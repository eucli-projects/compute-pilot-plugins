package comfyui

import (
	"crypto/rand"
	"encoding/hex"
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

// ModelBundle groups multiple catalog model filenames into a reusable named preset
// (e.g., diffusion model + text encoder + VAE) for one-click selection at launch.
type ModelBundle struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Models      []string `json:"models"`
}

// NormalizeSubdir validates and normalizes a user-supplied ComfyUI models subdirectory.
// Empty input defaults to "checkpoints". Nested relative paths like "loras/style" are allowed;
// traversal (".."), absolute paths, drive letters, and control characters are rejected.
func NormalizeSubdir(sub string) (string, error) {
	s := strings.TrimSpace(sub)
	if s == "" {
		return "checkpoints", nil
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") || strings.Contains(s, ":") {
		return "", fmt.Errorf("subdir must be a relative path under ComfyUI/models: %q", sub)
	}
	s = strings.Trim(s, "/")
	if s == "" {
		return "checkpoints", nil
	}
	rawParts := strings.Split(s, "/")
	cleanParts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid subdir path segment in %q", sub)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
				return "", fmt.Errorf("invalid character in subdir %q", sub)
			}
		}
		cleanParts = append(cleanParts, seg)
	}
	return strings.Join(cleanParts, "/"), nil
}

func DefaultSubdir(sub string) string {
	norm, err := NormalizeSubdir(sub)
	if err != nil || norm == "" {
		return "checkpoints"
	}
	return norm
}

func validateModelFilename(name string) (string, error) {
	fn := strings.TrimSpace(name)
	if fn == "" {
		return "", fmt.Errorf("filename is required")
	}
	if strings.ContainsAny(fn, "/\\:") || strings.Contains(fn, "..") {
		return "", fmt.Errorf("filename must not contain path separators or '..': %q", name)
	}
	for _, r := range fn {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("filename contains invalid control characters")
		}
	}
	return fn, nil
}

// ModelCatalogStore persists selectable ComfyUI model sources and named model bundles
// inside a plugin's private data dir.
type ModelCatalogStore struct {
	mu      sync.Mutex
	dataDir string
	models  []CatalogModel
	bundles []ModelBundle
}

func NewModelCatalogStore() *ModelCatalogStore {
	return &ModelCatalogStore{}
}

func (s *ModelCatalogStore) Init(dir string, seedProfiles map[string]ProfileOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataDir = dir
	s.models = nil
	s.bundles = nil
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "models.json")); err == nil {
		_ = json.Unmarshal(raw, &s.models)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "model_bundles.json")); err == nil {
		_ = json.Unmarshal(raw, &s.bundles)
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
		s.saveModelsLocked()
	}
	return nil
}

func (s *ModelCatalogStore) saveModelsLocked() {
	if s.dataDir == "" {
		return
	}
	list := s.models
	if list == nil {
		list = []CatalogModel{}
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	p := filepath.Join(s.dataDir, "models.json")
	if os.WriteFile(p+".tmp", append(raw, '\n'), 0o600) == nil {
		_ = os.Rename(p+".tmp", p)
	}
}

func (s *ModelCatalogStore) saveBundlesLocked() {
	if s.dataDir == "" {
		return
	}
	list := s.bundles
	if list == nil {
		list = []ModelBundle{}
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	p := filepath.Join(s.dataDir, "model_bundles.json")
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
	fn, err := validateModelFilename(m.Filename)
	if err != nil {
		return nil, err
	}
	m.Filename = fn
	m.URL = strings.TrimSpace(m.URL)
	if m.URL == "" {
		return nil, fmt.Errorf("filename and url are required")
	}
	sub, err := NormalizeSubdir(m.Subdir)
	if err != nil {
		return nil, err
	}
	m.Subdir = sub
	m.Profile = strings.TrimSpace(m.Profile)
	if m.Profile == "" {
		m.Profile = "image"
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
	s.saveModelsLocked()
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
	s.saveModelsLocked()
	cp := make([]CatalogModel, len(s.models))
	copy(cp, s.models)
	return cp
}

func cloneBundles(src []ModelBundle) []ModelBundle {
	cp := make([]ModelBundle, len(src))
	for i, b := range src {
		cp[i] = ModelBundle{
			ID:          b.ID,
			Name:        b.Name,
			Description: b.Description,
			Models:      append([]string(nil), b.Models...),
		}
	}
	return cp
}

func (s *ModelCatalogStore) ListBundles() []ModelBundle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneBundles(s.bundles)
}

func newBundleID() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return "bnd-" + hex.EncodeToString(buf)
}

func dedupModelNames(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		fn := strings.TrimSpace(raw)
		if fn == "" {
			continue
		}
		k := strings.ToLower(fn)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, fn)
	}
	return out
}

func (s *ModelCatalogStore) UpsertBundle(b ModelBundle) ([]ModelBundle, error) {
	b.ID = strings.TrimSpace(b.ID)
	b.Name = strings.TrimSpace(b.Name)
	b.Description = strings.TrimSpace(b.Description)
	b.Models = dedupModelNames(b.Models)
	if b.Name == "" {
		return nil, fmt.Errorf("bundle name is required")
	}
	if len(b.Models) == 0 {
		return nil, fmt.Errorf("bundle must include at least one model")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if b.ID == "" {
		b.ID = newBundleID()
	}
	replaced := false
	for i := range s.bundles {
		if s.bundles[i].ID == b.ID {
			s.bundles[i] = b
			replaced = true
			break
		}
	}
	if !replaced {
		s.bundles = append(s.bundles, b)
	}
	s.saveBundlesLocked()
	return cloneBundles(s.bundles), nil
}

func (s *ModelCatalogStore) RemoveBundle(id string) []ModelBundle {
	target := strings.TrimSpace(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	var kept []ModelBundle
	for _, b := range s.bundles {
		if b.ID != target {
			kept = append(kept, b)
		}
	}
	s.bundles = kept
	s.saveBundlesLocked()
	return cloneBundles(s.bundles)
}

// ResolveSelectedModels maps selected model filenames to ModelSource entries using both profile defaults and private catalog.
func (s *ModelCatalogStore) ResolveSelectedModels(profCfg ProfileOptions, selected []string) ([]ModelSource, string) {
	sources, firstCkpt, _ := s.ResolveBundlesAndModels(profCfg, nil, selected)
	return sources, firstCkpt
}

// ResolveBundlesAndModels expands selected named bundles (by ID or case-insensitive name),
// merges them with individually selected model filenames (deduplicating while preserving order),
// and resolves them against both profile defaults and the private catalog.
func (s *ModelCatalogStore) ResolveBundlesAndModels(
	profCfg ProfileOptions,
	selectedBundles []string,
	selectedModels []string,
) ([]ModelSource, string, []string) {
	bundles := s.ListBundles()
	bundleByID := make(map[string]ModelBundle, len(bundles))
	bundleByName := make(map[string]ModelBundle, len(bundles))
	for _, b := range bundles {
		bundleByID[b.ID] = b
		bundleByName[strings.ToLower(b.Name)] = b
	}

	var combined []string
	for _, ref := range selectedBundles {
		key := strings.TrimSpace(ref)
		if key == "" {
			continue
		}
		if b, ok := bundleByID[key]; ok {
			combined = append(combined, b.Models...)
		} else if b, ok := bundleByName[strings.ToLower(key)]; ok {
			combined = append(combined, b.Models...)
		}
	}
	combined = append(combined, selectedModels...)
	combined = dedupModelNames(combined)

	if len(combined) == 0 {
		defaults := make([]string, 0, len(profCfg.Models))
		for _, m := range profCfg.Models {
			defaults = append(defaults, m.Filename)
		}
		return profCfg.Models, profCfg.DefaultCheckpoint, defaults
	}

	lookup := make(map[string]ModelSource)
	for _, m := range profCfg.Models {
		lookup[strings.ToLower(m.Filename)] = m
	}
	for _, m := range s.List() {
		lookup[strings.ToLower(m.Filename)] = ModelSource{
			Filename: m.Filename,
			Subdir:   DefaultSubdir(m.Subdir),
			URL:      m.URL,
		}
	}

	var chosen []ModelSource
	var effectiveNames []string
	firstCkpt := profCfg.DefaultCheckpoint
	for _, name := range combined {
		if m, ok := lookup[strings.ToLower(name)]; ok {
			chosen = append(chosen, m)
			effectiveNames = append(effectiveNames, m.Filename)
			if strings.EqualFold(m.Subdir, "checkpoints") && firstCkpt == profCfg.DefaultCheckpoint {
				firstCkpt = m.Filename
			}
		}
	}
	if len(chosen) == 0 {
		defaults := make([]string, 0, len(profCfg.Models))
		for _, m := range profCfg.Models {
			defaults = append(defaults, m.Filename)
		}
		return profCfg.Models, profCfg.DefaultCheckpoint, defaults
	}
	return chosen, firstCkpt, effectiveNames
}
