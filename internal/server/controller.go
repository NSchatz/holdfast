// Package server is TRANSCODE-7: a chi REST API + SSE live stream over the holdfast
// engine. It is a READ-AND-CONTROL surface on top of the
// config-as-code engine - the YAML file remains the source of truth, the SQLite
// store remains the source of job state, and NOTHING here ever touches a media file
// or weakens the data-safety invariant. The API can only: read the store, start a
// scan, and pause/resume the feeding of NEW files. An in-flight encode is never
// interrupted by anything in this package.
package server

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// holdAsk is how often a scan that a hold put off asks whether it may start: once a minute,
	// as the health sweep asks. A run window is stated in minutes and the load is a 1-minute
	// average, so a finer question would learn nothing sooner.
	holdAsk = time.Minute

	// scanSpacing is how long after the last scan started one that was put off may start by
	// itself. Every scan walks the library from its beginning, so without this a load that keeps
	// crossing max_load would start one a minute, and each could be cut short before it reached
	// a file it has not decided. At ten minutes the walk over 100,000 decided files (about ten
	// seconds, docs/scan-cost.md) is under 2% of the time. It counts from the START of the last
	// scan, so where that one ran an encode, which is usually longer, nothing more is waited for.
	scanSpacing = 10 * time.Minute
)

// Scanner runs one full library scan (in production, engine.RunOneshot). It must
// honour ctx cancellation (shutdown kills any in-flight ffmpeg, discarding its temp
// - the source stays intact). Injected so the controller is unit-testable without
// a real engine.
type Scanner func(ctx context.Context) error

// Controller owns the two pieces of runtime control the API exposes: a pause flag
// (does the engine feed NEW files?) and scan orchestration (is a scan running, and
// start one on demand). It is the single source of truth for both, safe for
// concurrent callers (HTTP handlers + the scan goroutine + the engine's Paused
// hook all touch it).
//
// Pause semantics are deliberately conservative: pausing stops NEW files from being
// fed to workers; a file already encoding finishes normally (the atomic swap is
// never interrupted - that is the invariant). So pause only ever DELAYS work.
//
// The same is true of every hold (the run window, the load cap, a stream, the pause): a scan
// that one refuses, or cuts short before it has reached every file, is PUT OFF. The controller
// remembers it, and StartPutOff starts it once the hold has ended, whatever the scan interval is.
type Controller struct {
	scan Scanner
	log  *slog.Logger

	// baseCtx bounds every scan to the server's lifetime - shutdown cancels it,
	// stopping an in-flight scan safely (ffmpeg killed via ctx, temp discarded).
	baseCtx context.Context

	mu       sync.Mutex
	paused   bool
	scanning bool
	// closed is set by Wait and never cleared: no scan is admitted after it.
	closed bool
	// putOffBy is the hold that refused a scan or cut one short, "" while no scan is put off. It
	// is one fact and not a queue: a scan looks at the whole library, so the next one that runs
	// to its end stands for every one put off before it.
	putOffBy string
	// notBefore is when a scan that was put off may start by itself at the earliest
	// (scanSpacing).
	notBefore time.Time

	// wg tracks the in-flight scan goroutine so a shutdown can join it before the
	// caller closes resources the scan uses (the store). Add is called only under mu with
	// closed unset, and Wait sets closed under mu first, so no Add can race wg.Wait.
	wg sync.WaitGroup

	// onChange is notified (best-effort, outside the lock) whenever paused/scanning
	// changes, so the SSE hub can broadcast a fresh snapshot. nil = no listener.
	onChange func()

	// gate, when set, is an extra admission check consulted by Rescan (host-fair
	// scheduling, TRANSCODE-8): it returns (false, reason) to refuse starting a scan
	// now (e.g. outside the run window). nil = always admitted. It may do I/O, so it
	// is called OUTSIDE the lock.
	gate func() (bool, string)

	// onScanStart/onScanEnd bracket each scan goroutine (TRANSCODE-8: notify's
	// per-scan summary). Non-blocking, best-effort. nil = no hook.
	onScanStart func()
	onScanEnd   func()
	// onScanHeld is called in place of onScanEnd for a scan that a hold cut short, with the hold.
	onScanHeld func(hold string)
	// onScanRefused is called for a scan that a hold refuses.
	onScanRefused func()
}

// NewController builds a Controller. baseCtx bounds all scans (cancel it on
// shutdown); scan is the work function (engine.RunOneshot in production).
func NewController(baseCtx context.Context, scan Scanner, log *slog.Logger) *Controller {
	if log == nil {
		log = slog.Default()
	}
	return &Controller{scan: scan, log: log, baseCtx: baseCtx}
}

// SetOnChange registers a callback fired after any paused/scanning change. Set it
// once, before serving. The callback must be non-blocking (the hub's is).
func (c *Controller) SetOnChange(fn func()) {
	c.mu.Lock()
	c.onChange = fn
	c.mu.Unlock()
}

// SetGate registers the host-fair admission check (TRANSCODE-8). Set it once, before
// serving. gate may do I/O; Rescan calls it outside the lock.
func (c *Controller) SetGate(gate func() (bool, string)) {
	c.mu.Lock()
	c.gate = gate
	c.mu.Unlock()
}

// SetScanHooks registers per-scan start/end callbacks (TRANSCODE-8). Set once,
// before serving. Both must be non-blocking.
func (c *Controller) SetScanHooks(onStart, onEnd func()) {
	c.mu.Lock()
	c.onScanStart, c.onScanEnd = onStart, onEnd
	c.mu.Unlock()
}

// SetScanHeldHook registers what is called in place of the end callback when a hold cut the
// scan short, so nothing reports the library as done. Set once, before serving. It must be
// non-blocking.
func (c *Controller) SetScanHeldHook(onHeld func(hold string)) {
	c.mu.Lock()
	c.onScanHeld = onHeld
	c.mu.Unlock()
}

// SetScanRefusedHook registers what is called when a hold refuses a scan, so that nothing got
// ready for that scan is used by the one that starts much later. Set once, before serving. It
// must be non-blocking.
func (c *Controller) SetScanRefusedHook(onRefused func()) {
	c.mu.Lock()
	c.onScanRefused = onRefused
	c.mu.Unlock()
}

// notify calls onChange without holding the lock (it must never be held while
// calling out, to avoid a re-entrant deadlock if the callback reads state).
func (c *Controller) notify() {
	c.mu.Lock()
	fn := c.onChange
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Paused reports whether new-file feeding is paused. This is the function wired
// into engine.Paused, so the engine consults the live flag between files.
func (c *Controller) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// Scanning reports whether a scan is currently running.
func (c *Controller) Scanning() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scanning
}

// Pause stops the engine from feeding new files. A no-op if already paused.
func (c *Controller) Pause() {
	c.mu.Lock()
	changed := !c.paused
	c.paused = true
	c.mu.Unlock()
	if changed {
		c.log.Info("paused (new-file feeding stopped; in-flight encodes finish safely)")
		c.notify()
	}
}

// Resume clears the pause flag and starts the scan that the pause, or another hold, put off.
// It does so at once: a person asked for it, so scanSpacing does not apply. With no scan put
// off it starts none. A no-op if already running.
func (c *Controller) Resume() {
	c.mu.Lock()
	changed := c.paused
	c.paused = false
	if changed {
		c.notBefore = time.Time{}
	}
	c.mu.Unlock()
	if changed {
		c.log.Info("resumed")
		c.notify()
		c.StartPutOff()
	}
}

// PutOffBy is the hold that refused a scan or cut one short, "" while no scan is put off.
func (c *Controller) PutOffBy() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.putOffBy
}

// CutShort is told that hold made the running scan leave files for a later one. That scan ends
// once its encodes in flight have.
func (c *Controller) CutShort(hold string) {
	c.mu.Lock()
	news := c.scanning && c.putOffLocked(hold)
	c.mu.Unlock()
	if news {
		c.log.Info("a hold stopped the library scan before it reached every file; a scan starts by itself "+
			"when the hold ends", "hold", hold)
	}
}

// putOffLocked remembers that hold put a scan off, and reports whether none was put off before.
// A shutdown is not a hold: once it has begun there is nothing to start later. c.mu is held.
func (c *Controller) putOffLocked(hold string) (news bool) {
	if c.closed || c.baseCtx.Err() != nil {
		return false
	}
	if hold == "" {
		hold = "a hold that has ended since"
	}
	news = c.putOffBy == ""
	c.putOffBy = hold
	return news
}

// refused is Rescan's answer where a hold refused the scan, which is put off by it. While a scan
// is running nothing is: that one looks at the whole library, and says so if it is cut short.
func (c *Controller) refused(hold string) (started bool, reason string) {
	c.mu.Lock()
	news := !c.scanning && c.putOffLocked(hold)
	onRefused := c.onScanRefused
	c.mu.Unlock()
	if onRefused != nil {
		onRefused()
	}
	if news {
		c.log.Info("a hold refused a library scan; it starts by itself when the hold ends", "hold", hold)
	}
	return false, hold
}

// StartPutOff starts the scan that a hold put off, if there is one, no scan is running and
// scanSpacing has passed. Where a hold still refuses it, it stays put off by that one. The scan
// loop calls this every holdAsk.
func (c *Controller) StartPutOff() {
	c.mu.Lock()
	due := c.putOffBy != "" && !c.scanning && !time.Now().Before(c.notBefore)
	c.mu.Unlock()
	if due {
		c.Rescan()
	}
}

// Rescan starts a library scan if one is not already running and we are not paused.
// It returns (started, reason): started=false with a human reason when refused
// ("paused", "already scanning", or "shutting down" once baseCtx is cancelled or Wait has
// been called, whichever caller asked). A scan that a hold refuses is put off: it starts by
// itself later (StartPutOff). The scan runs on its own goroutine bound to
// baseCtx; scanning flips false when it returns. Refusing to overlap scans is what
// keeps two scans from double-claiming - though the store's Claim is the actual
// mutual-exclusion guard, so an overlap would be safe regardless.
func (c *Controller) Rescan() (started bool, reason string) {
	// Host-fair admission check first (TRANSCODE-8) - it may do I/O, so it runs
	// outside the lock. Refusing here only DELAYS work; it never bypasses a gate.
	c.mu.Lock()
	gate := c.gate
	onStart, onEnd := c.onScanStart, c.onScanEnd
	c.mu.Unlock()
	if gate != nil {
		if ok, why := gate(); !ok {
			return c.refused(why)
		}
	}

	// Shutdown is judged in the same critical section that admits the scan, so one that
	// began while the gate was being asked still refuses.
	c.mu.Lock()
	switch {
	case c.closed || c.baseCtx.Err() != nil:
		c.mu.Unlock()
		return false, "shutting down"
	case c.paused:
		c.mu.Unlock()
		return c.refused("paused")
	case c.scanning:
		c.mu.Unlock()
		return false, "already scanning"
	}
	c.scanning = true
	ended := c.putOffBy
	c.putOffBy = "" // this scan stands for the one put off
	c.notBefore = time.Now().Add(scanSpacing)
	c.wg.Add(1)
	c.mu.Unlock()
	if ended != "" {
		c.log.Info("the hold has ended; starting the library scan it put off", "hold", ended)
	}
	c.notify() // scanning -> true

	go func() {
		defer c.wg.Done()
		if onStart != nil {
			onStart()
		}
		c.log.Info("scan started")
		if err := c.scan(c.baseCtx); err != nil && c.baseCtx.Err() == nil {
			// A cancelled baseCtx (shutdown) is expected and already handled by the
			// engine; only log an unexpected scan error.
			c.log.Warn("scan ended with error", "err", err)
		}
		c.mu.Lock()
		c.scanning = false
		hold, onHeld := c.putOffBy, c.onScanHeld
		c.mu.Unlock()
		if hold != "" && onHeld != nil {
			onHeld(hold)
		} else if onEnd != nil {
			onEnd()
		}
		if hold != "" {
			c.log.Info("scan ended, cut short by a hold", "hold", hold)
		} else {
			c.log.Info("scan finished")
		}
		c.notify() // scanning -> false
	}()
	return true, ""
}

// Wait closes the controller to new scans, for good, then blocks until any in-flight
// scan goroutine has returned: once it returns, no scan runs or ever will. Call it during
// shutdown - after baseCtx is cancelled (which stops the scan) and before closing
// the store - so a worker can't issue a store call after the handle is closed.
func (c *Controller) Wait() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.wg.Wait()
}
