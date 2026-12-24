package engine

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/NSchatz/holdfast/internal/store"
)

// A PARKED film has failed max_failures times, or once with a verdict that is final under this
// configuration. Claim holds its row out from there on, also after the cause is put right, until
// somebody asks for it again. So it is said: once when it happens, for every kind of failure, and as
// one number on every pass.

// parked reports whether Claim refuses this file for its failures, and how many there are.
func (e *Engine) parked(ctx context.Context, path, key string) (fails int, held bool) {
	st, fails, exists, err := e.Store.Get(ctx, path, key)
	return fails, err == nil && exists && st == store.Failed && fails >= e.Cfg.MaxFailures
}

// sayParked says that the failure just recorded was the file's last attempt, naming each node attempt
// this process saw where a node's failures parked it.
func (e *Engine) sayParked(ctx context.Context, path, key string, o *store.Outcome) {
	fails, held := e.parked(ctx, path, key)
	if !held {
		return
	}
	e.nodeAttemptsMu.Lock()
	attempts := e.nodeAttempts[path]
	delete(e.nodeAttempts, path)
	e.nodeAttemptsMu.Unlock()

	why := "the retry bound parked this file"
	if o.FailureClass.Final() {
		why = "this verdict is final under this configuration, so the file is parked after one attempt"
	}
	args := []any{"file", path, "reason", o.Reason, "fail_count", fails, "max_failures", e.Cfg.MaxFailures, "next", e.takeUpAgain()}
	if len(attempts) > 0 {
		args = append(args, "node_attempts", strings.Join(attempts, " "))
	}
	e.Log.Warn(why+" (source untouched); it is held out until `holdfast requeue` offers it again", args...)
}

// takeUpAgain is what to do about a parked file. `requeue --failed` selects by max_failures, so it finds
// none where that is 0.
func (e *Engine) takeUpAgain() string {
	if e.Cfg.MaxFailures <= 0 {
		return "put the cause right, then `holdfast requeue <path>`"
	}
	return "put the cause right, then `holdfast requeue --failed`"
}

// parkedKey carries a pass's count of the parked files it met.
type parkedKey struct{}

// countingParked starts that count, and returns what reports it when the pass ends.
func (e *Engine) countingParked(ctx context.Context) (context.Context, func()) {
	met := new(atomic.Int64)
	return context.WithValue(ctx, parkedKey{}, met), func() {
		if n := met.Load(); n > 0 {
			e.Log.Info("this pass left parked files alone: each has failed max_failures times, or once for a reason that is "+
				"final under this configuration, and is not tried again by itself", "parked_files", n, "max_failures", e.Cfg.MaxFailures,
				"next", e.takeUpAgain())
		}
	}
}

// countParked counts a file whose claim was refused, where being parked is why.
func (e *Engine) countParked(ctx context.Context, path, key string) {
	if met, _ := ctx.Value(parkedKey{}).(*atomic.Int64); met != nil {
		if _, held := e.parked(ctx, path, key); held {
			met.Add(1)
		}
	}
}
