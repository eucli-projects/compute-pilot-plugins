package colab

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"compute-pilot-plugins/internal/rescue"
)

const (
	defaultPortableDriveRoot = "ComfyUI_Colab"
	portableSSHComment       = "compute-pilot-portable"
)

type driveConfigFile struct {
	DriveRoot        string             `json:"drive_root,omitempty"`
	DriveRemoteName  string             `json:"drive_remote_name,omitempty"`
	DriveOAuth       *rescue.DriveOAuth `json:"drive_oauth,omitempty"`
	RescueRemoteName string             `json:"rescue_remote_name,omitempty"`
	RescueCrypt      *rescue.CryptInfo  `json:"rescue_crypt,omitempty"`
	Source           string             `json:"source,omitempty"`
	UpdatedAt        string             `json:"updated_at,omitempty"`
}

// DriveConfigStatus is the safe, non-secret status summary exposed over HTTP.
// Raw client_secret, refresh_token, key_b64, and private SSH keys are NEVER included.
type DriveConfigStatus struct {
	DriveConfigured     bool   `json:"drive_configured"`
	DriveSource         string `json:"drive_source"` // "plugin_data" | "host_config" | "none"
	DriveRoot           string `json:"drive_root"`
	DriveRemoteName     string `json:"drive_remote_name,omitempty"`
	ClientIDMasked      string `json:"client_id_masked,omitempty"`
	RefreshTokenMasked  string `json:"refresh_token_masked,omitempty"`
	RescueConfigured    bool   `json:"rescue_configured"`
	RescueSource        string `json:"rescue_source"` // "plugin_data" | "host_config" | "none"
	RescueRemoteName    string `json:"rescue_remote_name,omitempty"`
	RescueRemotePath    string `json:"rescue_remote_path,omitempty"`
	SSHKeyConfigured    bool   `json:"ssh_key_configured"`
	SSHKeySource        string `json:"ssh_key_source"` // "plugin_data" | "host_config" | "none"
	SSHPublicKeyPreview string `json:"ssh_public_key_preview,omitempty"`
	ImportSource        string `json:"import_source,omitempty"`
	UpdatedAt           string `json:"updated_at,omitempty"`
}

// DriveConfigManualUpdate updates one or more portable Drive / Rescue settings.
type DriveConfigManualUpdate struct {
	DriveRoot        string `json:"drive_root,omitempty"`
	ClientID         string `json:"client_id,omitempty"`
	ClientSecret     string `json:"client_secret,omitempty"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	RescueRemotePath string `json:"rescue_remote_path,omitempty"`
	RescuePassphrase string `json:"rescue_passphrase,omitempty"`
	RescueSalt       string `json:"rescue_salt,omitempty"`
	ClearRescue      bool   `json:"clear_rescue,omitempty"`
}

// RcloneImportResult summarizes a read-only rclone.conf import without exposing secrets.
type RcloneImportResult struct {
	ConfigPath      string                        `json:"config_path"`
	SelectedDrive   string                        `json:"selected_drive"`
	SelectedRescue  string                        `json:"selected_rescue,omitempty"`
	DiscoveredDrive []rescue.RcloneDriveCandidate `json:"discovered_drives"`
	DiscoveredCrypt []rescue.RcloneCryptCandidate `json:"discovered_crypts"`
	SSHKeyCreated   bool                          `json:"ssh_key_created"`
}

// DriveConfigStore persists Google Drive OAuth, Rescue Crypt, Drive Root, and
// a portable Ed25519 SSH keypair inside the plugin's private DataDir.
type DriveConfigStore struct {
	mu      sync.Mutex
	dataDir string
	cfg     driveConfigFile
}

func NewDriveConfigStore() *DriveConfigStore {
	return &DriveConfigStore{}
}

func (s *DriveConfigStore) SetDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = strings.TrimSpace(dir)
	if s.dataDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	s.cfg = driveConfigFile{}
	raw, err := os.ReadFile(filepath.Join(s.dataDir, "drive_config.json"))
	if err == nil {
		var parsed driveConfigFile
		if json.Unmarshal(raw, &parsed) == nil {
			s.cfg = parsed
		}
	}
	return nil
}

func (s *DriveConfigStore) EffectiveDriveRoot(fallback string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := cleanDriveRoot(s.cfg.DriveRoot); r != "" {
		return r
	}
	if r := cleanDriveRoot(fallback); r != "" {
		return r
	}
	return defaultPortableDriveRoot
}

func (s *DriveConfigStore) DriveOAuth() *rescue.DriveOAuth {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !isCompleteDriveOAuth(s.cfg.DriveOAuth) {
		return nil
	}
	cp := *s.cfg.DriveOAuth
	return &cp
}

func (s *DriveConfigStore) RescueCrypt() *rescue.CryptInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !isCompleteRescueCrypt(s.cfg.RescueCrypt) {
		return nil
	}
	cp := *s.cfg.RescueCrypt
	return &cp
}

func (s *DriveConfigStore) ImportFromRcloneConfig(
	ctx context.Context,
	rcloneBin, explicitPath, preferredDrive, preferredRescue, driveRoot string,
) (RcloneImportResult, error) {
	confPath, err := rescue.DiscoverRcloneConfigPath(ctx, rcloneBin, explicitPath)
	if err != nil {
		return RcloneImportResult{}, err
	}
	insp, err := rescue.InspectRcloneConfig(confPath)
	if err != nil {
		return RcloneImportResult{}, fmt.Errorf("解析 rclone 配置失败：%w", err)
	}
	driveName, rescueName, err := rescue.AutoSelectRemotes(insp, preferredDrive, preferredRescue)
	if err != nil {
		return RcloneImportResult{}, err
	}
	oauth, err := rescue.ExtractDriveOAuth(confPath, driveName)
	if err != nil {
		return RcloneImportResult{}, fmt.Errorf("提取 Google Drive OAuth 凭证失败：%w", err)
	}
	var cryptInfo *rescue.CryptInfo
	if rescueName != "" {
		cryptInfo, err = rescue.ExtractRescueCrypt(confPath, rescueName)
		if err != nil {
			return RcloneImportResult{}, fmt.Errorf("提取加密抢救配置失败：%w", err)
		}
	}

	s.mu.Lock()
	next := s.cfg
	if r := cleanDriveRoot(driveRoot); r != "" {
		next.DriveRoot = r
	}
	next.DriveRemoteName = driveName
	next.DriveOAuth = oauth
	next.RescueRemoteName = rescueName
	next.RescueCrypt = cryptInfo
	next.Source = "rclone_import"
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.saveLocked(next); err != nil {
		s.mu.Unlock()
		return RcloneImportResult{}, err
	}
	s.mu.Unlock()

	_, _, sshCreated, err := s.EnsurePortableSSHKey()
	if err != nil {
		return RcloneImportResult{}, fmt.Errorf("生成便携 SSH 密钥失败：%w", err)
	}

	return RcloneImportResult{
		ConfigPath:      confPath,
		SelectedDrive:   driveName,
		SelectedRescue:  rescueName,
		DiscoveredDrive: insp.Drives,
		DiscoveredCrypt: insp.Crypts,
		SSHKeyCreated:   sshCreated,
	}, nil
}

func (s *DriveConfigStore) UpdateManual(in DriveConfigManualUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.cfg
	changed := false

	if r := cleanDriveRoot(in.DriveRoot); r != "" {
		next.DriveRoot = r
		changed = true
	}

	oauthChanged, err := applyManualOAuthUpdate(&next, in)
	if err != nil {
		return err
	}
	rescueChanged, err := applyManualRescueUpdate(&next, in)
	if err != nil {
		return err
	}
	if !changed && !oauthChanged && !rescueChanged {
		return errors.New("未提供任何需要更新的网盘配置字段")
	}
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return s.saveLocked(next)
}

func applyManualOAuthUpdate(next *driveConfigFile, in DriveConfigManualUpdate) (bool, error) {
	cid := strings.TrimSpace(in.ClientID)
	csec := strings.TrimSpace(in.ClientSecret)
	rt := strings.TrimSpace(in.RefreshToken)
	if cid == "" && csec == "" && rt == "" {
		return false, nil
	}
	cur := rescue.DriveOAuth{}
	if next.DriveOAuth != nil {
		cur = *next.DriveOAuth
	}
	if cid != "" {
		cur.ClientID = cid
	}
	if csec != "" {
		cur.ClientSecret = csec
	}
	if rt != "" {
		cur.RefreshToken = rt
	}
	if !isCompleteDriveOAuth(&cur) {
		return false, errors.New("手动配置 Google Drive OAuth 时，client_id、client_secret、refresh_token 均不能为空")
	}
	next.DriveOAuth = &cur
	next.DriveRemoteName = "manual"
	next.Source = "manual"
	return true, nil
}

func applyManualRescueUpdate(next *driveConfigFile, in DriveConfigManualUpdate) (bool, error) {
	if in.ClearRescue {
		next.RescueCrypt = nil
		next.RescueRemoteName = ""
		return true, nil
	}
	rPath := strings.Trim(strings.TrimSpace(in.RescueRemotePath), "/")
	rPass := strings.TrimSpace(in.RescuePassphrase)
	rSalt := strings.TrimSpace(in.RescueSalt)
	if rPath == "" && rPass == "" && rSalt == "" {
		return false, nil
	}
	cur := rescue.CryptInfo{}
	if next.RescueCrypt != nil {
		cur = *next.RescueCrypt
	}
	if rPath != "" {
		cur.RemotePath = rPath
	}
	if rPass != "" {
		cur.KeyB64 = rescue.DeriveRescueKeyB64(rPass, rSalt)
	}
	if !isCompleteRescueCrypt(&cur) {
		return false, errors.New("配置加密抢救目录时，需要同时具备网盘抢救路径与加密口令")
	}
	if cur.UnderlyingRemote == "" {
		cur.UnderlyingRemote = "drive"
	}
	next.RescueCrypt = &cur
	if next.RescueRemoteName == "" {
		next.RescueRemoteName = "manual"
	}
	if next.Source == "" {
		next.Source = "manual"
	}
	return true, nil
}

func (s *DriveConfigStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = driveConfigFile{}
	if s.dataDir == "" {
		return nil
	}
	p := filepath.Join(s.dataDir, "drive_config.json")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *DriveConfigStore) PortableSSHKeyPaths() (string, string, bool) {
	s.mu.Lock()
	dir := s.dataDir
	s.mu.Unlock()
	if dir == "" {
		return "", "", false
	}
	keyPath := filepath.Join(dir, "ssh", "id_ed25519")
	pubPath := filepath.Join(dir, "ssh", "id_ed25519.pub")
	fiKey, errKey := os.Stat(keyPath)
	fiPub, errPub := os.Stat(pubPath)
	if errKey != nil || errPub != nil || fiKey.IsDir() || fiPub.IsDir() || fiKey.Size() == 0 || fiPub.Size() == 0 {
		return keyPath, pubPath, false
	}
	return keyPath, pubPath, true
}

// EnsurePortableSSHKey guarantees a portable OpenSSH Ed25519 keypair exists inside
// <DataDir>/ssh/ using pure Go stdlib with zero host ~/.ssh coupling.
func (s *DriveConfigStore) EnsurePortableSSHKey() (string, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dataDir == "" {
		return "", "", false, errors.New("drive config data directory not initialized")
	}
	sshDir := filepath.Join(s.dataDir, "ssh")
	keyPath := filepath.Join(sshDir, "id_ed25519")
	pubPath := filepath.Join(sshDir, "id_ed25519.pub")
	if fiK, eK := os.Stat(keyPath); eK == nil && !fiK.IsDir() && fiK.Size() > 0 {
		if fiP, eP := os.Stat(pubPath); eP == nil && !fiP.IsDir() && fiP.Size() > 0 {
			_ = lockPrivateKeyPermissions(keyPath)
			return keyPath, pubPath, false, nil
		}
	}
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return "", "", false, err
	}
	privPEM, pubLine, err := generateOpenSSHEd25519Keypair(portableSSHComment)
	if err != nil {
		return "", "", false, err
	}
	if err := atomicWriteFile(keyPath, privPEM, 0o600); err != nil {
		return "", "", false, err
	}
	if err := lockPrivateKeyPermissions(keyPath); err != nil {
		return "", "", false, err
	}
	if err := atomicWriteFile(pubPath, []byte(pubLine), 0o644); err != nil {
		return "", "", false, err
	}
	return keyPath, pubPath, true, nil
}

// lockPrivateKeyPermissions restricts an OpenSSH private key file strictly to the
// current user so OpenSSH accepts it even on portable drives with inherited ACLs.
func lockPrivateKeyPermissions(keyPath string) error {
	if runtime.GOOS != "windows" {
		return os.Chmod(keyPath, 0o600)
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("resolve current user for private key ACL: %w", err)
	}
	uid := strings.TrimSpace(u.Uid)
	if uid == "" {
		return nil
	}
	grantTarget := "*" + uid + ":(F)"
	cmd := exec.Command("icacls", keyPath, "/inheritance:r", "/grant:r", grantTarget)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("icacls lock private key failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *DriveConfigStore) Status(fallbackRoot string, hostHasDrive, hostHasRescue, hostHasSSH bool) DriveConfigStatus {
	s.mu.Lock()
	cfg := s.cfg
	dir := s.dataDir
	s.mu.Unlock()

	root := cleanDriveRoot(cfg.DriveRoot)
	if root == "" {
		root = cleanDriveRoot(fallbackRoot)
	}
	if root == "" {
		root = defaultPortableDriveRoot
	}

	st := DriveConfigStatus{
		DriveSource:  "none",
		DriveRoot:    root,
		RescueSource: "none",
		SSHKeySource: "none",
		ImportSource: cfg.Source,
		UpdatedAt:    cfg.UpdatedAt,
	}

	if isCompleteDriveOAuth(cfg.DriveOAuth) {
		st.DriveConfigured = true
		st.DriveSource = "plugin_data"
		st.DriveRemoteName = cfg.DriveRemoteName
		st.ClientIDMasked = maskSecretValue(cfg.DriveOAuth.ClientID)
		st.RefreshTokenMasked = maskSecretValue(cfg.DriveOAuth.RefreshToken)
	} else if hostHasDrive {
		st.DriveConfigured = true
		st.DriveSource = "host_config"
	}

	if isCompleteRescueCrypt(cfg.RescueCrypt) {
		st.RescueConfigured = true
		st.RescueSource = "plugin_data"
		st.RescueRemoteName = cfg.RescueRemoteName
		st.RescueRemotePath = cfg.RescueCrypt.RemotePath
	} else if hostHasRescue {
		st.RescueConfigured = true
		st.RescueSource = "host_config"
	}

	if dir != "" {
		pubPath := filepath.Join(dir, "ssh", "id_ed25519.pub")
		keyPath := filepath.Join(dir, "ssh", "id_ed25519")
		if fiK, eK := os.Stat(keyPath); eK == nil && !fiK.IsDir() && fiK.Size() > 0 {
			if rawPub, eP := os.ReadFile(pubPath); eP == nil && len(bytes.TrimSpace(rawPub)) > 0 {
				st.SSHKeyConfigured = true
				st.SSHKeySource = "plugin_data"
				st.SSHPublicKeyPreview = previewSSHPubKey(string(rawPub))
			}
		}
	}
	if !st.SSHKeyConfigured && hostHasSSH {
		st.SSHKeyConfigured = true
		st.SSHKeySource = "host_config"
	}

	return st
}

func (s *DriveConfigStore) saveLocked(next driveConfigFile) error {
	s.cfg = next
	if s.dataDir == "" {
		return nil
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "drive_config.json"), append(raw, '\n'), 0o600)
}

func atomicWriteFile(dst string, data []byte, perm os.FileMode) error {
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func cleanDriveRoot(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\\", "/"))
	s = strings.Trim(s, "/")
	if s == "" || s == "." || strings.Contains(s, "..") {
		return ""
	}
	return s
}

func isCompleteDriveOAuth(o *rescue.DriveOAuth) bool {
	return o != nil &&
		strings.TrimSpace(o.ClientID) != "" &&
		strings.TrimSpace(o.ClientSecret) != "" &&
		strings.TrimSpace(o.RefreshToken) != ""
}

func isCompleteRescueCrypt(c *rescue.CryptInfo) bool {
	return c != nil &&
		strings.TrimSpace(c.RemotePath) != "" &&
		strings.TrimSpace(c.KeyB64) != ""
}

func maskSecretValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if len(v) <= 10 {
		return "••••"
	}
	return v[:4] + "••••" + v[len(v)-4:]
}

func previewSSHPubKey(pub string) string {
	parts := strings.Fields(strings.TrimSpace(pub))
	if len(parts) < 2 {
		return ""
	}
	body := parts[1]
	if len(body) > 18 {
		body = body[:10] + "…" + body[len(body)-6:]
	}
	if len(parts) >= 3 {
		return parts[0] + " " + body + " " + parts[2]
	}
	return parts[0] + " " + body
}

// generateOpenSSHEd25519Keypair creates an unencrypted OpenSSH Ed25519 keypair
// in standard openssh-key-v1 wire format using pure Go stdlib.
func generateOpenSSHEd25519Keypair(comment string) ([]byte, string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	const keyType = "ssh-ed25519"

	var pubBuf bytes.Buffer
	writeSSHString(&pubBuf, []byte(keyType))
	writeSSHString(&pubBuf, pub)
	pubBlob := pubBuf.Bytes()

	var check [4]byte
	if _, err := rand.Read(check[:]); err != nil {
		return nil, "", err
	}

	var privSec bytes.Buffer
	privSec.Write(check[:])
	privSec.Write(check[:])
	writeSSHString(&privSec, []byte(keyType))
	writeSSHString(&privSec, pub)
	writeSSHString(&privSec, priv)
	writeSSHString(&privSec, []byte(comment))
	for i := 1; privSec.Len()%8 != 0; i++ {
		privSec.WriteByte(byte(i))
	}

	var outer bytes.Buffer
	outer.WriteString("openssh-key-v1\x00")
	writeSSHString(&outer, []byte("none"))
	writeSSHString(&outer, []byte("none"))
	writeSSHString(&outer, nil)
	_ = binary.Write(&outer, binary.BigEndian, uint32(1))
	writeSSHString(&outer, pubBlob)
	writeSSHString(&outer, privSec.Bytes())

	privPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "OPENSSH PRIVATE KEY",
		Bytes: outer.Bytes(),
	})
	pubLine := fmt.Sprintf("%s %s %s\n", keyType, base64.StdEncoding.EncodeToString(pubBlob), comment)
	return privPEM, pubLine, nil
}

func writeSSHString(buf *bytes.Buffer, b []byte) {
	_ = binary.Write(buf, binary.BigEndian, uint32(len(b)))
	buf.Write(b)
}
