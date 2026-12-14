package watchdog

import (
	"testing"
	"time"
)

func TestEvaluateWatchdogPolicy(t *testing.T) {
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	pol := Policy{IdleTimeout: 9 * time.Minute, HardMax: 3 * time.Hour}

	if got := Evaluate(Snapshot{StartedAt: base, LastActivityAt: base, Now: base.Add(8 * time.Minute)}, pol); got != ActionKeepAlive {
		t.Fatalf("expected keep_alive before idle limit, got %s", got)
	}
	if got := Evaluate(Snapshot{StartedAt: base, LastActivityAt: base, Now: base.Add(10 * time.Minute), QueueBusy: true}, pol); got != ActionKeepAlive {
		t.Fatalf("expected keep_alive when queue busy, got %s", got)
	}
	if got := Evaluate(Snapshot{StartedAt: base, LastActivityAt: base, Now: base.Add(10 * time.Minute), ActiveJobs: 1}, pol); got != ActionKeepAlive {
		t.Fatalf("expected keep_alive when active jobs > 0, got %s", got)
	}
	if got := Evaluate(Snapshot{StartedAt: base, LastActivityAt: base, Now: base.Add(10 * time.Minute)}, pol); got != ActionIdleStop {
		t.Fatalf("expected idle_stop, got %s", got)
	}
	if got := Evaluate(Snapshot{StartedAt: base, LastActivityAt: base.Add(179 * time.Minute), Now: base.Add(180 * time.Minute), QueueBusy: true}, pol); got != ActionHardStop {
		t.Fatalf("expected hard_stop at hard max even when busy, got %s", got)
	}
}
