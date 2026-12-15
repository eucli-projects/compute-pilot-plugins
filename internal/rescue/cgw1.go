package rescue

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const wireMagic = "CGW1"

type DriveOAuth struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

type CryptInfo struct {
	UnderlyingRemote string `json:"underlying_remote"`
	RemotePath       string `json:"remote_path"`
	KeyB64           string `json:"key_b64"`
}

type RcloneDriveCandidate struct {
	Name            string `json:"name"`
	HasOAuth        bool   `json:"has_oauth"`
	HasClientID     bool   `json:"has_client_id"`
	HasClientSecret bool   `json:"has_client_secret"`
	HasRefreshToken bool   `json:"has_refresh_token"`
}

type RcloneCryptCandidate struct {
	Name             string `json:"name"`
	UnderlyingRemote string `json:"underlying_remote"`
	RemotePath       string `json:"remote_path"`
	HasPassword      bool   `json:"has_password"`
}

type RcloneInspection struct {
	ConfigPath string                 `json:"config_path"`
	Drives     []RcloneDriveCandidate `json:"drives"`
	Crypts     []RcloneCryptCandidate `json:"crypts"`
}

// DeriveRescueKeyB64 deterministically derives the 32-byte AES-256 CGW1 rescue key
// from a password and optional salt using SHA-256.
func DeriveRescueKeyB64(password, salt string) string {
	sum := sha256.Sum256([]byte(password + ":" + salt))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func parseRcloneINIOrdered(confPath string) ([]string, map[string]map[string]string, error) {
	f, err := os.Open(confPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	var order []string
	sections := make(map[string]map[string]string)
	var current string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			current = strings.TrimSpace(line[1 : len(line)-1])
			if _, ok := sections[current]; !ok {
				sections[current] = make(map[string]string)
				order = append(order, current)
			}
			continue
		}
		if current == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		sections[current][strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	return order, sections, nil
}

func parseRcloneINI(confPath string) (map[string]map[string]string, error) {
	_, sections, err := parseRcloneINIOrdered(confPath)
	return sections, err
}

func isRegularFile(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// DiscoverRcloneConfigPath locates an existing rclone.conf read-only via standard
// precedence: explicit path -> RCLONE_CONFIG env -> `rclone config file` ->
// OS user config dir -> ~/.config/rclone/rclone.conf -> ~/.rclone.conf.
func DiscoverRcloneConfigPath(ctx context.Context, rcloneBin, explicitPath string) (string, error) {
	if p := strings.TrimSpace(explicitPath); p != "" {
		if isRegularFile(p) {
			return p, nil
		}
		return "", fmt.Errorf("指定的 rclone 配置文件不存在：%s", p)
	}
	if envPath := strings.TrimSpace(os.Getenv("RCLONE_CONFIG")); envPath != "" && isRegularFile(envPath) {
		return envPath, nil
	}
	bin := strings.TrimSpace(rcloneBin)
	if bin == "" {
		bin = "rclone"
	}
	if _, lookErr := exec.LookPath(bin); lookErr == nil {
		cCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := exec.CommandContext(cCtx, bin, "config", "file").CombinedOutput()
		cancel()
		if err == nil {
			lines := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
			for i := len(lines) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(lines[i])
				if cand != "" && isRegularFile(cand) {
					return cand, nil
				}
			}
		}
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		cand := filepath.Join(cfgDir, "rclone", "rclone.conf")
		if isRegularFile(cand) {
			return cand, nil
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, cand := range []string{
			filepath.Join(home, ".config", "rclone", "rclone.conf"),
			filepath.Join(home, ".rclone.conf"),
		} {
			if isRegularFile(cand) {
				return cand, nil
			}
		}
	}
	return "", errors.New("未在本机发现可用的 rclone.conf 配置文件，请先确认已安装配置 rclone，或在弹窗中手动填入 OAuth 凭证")
}

// InspectRcloneConfig reads an rclone.conf read-only and summarizes discovered
// Google Drive and Crypt remotes without exposing any raw credentials.
func InspectRcloneConfig(confPath string) (RcloneInspection, error) {
	order, sections, err := parseRcloneINIOrdered(confPath)
	if err != nil {
		return RcloneInspection{}, err
	}
	insp := RcloneInspection{
		ConfigPath: confPath,
		Drives:     []RcloneDriveCandidate{},
		Crypts:     []RcloneCryptCandidate{},
	}
	for _, name := range order {
		sec := sections[name]
		typ := strings.ToLower(strings.TrimSpace(sec["type"]))
		switch typ {
		case "drive":
			var tok struct {
				RefreshToken string `json:"refresh_token"`
			}
			if rawTok := sec["token"]; rawTok != "" {
				_ = json.Unmarshal([]byte(rawTok), &tok)
			}
			hasCID := strings.TrimSpace(sec["client_id"]) != ""
			hasCSec := strings.TrimSpace(sec["client_secret"]) != ""
			hasRT := strings.TrimSpace(tok.RefreshToken) != ""
			insp.Drives = append(insp.Drives, RcloneDriveCandidate{
				Name:            name,
				HasOAuth:        hasCID && hasCSec && hasRT,
				HasClientID:     hasCID,
				HasClientSecret: hasCSec,
				HasRefreshToken: hasRT,
			})
		case "crypt":
			underRemote, underPath, ok := strings.Cut(sec["remote"], ":")
			if !ok {
				continue
			}
			insp.Crypts = append(insp.Crypts, RcloneCryptCandidate{
				Name:             name,
				UnderlyingRemote: strings.TrimSpace(underRemote),
				RemotePath:       strings.Trim(strings.TrimSpace(underPath), "/"),
				HasPassword:      strings.TrimSpace(sec["password"]) != "",
			})
		}
	}
	return insp, nil
}

// AutoSelectRemotes chooses the best Google Drive remote and optional matching
// Crypt remote from an inspected rclone.conf using purely generic heuristics.
func AutoSelectRemotes(insp RcloneInspection, preferredDrive, preferredRescue string) (string, string, error) {
	chosenDrive, err := selectDriveRemote(insp, strings.TrimRight(strings.TrimSpace(preferredDrive), ":"))
	if err != nil {
		return "", "", err
	}
	chosenRescue, err := selectRescueRemote(insp, chosenDrive, strings.TrimRight(strings.TrimSpace(preferredRescue), ":"))
	if err != nil {
		return "", "", err
	}
	return chosenDrive, chosenRescue, nil
}

func selectDriveRemote(insp RcloneInspection, prefDrive string) (string, error) {
	if prefDrive != "" {
		for _, d := range insp.Drives {
			if !strings.EqualFold(d.Name, prefDrive) {
				continue
			}
			if !d.HasOAuth {
				return "", fmt.Errorf("rclone 远端 %q 缺少完整 OAuth 凭证（需要 client_id、client_secret 与 refresh_token）", d.Name)
			}
			return d.Name, nil
		}
		return "", fmt.Errorf("在 rclone.conf 中未找到 Google Drive 远端 %q", prefDrive)
	}

	var ready []RcloneDriveCandidate
	for _, d := range insp.Drives {
		if d.HasOAuth {
			ready = append(ready, d)
		}
	}
	if len(ready) == 0 {
		if len(insp.Drives) > 0 {
			return "", fmt.Errorf("检测到 Google Drive 远端（%s），但缺少自定义 client_id / client_secret；直连 Drive API 需要自定义 OAuth 凭证，请改用手动编辑填写或在 rclone 中配置 OAuth Client", insp.Drives[0].Name)
		}
		return "", errors.New("rclone.conf 中未找到 type = drive 的 Google Drive 配置节")
	}
	// Prefer a Drive remote that already has a valid paired crypt remote.
	for _, d := range ready {
		if hasPairedCrypt(insp.Crypts, d.Name) {
			return d.Name, nil
		}
	}
	return ready[0].Name, nil
}

func hasPairedCrypt(crypts []RcloneCryptCandidate, driveName string) bool {
	for _, c := range crypts {
		if c.HasPassword && strings.EqualFold(c.UnderlyingRemote, driveName) {
			return true
		}
	}
	return false
}

func selectRescueRemote(insp RcloneInspection, chosenDrive, prefRescue string) (string, error) {
	if prefRescue != "" {
		for _, c := range insp.Crypts {
			if !strings.EqualFold(c.Name, prefRescue) {
				continue
			}
			if !c.HasPassword {
				return "", fmt.Errorf("加密抢救远端 %q 缺少 password 字段", c.Name)
			}
			return c.Name, nil
		}
		return "", fmt.Errorf("在 rclone.conf 中未找到加密远端 %q", prefRescue)
	}

	var matching []RcloneCryptCandidate
	for _, c := range insp.Crypts {
		if c.HasPassword && strings.EqualFold(c.UnderlyingRemote, chosenDrive) {
			matching = append(matching, c)
		}
	}
	if len(matching) == 0 {
		return "", nil
	}
	for _, c := range matching {
		low := strings.ToLower(c.Name + " " + c.RemotePath)
		if strings.Contains(low, "rescue") || strings.Contains(low, "comfy") {
			return c.Name, nil
		}
	}
	return matching[0].Name, nil
}

// ExtractDriveOAuth extracts OAuth client credentials and refresh token for a Google Drive
// remote section in rclone.conf so remote workloads can access Drive REST API v3 directly
// in Python without installing an rclone binary on remote compute nodes.
func ExtractDriveOAuth(confPath, remoteName string) (*DriveOAuth, error) {
	remoteName = strings.TrimRight(strings.TrimSpace(remoteName), ":")
	if strings.TrimSpace(confPath) == "" || remoteName == "" {
		return nil, nil
	}
	sections, err := parseRcloneINI(confPath)
	if err != nil {
		return nil, err
	}
	sec, ok := sections[remoteName]
	if !ok {
		return nil, fmt.Errorf("remote %q not found in rclone config", remoteName)
	}
	var tok struct {
		RefreshToken string `json:"refresh_token"`
	}
	if rawTok := sec["token"]; rawTok != "" {
		if err := json.Unmarshal([]byte(rawTok), &tok); err != nil {
			return nil, fmt.Errorf("parse token json for remote %q: %w", remoteName, err)
		}
	}
	if sec["client_id"] == "" || sec["client_secret"] == "" || tok.RefreshToken == "" {
		return nil, fmt.Errorf("remote %q is missing client_id, client_secret, or refresh_token", remoteName)
	}
	return &DriveOAuth{
		ClientID:     sec["client_id"],
		ClientSecret: sec["client_secret"],
		RefreshToken: tok.RefreshToken,
	}, nil
}

// ExtractRescueCrypt reads an rclone crypt remote definition and derives an AES-256 key
// for pure-Python remote rescue encryption alongside its underlying Drive path.
func ExtractRescueCrypt(confPath, rescueRemote string) (*CryptInfo, error) {
	rescueRemote = strings.TrimRight(strings.TrimSpace(rescueRemote), ":")
	if strings.TrimSpace(confPath) == "" || rescueRemote == "" {
		return nil, nil
	}
	sections, err := parseRcloneINI(confPath)
	if err != nil {
		return nil, err
	}
	sec, ok := sections[rescueRemote]
	if !ok {
		return nil, fmt.Errorf("rescue remote %q not found in rclone config", rescueRemote)
	}
	rawTarget := sec["remote"]
	underRemote, underPath, ok := strings.Cut(rawTarget, ":")
	if !ok || strings.TrimSpace(underRemote) == "" {
		return nil, fmt.Errorf("rescue remote %q has invalid target %q", rescueRemote, rawTarget)
	}
	pw1 := sec["password"]
	pw2 := sec["password2"]
	if pw1 == "" {
		return nil, fmt.Errorf("rescue remote %q missing password", rescueRemote)
	}
	return &CryptInfo{
		UnderlyingRemote: strings.TrimSpace(underRemote),
		RemotePath:       strings.Trim(strings.TrimSpace(underPath), "/"),
		KeyB64:           DeriveRescueKeyB64(pw1, pw2),
	}, nil
}

// EncryptPayload encrypts a relative filename + payload into the CGW1 AES-256-GCM wire format.
func EncryptPayload(origRelPath string, payload []byte, keyB64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyB64))
	if err != nil || len(key) != 32 {
		return nil, errors.New("invalid 32-byte rescue key")
	}
	nameBytes := []byte(filepath.ToSlash(origRelPath))
	if len(nameBytes) > 65535 {
		return nil, errors.New("filename too long")
	}
	plain := make([]byte, 2+len(nameBytes)+len(payload))
	binary.BigEndian.PutUint16(plain[0:2], uint16(len(nameBytes)))
	copy(plain[2:2+len(nameBytes)], nameBytes)
	copy(plain[2+len(nameBytes):], payload)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, []byte(wireMagic))
	out := make([]byte, 0, len(wireMagic)+len(nonce)+len(ct))
	out = append(out, []byte(wireMagic)...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

// DecryptPayload verifies and decrypts a CGW1 AES-256-GCM encrypted rescue blob.
func DecryptPayload(blob []byte, keyB64 string) (string, []byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(keyB64))
	if err != nil || len(key) != 32 {
		return "", nil, errors.New("invalid 32-byte rescue key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", nil, err
	}
	hdrLen := len(wireMagic) + gcm.NonceSize()
	if len(blob) <= hdrLen || string(blob[:len(wireMagic)]) != wireMagic {
		return "", nil, errors.New("invalid CGW1 rescue header")
	}
	nonce := blob[len(wireMagic):hdrLen]
	ct := blob[hdrLen:]
	plain, err := gcm.Open(nil, nonce, ct, []byte(wireMagic))
	if err != nil {
		return "", nil, fmt.Errorf("rescue decrypt failed: %w", err)
	}
	if len(plain) < 2 {
		return "", nil, errors.New("corrupt rescue payload")
	}
	nameLen := int(binary.BigEndian.Uint16(plain[0:2]))
	if 2+nameLen > len(plain) {
		return "", nil, errors.New("corrupt rescue filename length")
	}
	return string(plain[2 : 2+nameLen]), plain[2+nameLen:], nil
}
