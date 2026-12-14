package comfyui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const credentialsFilename = "credentials.json"

type credentialsPayload struct {
	HFToken   string `json:"hf_token,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// CredentialsStatus is the safe, masked view of plugin-owned credentials exposed to UIs and APIs.
// Raw secrets are never serialized in this struct.
type CredentialsStatus struct {
	HFTokenConfigured bool   `json:"hf_token_configured"`
	HFTokenMasked     string `json:"hf_token_masked"`
	HFTokenSource     string `json:"hf_token_source"` // "plugin_data" | "env_fallback" | "none"
	UpdatedAt         string `json:"updated_at,omitempty"`
}

// CredentialsStore persists plugin-owned model download credentials (such as a HuggingFace access token)
// inside the plugin's portable private data directory so the plugin does not depend on host OS env vars.
type CredentialsStore struct {
	mu      sync.Mutex
	dataDir string
	payload credentialsPayload
}

func NewCredentialsStore() *CredentialsStore {
	return &CredentialsStore{}
}

func (s *CredentialsStore) SetDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, credentialsFilename))
	if err == nil {
		var p credentialsPayload
		if json.Unmarshal(raw, &p) == nil {
			p.HFToken = strings.TrimSpace(p.HFToken)
			s.payload = p
		}
	}
	return nil
}

func (s *CredentialsStore) saveLocked() error {
	if s.dataDir == "" {
		return fmt.Errorf("credentials store directory not initialized")
	}
	raw, err := json.MarshalIndent(s.payload, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(s.dataDir, credentialsFilename)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// SetHFToken validates and persists a HuggingFace access token inside the plugin's private data directory.
func (s *CredentialsStore) SetHFToken(token string) (CredentialsStatus, error) {
	cleaned := strings.TrimSpace(token)
	if cleaned == "" {
		return CredentialsStatus{}, fmt.Errorf("HuggingFace Access Token 不能为空")
	}
	if strings.ContainsAny(cleaned, " \t\r\n") {
		return CredentialsStatus{}, fmt.Errorf("HuggingFace Access Token 不能包含空白字符")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.payload.HFToken = cleaned
	s.payload.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.saveLocked(); err != nil {
		return CredentialsStatus{}, err
	}
	return s.statusLocked(), nil
}

// ClearHFToken removes the saved HuggingFace access token from plugin private data.
func (s *CredentialsStore) ClearHFToken() (CredentialsStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.payload.HFToken = ""
	s.payload.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.saveLocked(); err != nil {
		return CredentialsStatus{}, err
	}
	return s.statusLocked(), nil
}

// ResolveHFToken returns the effective HuggingFace token and its source.
// Plugin-owned private data always takes precedence over any host OS HF_TOKEN env fallback.
func (s *CredentialsStore) ResolveHFToken() (token string, source string) {
	s.mu.Lock()
	stored := strings.TrimSpace(s.payload.HFToken)
	s.mu.Unlock()
	if stored != "" {
		return stored, "plugin_data"
	}
	if envTok := strings.TrimSpace(os.Getenv("HF_TOKEN")); envTok != "" {
		return envTok, "env_fallback"
	}
	return "", "none"
}

// Status returns a safe masked view of the effective credential state without ever leaking plaintext secrets.
func (s *CredentialsStore) Status() CredentialsStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *CredentialsStore) statusLocked() CredentialsStatus {
	stored := strings.TrimSpace(s.payload.HFToken)
	if stored != "" {
		return CredentialsStatus{
			HFTokenConfigured: true,
			HFTokenMasked:     MaskSecret(stored),
			HFTokenSource:     "plugin_data",
			UpdatedAt:         s.payload.UpdatedAt,
		}
	}
	if envTok := strings.TrimSpace(os.Getenv("HF_TOKEN")); envTok != "" {
		return CredentialsStatus{
			HFTokenConfigured: true,
			HFTokenMasked:     MaskSecret(envTok),
			HFTokenSource:     "env_fallback",
		}
	}
	return CredentialsStatus{
		HFTokenConfigured: false,
		HFTokenMasked:     "",
		HFTokenSource:     "none",
	}
}

// MaskSecret obscures the middle of a token while preserving short prefix/suffix hints for human recognition.
func MaskSecret(secret string) string {
	r := []rune(strings.TrimSpace(secret))
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 10 {
		return "••••••"
	}
	return string(r[:7]) + "••••" + string(r[len(r)-4:])
}
