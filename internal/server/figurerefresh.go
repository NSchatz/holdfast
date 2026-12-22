package server

import (
	"context"
	"runtime/debug"
	"sync"
	"time"
)

// When a whole-ledger figure is read again, and who waits for it
// (docs/design/ledger-totals.md#refresh). ledgerfigures.go and summary_roots.go say what is
// read; this file is the only place that decides when.

// ledgerFigureMaxAge is the oldest a figure may be and still be answered while a refresh
// runs behind it. At or past it the reader waits for that refresh.
//
// It is two intervals. The figures come due at one, so a client that keeps asking has a
// whole further interval to ask again in and never waits; one that stopped asking for
// longer than that waits once and is answered with figures read for it.
const ledgerFigureMaxAge = 2 * ledgerFigureInterval

// figureSchedule is when one cached figure set was last read, and the read in flight. It
// is guarded by figureRefresher.mu, as the values it schedules are.
type figureSchedule struct {
	// attemptedAt is when the last refresh STARTED. The interval is measured from the
	// attempt and not from the last clean read, so a ledger that cannot be read is retried
	// once per interval and not once per request.
	attemptedAt time.Time
	// finished says some refresh has ended, cleanly or not. Until one has there is nothing
	// to answer with, not even that a figure is unavailable.
	finished bool
	// inflight is closed when the running refresh has ended; nil while none runs.
	inflight chan struct{}
}

// figureSet is one cached set as the refresher sees it.
type figureSet struct {
	schedule *figureSchedule
	// oldest is when the oldest value being served was read; false while any figure of the
	// set has no value to serve. Called with figureRefresher.mu held.
	oldest func() (time.Time, bool)
	// read issues the set's store reads and returns what folds them into the cache. The
	// reads run with no lock held; the fold runs with figureRefresher.mu held and reports
	// whether any figure was read cleanly.
	read func(ctx context.Context) (fold func(at time.Time) bool)
}

// figureRefresher runs every refresh of a whole-ledger figure set.
type figureRefresher struct {
	// base is the server's lifetime. Every refresh is bound to it and never to the request
	// that found the figures expired: what is read is kept for every later caller, so one
	// client hanging up must not fail it.
	base context.Context

	// reading is held by the one refresh reading the ledger, so the two sets never read at
	// the same time either.
	reading sync.Mutex

	// mu guards the schedules, the cached values and closed. It is never held across a
	// store read.
	mu sync.Mutex
	// closed is set by wait and never cleared: no refresh is admitted after it.
	closed bool
	// wg tracks the refreshes. Add is called only under mu with closed unset, and wait
	// sets closed under mu first, so no Add can race wg.Wait.
	wg sync.WaitGroup

	// landed carries "a refresh nobody waited for has replaced some figures" to Hub.Run,
	// which sends the subscribers a frame carrying them.
	landed chan struct{}
}

// refreshFigures brings one figure set up to date as far as this reader needs, and returns
// when the cache may be read.
//
//   - Nothing has ever been read: it waits for a refresh, whatever mayRefresh says.
//   - mayRefresh is false (a progress tick): it starts nothing and waits for nothing.
//   - The interval has passed: it starts a refresh, unless one is running.
//   - Some figure is ledgerFigureMaxAge old, or has no value: it waits for the refresh that
//     is running, if one is. Otherwise it returns at once and the cache is served as it is.
//
// A failed refresh has spent its interval, so nobody waits again until the next is due.
func (h *Hub) refreshFigures(set figureSet, mayRefresh bool) {
	r, s := &h.refresher, set.schedule
	now := h.now()

	r.mu.Lock()
	cold := !s.finished
	if !cold && !mayRefresh {
		r.mu.Unlock()
		return
	}
	at, served := set.oldest()
	wait := cold || !served || now.Sub(at) >= ledgerFigureMaxAge
	due := cold || now.Sub(s.attemptedAt) >= ledgerFigureInterval
	// Shutdown is judged in the same critical section that admits the refresh.
	if due && s.inflight == nil && !r.closed && r.base.Err() == nil {
		s.attemptedAt = now
		s.inflight = make(chan struct{})
		r.wg.Add(1)
		go h.runRefresh(set, now, !wait)
	}
	running := s.inflight
	r.mu.Unlock()

	if wait && running != nil {
		<-running
	}
}

// runRefresh is one refresh, on its own goroutine. at is when it was admitted, which is
// never later than its reads: a published age may overstate a value's age by the time spent
// waiting for the other set, and never understates it.
func (h *Hub) runRefresh(set figureSet, at time.Time, background bool) {
	r, s := &h.refresher, set.schedule
	defer r.wg.Done()

	var fold func(time.Time) bool
	defer func() {
		// Off a request there is no router to recover a panic, and a reporting read must
		// not take the daemon and its encodes with it.
		if p := recover(); p != nil {
			h.log.Error("a whole-ledger figure refresh panicked; the figures it would have replaced are kept",
				"panic", p, "stack", string(debug.Stack()))
		}
		r.mu.Lock()
		// Reads cut off by the shutdown say nothing about the ledger: they are neither
		// kept nor logged as failures.
		moved := fold != nil && r.base.Err() == nil && fold(at)
		s.finished = true
		close(s.inflight)
		s.inflight = nil
		r.mu.Unlock()
		if moved && background {
			select {
			case r.landed <- struct{}{}:
			default: // a frame is already owed, and it will carry these figures too
			}
		}
	}()

	r.reading.Lock()
	defer r.reading.Unlock()
	if r.base.Err() == nil {
		fold = set.read(r.base)
	}
}

// wait closes the refresher, for good, then blocks until the refresh in flight has
// returned: once it returns, no refresh runs or ever will. A reader after it is served what
// the cache holds.
func (r *figureRefresher) wait() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.wg.Wait()
}
