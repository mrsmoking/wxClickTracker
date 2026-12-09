package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestThrottlePerMessage(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	now := time.Unix(1000, 0)
	th := NewThrottle(log, 10*time.Second)
	th.now = func() time.Time { return now }

	th.Warn("connection lost")
	th.Warn("broker unavailable") // different message: must not be hidden
	th.Warn("broker unavailable")
	th.Warn("broker unavailable")
	now = now.Add(11 * time.Second)
	th.Warn("broker unavailable", "attempt", 4)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3:\n%s", len(lines), buf.String())
	}
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &last); err != nil {
		t.Fatal(err)
	}
	if last["msg"] != "broker unavailable" || last["suppressed"] != float64(2) || last["attempt"] != float64(4) {
		t.Fatalf("last line %v", last)
	}
}

func TestNewSetsLevel(t *testing.T) {
	var buf bytes.Buffer
	l := newWithWriter(&buf, "svc", "warn")
	l.Info("hidden")
	l.Warn("shown")
	if strings.Contains(buf.String(), "hidden") || !strings.Contains(buf.String(), `"service":"svc"`) {
		t.Fatalf("output %q", buf.String())
	}
}
