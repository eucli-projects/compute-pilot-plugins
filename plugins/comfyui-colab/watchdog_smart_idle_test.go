package comfyuicolab

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"compute-pilot-plugins/internal/protocol"
	"compute-pilot-plugins/internal/watchdog"
)

// TestDefaultOptions_NoHardMaxCutoffActiveSessionNeverKilled proves that default plugin options
// disable arbitrary wall-clock hard cutoffs (HardMaxSeconds == 0): an active user session running
// for 12+ hours stays alive indefinitely, while a genuinely idle session still auto-stops safely.
func TestDefaultOptions_NoHardMaxCutoffActiveSessionNeverKilled(t *testing.T) {
	opts, err := ParseOptions(nil)
	if err != nil {
		t.Fatalf("ParseOptions(nil) failed: %v", err)
	}
	if opts.HardMaxSeconds != 0 {
		t.Fatalf("expected default HardMaxSeconds == 0 (no forced wall-clock cutoff), got %d", opts.HardMaxSeconds)
	}

	pol := watchdog.Policy{
		IdleTimeout: time.Duration(opts.LocalIdleSeconds) * time.Second,
		HardMax:     time.Duration(opts.HardMaxSeconds) * time.Second,
	}
	now := time.Now()
	// Active user session running for 14 continuous hours must NEVER be hard-stopped.
	gotActive := watchdog.Evaluate(watchdog.Snapshot{
		StartedAt:      now.Add(-14 * time.Hour),
		LastActivityAt: now.Add(-2 * time.Minute),
		Now:            now,
	}, pol)
	if gotActive != watchdog.ActionKeepAlive {
		t.Fatalf("14h active session must stay KeepAlive when HardMax=0, got %s", gotActive)
	}

	// Genuinely idle session still safely stops once idle exceeds IdleTimeout.
	gotIdle := watchdog.Evaluate(watchdog.Snapshot{
		StartedAt:      now.Add(-14 * time.Hour),
		LastActivityAt: now.Add(-15 * time.Minute),
		Now:            now,
	}, pol)
	if gotIdle != watchdog.ActionIdleStop {
		t.Fatalf("genuinely idle session must still IdleStop, got %s", gotIdle)
	}
}

// TestSmartIdle_FastCompletedHistoryPromptResetsIdleTimer proves that even when auto_sync_outputs
// is disabled and a fast generation finishes between two watchdog ticks (so /queue is already idle),
// a new prompt ID in ComfyUI /history?max_items=1 refreshes lastActivityAt and prevents false idle stop.
func TestSmartIdle_FastCompletedHistoryPromptResetsIdleTimer(t *testing.T) {
	var promptSeq atomic.Int32
	promptSeq.Store(1)

	fakeComfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/queue":
			_, _ = w.Write([]byte(`{"queue_running":[],"queue_pending":[]}`))
		case "/history":
			seq := promptSeq.Load()
			if seq == 1 {
				_, _ = w.Write([]byte(`{"prompt-001":{"status":{"completed":true}}}`))
			} else {
				_, _ = w.Write([]byte(`{"prompt-002":{"status":{"completed":true}}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeComfy.Close()

	p := newTestPlugin(t, &recordingEvents{})
	if _, err := p.prefs.SetAutoSyncOutputs(false); err != nil {
		t.Fatalf("disable auto sync: %v", err)
	}

	staleTime := time.Now().Add(-7 * time.Minute)
	inst := &runningInstance{
		id:                "primary",
		state:             protocol.StateReady,
		localURL:          fakeComfy.URL,
		startedAt:         time.Now().Add(-4 * time.Hour),
		lastActivityAt:    staleTime,
		lastComfyPromptID: "prompt-001",
		downloads:         make(map[string]*ModelDownloadProgress),
		syncedKeys:        make(map[string]struct{}),
	}
	p.mu.Lock()
	p.instances["primary"] = inst
	p.mu.Unlock()

	// Simulate a fast 3-second generation that completed between ticks (/queue is idle, /history now has prompt-002).
	promptSeq.Store(2)
	p.watchdogTickAll(context.Background())

	inst.mu.Lock()
	gotLastAct := inst.lastActivityAt
	gotPromptID := inst.lastComfyPromptID
	inst.mu.Unlock()

	if gotPromptID != "prompt-002" {
		t.Fatalf("expected lastComfyPromptID updated to prompt-002, got %q", gotPromptID)
	}
	if !gotLastAct.After(staleTime) {
		t.Fatalf("expected fast completed generation to refresh lastActivityAt (was %v, now %v)", staleTime, gotLastAct)
	}
}

// TestPrefs_IdleTimeoutMinutesPersistsAndAutoStaggersRemote verifies that users can tune
// idle_timeout_minutes cleanly via /prefs without clobbering auto_sync_outputs, and remote
// watchdog automatically stays 4 minutes behind local idle.
func TestPrefs_IdleTimeoutMinutesPersistsAndAutoStaggersRemote(t *testing.T) {
	p := newTestPlugin(t, &recordingEvents{})
	h := p.HTTPHandler()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/prefs", bytes.NewBufferString(`{"idle_timeout_minutes":20}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /prefs idle_timeout_minutes returned %d: %s", rec.Code, rec.Body.String())
	}
	var got PluginPrefs
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode prefs: %v", err)
	}
	if got.IdleTimeoutMinutes != 20 || !got.AutoSyncOutputs {
		t.Fatalf("expected idle_timeout_minutes=20 and auto_sync_outputs preserved true, got %+v", got)
	}
	if p.effectiveLocalIdleSeconds() != 1200 {
		t.Fatalf("expected effectiveLocalIdleSeconds=1200, got %d", p.effectiveLocalIdleSeconds())
	}
	if p.effectiveRemoteIdleSeconds() != 1440 {
		t.Fatalf("expected effectiveRemoteIdleSeconds=1440 (local+240), got %d", p.effectiveRemoteIdleSeconds())
	}
}
