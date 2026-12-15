package comfyuicolab

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/colab"
	"compute-pilot-plugins/modules/comfyui"
)

const (
	ModelStatusQueued      = "queued"
	ModelStatusDownloading = "downloading"
	ModelStatusCached      = "cached"
	ModelStatusDone        = "done"
	ModelStatusFailed      = "failed"

	modelProgressPrefix = "CP_MODEL_PROGRESS "
)

// ModelDownloadProgress represents the live state of one model weight being downloaded onto a running VM.
type ModelDownloadProgress struct {
	Filename        string  `json:"filename"`
	Subdir          string  `json:"subdir"`
	URL             string  `json:"url,omitempty"`
	Status          string  `json:"status"`
	DownloadedBytes int64   `json:"downloaded_bytes"`
	TotalBytes      int64   `json:"total_bytes"`
	Percent         int     `json:"percent"`
	SpeedMBps       float64 `json:"speed_mbps"`
	Error           string  `json:"error,omitempty"`
	UpdatedAt       string  `json:"updated_at,omitempty"`
}

// PullModelsParams accepts catalog bundle IDs, catalog filenames, and/or ad-hoc model specs
// to download asynchronously onto a running Colab instance without restarting ComfyUI.
type PullModelsParams struct {
	InstanceID      string                `json:"instance_id,omitempty"`
	SelectedBundles []string              `json:"selected_bundles,omitempty"`
	SelectedModels  []string              `json:"selected_models,omitempty"`
	Models          []comfyui.ModelSource `json:"models,omitempty"`
}

// PullModelsResult summarizes an asynchronous runtime model-download submission.
type PullModelsResult struct {
	InstanceID     string                  `json:"instance_id"`
	Enqueued       []string                `json:"enqueued"`
	Skipped        []string                `json:"skipped"`
	ModelDownloads []ModelDownloadProgress `json:"model_downloads"`
}

func modelDownloadKey(subdir, filename string) string {
	return strings.ToLower(strings.TrimSpace(subdir)) + "/" + strings.ToLower(strings.TrimSpace(filename))
}

// ParseModelProgressLine parses and clamps a structured CP_MODEL_PROGRESS stdout line from pull_models.py.
func ParseModelProgressLine(line string) (ModelDownloadProgress, bool) {
	idx := strings.Index(line, modelProgressPrefix)
	if idx < 0 {
		return ModelDownloadProgress{}, false
	}
	rawJSON := strings.TrimSpace(line[idx+len(modelProgressPrefix):])
	var ev ModelDownloadProgress
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return ModelDownloadProgress{}, false
	}
	ev.Filename = strings.TrimSpace(ev.Filename)
	if ev.Filename == "" {
		return ModelDownloadProgress{}, false
	}
	normSub, err := comfyui.NormalizeSubdir(ev.Subdir)
	if err != nil {
		normSub = "checkpoints"
	}
	ev.Subdir = normSub
	ev.Status = normalizeModelDownloadStatus(ev.Status)
	if ev.DownloadedBytes < 0 {
		ev.DownloadedBytes = 0
	}
	if ev.TotalBytes < 0 {
		ev.TotalBytes = 0
	}
	if math.IsNaN(ev.SpeedMBps) || math.IsInf(ev.SpeedMBps, 0) || ev.SpeedMBps < 0 {
		ev.SpeedMBps = 0
	}
	if ev.Percent < 0 {
		ev.Percent = 0
	}
	if ev.Percent > 100 {
		ev.Percent = 100
	}
	if ev.Status == ModelStatusDone || ev.Status == ModelStatusCached {
		ev.Percent = 100
	}
	if ev.Status == ModelStatusQueued {
		ev.Percent = 0
	}
	ev.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return ev, true
}

func normalizeModelDownloadStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ModelStatusQueued:
		return ModelStatusQueued
	case ModelStatusDownloading:
		return ModelStatusDownloading
	case ModelStatusCached:
		return ModelStatusCached
	case ModelStatusDone:
		return ModelStatusDone
	case ModelStatusFailed:
		return ModelStatusFailed
	default:
		return ModelStatusDownloading
	}
}

func (p *Plugin) snapshotDownloads(inst *runningInstance) []ModelDownloadProgress {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return snapshotDownloadsLocked(inst)
}

func snapshotDownloadsLocked(inst *runningInstance) []ModelDownloadProgress {
	if len(inst.downloads) == 0 {
		return nil
	}
	out := make([]ModelDownloadProgress, 0, len(inst.downloads))
	for _, d := range inst.downloads {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Subdir != out[j].Subdir {
			return out[i].Subdir < out[j].Subdir
		}
		return out[i].Filename < out[j].Filename
	})
	return out
}

func (p *Plugin) hasActiveModelDownloads(inst *runningInstance) bool {
	if inst == nil {
		return false
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if len(inst.dlQueue) > 0 || inst.dlWorkerRunning {
		return true
	}
	for _, d := range inst.downloads {
		if d.Status == ModelStatusQueued || d.Status == ModelStatusDownloading {
			return true
		}
	}
	return false
}

// resolvePullModelsList resolves requested bundles, catalog filenames, and ad-hoc model sources.
func (p *Plugin) resolvePullModelsList(profCfg comfyui.ProfileOptions, params PullModelsParams) ([]comfyui.ModelSource, error) {
	var resolved []comfyui.ModelSource
	seen := map[string]struct{}{}
	addOne := func(m comfyui.ModelSource) error {
		fn := path.Base(strings.TrimSpace(strings.ReplaceAll(m.Filename, "\\", "/")))
		u := strings.TrimSpace(m.URL)
		if fn == "" || fn == "." || fn == "/" || u == "" {
			return fmt.Errorf("invalid model source: filename and url are required")
		}
		sub, err := comfyui.NormalizeSubdir(m.Subdir)
		if err != nil {
			return err
		}
		key := modelDownloadKey(sub, fn)
		if _, dup := seen[key]; dup {
			return nil
		}
		seen[key] = struct{}{}
		resolved = append(resolved, comfyui.ModelSource{Filename: fn, Subdir: sub, URL: u})
		return nil
	}

	if len(params.SelectedBundles) > 0 || len(params.SelectedModels) > 0 {
		fromCatalog, _, _ := p.models.ResolveBundlesAndModels(profCfg, params.SelectedBundles, params.SelectedModels)
		for _, m := range fromCatalog {
			if err := addOne(m); err != nil {
				return nil, err
			}
		}
	}
	for _, m := range params.Models {
		if err := addOne(m); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// EnqueueModelDownloads queues one or more models for detached asynchronous background download
// on an active instance, deduplicating models already queued/downloading/done/cached while allowing
// previously failed models to be retried cleanly.
func (p *Plugin) EnqueueModelDownloads(instID string, models []comfyui.ModelSource) (PullModelsResult, error) {
	inst, err := p.findActiveInstance(instID)
	if err != nil {
		return PullModelsResult{}, err
	}
	if len(models) == 0 {
		return PullModelsResult{
			InstanceID:     inst.id,
			Enqueued:       []string{},
			Skipped:        []string{},
			ModelDownloads: p.snapshotDownloads(inst),
		}, nil
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	enqueued := []string{}
	skipped := []string{}
	var batch []comfyui.ModelSource

	inst.mu.Lock()
	if inst.state != protocol.StateReady {
		st := inst.state
		inst.mu.Unlock()
		return PullModelsResult{}, fmt.Errorf("instance %q is in state %q (must be ready before pulling models)", inst.id, st)
	}
	if inst.downloads == nil {
		inst.downloads = make(map[string]*ModelDownloadProgress)
	}
	for _, m := range models {
		sub, sErr := comfyui.NormalizeSubdir(m.Subdir)
		if sErr != nil {
			inst.mu.Unlock()
			return PullModelsResult{}, sErr
		}
		fn := strings.TrimSpace(m.Filename)
		if fn == "" || strings.TrimSpace(m.URL) == "" {
			continue
		}
		key := modelDownloadKey(sub, fn)
		if cur, exists := inst.downloads[key]; exists && cur.Status != ModelStatusFailed {
			skipped = append(skipped, sub+"/"+fn)
			continue
		}
		inst.downloads[key] = &ModelDownloadProgress{
			Filename:  fn,
			Subdir:    sub,
			URL:       strings.TrimSpace(m.URL),
			Status:    ModelStatusQueued,
			Percent:   0,
			UpdatedAt: nowStr,
		}
		batch = append(batch, comfyui.ModelSource{Filename: fn, Subdir: sub, URL: strings.TrimSpace(m.URL)})
		enqueued = append(enqueued, sub+"/"+fn)
	}

	startWorker := false
	if len(batch) > 0 {
		inst.dlQueue = append(inst.dlQueue, batch)
		inst.lastActivityAt = time.Now()
		if !inst.dlWorkerRunning {
			inst.dlWorkerRunning = true
			startWorker = true
		}
	}
	snap := snapshotDownloadsLocked(inst)
	actualInstID := inst.id
	inst.mu.Unlock()

	if len(batch) > 0 {
		p.emitModelProgressEvent(actualInstID, snap)
		p.notifyChanged()
	}
	if startWorker {
		go p.runModelDownloadWorker(inst)
	}

	return PullModelsResult{
		InstanceID:     actualInstID,
		Enqueued:       enqueued,
		Skipped:        skipped,
		ModelDownloads: snap,
	}, nil
}

func (p *Plugin) findActiveInstance(instID string) (*runningInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := strings.TrimSpace(instID)
	if id != "" {
		inst, ok := p.instances[id]
		if !ok {
			return nil, fmt.Errorf("instance %q not found", id)
		}
		return inst, nil
	}
	list := p.sortedInstancesLocked()
	if len(list) == 0 {
		return nil, fmt.Errorf("no active Colab instance running")
	}
	return list[0], nil
}

func (p *Plugin) runModelDownloadWorker(inst *runningInstance) {
	for {
		inst.mu.Lock()
		if len(inst.dlQueue) == 0 || inst.stopRequested || inst.state != protocol.StateReady {
			inst.dlWorkerRunning = false
			inst.mu.Unlock()
			return
		}
		batch := inst.dlQueue[0]
		inst.dlQueue = inst.dlQueue[1:]
		rtCtx := inst.runtimeCtx
		if rtCtx == nil {
			rtCtx = p.baseLifecycleContext()
		}
		inst.mu.Unlock()

		p.executeModelDownloadBatch(rtCtx, inst, batch)
	}
}

func (p *Plugin) executeModelDownloadBatch(ctx context.Context, inst *runningInstance, batch []comfyui.ModelSource) {
	var lastEmit time.Time
	emit := func(ev ModelDownloadProgress) {
		key := modelDownloadKey(ev.Subdir, ev.Filename)
		inst.mu.Lock()
		if inst.downloads == nil {
			inst.downloads = make(map[string]*ModelDownloadProgress)
		}
		if prev, ok := inst.downloads[key]; ok && ev.URL == "" {
			ev.URL = prev.URL
		}
		cp := ev
		inst.downloads[key] = &cp
		inst.lastActivityAt = time.Now()
		snap := snapshotDownloadsLocked(inst)
		instID := inst.id
		inst.mu.Unlock()

		isTerminal := ev.Status == ModelStatusDone || ev.Status == ModelStatusCached || ev.Status == ModelStatusFailed || ev.Status == ModelStatusQueued
		if isTerminal || time.Since(lastEmit) >= 350*time.Millisecond {
			lastEmit = time.Now()
			p.emitModelProgressEvent(instID, snap)
			if isTerminal {
				p.notifyChanged()
			}
		}
	}

	var err error
	if p.modelPullOverride != nil {
		err = p.modelPullOverride(ctx, inst, batch, emit)
	} else {
		err = p.execRemoteModelDownloadBatch(ctx, inst, batch, emit)
	}

	if err != nil && ctx.Err() == nil {
		p.emitLog(inst.id, "[models]", fmt.Sprintf("model download batch error: %v", err))
		inst.mu.Lock()
		for _, m := range batch {
			key := modelDownloadKey(m.Subdir, m.Filename)
			if cur, ok := inst.downloads[key]; ok && (cur.Status == ModelStatusQueued || cur.Status == ModelStatusDownloading) {
				cur.Status = ModelStatusFailed
				cur.Error = err.Error()
				cur.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			}
		}
		snap := snapshotDownloadsLocked(inst)
		instID := inst.id
		inst.mu.Unlock()
		p.emitModelProgressEvent(instID, snap)
		p.notifyChanged()
	}
}

func (p *Plugin) execRemoteModelDownloadBatch(
	ctx context.Context,
	inst *runningInstance,
	batch []comfyui.ModelSource,
	emit func(ModelDownloadProgress),
) error {
	inst.mu.Lock()
	accountID := inst.accountID
	sessionName := inst.sessionName
	instID := inst.id
	inst.mu.Unlock()

	instCli, _, _, err := p.resolveColabClient(accountID)
	if err != nil {
		return err
	}
	cfgPayload := map[string]any{
		"models":      batch,
		"concurrency": 3,
	}
	rawCfg, err := json.Marshal(cfgPayload)
	if err != nil {
		return err
	}
	remoteCfgPath := fmt.Sprintf("/tmp/pull_models_%d.json", time.Now().UnixNano())
	if err := instCli.Upload(ctx, sessionName, []colab.UploadItem{
		{RemotePath: remoteCfgPath, Content: string(rawCfg)},
	}); err != nil {
		return err
	}
	envMap := map[string]string{
		"CP_PULL_CFG": remoteCfgPath,
	}
	if hf, _ := p.creds.ResolveHFToken(); hf != "" {
		envMap["HF_TOKEN"] = hf
	}
	_, execErr := instCli.Exec(ctx, sessionName, comfyui.PullModelsScript(), 3600, envMap, "[models]", func(prefix, line string) {
		if ev, ok := ParseModelProgressLine(line); ok {
			emit(ev)
			return
		}
		p.emitLog(instID, prefix, line)
	})
	return execErr
}

func (p *Plugin) emitModelProgressEvent(instID string, downloads []ModelDownloadProgress) {
	if p.host.Events == nil {
		return
	}
	p.host.Events.EmitEvent("models.progress", map[string]any{
		"plugin_id":       p.id,
		"instance_id":     instID,
		"model_downloads": downloads,
	})
}

func (p *Plugin) resolveAndEnqueuePullModels(params PullModelsParams) (PullModelsResult, error) {
	inst, err := p.findActiveInstance(params.InstanceID)
	if err != nil {
		return PullModelsResult{}, err
	}
	inst.mu.Lock()
	profName := inst.profile
	instID := inst.id
	inst.mu.Unlock()

	_, profCfg, err := p.resolveProfile(profName)
	if err != nil {
		return PullModelsResult{}, err
	}
	models, err := p.resolvePullModelsList(profCfg, params)
	if err != nil {
		return PullModelsResult{}, err
	}
	if len(models) == 0 {
		return PullModelsResult{}, fmt.Errorf("请至少选择一个模型组合包、模型文件名或模型直链")
	}
	return p.EnqueueModelDownloads(instID, models)
}

func (p *Plugin) runPullModelsAction(req protocol.ActionRequest, started time.Time) (protocol.ActionResponse, error) {
	var params PullModelsParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return protocol.ActionResponse{}, err
		}
	}
	if strings.TrimSpace(params.InstanceID) == "" && strings.TrimSpace(req.InstanceID) != "" {
		params.InstanceID = req.InstanceID
	}
	res, err := p.resolveAndEnqueuePullModels(params)
	if err != nil {
		return protocol.ActionResponse{}, err
	}
	data, _ := json.Marshal(res)
	return protocol.ActionResponse{
		PluginID:   p.id,
		InstanceID: res.InstanceID,
		Action:     "pull-models",
		DurationMs: time.Since(started).Milliseconds(),
		Data:       data,
	}, nil
}

func (p *Plugin) handleInstancesPullModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "use POST"})
		return
	}
	var body PullModelsParams
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	res, err := p.resolveAndEnqueuePullModels(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}
