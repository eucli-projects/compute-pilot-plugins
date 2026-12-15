package comfyuicolab

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// PluginPrefs stores user-controlled explicit behavioral switches persisted in the plugin's private data directory.
type PluginPrefs struct {
	AutoSyncOutputs    bool `json:"auto_sync_outputs"`
	IdleTimeoutMinutes int  `json:"idle_timeout_minutes"`
}

func defaultPluginPrefs() PluginPrefs {
	return PluginPrefs{
		AutoSyncOutputs:    true,
		IdleTimeoutMinutes: 0,
	}
}

// PrefsStore provides thread-safe atomic persistence for PluginPrefs under <DataDir>/prefs.json.
type PrefsStore struct {
	mu      sync.RWMutex
	dataDir string
	prefs   PluginPrefs
}

func NewPrefsStore() *PrefsStore {
	return &PrefsStore{
		prefs: defaultPluginPrefs(),
	}
}

func (s *PrefsStore) SetDir(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = dir
	s.prefs = defaultPluginPrefs()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "prefs.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var disk struct {
		AutoSyncOutputs    *bool `json:"auto_sync_outputs"`
		IdleTimeoutMinutes *int  `json:"idle_timeout_minutes"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		return nil
	}
	if disk.AutoSyncOutputs != nil {
		s.prefs.AutoSyncOutputs = *disk.AutoSyncOutputs
	}
	if disk.IdleTimeoutMinutes != nil && (*disk.IdleTimeoutMinutes == 0 || (*disk.IdleTimeoutMinutes >= 3 && *disk.IdleTimeoutMinutes <= 120)) {
		s.prefs.IdleTimeoutMinutes = *disk.IdleTimeoutMinutes
	}
	return nil
}

func (s *PrefsStore) Get() PluginPrefs {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.prefs
}

func (s *PrefsStore) AutoSyncOutputs() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.prefs.AutoSyncOutputs
}

func (s *PrefsStore) IdleTimeoutMinutes() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.prefs.IdleTimeoutMinutes
}

func (s *PrefsStore) SetAutoSyncOutputs(enabled bool) (PluginPrefs, error) {
	return s.Update(&enabled, nil)
}

func (s *PrefsStore) Update(autoSync *bool, idleMinutes *int) (PluginPrefs, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idleMinutes != nil {
		m := *idleMinutes
		if m != 0 && (m < 3 || m > 120) {
			return s.prefs, fmt.Errorf("idle_timeout_minutes must be 0 (default) or between 3 and 120")
		}
		s.prefs.IdleTimeoutMinutes = m
	}
	if autoSync != nil {
		s.prefs.AutoSyncOutputs = *autoSync
	}
	if err := s.saveLocked(); err != nil {
		return s.prefs, err
	}
	return s.prefs, nil
}

func (s *PrefsStore) saveLocked() error {
	if s.dataDir == "" {
		return nil
	}
	raw, err := json.MarshalIndent(s.prefs, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(s.dataDir, "prefs.json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
