package comfyuicolab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/comfyui"
)

// TestAsyncModelDownload_BootReachesReadyWithoutWaitingForModels proves that initial model
// downloads run asynchronously AFTER boot readiness — ComfyUI reaches `ready` immediately
// while large model weights continue downloading in the background with per-model progress.
func TestAsyncModelDownload_BootReachesReadyWithoutWaitingForModels(t *testing.T) {
	ev := &recordingEvents{}
	p := newTestPlugin(t, ev)

	if _, err := p.models.Add(comfyui.CatalogModel{
		Profile:  "image",
		Filename: "slow_model_a.safetensors",
		Subdir:   "checkpoints",
		URL:      "https://example.invalid/slow_model_a.safetensors",
		Default:  true,
	}); err != nil {
		t.Fatalf("add model a: %v", err)
	}
	if _, err := p.models.Add(comfyui.CatalogModel{
		Profile:  "image",
		Filename: "slow_model_b.safetensors",
		Subdir:   "vae",
		URL:      "https://example.invalid/slow_model_b.safetensors",
		Default:  true,
	}); err != nil {
		t.Fatalf("add model b: %v", err)
	}

	p.bootOverride = func(ctx context.Context, inst *runningInstance, profName string, profCfg comfyui.ProfileOptions, params StartParams) (string, *float64, float64, error) {
		return inst.sessionName, nil, 2.73, nil
	}

	dlStarted := make(chan struct{})
	releaseDL := make(chan struct{})
	var pullCalls atomic.Int32
	p.modelPullOverride = func(ctx context.Context, inst *runningInstance, batch []comfyui.ModelSource, emit func(ModelDownloadProgress)) error {
		if pullCalls.Add(1) == 1 {
			close(dlStarted)
		}
		for _, m := range batch {
			emit(ModelDownloadProgress{
				Filename:        m.Filename,
				Subdir:          m.Subdir,
				Status:          ModelStatusDownloading,
				DownloadedBytes: 512 * 1024 * 1024,
				TotalBytes:      1024 * 1024 * 1024,
				Percent:         50,
				SpeedMBps:       128.5,
			})
		}
		select {
		case <-releaseDL:
		case <-ctx.Done():
			return ctx.Err()
		}
		for _, m := range batch {
			emit(ModelDownloadProgress{
				Filename:        m.Filename,
				Subdir:          m.Subdir,
				Status:          ModelStatusDone,
				DownloadedBytes: 1024 * 1024 * 1024,
				TotalBytes:      1024 * 1024 * 1024,
				Percent:         100,
			})
		}
		return nil
	}

	rawParams, _ := json.Marshal(StartParams{
		Profile:        "image",
		Hardware:       "L4",
		SelectedModels: []string{"slow_model_a.safetensors", "slow_model_b.safetensors"},
	})
	sum, err := p.Start(context.Background(), protocol.StartRequest{
		PluginID:   "comfyui-colab",
		InstanceID: "primary",
		Params:     rawParams,
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if sum.State != protocol.StateReady {
		t.Fatalf("expected instance to reach ready without waiting for models, got state=%q", sum.State)
	}

	// Background download MUST have started asynchronously while instance is already ready.
	select {
	case <-dlStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected initial selected models to start downloading asynchronously after ready")
	}

	// Verify live per-model progress is visible in richInstances while downloading.
	waitDeadline := time.Now().Add(2 * time.Second)
	sawProgress := false
	for time.Now().Before(waitDeadline) {
		rich := p.richInstances()
		if len(rich) == 1 && len(rich[0].ModelDownloads) == 2 {
			downloadingCount := 0
			for _, d := range rich[0].ModelDownloads {
				if d.Status == ModelStatusDownloading && d.Percent == 50 {
					downloadingCount++
				}
			}
			if downloadingCount == 2 {
				sawProgress = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawProgress {
		t.Fatalf("expected 2 models at 50%% downloading in richInstances, got %+v", p.richInstances())
	}

	// Verify watchdog keeps instance alive while model downloads are active.
	inst := p.instances["primary"]
	if !p.hasActiveModelDownloads(inst) {
		t.Fatal("expected hasActiveModelDownloads=true while downloads are in flight")
	}

	// Release downloads and verify completion + models.progress WebSocket event.
	close(releaseDL)
	waitDone := time.Now().Add(2 * time.Second)
	allDone := false
	for time.Now().Before(waitDone) {
		rich := p.richInstances()
		if len(rich) == 1 && len(rich[0].ModelDownloads) == 2 {
			doneCount := 0
			for _, d := range rich[0].ModelDownloads {
				if d.Status == ModelStatusDone && d.Percent == 100 {
					doneCount++
				}
			}
			if doneCount == 2 {
				allDone = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !allDone {
		t.Fatalf("expected all 2 models to reach done/100%%, got %+v", p.richInstances())
	}
	if _, ok := ev.hasEvent("models.progress"); !ok {
		t.Fatal("expected models.progress WebSocket event to be emitted during download lifecycle")
	}
}

// TestAsyncModelDownload_RuntimePullModelsHTTPAndCLI_SurvivesDisconnect proves that:
// 1. POST /instances/models/pull returns 202 Accepted immediately and never aborts on HTTP disconnect;
// 2. CLI Invoke("pull-models") works with bundles, catalog filenames, and ad-hoc model URLs;
// 3. Duplicate requests for an already-done model are cleanly deduplicated, while failed models can be retried.
func TestAsyncModelDownload_RuntimePullModelsHTTPAndCLI_SurvivesDisconnect(t *testing.T) {
	ev := &recordingEvents{}
	p := newTestPlugin(t, ev)

	if _, err := p.models.Add(comfyui.CatalogModel{
		Profile:  "image",
		Filename: "bundle_unet.safetensors",
		Subdir:   "diffusion_models",
		URL:      "https://example.invalid/bundle_unet.safetensors",
	}); err != nil {
		t.Fatalf("add bundle model: %v", err)
	}
	if _, err := p.models.UpsertBundle(comfyui.ModelBundle{
		ID:     "demo-pack",
		Name:   "Demo Pack",
		Models: []string{"bundle_unet.safetensors"},
	}); err != nil {
		t.Fatalf("add bundle: %v", err)
	}

	p.bootOverride = func(ctx context.Context, inst *runningInstance, profName string, profCfg comfyui.ProfileOptions, params StartParams) (string, *float64, float64, error) {
		return inst.sessionName, nil, 2.73, nil
	}

	var mu sync.Mutex
	seenFiles := map[string]int{}
	failOnce := true
	release := make(chan struct{})
	p.modelPullOverride = func(ctx context.Context, inst *runningInstance, batch []comfyui.ModelSource, emit func(ModelDownloadProgress)) error {
		<-release
		for _, m := range batch {
			mu.Lock()
			seenFiles[m.Filename]++
			shouldFail := m.Filename == "flaky_lora.safetensors" && failOnce
			if shouldFail {
				failOnce = false
			}
			mu.Unlock()
			if shouldFail {
				emit(ModelDownloadProgress{
					Filename: m.Filename,
					Subdir:   m.Subdir,
					Status:   ModelStatusFailed,
					Error:    "simulated transient network error",
				})
				continue
			}
			emit(ModelDownloadProgress{
				Filename:        m.Filename,
				Subdir:          m.Subdir,
				Status:          ModelStatusDone,
				DownloadedBytes: 100,
				TotalBytes:      100,
				Percent:         100,
			})
		}
		return nil
	}

	// Boot with zero initial models
	rawStart, _ := json.Marshal(StartParams{Profile: "image", Hardware: "L4", SkipAssets: true})
	if _, err := p.Start(context.Background(), protocol.StartRequest{
		PluginID:   "comfyui-colab",
		InstanceID: "primary",
		Params:     rawStart,
	}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// 1. Runtime HTTP pull via /instances/models/pull with already-cancelled request ctx
	handler := p.HTTPHandler()
	reqCtx, cancelReq := context.WithCancel(context.Background())
	cancelReq()
	payload := `{"instance_id":"primary","selected_bundles":["demo-pack"],"models":[{"filename":"flaky_lora.safetensors","subdir":"loras","url":"https://example.invalid/flaky.safetensors"}]}`
	req := httptest.NewRequest(http.MethodPost, "/instances/models/pull", bytes.NewBufferString(payload)).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted from /instances/models/pull, got %d: %s", rec.Code, rec.Body.String())
	}

	// Release downloads and wait for both to finish (1 done, 1 failed)
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rich := p.richInstances()
		if len(rich) == 1 && len(rich[0].ModelDownloads) == 2 {
			var doneOK, failOK bool
			for _, d := range rich[0].ModelDownloads {
				if d.Filename == "bundle_unet.safetensors" && d.Status == ModelStatusDone {
					doneOK = true
				}
				if d.Filename == "flaky_lora.safetensors" && d.Status == ModelStatusFailed {
					failOK = true
				}
			}
			if doneOK && failOK {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 2. CLI Invoke("pull-models") with cancelled caller ctx:
	//    - bundle_unet.safetensors (already done) MUST be deduplicated (not re-downloaded);
	//    - flaky_lora.safetensors (previously failed) MUST be retried and succeed!
	cliCtx, cancelCLI := context.WithCancel(context.Background())
	cancelCLI()
	cliParams, _ := json.Marshal(map[string]any{
		"instance_id":      "primary",
		"selected_bundles": []string{"demo-pack"},
		"models": []map[string]string{
			{"filename": "flaky_lora.safetensors", "subdir": "loras", "url": "https://example.invalid/flaky.safetensors"},
		},
	})
	resp, err := p.Invoke(cliCtx, "pull-models", protocol.ActionRequest{Params: cliParams})
	if err != nil {
		t.Fatalf("CLI Invoke(pull-models) failed: %v", err)
	}
	if resp.Action != "pull-models" || len(resp.Data) == 0 {
		t.Fatalf("expected valid pull-models ActionResponse, got %+v", resp)
	}

	// Wait for retry of flaky_lora.safetensors to complete
	deadline2 := time.Now().Add(2 * time.Second)
	retriedOK := false
	for time.Now().Before(deadline2) {
		rich := p.richInstances()
		if len(rich) == 1 {
			for _, d := range rich[0].ModelDownloads {
				if d.Filename == "flaky_lora.safetensors" && d.Status == ModelStatusDone {
					retriedOK = true
				}
			}
		}
		if retriedOK {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !retriedOK {
		t.Fatalf("expected flaky_lora.safetensors retry via CLI pull-models to reach done, got %+v", p.richInstances())
	}

	mu.Lock()
	bundleCount := seenFiles["bundle_unet.safetensors"]
	flakyCount := seenFiles["flaky_lora.safetensors"]
	mu.Unlock()
	if bundleCount != 1 {
		t.Fatalf("expected already-done bundle_unet.safetensors to be deduplicated (runs=1), got %d", bundleCount)
	}
	if flakyCount != 2 {
		t.Fatalf("expected failed flaky_lora.safetensors to be retried cleanly (runs=2), got %d", flakyCount)
	}
}

// TestOverviewOutputs_NeverTruncatedAt40 proves that /overview returns the full gallery list
// (e.g. 85 images) without silently truncating at 40.
func TestOverviewOutputs_NeverTruncatedAt40(t *testing.T) {
	p := newTestPlugin(t, &recordingEvents{})
	if err := os.MkdirAll(p.host.OutputDir, 0o755); err != nil {
		t.Fatalf("mkdir output dir: %v", err)
	}
	base := time.Now().Add(-2 * time.Hour)
	for i := 0; i < 85; i++ {
		fp := filepath.Join(p.host.OutputDir, fmt.Sprintf("img_%03d.png", i))
		if err := os.WriteFile(fp, []byte("png"), 0o644); err != nil {
			t.Fatalf("write dummy png: %v", err)
		}
		mt := base.Add(time.Duration(i) * time.Second)
		_ = os.Chtimes(fp, mt, mt)
	}

	req := httptest.NewRequest(http.MethodGet, "/overview", nil)
	rec := httptest.NewRecorder()
	p.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/overview returned %d", rec.Code)
	}
	var body struct {
		Outputs      []map[string]any `json:"outputs"`
		OutputsTotal int              `json:"outputs_total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /overview: %v", err)
	}
	if len(body.Outputs) != 85 || body.OutputsTotal != 85 {
		t.Fatalf("gallery truncated: got len(outputs)=%d outputs_total=%d, want 85", len(body.Outputs), body.OutputsTotal)
	}
	if body.Outputs[0]["filename"] != "img_084.png" {
		t.Fatalf("expected newest image img_084.png first, got %v", body.Outputs[0]["filename"])
	}
}

// TestProperty_ModelDownloadProgressInvariants verifies progress line parsing and state clamping
// across 500 randomized and adversarial payloads.
func TestProperty_ModelDownloadProgressInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121518))
	statuses := []string{"queued", "downloading", "cached", "done", "failed", "UNKNOWN", "", "  DONE  "}

	for i := 0; i < 500; i++ {
		dl := int64(rng.Intn(20000) - 5000)
		tot := int64(rng.Intn(20000) - 5000)
		pct := rng.Intn(300) - 50
		spd := float64(rng.Intn(500)-100) / 3.0
		st := statuses[rng.Intn(len(statuses))]
		line := fmt.Sprintf(
			`CP_MODEL_PROGRESS {"filename":"m_%d.safetensors","subdir":"checkpoints","status":%q,"downloaded_bytes":%d,"total_bytes":%d,"percent":%d,"speed_mbps":%.2f}`,
			i, st, dl, tot, pct, spd,
		)
		ev, ok := ParseModelProgressLine(line)
		if !ok {
			t.Fatalf("expected valid CP_MODEL_PROGRESS line to parse: %s", line)
		}
		if ev.Percent < 0 || ev.Percent > 100 {
			t.Fatalf("percent out of [0,100]: %d (line=%s)", ev.Percent, line)
		}
		if ev.DownloadedBytes < 0 || ev.TotalBytes < 0 || ev.SpeedMBps < 0 {
			t.Fatalf("negative metric leaked: %+v", ev)
		}
		switch ev.Status {
		case ModelStatusQueued, ModelStatusDownloading, ModelStatusCached, ModelStatusDone, ModelStatusFailed:
		default:
			t.Fatalf("invalid normalized status %q", ev.Status)
		}
		if (ev.Status == ModelStatusDone || ev.Status == ModelStatusCached) && ev.Percent != 100 {
			t.Fatalf("completed status %q must have percent=100, got %d", ev.Status, ev.Percent)
		}
	}

	if _, ok := ParseModelProgressLine("normal log line without prefix"); ok {
		t.Fatal("non-progress log line unexpectedly parsed")
	}
	if _, ok := ParseModelProgressLine("CP_MODEL_PROGRESS {not-json"); ok {
		t.Fatal("malformed JSON progress line unexpectedly parsed")
	}
}

// TestSSHModelAgent_RealPythonAgentEndToEndInitialAppendAndRetry runs the ACTUAL embedded
// Python model_agent.py HTTP daemon against the ACTUAL Go Plugin HTTP client (zero transport
// mocks!) and verifies:
//  1. Unauthorized / wrong-token requests are rejected with HTTP 401;
//  2. Initial post-boot download runs over HTTP, writes exact bytes, and touches heartbeat;
//  3. Appending a new model AFTER the poller goes idle (45-min-later scenario) starts immediately
//     without ever invoking colab exec or getting stuck in `queued`;
//  4. A 404 download fails cleanly without wedging subsequent CLI pulls, and retrying succeeds
//     once the source becomes healthy.
func TestSSHModelAgent_RealPythonAgentEndToEndInitialAppendAndRetry(t *testing.T) {
	pyBin, err := exec.LookPath("python")
	if err != nil {
		pyBin, err = exec.LookPath("python3")
		if err != nil {
			t.Skip("python interpreter not available for live model_agent integration test")
		}
	}

	// Serve deterministic ~1.2 MiB model payloads over local HTTP (simulating CDN/HF weights).
	baseBytes := bytes.Repeat([]byte("A"), 1200*1024)
	extraBytes := bytes.Repeat([]byte("B"), 1250*1024)
	loraBytes := bytes.Repeat([]byte("C"), 1100*1024)
	var flakyOK atomic.Bool

	weightSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base_model.safetensors":
			w.Header().Set("Content-Length", strconv.Itoa(len(baseBytes)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(baseBytes)
			}
		case "/silvermoon_extra.safetensors":
			w.Header().Set("Content-Length", strconv.Itoa(len(extraBytes)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(extraBytes)
			}
		case "/good_lora.safetensors":
			w.Header().Set("Content-Length", strconv.Itoa(len(loraBytes)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(loraBytes)
			}
		case "/flaky_model.safetensors":
			if !flakyOK.Load() {
				http.Error(w, "temporary 404", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(loraBytes)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(loraBytes)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer weightSrv.Close()

	// Write the real embedded model_agent.py to a temp workspace and spawn it on an ephemeral port.
	tmpDir := t.TempDir()
	comfyDir := filepath.Join(tmpDir, "ComfyUI")
	hbFile := filepath.Join(tmpDir, "gateway_heartbeat")
	scriptPath := filepath.Join(tmpDir, "model_agent.py")
	if err := os.WriteFile(scriptPath, []byte(comfyui.ModelAgentScript()), 0o600); err != nil {
		t.Fatalf("write model_agent.py: %v", err)
	}
	agentPort, err := allocateEphemeralLoopbackPort()
	if err != nil {
		t.Fatalf("allocate agent port: %v", err)
	}
	agentToken := generateModelAgentToken()
	agentURL := fmt.Sprintf("http://127.0.0.1:%d", agentPort)

	agentCtx, stopAgent := context.WithCancel(context.Background())
	defer stopAgent()
	cmd := exec.CommandContext(agentCtx, pyBin, scriptPath)
	cmd.Env = append(os.Environ(),
		"CP_AGENT_PORT="+strconv.Itoa(agentPort),
		"CP_AGENT_TOKEN="+agentToken,
		"CP_COMFY_DIR="+comfyDir,
		"CP_HEARTBEAT_FILE="+hbFile,
		"CP_AGENT_CFG="+filepath.Join(tmpDir, "unused_cfg.json"),
	)
	var agentLogs bytes.Buffer
	cmd.Stdout = &agentLogs
	cmd.Stderr = &agentLogs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start real python model_agent.py: %v", err)
	}
	defer func() {
		stopAgent()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	ev := &recordingEvents{}
	p := newTestPlugin(t, ev)

	// Wait for real model_agent.py /health to become ready.
	readyDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(readyDeadline) {
		if p.checkModelAgentHealth(context.Background(), agentURL, agentToken) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !p.checkModelAgentHealth(context.Background(), agentURL, agentToken) {
		t.Fatalf("real model_agent.py failed to become healthy at %s; logs:\n%s", agentURL, agentLogs.String())
	}

	// 1. Verify Bearer token auth strictly blocks missing / wrong tokens.
	for _, tc := range []struct {
		name string
		auth string
	}{
		{"missing", ""},
		{"wrong", "Bearer wrong-token"},
	} {
		req, _ := http.NewRequest(http.MethodGet, agentURL+"/status", nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		resp, reqErr := http.DefaultClient.Do(req)
		if reqErr != nil {
			t.Fatalf("auth check (%s) failed: %v", tc.name, reqErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth check (%s): expected 401, got %d", tc.name, resp.StatusCode)
		}
	}

	// Register catalog models pointing at our local weight server.
	for _, m := range []comfyui.CatalogModel{
		{Profile: "image", Filename: "base_model.safetensors", Subdir: "diffusion_models", URL: weightSrv.URL + "/base_model.safetensors", Default: true},
		{Profile: "image", Filename: "silvermoon_extra.safetensors", Subdir: "diffusion_models", URL: weightSrv.URL + "/silvermoon_extra.safetensors"},
		{Profile: "image", Filename: "good_lora.safetensors", Subdir: "loras", URL: weightSrv.URL + "/good_lora.safetensors"},
	} {
		if _, err := p.models.Add(m); err != nil {
			t.Fatalf("add catalog model %s: %v", m.Filename, err)
		}
	}

	// Wire Plugin bootOverride to point the running instance directly at the real Python agent
	// (with p.modelPullOverride == nil so the REAL SSH-HTTP path executes end-to-end!).
	p.bootOverride = func(ctx context.Context, inst *runningInstance, profName string, profCfg comfyui.ProfileOptions, params StartParams) (string, *float64, float64, error) {
		inst.mu.Lock()
		inst.agentPort = agentPort
		inst.agentURL = agentURL
		inst.agentToken = agentToken
		inst.mu.Unlock()
		return inst.sessionName, nil, 2.73, nil
	}

	rawStart, _ := json.Marshal(StartParams{
		Profile:        "image",
		Hardware:       "L4",
		SelectedModels: []string{"base_model.safetensors"},
	})
	if _, err := p.Start(context.Background(), protocol.StartRequest{
		PluginID:   "comfyui-colab",
		InstanceID: "primary",
		Params:     rawStart,
	}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	waitStatus := func(filename, wantStatus string, timeout time.Duration) ModelDownloadProgress {
		t.Helper()
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			for _, inst := range p.richInstances() {
				for _, item := range inst.ModelDownloads {
					if item.Filename == filename && item.Status == wantStatus {
						return item
					}
				}
			}
			time.Sleep(80 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s -> %s; current=%+v; agent logs:\n%s", filename, wantStatus, p.richInstances(), agentLogs.String())
		return ModelDownloadProgress{}
	}

	// 2. Initial post-boot download completes cleanly, writes exact bytes, and touches heartbeat.
	baseDone := waitStatus("base_model.safetensors", ModelStatusDone, 10*time.Second)
	if baseDone.DownloadedBytes != int64(len(baseBytes)) || baseDone.Percent != 100 {
		t.Fatalf("unexpected base_model final stats: %+v", baseDone)
	}
	gotBase, err := os.ReadFile(filepath.Join(comfyDir, "models", "diffusion_models", "base_model.safetensors"))
	if err != nil || !bytes.Equal(gotBase, baseBytes) {
		t.Fatalf("base_model disk verification failed: err=%v len=%d", err, len(gotBase))
	}
	if _, err := os.Stat(hbFile); err != nil {
		t.Fatalf("expected model_agent to touch remote heartbeat file %s: %v", hbFile, err)
	}

	// Wait until poller goes cleanly idle (simulating 45 minutes later after initial batch finished).
	idleDeadline := time.Now().Add(5 * time.Second)
	inst := p.instances["primary"]
	for time.Now().Before(idleDeadline) {
		inst.mu.Lock()
		idle := !inst.dlPollRunning && !inst.dlWorkerRunning
		inst.mu.Unlock()
		if idle {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 3. Append a new model via HTTP /instances/models/pull AFTER idle: must start & finish promptly!
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/instances/models/pull", strings.NewReader(`{"instance_id":"primary","selected_models":["silvermoon_extra.safetensors"]}`))
	p.HTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("append pull HTTP status=%d body=%s", rec.Code, rec.Body.String())
	}
	extraDone := waitStatus("silvermoon_extra.safetensors", ModelStatusDone, 10*time.Second)
	if extraDone.DownloadedBytes != int64(len(extraBytes)) || extraDone.Percent != 100 {
		t.Fatalf("unexpected silvermoon_extra final stats: %+v", extraDone)
	}
	gotExtra, err := os.ReadFile(filepath.Join(comfyDir, "models", "diffusion_models", "silvermoon_extra.safetensors"))
	if err != nil || !bytes.Equal(gotExtra, extraBytes) {
		t.Fatalf("silvermoon_extra disk verification failed: err=%v len=%d", err, len(gotExtra))
	}

	// 4. Failure isolation & retry: 404 fails cleanly without wedging subsequent CLI pull, and retry succeeds!
	flakyParams, _ := json.Marshal(PullModelsParams{
		InstanceID: "primary",
		Models: []comfyui.ModelSource{
			{Filename: "flaky_model.safetensors", Subdir: "loras", URL: weightSrv.URL + "/flaky_model.safetensors"},
		},
	})
	if _, err := p.Invoke(context.Background(), "pull-models", protocol.ActionRequest{
		PluginID: "comfyui-colab",
		Params:   flakyParams,
	}); err != nil {
		t.Fatalf("CLI pull-models (flaky) failed: %v", err)
	}
	flakyFailed := waitStatus("flaky_model.safetensors", ModelStatusFailed, 10*time.Second)
	if flakyFailed.Error == "" {
		t.Fatalf("expected non-empty error on failed 404 model: %+v", flakyFailed)
	}

	// Subsequent CLI pull must still succeed immediately.
	goodParams, _ := json.Marshal(PullModelsParams{
		InstanceID:     "primary",
		SelectedModels: []string{"good_lora.safetensors"},
	})
	if _, err := p.Invoke(context.Background(), "pull-models", protocol.ActionRequest{
		PluginID: "comfyui-colab",
		Params:   goodParams,
	}); err != nil {
		t.Fatalf("CLI pull-models (good_lora) failed: %v", err)
	}
	waitStatus("good_lora.safetensors", ModelStatusDone, 10*time.Second)

	// Flip server from 404 -> 200 and retry flaky_model.safetensors: must recover to done!
	flakyOK.Store(true)
	if _, err := p.Invoke(context.Background(), "pull-models", protocol.ActionRequest{
		PluginID: "comfyui-colab",
		Params:   flakyParams,
	}); err != nil {
		t.Fatalf("CLI pull-models retry failed: %v", err)
	}
	waitStatus("flaky_model.safetensors", ModelStatusDone, 10*time.Second)
}
