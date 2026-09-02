// Package progress emits time-throttled progress logs so a long backup or
// restore never looks hung. It is shared by both the qcow2 and cas paths.
//
// Reporting is time-based, not count-based: Tick may be called on every chunk or
// record, but it only logs once per interval (default 5s, override with
// CBT_PROGRESS_SECONDS). Extra fields are computed lazily, only when a line is
// actually emitted, so per-chunk calls stay cheap.
package progress

import (
	"log/slog"
	"math"
	"os"
	"strconv"
	"time"
)

// DefaultInterval between progress lines. Overridden by CBT_PROGRESS_SECONDS.
const DefaultInterval = 5 * time.Second

// Reporter throttles progress logging for one operation.
type Reporter struct {
	log      *slog.Logger
	label    string
	capacity int64
	interval time.Duration
	start    time.Time
	lastLog  time.Time
}

// New builds a reporter. capacity is the total byte size for percentage/ETA (0
// if unknown). A nil logger makes every method a no-op.
func New(log *slog.Logger, label string, capacity int64) *Reporter {
	now := time.Now()
	return &Reporter{
		log:      log,
		label:    label,
		capacity: capacity,
		interval: intervalFromEnv(),
		start:    now,
		lastLog:  now,
	}
}

// Tick reports that `done` bytes have been processed. It logs only if the
// interval has elapsed since the last line. extra, if non-nil, is called to
// append key/value pairs only when a line is emitted.
func (r *Reporter) Tick(done int64, extra func() []any) {
	if r == nil || r.log == nil {
		return
	}
	now := time.Now()
	if now.Sub(r.lastLog) < r.interval {
		return
	}
	r.lastLog = now
	r.emit("progress", now, done, extra)
}

// Done emits a final summary line regardless of the interval.
func (r *Reporter) Done(done int64, extra func() []any) {
	if r == nil || r.log == nil {
		return
	}
	r.emit("progress done", time.Now(), done, extra)
}

func (r *Reporter) emit(msg string, now time.Time, done int64, extra func() []any) {
	elapsed := now.Sub(r.start).Seconds()
	args := []any{"op", r.label, "bytes", done}
	if r.capacity > 0 {
		args = append(args, "capacity", r.capacity, "pct", round1(100*float64(done)/float64(r.capacity)))
	}
	if elapsed > 0 {
		args = append(args, "MBps", round1(float64(done)/1e6/elapsed), "elapsedSec", round1(elapsed))
		if r.capacity > done && done > 0 {
			etaSec := elapsed * float64(r.capacity-done) / float64(done)
			args = append(args, "etaSec", round1(etaSec))
		}
	}
	if extra != nil {
		args = append(args, extra()...)
	}
	r.log.Info(msg, args...)
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

func intervalFromEnv() time.Duration {
	if v := os.Getenv("CBT_PROGRESS_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return DefaultInterval
}
