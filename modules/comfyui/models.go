package comfyui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type ModelSource struct {
	Filename string `json:"filename"`
	Subdir   string `json:"subdir"`
	URL      string `json:"url"`
}

type ProfileOptions struct {
	DefaultCheckpoint string        `json:"default_checkpoint,omitempty"`
	Models            []ModelSource `json:"models,omitempty"`
}

type CatalogModel struct {
	ID       string `json:"id"`
	Profile  string `json:"profile"`
	Filename string `json:"filename"`
	Subdir   string `json:"subdir"`
	URL      string `json:"url"`
	Default  bool   `json:"default"`
}

func DefaultSubdir(sub string) string {
	if s := strings.TrimSpace(sub); s != "" {
		return s
	}
	return "checkpoints"
}

// ModelCatalogStore persists selectable ComfyUI model sources inside a plugin's private data dir.
type ModelCatalogStore struct {
	mu      sync.Mutex
	dataDir string
	models  []CatalogModel
}

func NewModelCatalogStore() *ModelCatalogStore {
	return &ModelCatalogStore{}
}

func (s *ModelCatalogStore) Init(dir string, seedProfiles map[string]ProfileOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "models.json")); err == nil {
		_ = json.Unmarshal(raw, &s.models)
	}
	existing := make(map[string]bool)
	for _, m := range s.models {
		existing[strings.ToLower(m.Filename)] = true
	}
	added := false
	for profName, pCfg := range seedProfiles {
		for _, m := range pCfg.Models {
			if strings.TrimSpace(m.Filename) == "" || existing[strings.ToLower(m.Filename)] {
				continue
			}
			s.models = append(s.models, CatalogModel{
				ID:       profName + ":" + m.Filename,
				Profile:  profName,
				Filename: m.Filename,
				Subdir:   DefaultSubdir(m.Subdir),
				URL:      m.URL,
				Default:  true,
			})
			existing[strings.ToLower(m.Filename)] = true
			added = true
		}
	}
	if added {
		s.saveLocked()
	}
	return nil
}

func (s *ModelCatalogStore) saveLocked() {
	if s.dataDir == "" {
		return
	}
	raw, err := json.MarshalIndent(s.models, "", "  ")
	if err != nil {
		return
	}
	p := filepath.Join(s.dataDir, "models.json")
	if os.WriteFile(p+".tmp", append(raw, '\n'), 0o600) == nil {
		_ = os.Rename(p+".tmp", p)
	}
}

func (s *ModelCatalogStore) List() []CatalogModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]CatalogModel, len(s.models))
	copy(cp, s.models)
	return cp
}

func (s *ModelCatalogStore) Add(m CatalogModel) ([]CatalogModel, error) {
	m.Filename = strings.TrimSpace(m.Filename)
	m.URL = strings.TrimSpace(m.URL)
	m.Subdir = DefaultSubdir(m.Subdir)
	m.Profile = strings.TrimSpace(m.Profile)
	if m.Profile == "" {
		m.Profile = "image"
	}
	if m.Filename == "" || m.URL == "" {
		return nil, fmt.Errorf("filename and url are required")
	}
	m.ID = m.Profile + ":" + m.Filename

	s.mu.Lock()
	defer s.mu.Unlock()
	replaced := false
	for i := range s.models {
		if strings.EqualFold(s.models[i].Filename, m.Filename) {
			s.models[i] = m
			replaced = true
			break
		}
	}
	if !replaced {
		s.models = append(s.models, m)
	}
	s.saveLocked()
	cp := make([]CatalogModel, len(s.models))
	copy(cp, s.models)
	return cp, nil
}

func (s *ModelCatalogStore) Remove(filename string) []CatalogModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	var kept []CatalogModel
	for _, m := range s.models {
		if !strings.EqualFold(m.Filename, strings.TrimSpace(filename)) {
			kept = append(kept, m)
		}
	}
	s.models = kept
	s.saveLocked()
	cp := make([]CatalogModel, len(s.models))
	copy(cp, s.models)
	return cp
}

// ResolveSelectedModels maps selected model filenames to ModelSource entries using both profile defaults and private catalog.
func (s *ModelCatalogStore) ResolveSelectedModels(profCfg ProfileOptions, selected []string) ([]ModelSource, string) {
	if len(selected) == 0 {
		return profCfg.Models, profCfg.DefaultCheckpoint
	}
	lookup := make(map[string]ModelSource)
	for _, m := range profCfg.Models {
		lookup[strings.ToLower(m.Filename)] = m
	}
	for _, m := range s.List() {
		lookup[strings.ToLower(m.Filename)] = ModelSource{
			Filename: m.Filename,
			Subdir:   m.Subdir,
			URL:      m.URL,
		}
	}
	var chosen []ModelSource
	firstCkpt := profCfg.DefaultCheckpoint
	for _, name := range selected {
		if m, ok := lookup[strings.ToLower(strings.TrimSpace(name))]; ok {
			chosen = append(chosen, m)
			if strings.EqualFold(m.Subdir, "checkpoints") && firstCkpt == profCfg.DefaultCheckpoint {
				firstCkpt = m.Filename
			}
		}
	}
	if len(chosen) == 0 {
		return profCfg.Models, profCfg.DefaultCheckpoint
	}
	return chosen, firstCkpt
}
