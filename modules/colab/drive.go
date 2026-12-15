package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"compute-pilot-plugins/internal/rescue"
)

type DriveBundleFile struct {
	Name       string `json:"name"`
	SizeBytes  int64  `json:"size_bytes"`
	ModifiedAt string `json:"modified_at,omitempty"`
	IsLatest   bool   `json:"is_latest"`
}

type DriveProfileAssets struct {
	Profile string            `json:"profile"`
	Latest  string            `json:"latest,omitempty"`
	History []string          `json:"history,omitempty"`
	Bundles []DriveBundleFile `json:"bundles"`
}

type DriveScanSnapshot struct {
	DriveRoot   string               `json:"drive_root"`
	ScannedAt   string               `json:"scanned_at"`
	Profiles    []DriveProfileAssets `json:"profiles"`
	PrivateLoRA []DriveBundleFile    `json:"private_loras"`
}

// DriveCacheStore persists the latest Google Drive bundle scan snapshot under a plugin's private dir.
type DriveCacheStore struct {
	mu      sync.Mutex
	dataDir string
	cache   *DriveScanSnapshot
}

func NewDriveCacheStore() *DriveCacheStore {
	return &DriveCacheStore{}
}

func (s *DriveCacheStore) SetDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "drive_cache.json")); err == nil {
		var snap DriveScanSnapshot
		if json.Unmarshal(raw, &snap) == nil {
			s.cache = &snap
		}
	}
	return nil
}

func (s *DriveCacheStore) Save(snap DriveScanSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := snap
	s.cache = &cp
	if s.dataDir == "" {
		return
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	p := filepath.Join(s.dataDir, "drive_cache.json")
	if os.WriteFile(p+".tmp", append(raw, '\n'), 0o600) == nil {
		_ = os.Rename(p+".tmp", p)
	}
}

func (s *DriveCacheStore) Load() *DriveScanSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		return nil
	}
	cp := *s.cache
	return &cp
}

var (
	driveOAuthTokenURL = "https://oauth2.googleapis.com/token"
	driveFilesBaseURL  = "https://www.googleapis.com/drive/v3/files"
)

// PullEncryptedRescueWithOAuth downloads, decrypts, and removes CGW1 AES-256-GCM
// rescue files from Google Drive using pure Go Drive REST API v3 (zero rclone binary required).
func PullEncryptedRescueWithOAuth(ctx context.Context, oauth *rescue.DriveOAuth, rescueInfo *rescue.CryptInfo, rescuedDir string) (map[string]any, error) {
	if rescueInfo == nil || strings.TrimSpace(rescueInfo.RemotePath) == "" || strings.TrimSpace(rescueInfo.KeyB64) == "" {
		return map[string]any{
			"rescued_files": []string{},
			"pulled_count":  0,
			"target_dir":    rescuedDir,
			"message":       "未配置加密抢救目录，暂无可拉取文件",
		}, nil
	}
	if oauth == nil {
		return nil, fmt.Errorf("未配置 Google Drive OAuth 凭证，请先在「模型与网盘 → Google Drive 整合包」中一键导入或手动配置")
	}
	if err := os.MkdirAll(rescuedDir, 0o755); err != nil {
		return nil, err
	}

	cli := &http.Client{Timeout: 60 * time.Second}
	token, err := exchangeDriveToken(ctx, cli, oauth)
	if err != nil {
		return nil, err
	}

	rescueFolderPath := strings.Trim(rescueInfo.RemotePath, "/") + "/rescue"
	rootID, err := driveResolveFolder(ctx, cli, token, rescueFolderPath)
	if err != nil {
		return nil, fmt.Errorf("定位云端加密抢救目录失败：%w", err)
	}

	pulledNow := 0
	if rootID != "" {
		if n, err := pullRescueFolderRecursive(ctx, cli, token, rootID, rescueInfo.KeyB64, rescuedDir, false); err != nil {
			return nil, err
		} else {
			pulledNow = n
		}
	}

	files := listLocalRescuedFiles(rescuedDir)
	msg := fmt.Sprintf("加密抢救拉取完成（本次新解密 %d 个，本地共 %d 个文件）", pulledNow, len(files))
	if pulledNow == 0 && len(files) == 0 {
		msg = "云端加密抢救目录当前为空，无待恢复文件"
	}
	return map[string]any{
		"rescued_files": files,
		"pulled_count":  pulledNow,
		"target_dir":    rescuedDir,
		"message":       msg,
	}, nil
}

func pullRescueFolderRecursive(
	ctx context.Context,
	cli *http.Client,
	token, folderID, keyB64, rescuedDir string,
	deleteIfEmpty bool,
) (int, error) {
	pulled := 0
	files, err := driveListChildren(ctx, cli, token, folderID, false)
	if err != nil {
		return 0, err
	}
	remainingOther := 0
	for _, f := range files {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".cenc") {
			remainingOther++
			continue
		}
		raw, dErr := driveDownloadBytes(ctx, cli, token, f.ID)
		if dErr != nil {
			return pulled, fmt.Errorf("下载加密抢救文件 %s 失败：%w", f.Name, dErr)
		}
		origName, plain, decErr := rescue.DecryptPayload(raw, keyB64)
		if decErr != nil {
			return pulled, fmt.Errorf("解密抢救文件 %s 失败：%w", f.Name, decErr)
		}
		safeRel := filepath.Clean(filepath.FromSlash(origName))
		if strings.HasPrefix(safeRel, "..") || filepath.IsAbs(safeRel) || safeRel == "." {
			safeRel = filepath.Base(safeRel)
		}
		dst := filepath.Join(rescuedDir, safeRel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return pulled, err
		}
		if err := atomicWriteFile(dst, plain, 0o644); err != nil {
			return pulled, err
		}
		_ = driveDeleteFile(ctx, cli, token, f.ID)
		pulled++
	}

	subfolders, err := driveListChildren(ctx, cli, token, folderID, true)
	if err != nil {
		return pulled, err
	}
	for _, sub := range subfolders {
		n, sErr := pullRescueFolderRecursive(ctx, cli, token, sub.ID, keyB64, rescuedDir, true)
		pulled += n
		if sErr != nil {
			return pulled, sErr
		}
	}

	if deleteIfEmpty && remainingOther == 0 && len(subfolders) == 0 {
		_ = driveDeleteFile(ctx, cli, token, folderID)
	}
	return pulled, nil
}

func listLocalRescuedFiles(rescuedDir string) []string {
	files := []string{}
	_ = filepath.WalkDir(rescuedDir, func(fpath string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() {
			if rel, rErr := filepath.Rel(rescuedDir, fpath); rErr == nil {
				files = append(files, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(files)
	return files
}

// PullEncryptedRescue moves CGW1 AES-256-GCM encrypted rescue files from Drive and decrypts them locally.
func PullEncryptedRescue(ctx context.Context, rcloneBin, rcloneConf, rescueRemote, rescuedDir string) (map[string]any, error) {
	if strings.TrimSpace(rescueRemote) == "" {
		return map[string]any{
			"rescued_files": []string{},
			"target_dir":    rescuedDir,
			"message":       "未配置 rescue_remote，暂无加密抢救目录",
		}, nil
	}
	if err := os.MkdirAll(rescuedDir, 0o755); err != nil {
		return nil, err
	}
	rescueInfo, err := rescue.ExtractRescueCrypt(rcloneConf, rescueRemote)
	if err != nil {
		return nil, fmt.Errorf("read rescue crypt config: %w", err)
	}
	if rescueInfo != nil {
		if err := pullAndDecryptRescueStage(ctx, rcloneBin, rcloneConf, rescuedDir, rescueInfo); err != nil {
			return nil, err
		}
	}

	var files []string
	_ = filepath.WalkDir(rescuedDir, func(fpath string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() {
			if rel, rErr := filepath.Rel(rescuedDir, fpath); rErr == nil {
				files = append(files, rel)
			}
		}
		return nil
	})
	return map[string]any{
		"rescued_files": files,
		"target_dir":    rescuedDir,
		"message":       fmt.Sprintf("加密抢救拉取完成（共 %d 个文件）", len(files)),
	}, nil
}

func pullAndDecryptRescueStage(ctx context.Context, rcloneBin, rcloneConf, rescuedDir string, rescueInfo *rescue.CryptInfo) error {
	encStage := filepath.Join(rescuedDir, ".enc_stage")
	_ = os.MkdirAll(encStage, 0o755)
	defer func() { _ = os.RemoveAll(encStage) }()

	encSrc := rescueInfo.UnderlyingRemote + ":" + strings.Trim(rescueInfo.RemotePath, "/") + "/rescue"
	var args []string
	if strings.TrimSpace(rcloneConf) != "" {
		args = append(args, "--config", rcloneConf)
	}
	args = append(args, "move", encSrc, encStage, "--include", "*.cenc", "--transfers", "4")
	cmd := exec.CommandContext(ctx, rcloneBin, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if rErr := cmd.Run(); rErr != nil && !strings.Contains(strings.ToLower(buf.String()), "directory not found") {
		return fmt.Errorf("rclone pull encrypted rescue failed: %w\n%s", rErr, buf.String())
	}
	_ = filepath.WalkDir(encStage, func(fpath string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".cenc") {
			decryptSingleRescueFile(fpath, rescuedDir, rescueInfo.KeyB64)
		}
		return nil
	})
	return nil
}

func decryptSingleRescueFile(fpath, rescuedDir, keyB64 string) {
	raw, err := os.ReadFile(fpath)
	if err != nil {
		return
	}
	origName, plain, err := rescue.DecryptPayload(raw, keyB64)
	if err != nil {
		return
	}
	safeRel := filepath.Clean(filepath.FromSlash(origName))
	if strings.HasPrefix(safeRel, "..") || filepath.IsAbs(safeRel) {
		safeRel = filepath.Base(safeRel)
	}
	dst := filepath.Join(rescuedDir, safeRel)
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	if os.WriteFile(dst, plain, 0o644) == nil {
		_ = os.Remove(fpath)
	}
}

// ScanGoogleDrive inspects <drive_root>/env/* and <drive_root>/models/loras using pure Go Drive REST API v3.
func ScanGoogleDrive(ctx context.Context, rcloneConf, driveRemote, driveRoot string) (DriveScanSnapshot, error) {
	oauth, err := rescue.ExtractDriveOAuth(rcloneConf, driveRemote)
	if err != nil {
		return DriveScanSnapshot{}, err
	}
	if oauth == nil {
		return DriveScanSnapshot{}, fmt.Errorf("未配置 Google Drive 凭证，请先在「模型与网盘 → Google Drive 整合包」中一键导入或手动配置")
	}
	return ScanGoogleDriveWithOAuth(ctx, oauth, driveRoot)
}

// ScanGoogleDriveWithOAuth inspects <drive_root>/env/* and <drive_root>/models/loras directly
// via Google Drive REST API v3 using portable OAuth credentials (zero rclone binary required).
func ScanGoogleDriveWithOAuth(ctx context.Context, oauth *rescue.DriveOAuth, driveRoot string) (DriveScanSnapshot, error) {
	if !isCompleteDriveOAuth(oauth) {
		return DriveScanSnapshot{}, fmt.Errorf("未配置 Google Drive 凭证，请先在「模型与网盘 → Google Drive 整合包」中一键导入或手动配置")
	}
	if strings.TrimSpace(driveRoot) == "" {
		driveRoot = defaultPortableDriveRoot
	}

	cli := &http.Client{Timeout: 25 * time.Second}
	token, err := exchangeDriveToken(ctx, cli, oauth)
	if err != nil {
		return DriveScanSnapshot{}, err
	}

	snap := DriveScanSnapshot{
		DriveRoot:   driveRoot,
		ScannedAt:   time.Now().UTC().Format(time.RFC3339),
		Profiles:    []DriveProfileAssets{},
		PrivateLoRA: []DriveBundleFile{},
	}

	rootID, err := driveResolveFolder(ctx, cli, token, driveRoot)
	if err != nil || rootID == "" {
		return snap, err
	}

	snap.Profiles = scanDriveEnvProfiles(ctx, cli, token, rootID)
	snap.PrivateLoRA = scanDrivePrivateLoRAs(ctx, cli, token, rootID)

	return snap, nil
}

func scanDriveEnvProfiles(ctx context.Context, cli *http.Client, token, rootID string) []DriveProfileAssets {
	out := []DriveProfileAssets{}
	envID, err := driveFindChildFolder(ctx, cli, token, rootID, "env")
	if err != nil || envID == "" {
		return out
	}
	profFolders, err := driveListChildren(ctx, cli, token, envID, true)
	if err != nil {
		return out
	}
	for _, pf := range profFolders {
		if pa, ok := scanOneDriveProfile(ctx, cli, token, pf); ok {
			out = append(out, pa)
		}
	}
	return out
}

func scanOneDriveProfile(ctx context.Context, cli *http.Client, token string, pf driveItem) (DriveProfileAssets, bool) {
	files, err := driveListChildren(ctx, cli, token, pf.ID, false)
	if err != nil {
		return DriveProfileAssets{}, false
	}
	pa := DriveProfileAssets{Profile: pf.Name, Bundles: []DriveBundleFile{}}
	for _, f := range files {
		if f.Name == "latest.json" {
			pa.Latest, pa.History = parseDriveLatestManifest(ctx, cli, token, f.ID)
			continue
		}
		if strings.HasSuffix(strings.ToLower(f.Name), ".tar") {
			sz, _ := strconv.ParseInt(f.Size, 10, 64)
			pa.Bundles = append(pa.Bundles, DriveBundleFile{
				Name:       f.Name,
				SizeBytes:  sz,
				ModifiedAt: f.ModifiedTime,
			})
		}
	}
	for i := range pa.Bundles {
		if pa.Bundles[i].Name == pa.Latest {
			pa.Bundles[i].IsLatest = true
		}
	}
	sort.Slice(pa.Bundles, func(i, j int) bool { return pa.Bundles[i].Name > pa.Bundles[j].Name })
	return pa, true
}

func parseDriveLatestManifest(ctx context.Context, cli *http.Client, token, fileID string) (string, []string) {
	txt, err := driveDownloadText(ctx, cli, token, fileID)
	if err != nil {
		return "", nil
	}
	var mf struct {
		Latest  string   `json:"latest"`
		History []string `json:"history"`
	}
	if json.Unmarshal([]byte(txt), &mf) != nil {
		return "", nil
	}
	return mf.Latest, mf.History
}

func scanDrivePrivateLoRAs(ctx context.Context, cli *http.Client, token, rootID string) []DriveBundleFile {
	out := []DriveBundleFile{}
	modelsID, err := driveFindChildFolder(ctx, cli, token, rootID, "models")
	if err != nil || modelsID == "" {
		return out
	}
	lorasID, err := driveFindChildFolder(ctx, cli, token, modelsID, "loras")
	if err != nil || lorasID == "" {
		return out
	}
	files, err := driveListChildren(ctx, cli, token, lorasID, false)
	if err != nil {
		return out
	}
	for _, f := range files {
		sz, _ := strconv.ParseInt(f.Size, 10, 64)
		out = append(out, DriveBundleFile{
			Name:       f.Name,
			SizeBytes:  sz,
			ModifiedAt: f.ModifiedTime,
		})
	}
	return out
}

type driveItem struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	MimeType     string `json:"mimeType"`
	Size         string `json:"size"`
	ModifiedTime string `json:"modifiedTime"`
}

func exchangeDriveToken(ctx context.Context, cli *http.Client, oauth *rescue.DriveOAuth) (string, error) {
	form := url.Values{
		"client_id":     {oauth.ClientID},
		"client_secret": {oauth.ClientSecret},
		"refresh_token": {oauth.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, driveOAuthTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("oauth token exchange status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	return parsed.AccessToken, nil
}

func driveResolveFolder(ctx context.Context, cli *http.Client, token, pathStr string) (string, error) {
	parent := "root"
	for _, part := range strings.Split(strings.Trim(pathStr, "/"), "/") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := driveFindChildFolder(ctx, cli, token, parent, part)
		if err != nil || id == "" {
			return "", err
		}
		parent = id
	}
	return parent, nil
}

func driveFindChildFolder(ctx context.Context, cli *http.Client, token, parentID, name string) (string, error) {
	esc := strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), `'`, `\'`)
	q := fmt.Sprintf("'%s' in parents and name = '%s' and mimeType = 'application/vnd.google-apps.folder' and trashed = false", parentID, esc)
	items, err := driveQuery(ctx, cli, token, q, 1)
	if err != nil || len(items) == 0 {
		return "", err
	}
	return items[0].ID, nil
}

func driveListChildren(ctx context.Context, cli *http.Client, token, parentID string, foldersOnly bool) ([]driveItem, error) {
	op := "!="
	if foldersOnly {
		op = "="
	}
	q := fmt.Sprintf("'%s' in parents and mimeType %s 'application/vnd.google-apps.folder' and trashed = false", parentID, op)
	return driveQuery(ctx, cli, token, q, 100)
}

func driveQuery(ctx context.Context, cli *http.Client, token, q string, pageSize int) ([]driveItem, error) {
	params := url.Values{
		"q":                         {q},
		"fields":                    {"files(id,name,mimeType,size,modifiedTime)"},
		"pageSize":                  {strconv.Itoa(pageSize)},
		"supportsAllDrives":         {"true"},
		"includeItemsFromAllDrives": {"true"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, driveFilesBaseURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("drive list status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var parsed struct {
		Files []driveItem `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	return parsed.Files, nil
}

func driveDownloadBytes(ctx context.Context, cli *http.Client, token, fileID string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, driveFilesBaseURL+"/"+url.PathEscape(fileID)+"?alt=media&supportsAllDrives=true", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("drive download status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return io.ReadAll(resp.Body)
}

func driveDownloadText(ctx context.Context, cli *http.Client, token, fileID string) (string, error) {
	b, err := driveDownloadBytes(ctx, cli, token, fileID)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func driveDeleteFile(ctx context.Context, cli *http.Client, token, fileID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, driveFilesBaseURL+"/"+url.PathEscape(fileID)+"?supportsAllDrives=true", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("drive delete status %d", resp.StatusCode)
}
