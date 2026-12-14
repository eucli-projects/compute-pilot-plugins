package watchdog

import "time"

type Action string

const (
	ActionKeepAlive Action = "keep_alive"
	ActionIdleStop  Action = "idle_stop"
	ActionHardStop  Action = "hard_stop"
)

type Snapshot struct {
	StartedAt      time.Time
	LastActivityAt time.Time
	Now            time.Time
	QueueBusy      bool
	ActiveJobs     int
}

type Policy struct {
	IdleTimeout time.Duration
	HardMax     time.Duration
}

// Evaluate determines whether an active ephemeral runtime should keep running or stop.
func Evaluate(s Snapshot, p Policy) Action {
	if s.StartedAt.IsZero() {
		return ActionKeepAlive
	}
	if p.HardMax > 0 && s.Now.Sub(s.StartedAt) >= p.HardMax {
		return ActionHardStop
	}
	if s.QueueBusy || s.ActiveJobs > 0 {
		return ActionKeepAlive
	}
	ref := s.LastActivityAt
	if ref.IsZero() {
		ref = s.StartedAt
	}
	if p.IdleTimeout > 0 && s.Now.Sub(ref) >= p.IdleTimeout {
		return ActionIdleStop
	}
	return ActionKeepAlive
}
