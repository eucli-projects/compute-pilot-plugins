package comfyuicolab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"compute-pilot-plugins/internal/plugin"
	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/modules/comfyui"
)

type recordingEvents struct {
	mu       sync.Mutex
	changes  int
	emitted  []emittedEvent
	logs     []string
}

type emittedEvent struct {
	name    string
	payload map[string]any
}

func (r *recordingEvents) NotifyInstancesChanged() {
	r.mu.Lock()
	r.changes++
	r.mu.Unlock()
}

func (r *recordingEvents) EmitLog(_ string, line string) {
	r.mu.Lock()
	r.logs = append(r.logs, line)
	r.mu.Unlock()
}

func (r *recordingEvents) EmitEvent(event string, payload any) {
	r.mu.Lock()
	m, _ := payload.(map[string]any)
	r.emitted = append(r.emitted, emittedEvent{name: event, payload: m})
	r.mu.Unlock()
}

func (r *recordingEvents) hasEvent(name string) (emittedEvent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.emitted {
		if e.name == name {
			return e, true
		}
	}
	return emittedEvent{}, false
}

func newTestPlugin(t *testing.T, ev plugin.EventEmitter) *Plugin {
	t.Helper()
	tmp := t.TempDir()
	raw, err := Factory("comfyui-colab", map[string]any{
		"default_hardware": "L4",
		"default_profile":  "image",
		"colab_bin":        "nonexistent-colab-for-unit-test",
	})
	if err != nil {
		t.Fatalf("Factory failed: %v", err)
	}
	p := raw.(*Plugin)
	if err := p.Init(context.Background(), plugin.HostContext{
		PluginID:      "comfyui-colab",
		DataDir:       filepath.Join(tmp, "plugin"),
		GlobalDataDir: tmp,
		OutputDir:     filepath.Join(tmp, "outputs"),
		Events:        ev,
		AllocatePort:  func(_ int) (int, error) { return allocateEphemeralLoopbackPort() },
	}); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return p
}

// TestLifecycleDecoupling_SyncStartSurvivesCallerDisconnect verifies that even synchronous
// CLI/host callers cancelling their ctx do NOT assassinate the server's cloud provisioning.
func TestLifecycleDecoupling_SyncStartSurvivesCallerDisconnect(t *testing.T) {
	p := newTestPlugin(t, &recordingEvents{})

	bootStarted := make(chan struct{})
	releaseBoot := make(chan struct{})
	var sawCancel atomic.Bool

	p.bootOverride = func(ctx context.Context, inst *runningInstance, _ string, _ comfyui.ProfileOptions, _ StartParams) (string, *float64, float64, error) {
		close(bootStarted)
		select {
		case <-ctx.Done():
			sawCancel.Store(true)
			return inst.sessionName, nil, 0, ctx.Err()
		case <-releaseBoot:
			return inst.sessionName, nil, 2.73, nil
		}
	}

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := p.Start(callerCtx, protocol.StartRequest{PluginID: "comfyui-colab"})
		errCh <- err
	}()

	select {
	case <-bootStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("boot goroutine did not start")
	}

	// Caller disconnects mid-boot -> caller receives context.Canceled,
	// BUT server-side boot MUST continue unaffected and transition to ready!
	cancelCaller()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller to get context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sync Start caller did not unblock on cancel")
	}

	time.Sleep(40 * time.Millisecond)
	if sawCancel.Load() {
		t.Fatal("server boot context was cancelled when sync caller disconnected!")
	}

	close(releaseBoot)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		insts := p.Instances()
		if len(insts) == 1 && insts[0].State == protocol.StateReady {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected server boot to reach ready after caller disconnect, got %+v", p.Instances())
}

// TestLifecycleDecoupling_ConcurrentStartClicksAreIdempotent verifies rapid duplicate
// start requests never spawn duplicate cloud VMs or double-billing.
func TestLifecycleDecoupling_ConcurrentStartClicksAreIdempotent(t *testing.T) {
	p := newTestPlugin(t, &recordingEvents{})

	var bootCount atomic.Int32
	releaseBoot := make(chan struct{})
	p.bootOverride = func(ctx context.Context, inst *runningInstance, _ string, _ comfyui.ProfileOptions, _ StartParams) (string, *float64, float64, error) {
		bootCount.Add(1)
		select {
		case <-ctx.Done():
			return inst.sessionName, nil, 0, ctx.Err()
		case <-releaseBoot:
			return inst.sessionName, nil, 2.73, nil
		}
	}

	hp := p.HTTPHandler()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			hp.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/instances/start", bytes.NewBufferString(`{"hardware":"L4","profile":"image"}`)))
			if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
				t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	time.Sleep(40 * time.Millisecond)

	if got := bootCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 cloud boot for 5 concurrent clicks, got %d", got)
	}
	close(releaseBoot)
}

// TestLifecycleDecoupling_AsyncBootFailureEmitsEventAndCleansState ensures background
// cloud failure broadcasts instance.start_failed, removes ghost instance, and writes ledger.
func TestLifecycleDecoupling_AsyncBootFailureEmitsEventAndCleansState(t *testing.T) {
	ev := &recordingEvents{}
	p := newTestPlugin(t, ev)

	p.bootOverride = func(_ context.Context, inst *runningInstance, _ string, _ comfyui.ProfileOptions, _ StartParams) (string, *float64, float64, error) {
		return inst.sessionName, nil, 0, errors.New("simulated cloud quota refused")
	}

	hp := p.HTTPHandler()
	rec := httptest.NewRecorder()
	hp.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/instances/start", bytes.NewBufferString(`{"hardware":"L4","profile":"image"}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d %s", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := ev.hasEvent("instance.start_failed"); ok && len(p.Instances()) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	failEv, ok := ev.hasEvent("instance.start_failed")
	if !ok {
		t.Fatalf("expected instance.start_failed event to be emitted on async boot failure")
	}
	if gotErr, _ := failEv.payload["error"].(string); gotErr != "simulated cloud quota refused" {
		t.Fatalf("unexpected start_failed payload: %+v", failEv.payload)
	}
	if len(p.Instances()) != 0 {
		t.Fatalf("failed instance must be cleaned from active list, got %+v", p.Instances())
	}

	recs, _ := p.ledger.List()
	if len(recs) != 1 || recs[0].Status != "failed" {
		t.Fatalf("expected failed ledger record, got %+v", recs)
	}
}

// TestLifecycleDecoupling_RealHTTPServerAbortDuringStart verifies over a real TCP socket
// that closing the HTTP client right after /instances/start leaves backend boot completely intact.
func TestLifecycleDecoupling_RealHTTPServerAbortDuringStart(t *testing.T) {
	p := newTestPlugin(t, &recordingEvents{})

	bootStarted := make(chan struct{})
	releaseBoot := make(chan struct{})
	p.bootOverride = func(ctx context.Context, inst *runningInstance, _ string, _ comfyui.ProfileOptions, _ StartParams) (string, *float64, float64, error) {
		close(bootStarted)
		select {
		case <-ctx.Done():
			return inst.sessionName, nil, 0, ctx.Err()
		case <-releaseBoot:
			return inst.sessionName, nil, 2.73, nil
		}
	}

	ts := httptest.NewServer(p.HTTPHandler())
	defer ts.Close()

	start := time.Now()
	resp, err := http.Post(ts.URL+"/instances/start", "application/json", bytes.NewBufferString(`{"hardware":"L4","profile":"image"}`))
	if err != nil {
		t.Fatalf("POST /instances/start failed: %v", err)
	}
	var sum protocol.InstanceSummary
	_ = json.NewDecoder(resp.Body).Decode(&sum)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", resp.StatusCode)
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("POST /instances/start blocked too long (%v); must return immediately", time.Since(start))
	}
	if sum.State != protocol.StateStarting {
		t.Fatalf("expected state=starting, got %q", sum.State)
	}

	<-bootStarted
	close(releaseBoot)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if insts := p.Instances(); len(insts) == 1 && insts[0].State == protocol.StateReady {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("instance did not transition to ready: %+v", p.Instances())
}
