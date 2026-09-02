package progress

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestTickThrottlesAndDoneAlwaysEmits(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	r := New(log, "job", 100)

	// Fresh reporter: not enough time has elapsed, so Tick must stay silent.
	r.interval = 1 << 62 // effectively never
	r.Tick(10, nil)
	if n := strings.Count(buf.String(), "op=job"); n != 0 {
		t.Fatalf("Tick should be throttled, got %d lines", n)
	}

	// Interval elapsed: Tick emits exactly one line.
	r.interval = 0
	r.Tick(50, nil)
	if n := strings.Count(buf.String(), "msg=progress"); n != 1 {
		t.Fatalf("want 1 progress line, got %d", n)
	}

	// Done always emits regardless of interval.
	r.interval = 1 << 62
	r.Done(100, func() []any { return []any{"extra", "yes"} })
	out := buf.String()
	if !strings.Contains(out, `msg="progress done"`) {
		t.Fatalf("Done should always emit; output:\n%s", out)
	}
	if !strings.Contains(out, "pct=100") || !strings.Contains(out, "extra=yes") {
		t.Fatalf("Done should include pct and lazy extra fields; output:\n%s", out)
	}
}

func TestNilLoggerIsNoOp(t *testing.T) {
	r := New(nil, "job", 100)
	r.Tick(10, func() []any { panic("extra must not be called for a nil logger") })
	r.Done(100, func() []any { panic("extra must not be called for a nil logger") })
}
