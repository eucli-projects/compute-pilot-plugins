package colab

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// Official remote copy-paste redirect URI registered to Google's Colab/Cloud SDK OAuth client.
	RemoteOAuthRedirectURI = "https://sdk.cloud.google.com/applicationdefaultauthcode.html"
	DefaultTokenInfoURL    = "https://oauth2.googleapis.com/tokeninfo"
	oauthFlowTTL           = 15 * time.Minute
)

// PublicOAuthScopes matches official colab_cli.auth.PUBLIC_SCOPES.
var PublicOAuthScopes = []string{
	"openid",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/colaboratory",
	"https://www.googleapis.com/auth/drive.file",
}

// AuthorizedUserCredentials is the standard Google ADC authorized_user JSON written
// strictly inside `<pluginDataDir>/accounts/<id>/credentials.json` (0o600) and NEVER
// exposed in any API response or DOM payload.
type AuthorizedUserCredentials struct {
	Type           string `json:"type"`
	ClientID       string `json:"client_id"`
	ClientSecret   string `json:"client_secret"`
	RefreshToken   string `json:"refresh_token"`
	QuotaProjectID string `json:"quota_project_id,omitempty"`
}

// OAuthClientConfig represents Google's installed-app OAuth client metadata loaded dynamically
// at runtime from `~/.colab-cli-oauth-config.json` or the installed `colab_cli` package.
type OAuthClientConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AuthURI      string `json:"auth_uri"`
	TokenURI     string `json:"token_uri"`
}

// AccountMeta is the non-secret metadata persisted in `<pluginDataDir>/accounts/accounts.json`.
type AccountMeta struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	Email     string     `json:"email,omitempty"`
	Tier      string     `json:"tier,omitempty"`
	Source    string     `json:"source"` // "oauth_web" | "system_import"
	IsDefault bool       `json:"is_default"`
	CreatedAt string     `json:"created_at"`
	LastUsage *UsageInfo `json:"last_usage,omitempty"`
	LastError string     `json:"last_error,omitempty"`
}

// AccountRuntime holds the resolved per-account isolated file paths injected per subprocess.
type AccountRuntime struct {
	CredentialsPath string
	SessionsPath    string
}

// AccountStore manages multiple isolated Colab accounts inside a single portable plugin data dir.
type AccountStore struct {
	mu       sync.Mutex
	rootDir  string
	accounts []AccountMeta
}

func NewAccountStore() *AccountStore {
	return &AccountStore{}
}

func (s *AccountStore) SetDir(pluginDataDir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rootDir = filepath.Join(pluginDataDir, "accounts")
	if err := os.MkdirAll(s.rootDir, 0o700); err != nil {
		return err
	}
	s.accounts = nil
	raw, err := os.ReadFile(filepath.Join(s.rootDir, "accounts.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []AccountMeta
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	s.accounts = list
	s.normalizeDefaultsLocked()
	return nil
}

func (s *AccountStore) normalizeDefaultsLocked() {
	if len(s.accounts) == 0 {
		return
	}
	hasDef := false
	for i := range s.accounts {
		if s.accounts[i].IsDefault {
			if hasDef {
				s.accounts[i].IsDefault = false
			} else {
				hasDef = true
			}
		}
	}
	if !hasDef {
		s.accounts[0].IsDefault = true
	}
}

func (s *AccountStore) saveLocked() error {
	if s.rootDir == "" {
		return errors.New("account store directory not initialized")
	}
	if err := os.MkdirAll(s.rootDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.accounts, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.rootDir, "accounts.json"), append(raw, '\n'), 0o600)
}

func (s *AccountStore) List() []AccountMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AccountMeta, 0, len(s.accounts))
	for _, a := range s.accounts {
		cp := a
		if a.LastUsage != nil {
			u := *a.LastUsage
			cp.LastUsage = &u
		}
		out = append(out, cp)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsDefault != out[j].IsDefault {
			return out[i].IsDefault
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

func (s *AccountStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.accounts)
}

func (s *AccountStore) Default() (AccountMeta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.IsDefault {
			return copyAccountMeta(a), true
		}
	}
	if len(s.accounts) > 0 {
		return copyAccountMeta(s.accounts[0]), true
	}
	return AccountMeta{}, false
}

func (s *AccountStore) Get(id string) (AccountMeta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.TrimSpace(id)
	for _, a := range s.accounts {
		if a.ID == id {
			return copyAccountMeta(a), true
		}
	}
	return AccountMeta{}, false
}

func (s *AccountStore) ResolveRuntime(id string) (AccountMeta, AccountRuntime, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rootDir == "" {
		return AccountMeta{}, AccountRuntime{}, errors.New("account store not initialized")
	}
	target := strings.TrimSpace(id)
	var found *AccountMeta
	if target == "" {
		for i := range s.accounts {
			if s.accounts[i].IsDefault {
				found = &s.accounts[i]
				break
			}
		}
		if found == nil && len(s.accounts) > 0 {
			found = &s.accounts[0]
		}
	} else {
		for i := range s.accounts {
			if s.accounts[i].ID == target {
				found = &s.accounts[i]
				break
			}
		}
	}
	if found == nil {
		return AccountMeta{}, AccountRuntime{}, fmt.Errorf("未找到指定的 Colab 账号 (%q)", target)
	}
	accDir := filepath.Join(s.rootDir, found.ID)
	credPath := filepath.Join(accDir, "credentials.json")
	if _, err := os.Stat(credPath); err != nil {
		return AccountMeta{}, AccountRuntime{}, fmt.Errorf("账号 %q 的隔离凭证文件缺失，请重新授权导入", found.Label)
	}
	return copyAccountMeta(*found), AccountRuntime{
		CredentialsPath: credPath,
		SessionsPath:    filepath.Join(accDir, "sessions.json"),
	}, nil
}

// UpsertAuthorizedUser stores an isolated ADC credential file (0o600) and registers or refreshes
// the account metadata (deduplicating by verified email when available).
func (s *AccountStore) UpsertAuthorizedUser(cred AuthorizedUserCredentials, meta AccountMeta) (AccountMeta, bool, error) {
	if strings.TrimSpace(cred.ClientID) == "" || strings.TrimSpace(cred.ClientSecret) == "" || strings.TrimSpace(cred.RefreshToken) == "" {
		return AccountMeta{}, false, errors.New("Google OAuth 凭证缺少 refresh_token 或客户端配置，请重试并允许离线访问")
	}
	cred.Type = "authorized_user"

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rootDir == "" {
		return AccountMeta{}, false, errors.New("account store not initialized")
	}

	emailNorm := strings.ToLower(strings.TrimSpace(meta.Email))
	existingIdx := s.findAccountByEmailLocked(emailNorm)
	updated := existingIdx >= 0
	targetID := "acc-" + randomHex(4)
	if updated {
		targetID = s.accounts[existingIdx].ID
	}

	if err := s.writeIsolatedCredLocked(targetID, cred); err != nil {
		return AccountMeta{}, false, err
	}

	if updated {
		cur := &s.accounts[existingIdx]
		applyAccountMetaUpdate(cur, meta)
		if err := s.saveLocked(); err != nil {
			return AccountMeta{}, true, err
		}
		return copyAccountMeta(*cur), true, nil
	}

	rec := s.newAccountRecordLocked(targetID, emailNorm, meta)
	if rec.IsDefault {
		for i := range s.accounts {
			s.accounts[i].IsDefault = false
		}
	}
	s.accounts = append(s.accounts, rec)
	s.normalizeDefaultsLocked()
	if err := s.saveLocked(); err != nil {
		return AccountMeta{}, false, err
	}
	return copyAccountMeta(rec), false, nil
}

func (s *AccountStore) findAccountByEmailLocked(emailNorm string) int {
	if emailNorm == "" {
		return -1
	}
	for i := range s.accounts {
		if strings.ToLower(strings.TrimSpace(s.accounts[i].Email)) == emailNorm {
			return i
		}
	}
	return -1
}

func (s *AccountStore) writeIsolatedCredLocked(targetID string, cred AuthorizedUserCredentials) error {
	accDir := filepath.Join(s.rootDir, targetID)
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		return err
	}
	credBytes, err := json.MarshalIndent(cred, "", "  ")
	if err != nil {
		return err
	}
	credPath := filepath.Join(accDir, "credentials.json")
	if err := writeFileAtomic(credPath, append(credBytes, '\n'), 0o600); err != nil {
		return fmt.Errorf("写入隔离凭证文件失败: %w", err)
	}
	return nil
}

func applyAccountMetaUpdate(cur *AccountMeta, meta AccountMeta) {
	if lbl := strings.TrimSpace(meta.Label); lbl != "" {
		cur.Label = lbl
	}
	if tier := normalizeTier(meta.Tier); tier != "" {
		cur.Tier = tier
	}
	if src := strings.TrimSpace(meta.Source); src != "" {
		cur.Source = src
	}
	cur.LastError = ""
	if meta.LastUsage != nil {
		u := *meta.LastUsage
		cur.LastUsage = &u
	}
}

func (s *AccountStore) newAccountRecordLocked(targetID, emailNorm string, meta AccountMeta) AccountMeta {
	label := resolveAccountLabel(meta.Label, emailNorm, len(s.accounts)+1)
	source := strings.TrimSpace(meta.Source)
	if source == "" {
		source = "oauth_web"
	}
	rec := AccountMeta{
		ID:        targetID,
		Label:     label,
		Email:     strings.TrimSpace(meta.Email),
		Tier:      normalizeTier(meta.Tier),
		Source:    source,
		IsDefault: len(s.accounts) == 0 || meta.IsDefault,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if meta.LastUsage != nil {
		u := *meta.LastUsage
		rec.LastUsage = &u
	}
	return rec
}

func resolveAccountLabel(rawLabel, emailNorm string, nextIndex int) string {
	if lbl := strings.TrimSpace(rawLabel); lbl != "" {
		return lbl
	}
	if emailNorm != "" {
		if local, _, ok := strings.Cut(emailNorm, "@"); ok && local != "" {
			return local
		}
		return emailNorm
	}
	return fmt.Sprintf("Colab 账号 #%d", nextIndex)
}

func (s *AccountStore) UpdateMeta(id, label, tier string, setDefault bool) (AccountMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.TrimSpace(id)
	idx := -1
	for i := range s.accounts {
		if s.accounts[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return AccountMeta{}, fmt.Errorf("未找到账号 %q", id)
	}
	if lbl := strings.TrimSpace(label); lbl != "" {
		s.accounts[idx].Label = lbl
	}
	if strings.TrimSpace(tier) != "" {
		s.accounts[idx].Tier = normalizeTier(tier)
	}
	if setDefault {
		for i := range s.accounts {
			s.accounts[i].IsDefault = (i == idx)
		}
	}
	s.normalizeDefaultsLocked()
	if err := s.saveLocked(); err != nil {
		return AccountMeta{}, err
	}
	return copyAccountMeta(s.accounts[idx]), nil
}

func (s *AccountStore) SaveUsage(id string, usage UsageInfo, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.TrimSpace(id)
	for i := range s.accounts {
		if s.accounts[i].ID == id {
			if errMsg != "" {
				s.accounts[i].LastError = errMsg
			} else {
				u := usage
				s.accounts[i].LastUsage = &u
				s.accounts[i].LastError = ""
				if s.accounts[i].Tier == "" && usage.HasBalance {
					s.accounts[i].Tier = InferTierFromBalance(usage.Balance)
				}
			}
			return s.saveLocked()
		}
	}
	return fmt.Errorf("account %q not found", id)
}

func (s *AccountStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.TrimSpace(id)
	idx := -1
	for i := range s.accounts {
		if s.accounts[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("未找到账号 %q", id)
	}
	s.accounts = append(s.accounts[:idx], s.accounts[idx+1:]...)
	s.normalizeDefaultsLocked()
	if s.rootDir != "" {
		_ = os.RemoveAll(filepath.Join(s.rootDir, id))
	}
	return s.saveLocked()
}

// AggregateUsage sums cached live balance and burn rate across all accounts in the pool.
func (s *AccountStore) AggregateUsage() (totalBalance float64, hasBalance bool, totalRate float64, hasRate bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.LastUsage == nil {
			continue
		}
		if a.LastUsage.HasBalance {
			totalBalance += a.LastUsage.Balance
			hasBalance = true
		}
		if a.LastUsage.HasRate {
			totalRate += a.LastUsage.HourlyRate
			hasRate = true
		}
	}
	totalBalance = math.Round(totalBalance*100) / 100
	totalRate = math.Round(totalRate*100) / 100
	return totalBalance, hasBalance, totalRate, hasRate
}

func InferTierFromBalance(balance float64) string {
	switch {
	case balance >= 450:
		return "Ultra"
	case balance >= 80:
		return "Pro"
	default:
		return ""
	}
}

func normalizeTier(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "ultra", "pro+", "pro plus":
		if strings.ToLower(strings.TrimSpace(t)) == "ultra" {
			return "Ultra"
		}
		return "Pro+"
	case "pro":
		return "Pro"
	case "free", "免费":
		return "Free"
	case "auto", "自动", "":
		return ""
	default:
		return strings.TrimSpace(t)
	}
}

func copyAccountMeta(a AccountMeta) AccountMeta {
	cp := a
	if a.LastUsage != nil {
		u := *a.LastUsage
		cp.LastUsage = &u
	}
	return cp
}

// ==================== Official OAuth2 Remote PKCE Flow ====================

type OAuthStartResult struct {
	FlowID       string `json:"flow_id"`
	AuthURL      string `json:"auth_url"`
	RedirectURI  string `json:"redirect_uri"`
	ExpiresInSec int    `json:"expires_in_sec"`
}

type pendingOAuthFlow struct {
	Client       OAuthClientConfig
	CodeVerifier string
	State        string
	ExpiresAt    time.Time
}

type OAuthFlowManager struct {
	mu           sync.Mutex
	pending      map[string]pendingOAuthFlow
	httpClient   *http.Client
	tokenInfoURL string
	configLoader func(ctx context.Context, colabBin string) (OAuthClientConfig, error)
}

func NewOAuthFlowManager() *OAuthFlowManager {
	return &OAuthFlowManager{
		pending:      make(map[string]pendingOAuthFlow),
		httpClient:   &http.Client{Timeout: 20 * time.Second},
		tokenInfoURL: DefaultTokenInfoURL,
		configLoader: DiscoverOAuthClientConfig,
	}
}

func (m *OAuthFlowManager) StartFlow(ctx context.Context, colabBin string) (OAuthStartResult, error) {
	loader := m.configLoader
	if loader == nil {
		loader = DiscoverOAuthClientConfig
	}
	cfg, err := loader(ctx, colabBin)
	if err != nil {
		return OAuthStartResult{}, err
	}
	if strings.TrimSpace(cfg.AuthURI) == "" {
		cfg.AuthURI = "https://accounts.google.com/o/oauth2/auth"
	}
	if strings.TrimSpace(cfg.TokenURI) == "" {
		cfg.TokenURI = "https://oauth2.googleapis.com/token"
	}

	verifier := randomBase64URL(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randomBase64URL(18)
	flowID := "flow-" + randomHex(8)

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", RemoteOAuthRedirectURI)
	q.Set("scope", strings.Join(PublicOAuthScopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "select_account consent")
	q.Set("token_usage", "remote")

	authURL := cfg.AuthURI + "?" + q.Encode()

	m.mu.Lock()
	now := time.Now()
	for k, v := range m.pending {
		if now.After(v.ExpiresAt) {
			delete(m.pending, k)
		}
	}
	m.pending[flowID] = pendingOAuthFlow{
		Client:       cfg,
		CodeVerifier: verifier,
		State:        state,
		ExpiresAt:    now.Add(oauthFlowTTL),
	}
	m.mu.Unlock()

	return OAuthStartResult{
		FlowID:       flowID,
		AuthURL:      authURL,
		RedirectURI:  RemoteOAuthRedirectURI,
		ExpiresInSec: int(oauthFlowTTL.Seconds()),
	}, nil
}

func (m *OAuthFlowManager) ExchangeCode(ctx context.Context, flowID, authCode string) (AuthorizedUserCredentials, string, error) {
	flowID = strings.TrimSpace(flowID)
	authCode = strings.TrimSpace(authCode)
	if flowID == "" {
		return AuthorizedUserCredentials{}, "", errors.New("缺少授权会话 ID，请重新生成授权链接")
	}
	if authCode == "" {
		return AuthorizedUserCredentials{}, "", errors.New("请粘贴 Google 页面显示的授权码")
	}

	m.mu.Lock()
	flow, ok := m.pending[flowID]
	m.mu.Unlock()
	if !ok || time.Now().After(flow.ExpiresAt) {
		m.mu.Lock()
		delete(m.pending, flowID)
		m.mu.Unlock()
		return AuthorizedUserCredentials{}, "", errors.New("本次授权链接已过期，请点击重新生成链接")
	}

	form := url.Values{}
	form.Set("code", authCode)
	form.Set("client_id", flow.Client.ClientID)
	form.Set("client_secret", flow.Client.ClientSecret)
	form.Set("redirect_uri", RemoteOAuthRedirectURI)
	form.Set("grant_type", "authorization_code")
	form.Set("code_verifier", flow.CodeVerifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, flow.Client.TokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return AuthorizedUserCredentials{}, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	httpCli := m.httpClient
	if httpCli == nil {
		httpCli = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := httpCli.Do(req)
	if err != nil {
		return AuthorizedUserCredentials{}, "", fmt.Errorf("连接 Google 授权服务器失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &errResp)
		detail := strings.TrimSpace(errResp.ErrorDescription)
		if detail == "" {
			detail = strings.TrimSpace(errResp.Error)
		}
		if detail == "" {
			detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return AuthorizedUserCredentials{}, "", fmt.Errorf("授权码换取令牌失败：%s（请确认复制完整且未重复使用）", detail)
	}

	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return AuthorizedUserCredentials{}, "", fmt.Errorf("解析 Google OAuth 响应失败: %w", err)
	}
	if strings.TrimSpace(tok.RefreshToken) == "" {
		return AuthorizedUserCredentials{}, "", errors.New("Google 未返回长期刷新令牌（refresh_token），请重新打开授权页并确认授权")
	}

	// Consume flow once token exchange succeeded.
	m.mu.Lock()
	delete(m.pending, flowID)
	m.mu.Unlock()

	email := ""
	if strings.TrimSpace(tok.AccessToken) != "" {
		email = m.fetchTokenEmail(ctx, httpCli, tok.AccessToken)
	}

	return AuthorizedUserCredentials{
		Type:         "authorized_user",
		ClientID:     flow.Client.ClientID,
		ClientSecret: flow.Client.ClientSecret,
		RefreshToken: tok.RefreshToken,
	}, email, nil
}

func (m *OAuthFlowManager) fetchTokenEmail(ctx context.Context, httpCli *http.Client, accessToken string) string {
	base := m.tokenInfoURL
	if strings.TrimSpace(base) == "" {
		base = DefaultTokenInfoURL
	}
	u := base + "?access_token=" + url.QueryEscape(accessToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return ""
	}
	resp, err := httpCli.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var info struct {
		Email string `json:"email"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&info) == nil {
		return strings.TrimSpace(info.Email)
	}
	return ""
}

// ==================== Runtime colab-cli Discovery & Read-Only Keyring Import ====================

// DiscoverOAuthClientConfig reads Google's public installed-app OAuth config at runtime from
// either `~/.colab-cli-oauth-config.json` or the user's installed `colab_cli` Python package,
// keeping the repository completely free of OAuth client secrets.
func DiscoverOAuthClientConfig(ctx context.Context, colabBin string) (OAuthClientConfig, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		customPath := filepath.Join(home, ".colab-cli-oauth-config.json")
		if raw, rErr := os.ReadFile(customPath); rErr == nil {
			if cfg, pErr := parseOAuthConfigJSON(raw); pErr == nil {
				return cfg, nil
			}
		}
	}

	pyBin, err := DiscoverColabPython(ctx, colabBin)
	if err != nil {
		return OAuthClientConfig{}, fmt.Errorf("未找到已安装的 google-colab-cli 运行环境: %w", err)
	}
	script := `import importlib.resources, sys; sys.stdout.write(importlib.resources.files('colab_cli').joinpath('oauth_config.json').read_text(encoding='utf-8'))`
	out, err := runBuffered(ctx, nil, pyBin, "-c", script)
	if err != nil {
		return OAuthClientConfig{}, fmt.Errorf("从已安装的 colab_cli 读取 OAuth 配置失败: %w", err)
	}
	return parseOAuthConfigJSON([]byte(out))
}

func parseOAuthConfigJSON(raw []byte) (OAuthClientConfig, error) {
	var wrapped struct {
		Installed *OAuthClientConfig `json:"installed"`
		Web       *OAuthClientConfig `json:"web"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return OAuthClientConfig{}, err
	}
	var cfg OAuthClientConfig
	switch {
	case wrapped.Installed != nil:
		cfg = *wrapped.Installed
	case wrapped.Web != nil:
		cfg = *wrapped.Web
	default:
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return OAuthClientConfig{}, err
		}
	}
	if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
		return OAuthClientConfig{}, errors.New("oauth_config.json 缺少 client_id 或 client_secret")
	}
	return cfg, nil
}

// ReadSystemKeyringCredentials performs a strictly READ-ONLY lookup of the existing `colab` CLI
// OAuth token in the OS keyring (or legacy token.json) so the user can import their already-logged-in
// account into the isolated plugin pool without touching or altering their global CLI state.
func ReadSystemKeyringCredentials(ctx context.Context, colabBin string) (AuthorizedUserCredentials, error) {
	pyBin, err := DiscoverColabPython(ctx, colabBin)
	if err != nil {
		return AuthorizedUserCredentials{}, fmt.Errorf("未找到已安装的 google-colab-cli 运行环境: %w", err)
	}
	script := `import json, os, sys
raw = None
try:
    import keyring
    raw = keyring.get_password('google-colab-cli', 'oauth_token')
except Exception:
    pass
if not raw:
    p = os.path.expanduser('~/.config/colab-cli/token.json')
    if os.path.exists(p):
        with open(p, 'r', encoding='utf-8') as f:
            raw = f.read()
if not raw:
    sys.exit(2)
d = json.loads(raw)
out = {
    'type': 'authorized_user',
    'client_id': d.get('client_id', ''),
    'client_secret': d.get('client_secret', ''),
    'refresh_token': d.get('refresh_token', ''),
}
if d.get('quota_project_id'):
    out['quota_project_id'] = d['quota_project_id']
sys.stdout.write(json.dumps(out))
`
	cmd := exec.CommandContext(ctx, pyBin, "-c", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
			return AuthorizedUserCredentials{}, errors.New("系统默认 Colab CLI 当前未登录账号，请直接点击「添加 Colab 账号」走网页授权")
		}
		return AuthorizedUserCredentials{}, fmt.Errorf("只读读取系统 CLI 凭证失败: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var cred AuthorizedUserCredentials
	if err := json.Unmarshal(stdout.Bytes(), &cred); err != nil {
		return AuthorizedUserCredentials{}, fmt.Errorf("解析系统 CLI 凭证失败: %w", err)
	}
	if strings.TrimSpace(cred.ClientID) == "" || strings.TrimSpace(cred.ClientSecret) == "" || strings.TrimSpace(cred.RefreshToken) == "" {
		return AuthorizedUserCredentials{}, errors.New("系统 CLI 凭证缺少完整的 OAuth 刷新令牌，请直接通过网页授权添加账号")
	}
	cred.Type = "authorized_user"
	return cred, nil
}

// DiscoverColabPython locates the Python interpreter that hosts the `colab_cli` package
// across uv tool installs, virtualenvs, pip/pipx installs, and standard PATH installs.
func DiscoverColabPython(ctx context.Context, colabBin string) (string, error) {
	if strings.TrimSpace(colabBin) == "" {
		colabBin = "colab"
	}
	var candidates []string
	seen := map[string]struct{}{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		norm := strings.ToLower(filepath.Clean(p))
		if _, ok := seen[norm]; ok {
			return
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			seen[norm] = struct{}{}
			candidates = append(candidates, p)
		}
	}

	if colabPath, err := exec.LookPath(colabBin); err == nil {
		binDir := filepath.Dir(colabPath)
		parentDir := filepath.Dir(binDir)
		if runtime.GOOS == "windows" {
			add(filepath.Join(binDir, "python.exe"))
			add(filepath.Join(parentDir, "tools", "google-colab-cli", "Scripts", "python.exe"))
		} else {
			add(filepath.Join(binDir, "python3"))
			add(filepath.Join(binDir, "python"))
			add(filepath.Join(parentDir, "tools", "google-colab-cli", "bin", "python"))
		}
	}

	// Ask `uv tool dir` if uv is available (covers custom UV_TOOL_DIR setups).
	add(discoverUVColabPython(ctx))

	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil {
			add(p)
		}
	}

	for _, py := range candidates {
		cCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(cCtx, py, "-c", "import colab_cli")
		err := cmd.Run()
		cancel()
		if err == nil {
			return py, nil
		}
	}
	return "", errors.New("未检测到包含 colab_cli 的 Python 环境，请确认已安装 google-colab-cli")
}

func discoverUVColabPython(ctx context.Context) string {
	uvPath, err := exec.LookPath("uv")
	if err != nil {
		return ""
	}
	uCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	out, uErr := runBuffered(uCtx, nil, uvPath, "tool", "dir")
	cancel()
	if uErr != nil {
		return ""
	}
	toolDir := strings.TrimSpace(out)
	if toolDir == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(toolDir, "google-colab-cli", "Scripts", "python.exe")
	}
	return filepath.Join(toolDir, "google-colab-cli", "bin", "python")
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomBase64URL(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
