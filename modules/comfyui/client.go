package comfyui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/comfyui/assets"
)

const (
	DefaultSteps  = 28
	DefaultCFG    = 5.5
	DefaultWidth  = 1024
	DefaultHeight = 1024
)

type GenerateParams struct {
	Checkpoint     string         `json:"checkpoint,omitempty"`
	Prompt         string         `json:"prompt,omitempty"`
	NegativePrompt string         `json:"negative_prompt,omitempty"`
	Width          int            `json:"width,omitempty"`
	Height         int            `json:"height,omitempty"`
	Steps          int            `json:"steps,omitempty"`
	CFG            float64        `json:"cfg,omitempty"`
	Seed           int64          `json:"seed,omitempty"`
	Workflow       map[string]any `json:"workflow,omitempty"`
	WorkflowFile   string         `json:"workflow_file,omitempty"`
	KeepRemoteCopy bool           `json:"keep_remote_copy,omitempty"`
}

type SyncedArtifact struct {
	Key        string
	Filename   string
	LocalPath  string
	DownloadEP string
	SizeBytes  int64
}

// BootstrapScript returns the pure-Python ComfyUI launcher script embedded in this module.
func BootstrapScript() string { return assets.BootstrapComfyPy }

// BuildAssetsScript returns the pure-Python ComfyUI environment builder script embedded in this module.
func BuildAssetsScript() string { return assets.BuildDriveAssetsPy }

// ModelAgentScript returns the pure-Python remote HTTP model download agent run over SSH port forwarding.
func ModelAgentScript() string { return assets.ModelAgentPy }

// Client talks to any reachable ComfyUI HTTP API endpoint (local or tunneled).
type Client struct {
	baseURL    string
	probeHTTP  *http.Client
	streamHTTP *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		probeHTTP: &http.Client{
			Timeout: protocol.ProbeTimeout,
		},
		streamHTTP: &http.Client{
			Timeout: 0,
		},
	}
}

func (c *Client) Healthy(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/system_stats", nil)
	if err != nil {
		return false
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

func (c *Client) QueueBusy(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/queue", nil)
	if err != nil {
		return false, err
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("comfy /queue returned status %d", resp.StatusCode)
	}
	var payload struct {
		Running []any `json:"queue_running"`
		Pending []any `json:"queue_pending"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false, err
	}
	return len(payload.Running) > 0 || len(payload.Pending) > 0, nil
}

// LatestHistoryPromptID queries ComfyUI's latest completed history key so the local watchdog
// still detects fast or preview-only generations that finish between queue polls.
func (c *Client) LatestHistoryPromptID(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/history?max_items=1", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("comfy /history?max_items=1 returned status %d", resp.StatusCode)
	}
	var payload map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	if len(payload) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ","), nil
}

func (c *Client) ListCheckpoints(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/object_info/CheckpointLoaderSimple", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("object_info returned status %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	node, _ := body["CheckpointLoaderSimple"].(map[string]any)
	input, _ := node["input"].(map[string]any)
	required, _ := input["required"].(map[string]any)
	ckptSpec, _ := required["ckpt_name"].([]any)
	if len(ckptSpec) == 0 {
		return nil, nil
	}
	rawList, _ := ckptSpec[0].([]any)
	out := make([]string, 0, len(rawList))
	for _, v := range rawList {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func (c *Client) SubmitPrompt(ctx context.Context, workflow map[string]any) (string, error) {
	bodyBytes, err := json.Marshal(map[string]any{"prompt": workflow})
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, protocol.ShortControlTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+"/prompt", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("comfy /prompt status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		PromptID string `json:"prompt_id"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decode /prompt response: %w", err)
	}
	if parsed.PromptID == "" {
		return "", fmt.Errorf("comfy /prompt returned empty prompt_id: %s", string(raw))
	}
	return parsed.PromptID, nil
}

type HistoryOutputFile struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

type HistoryOutputEntry struct {
	PromptID string
	File     HistoryOutputFile
}

func (c *Client) ListHistoryOutputs(ctx context.Context) ([]HistoryOutputEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/history", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("comfy /history returned status %d", resp.StatusCode)
	}
	var all map[string]struct {
		Outputs map[string]struct {
			Images []HistoryOutputFile `json:"images"`
			Gifs   []HistoryOutputFile `json:"gifs"`
			Videos []HistoryOutputFile `json:"videos"`
			Audio  []HistoryOutputFile `json:"audio"`
		} `json:"outputs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, err
	}
	var entries []HistoryOutputEntry
	for pid, entry := range all {
		for _, nodeOut := range entry.Outputs {
			for _, f := range append(append(append(nodeOut.Images, nodeOut.Gifs...), nodeOut.Videos...), nodeOut.Audio...) {
				if strings.TrimSpace(f.Filename) == "" || strings.EqualFold(f.Type, "temp") {
					continue
				}
				entries = append(entries, HistoryOutputEntry{PromptID: pid, File: f})
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].PromptID != entries[j].PromptID {
			return entries[i].PromptID < entries[j].PromptID
		}
		if entries[i].File.Subfolder != entries[j].File.Subfolder {
			return entries[i].File.Subfolder < entries[j].File.Subfolder
		}
		return entries[i].File.Filename < entries[j].File.Filename
	})
	return entries, nil
}

func (c *Client) WaitForOutputs(ctx context.Context, promptID string) ([]HistoryOutputFile, error) {
	ticker := time.NewTicker(protocol.PollInterval)
	defer ticker.Stop()

	for {
		files, done, err := c.checkHistory(ctx, promptID)
		if err != nil {
			return nil, err
		}
		if done {
			return files, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (c *Client) checkHistory(ctx context.Context, promptID string) ([]HistoryOutputFile, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/history/"+url.PathEscape(promptID), nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false, nil
	}
	var all map[string]struct {
		Status struct {
			StatusStr string `json:"status_str"`
			Completed bool   `json:"completed"`
		} `json:"status"`
		Outputs map[string]struct {
			Images []HistoryOutputFile `json:"images"`
			Gifs   []HistoryOutputFile `json:"gifs"`
			Videos []HistoryOutputFile `json:"videos"`
			Audio  []HistoryOutputFile `json:"audio"`
		} `json:"outputs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, false, nil
	}
	entry, ok := all[promptID]
	if !ok {
		return nil, false, nil
	}
	if strings.EqualFold(entry.Status.StatusStr, "error") {
		return nil, true, fmt.Errorf("comfy execution failed for prompt %s", promptID)
	}
	var files []HistoryOutputFile
	for _, nodeOut := range entry.Outputs {
		files = append(files, nodeOut.Images...)
		files = append(files, nodeOut.Gifs...)
		files = append(files, nodeOut.Videos...)
		files = append(files, nodeOut.Audio...)
	}
	if entry.Status.Completed || len(files) > 0 {
		return files, true, nil
	}
	return nil, false, nil
}

func (c *Client) DownloadOutput(ctx context.Context, key string, item HistoryOutputFile, destDir string) (SyncedArtifact, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return SyncedArtifact{}, err
	}
	q := url.Values{}
	q.Set("filename", item.Filename)
	if item.Subfolder != "" {
		q.Set("subfolder", item.Subfolder)
	}
	if item.Type != "" {
		q.Set("type", item.Type)
	} else {
		q.Set("type", "output")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/view?"+q.Encode(), nil)
	if err != nil {
		return SyncedArtifact{}, err
	}
	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return SyncedArtifact{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return SyncedArtifact{}, fmt.Errorf("comfy /view status %d for %s", resp.StatusCode, item.Filename)
	}

	safeName := filepath.Base(item.Filename)
	if safeName == "." || safeName == "" || safeName == string(filepath.Separator) {
		return SyncedArtifact{}, errors.New("invalid output filename from comfy")
	}
	uniqueName := UniqueOutputFilename(destDir, safeName, time.Now())
	dstPath := filepath.Join(destDir, uniqueName)
	tmpPath := dstPath + ".part"
	f, err := os.Create(tmpPath)
	if err != nil {
		return SyncedArtifact{}, err
	}
	n, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return SyncedArtifact{}, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return SyncedArtifact{}, closeErr
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return SyncedArtifact{}, err
	}
	return SyncedArtifact{
		Key:        key,
		Filename:   uniqueName,
		LocalPath:  dstPath,
		DownloadEP: "/api/outputs/" + url.PathEscape(uniqueName),
		SizeBytes:  n,
	}, nil
}

func UniqueOutputFilename(destDir, baseName string, now time.Time) string {
	stamp := now.Format("20060102_150405")
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	candidate := fmt.Sprintf("%s_%s%s", stamp, stem, ext)
	if _, err := os.Stat(filepath.Join(destDir, candidate)); os.IsNotExist(err) {
		return candidate
	}
	for i := 2; i < 10000; i++ {
		next := fmt.Sprintf("%s_%s_%d%s", stamp, stem, i, ext)
		if _, err := os.Stat(filepath.Join(destDir, next)); os.IsNotExist(err) {
			return next
		}
	}
	return fmt.Sprintf("%s_%d_%s", stamp, now.UnixNano(), baseName)
}

func BuildSDXLWorkflow(base map[string]any, req GenerateParams, fallbackCkpt string) (map[string]any, error) {
	raw, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	var wf map[string]any
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, err
	}

	ckpt := strings.TrimSpace(req.Checkpoint)
	if ckpt == "" {
		ckpt = strings.TrimSpace(fallbackCkpt)
	}
	seed := req.Seed
	if seed <= 0 {
		seed = randomSeed()
	}
	steps := req.Steps
	if steps <= 0 {
		steps = DefaultSteps
	}
	cfgScale := req.CFG
	if cfgScale <= 0 {
		cfgScale = DefaultCFG
	}
	width := req.Width
	if width <= 0 {
		width = DefaultWidth
	}
	height := req.Height
	if height <= 0 {
		height = DefaultHeight
	}

	setInput := func(nodeID, key string, val any) {
		node, ok := wf[nodeID].(map[string]any)
		if !ok {
			return
		}
		inputs, ok := node["inputs"].(map[string]any)
		if !ok {
			return
		}
		inputs[key] = val
	}

	if ckpt != "" {
		setInput("4", "ckpt_name", ckpt)
	}
	if strings.TrimSpace(req.Prompt) != "" {
		setInput("6", "text", req.Prompt)
	}
	if strings.TrimSpace(req.NegativePrompt) != "" {
		setInput("7", "text", req.NegativePrompt)
	}
	setInput("5", "width", width)
	setInput("5", "height", height)
	setInput("3", "seed", seed)
	setInput("3", "steps", steps)
	setInput("3", "cfg", cfgScale)
	return wf, nil
}

func LoadBaseSDXLWorkflow(workflowsDir string) (map[string]any, error) {
	wfPath := filepath.Join(workflowsDir, "sdxl_basic_api.json")
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		return nil, fmt.Errorf("read base workflow %s: %w", wfPath, err)
	}
	var wf map[string]any
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, err
	}
	return wf, nil
}

func LoadExplicitWorkflow(gp GenerateParams, workflowsDir string) (map[string]any, error) {
	if len(gp.Workflow) > 0 {
		return gp.Workflow, nil
	}
	if strings.TrimSpace(gp.WorkflowFile) == "" {
		return nil, fmt.Errorf("run-workflow requires workflow or workflow_file")
	}
	wfPath := gp.WorkflowFile
	if !filepath.IsAbs(wfPath) {
		wfPath = filepath.Join(workflowsDir, wfPath)
	}
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		return nil, err
	}
	var wf map[string]any
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, err
	}
	return wf, nil
}

// LoadUIWorkflowsFromDir collects ComfyUI Web UI canvas JSON files and injects defaultCkpt where empty.
func LoadUIWorkflowsFromDir(dir, defaultCkpt string) map[string]string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make(map[string]string)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		nodes, okNodes := doc["nodes"].([]any)
		_, okLinks := doc["links"].([]any)
		if !okNodes || !okLinks {
			continue
		}
		if ckpt := strings.TrimSpace(defaultCkpt); ckpt != "" {
			for _, item := range nodes {
				node, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if typ, _ := node["type"].(string); typ == "CheckpointLoaderSimple" {
					wv, _ := node["widgets_values"].([]any)
					if len(wv) == 0 {
						node["widgets_values"] = []any{ckpt}
					} else if cur, _ := wv[0].(string); strings.TrimSpace(cur) == "" {
						wv[0] = ckpt
						node["widgets_values"] = wv
					}
				}
			}
		}
		encoded, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			continue
		}
		out[e.Name()] = string(encoded)
	}
	return out
}

// ListRecentOutputs returns the newest local image outputs in dir.
func ListRecentOutputs(dir string, limit int) []map[string]any {
	if dir == "" {
		return []map[string]any{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []map[string]any{}
	}
	type fileItem struct {
		name  string
		size  int64
		mtime int64
	}
	var items []fileItem
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		low := strings.ToLower(e.Name())
		if !strings.HasSuffix(low, ".png") && !strings.HasSuffix(low, ".jpg") && !strings.HasSuffix(low, ".jpeg") && !strings.HasSuffix(low, ".webp") {
			continue
		}
		if info, err := e.Info(); err == nil {
			items = append(items, fileItem{name: e.Name(), size: info.Size(), mtime: info.ModTime().Unix()})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mtime > items[j].mtime })
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{"filename": it.name, "size_bytes": it.size, "mtime": it.mtime})
	}
	return out
}

func randomSeed() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UnixNano() & 0x7fffffff
	}
	v := int64(binary.LittleEndian.Uint64(b[:]) & 0x7fffffffffffffff)
	if v == 0 {
		v = 1
	}
	return v
}
