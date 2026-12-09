package logging

import (
	"log/slog"
	"sync"
	"time"
)

// Throttle rate-limits repeated log lines per message, so an outage produces
// one warning every `every` per distinct problem instead of a flood, while
// different problems ("broker unavailable" vs "connection lost") are never
// hidden behind each other. Suppressed repeats are counted and reported with
// the next line that gets through.
type Throttle struct {
	log   *slog.Logger
	every time.Duration
	now   func() time.Time

	mu    sync.Mutex
	state map[string]*throttleState
}

type throttleState struct {
	last       time.Time
	suppressed int
}

// NewThrottle returns a Throttle that logs each message at most once per every.
func NewThrottle(log *slog.Logger, every time.Duration) *Throttle {
	return &Throttle{log: log, every: every, now: time.Now, state: map[string]*throttleState{}}
}

// Warn logs msg at warn level unless the same msg was logged within the window.
func (t *Throttle) Warn(msg string, args ...any) {
	t.mu.Lock()
	st, ok := t.state[msg]
	if !ok {
		st = &throttleState{}
		t.state[msg] = st
	}
	now := t.now()
	if ok && now.Sub(st.last) < t.every {
		st.suppressed++
		t.mu.Unlock()
		return
	}
	suppressed := st.suppressed
	st.last, st.suppressed = now, 0
	t.mu.Unlock()

	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	t.log.Warn(msg, args...)
}
