package comfyuicolab

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/comfyui"
)

const (
	ModelStatusQueued      = "queued"
	ModelStatusDownloading = "downloading"
	ModelStatusCached      = "cached"
	ModelStatusDone        = "done"
	ModelStatusFailed      = "failed"

	remoteModelAgentPort = 18199
	modelProgressPrefix  = "CP_MODEL_PROGRESS "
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

type agentPullRequest struct {
	Models  []comfyui.ModelSource `json:"models"`
	HFToken string                `json:"hf_token,omitempty"`
}

type agentPullResponse struct {
	Enqueued  []string                `json:"enqueued"`
	Skipped   []string                `json:"skipped"`
	Downloads []ModelDownloadProgress `json:"downloads"`
	Error     string                  `json:"error,omitempty"`
}

type agentStatusResponse struct {
	Downloads   []ModelDownloadProgress `json:"downloads"`
	ActiveCount int                     `json:"active_count"`
	Error       string                  `json:"error,omitempty"`
}

func generateModelAgentToken() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("tok-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func allocateEphemeralLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return 0, fmt.Errorf("failed to resolve ephemeral loopback port")
	}
	return addr.Port, nil
}

func modelDownloadKey(subdir, filename string) string {
	return strings.ToLower(strings.TrimSpace(subdir)) + "/" + strings.ToLower(strings.TrimSpace(filename))
}

// NormalizeModelDownloadProgress clamps percent/metrics and normalizes subdir & status invariants.
func NormalizeModelDownloadProgress(ev ModelDownloadProgress) ModelDownloadProgress {
	ev.Filename = strings.TrimSpace(ev.Filename)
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
	if strings.TrimSpace(ev.UpdatedAt) == "" {
		ev.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return ev
}

// ParseModelProgressLine parses and clamps a structured CP_MODEL_PROGRESS JSON line.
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
	ev.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return NormalizeModelDownloadProgress(ev), true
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
	return hasActiveModelDownloadsLocked(inst)
}

func hasActiveModelDownloadsLocked(inst *runningInstance) bool {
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
// via the persistent SSH-forwarded model agent on an active instance, deduplicating models
// already queued/downloading/done/cached while allowing previously failed models to be retried.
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
	if p.modelPullOverride != nil {
		p.executeModelDownloadBatchOverride(ctx, inst, batch)
		return
	}

	downloads, err := p.submitBatchToModelAgent(ctx, inst, batch)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		p.failModelBatch(inst, batch, err)
		return
	}
	p.applyRemoteDownloadSnapshot(inst, downloads)
	p.ensureModelAgentPoller(inst)
}

func (p *Plugin) executeModelDownloadBatchOverride(ctx context.Context, inst *runningInstance, batch []comfyui.ModelSource) {
	var lastEmit time.Time
	emit := func(ev ModelDownloadProgress) {
		ev = NormalizeModelDownloadProgress(ev)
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

	if err := p.modelPullOverride(ctx, inst, batch, emit); err != nil && ctx.Err() == nil {
		p.failModelBatch(inst, batch, err)
	}
}

func (p *Plugin) failModelBatch(inst *runningInstance, batch []comfyui.ModelSource, err error) {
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

func (p *Plugin) modelAgentHTTPClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second}
}

func (p *Plugin) checkModelAgentHealth(ctx context.Context, agentURL, token string) bool {
	if strings.TrimSpace(agentURL) == "" || strings.TrimSpace(token) == "" {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(agentURL, "/")+"/health", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.modelAgentHTTPClient().Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == http.StatusOK
}

func (p *Plugin) submitBatchToModelAgent(ctx context.Context, inst *runningInstance, batch []comfyui.ModelSource) ([]ModelDownloadProgress, error) {
	inst.mu.Lock()
	agentURL := strings.TrimRight(inst.agentURL, "/")
	agentToken := inst.agentToken
	instID := inst.id
	inst.mu.Unlock()

	if agentURL == "" || agentToken == "" {
		return nil, fmt.Errorf("SSH model agent endpoint is not initialized for instance %q", instID)
	}

	hfTok, _ := p.creds.ResolveHFToken()
	rawBody, err := json.Marshal(agentPullRequest{
		Models:  batch,
		HFToken: hfTok,
	})
	if err != nil {
		return nil, err
	}

	client := p.modelAgentHTTPClient()
	var lastErr error
	backoffs := []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second, 4 * time.Second}
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		downloads, statusCode, callErr := doAgentPullRequest(ctx, client, agentURL+"/pull", agentToken, rawBody)
		if callErr == nil {
			return downloads, nil
		}
		lastErr = callErr
		// 4xx errors are terminal request errors; only retry transport / 5xx errors (e.g. tunnel reconnecting).
		if statusCode >= 400 && statusCode < 500 {
			return nil, callErr
		}
		if attempt >= len(backoffs) {
			break
		}
		p.emitLog(instID, "[models]", fmt.Sprintf("SSH model agent submit attempt %d failed (%v); retrying...", attempt+1, callErr))
		if !waitContextDelay(ctx, backoffs[attempt]) {
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("SSH model agent unreachable after retries: %w", lastErr)
}

func doAgentPullRequest(ctx context.Context, client *http.Client, endpoint, token string, rawBody []byte) ([]ModelDownloadProgress, int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var parsed agentPullResponse
	_ = json.Unmarshal(body, &parsed)
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(parsed.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		return nil, resp.StatusCode, fmt.Errorf("agent HTTP %d: %s", resp.StatusCode, msg)
	}
	return parsed.Downloads, resp.StatusCode, nil
}

func (p *Plugin) fetchModelAgentStatus(ctx context.Context, client *http.Client, agentURL, token string) (agentStatusResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(agentURL, "/")+"/status", nil)
	if err != nil {
		return agentStatusResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return agentStatusResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return agentStatusResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return agentStatusResponse{}, fmt.Errorf("agent status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed agentStatusResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return agentStatusResponse{}, err
	}
	return parsed, nil
}

func (p *Plugin) ensureModelAgentPoller(inst *runningInstance) {
	inst.mu.Lock()
	if inst.dlPollRunning || inst.stopRequested || inst.state != protocol.StateReady {
		inst.mu.Unlock()
		return
	}
	inst.dlPollRunning = true
	rtCtx := inst.runtimeCtx
	if rtCtx == nil {
		rtCtx = p.baseLifecycleContext()
	}
	inst.mu.Unlock()

	go p.runModelAgentPollLoop(rtCtx, inst)
}

func (p *Plugin) runModelAgentPollLoop(ctx context.Context, inst *runningInstance) {
	cleared := false
	defer func() {
		if !cleared {
			inst.mu.Lock()
			inst.dlPollRunning = false
			inst.mu.Unlock()
		}
	}()

	client := p.modelAgentHTTPClient()
	consecutiveErrs := 0
	for {
		inst.mu.Lock()
		agentURL := inst.agentURL
		agentToken := inst.agentToken
		instID := inst.id
		stop := inst.stopRequested || inst.state != protocol.StateReady
		stillActive := hasActiveModelDownloadsLocked(inst)
		if stop || ctx.Err() != nil || !stillActive || agentURL == "" {
			inst.dlPollRunning = false
			cleared = true
			inst.mu.Unlock()
			return
		}
		inst.mu.Unlock()

		st, err := p.fetchModelAgentStatus(ctx, client, agentURL, agentToken)
		if err != nil {
			consecutiveErrs++
			if consecutiveErrs == 1 || consecutiveErrs%10 == 0 {
				p.emitLog(instID, "[models]", fmt.Sprintf("waiting for SSH model agent status reconnect (%v)", err))
			}
			if !waitContextDelay(ctx, 2*time.Second) {
				return
			}
			continue
		}
		if consecutiveErrs > 0 {
			p.emitLog(instID, "[models]", "SSH model agent connection restored; resuming progress stream")
			consecutiveErrs = 0
		}

		p.applyRemoteDownloadSnapshot(inst, st.Downloads)

		inst.mu.Lock()
		if st.ActiveCount == 0 && !hasActiveModelDownloadsLocked(inst) {
			inst.dlPollRunning = false
			cleared = true
			inst.mu.Unlock()
			return
		}
		inst.mu.Unlock()
		if !waitContextDelay(ctx, 750*time.Millisecond) {
			return
		}
	}
}

func (p *Plugin) applyRemoteDownloadSnapshot(inst *runningInstance, items []ModelDownloadProgress) {
	if len(items) == 0 {
		return
	}
	changed := false
	terminalTransition := false

	inst.mu.Lock()
	if inst.downloads == nil {
		inst.downloads = make(map[string]*ModelDownloadProgress)
	}
	for _, raw := range items {
		ev := NormalizeModelDownloadProgress(raw)
		if ev.Filename == "" {
			continue
		}
		key := modelDownloadKey(ev.Subdir, ev.Filename)
		prev, exists := inst.downloads[key]
		if exists && ev.URL == "" {
			ev.URL = prev.URL
		}
		if !exists || progressMeaningfullyChanged(*prev, ev) {
			changed = true
			if !exists || (prev.Status != ev.Status && isTerminalModelStatus(ev.Status)) {
				terminalTransition = true
			}
		}
		cp := ev
		inst.downloads[key] = &cp
		if ev.Status == ModelStatusQueued || ev.Status == ModelStatusDownloading {
			inst.lastActivityAt = time.Now()
		}
	}
	snap := snapshotDownloadsLocked(inst)
	instID := inst.id
	inst.mu.Unlock()

	if changed {
		p.emitModelProgressEvent(instID, snap)
	}
	if terminalTransition {
		p.notifyChanged()
	}
}

func progressMeaningfullyChanged(a, b ModelDownloadProgress) bool {
	return a.Status != b.Status ||
		a.Percent != b.Percent ||
		a.DownloadedBytes != b.DownloadedBytes ||
		a.TotalBytes != b.TotalBytes ||
		a.SpeedMBps != b.SpeedMBps ||
		a.Error != b.Error
}

func isTerminalModelStatus(st string) bool {
	return st == ModelStatusDone || st == ModelStatusCached || st == ModelStatusFailed
}

func waitContextDelay(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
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
