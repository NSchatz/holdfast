package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

// When the whole-ledger figures are read again, and who waits for it (figurerefresh.go).
//
// The clock is the test's and every read of the ledger can be held open, so each rule is
// graded on what a reader was answered with and never on how long it took. A reader that
// waits where it must not would hang on a held read; within turns that into a failure.

// gatedStore is the counting double with whole-ledger reads a test can hold open, and a
// queue total it can change. It records the most of those reads that ever ran at once.
type gatedStore struct {
	*countingStore
	rows atomic.Int64 // the queue total
	fail atomic.Bool
	boom atomic.Bool // Aggregates panics

	held    atomic.Bool
	deaf    atomic.Bool   // a held read ignores its context, as a query past its last check does
	entered chan string   // one entry per held read
	release chan struct{} // one receive lets one held read go

	running, peak, ended atomic.Int64
	rootReads            atomic.Int64
}

func (g *gatedStore) read(ctx context.Context, name string) error {
	n := g.running.Add(1)
	defer g.running.Add(-1)
	for {
		p := g.peak.Load()
		if n <= p || g.peak.CompareAndSwap(p, n) {
			break
		}
	}
	defer g.ended.Add(1)
	if g.held.Load() {
		g.entered <- name
		done := ctx.Done()
		if g.deaf.Load() {
			done = nil
		}
		select {
		case <-g.release:
		case <-done:
			return ctx.Err()
		}
	}
	if g.fail.Load() {
		return errors.New("simulated: the ledger could not be read")
	}
	return nil
}

func (g *gatedStore) Aggregates(ctx context.Context) store.Aggregates {
	err := g.read(ctx, "aggregates")
	if g.boom.Load() {
		panic("simulated: a bug in an aggregate")
	}
	a := g.countingStore.Aggregates(ctx)
	if err != nil {
		a.Outcomes.Err, a.SkipsByGuard.Err, a.SizeRatio.Err = err, err, err
		a.EncodeMs.Err, a.VmafMean.Err, a.VmafMin.Err = err, err, err
	}
	return a
}

func (g *gatedStore) CountRows(ctx context.Context, in []store.Status) store.RowTotal {
	t := g.countingStore.CountRows(ctx, in)
	t.Count = g.rows.Load()
	if g.fail.Load() {
		t.Err = errors.New("simulated: the ledger could not be read")
	}
	return t
}

func (g *gatedStore) RootTotals(ctx context.Context) ([]store.RootTotal, error) {
	g.rootReads.Add(1)
	if err := g.read(ctx, "roots"); err != nil {
		return nil, err
	}
	return []store.RootTotal{{LibraryRoot: "/lib", CandidateFiles: g.rows.Load()}}, nil
}

// refreshFixture is a real server and hub over the gated store, on the test's clock.
type refreshFixture struct {
	srv      *Server
	hub      *Hub
	store    *gatedStore
	clock    *testClock
	logs     *warnLog
	shutdown context.CancelFunc
}

func newRefreshFixture(t *testing.T) *refreshFixture {
	t.Helper()
	f := &refreshFixture{
		store: &gatedStore{countingStore: &countingStore{}, entered: make(chan string, 64), release: make(chan struct{}, 64)},
		clock: &testClock{at: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		logs:  &warnLog{},
	}
	f.store.rows.Store(1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.shutdown = cancel
	log := slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctrl := NewController(ctx, func(context.Context) error { return nil }, discard())
	f.hub = NewHub(f.store, ctrl, log)
	f.hub.now = f.clock.now
	f.srv = New(ctx, config.Config{LibraryRoots: []string{"/lib"}}, secret.Value{}, secret.Value{},
		f.store, ctrl, f.hub, nil, log)
	return f
}

// queue is the queue total a reader is answered with now, and its age.
func (f *refreshFixture) queue(t *testing.T) (count, age int64) {
	t.Helper()
	r := within(t, "a read of the figures", func() figureReading[store.RowTotal] { return f.hub.ledgerFigures(true).QueueTotal })
	if !r.served {
		t.Fatal("the queue total is served as unavailable")
	}
	return r.value.Count, r.ageSec
}

func (f *refreshFixture) wantQueue(t *testing.T, when string, count, age int64) {
	t.Helper()
	if c, a := f.queue(t); c != count || a != age {
		t.Errorf("%s: the queue total is %d, %d s old; want %d, %d s old", when, c, a, count, age)
	}
}

func (f *refreshFixture) wantReads(t *testing.T, when string, want int) {
	t.Helper()
	if got, _ := f.store.counts(); got != want {
		t.Errorf("%s: the figures have been read %d times, want %d", when, got, want)
	}
}

// within runs a call that must not wait for a held read, or whose wait the test has ended.
// The bound only turns a hang into a failure; nothing is graded on time.
func within[T any](t *testing.T, what string, call func() T) T {
	t.Helper()
	out := make(chan T, 1)
	go func() { out <- call() }()
	select {
	case v := <-out:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not return", what)
		panic("unreachable")
	}
}

// settle waits until no refresh is running.
func settle(t *testing.T, h *Hub) {
	t.Helper()
	for _, s := range []*figureSchedule{&h.figures.schedule, &h.rootFigures.schedule} {
		h.refresher.mu.Lock()
		running := s.inflight
		h.refresher.mu.Unlock()
		if running != nil {
			within(t, "the refresh", func() bool { <-running; return true })
		}
	}
}

// The first read ever waits for its figures: there is nothing to answer with before it.
// Expired figures are then answered at once with their true age, one refresh runs behind
// them, and the next reader gets what it read.
func TestFigureRefresh_ExpiredFiguresAreServedWhileOneRefreshRuns(t *testing.T) {
	f := newRefreshFixture(t)
	f.wantQueue(t, "the first read ever", 1, 0)

	f.store.rows.Store(2)
	f.clock.advance(ledgerFigureInterval - time.Second)
	f.wantQueue(t, "inside the interval", 1, 29)
	f.wantReads(t, "inside the interval", 1)

	f.store.held.Store(true)
	f.clock.advance(time.Second)
	f.wantQueue(t, "at the interval, its refresh held", 1, 30)
	<-f.store.entered
	f.clock.advance(5 * time.Second)
	f.wantQueue(t, "while the refresh runs", 1, 35)

	f.store.release <- struct{}{}
	settle(t, f.hub)
	// Five seconds passed while it read, and the age says so.
	f.wantQueue(t, "after the refresh", 2, 5)
	f.wantReads(t, "after the refresh", 2)
}

// However many readers arrive while a refresh runs, of either figure set, none waits and
// none starts another; and the two sets never read the ledger at the same time.
func TestFigureRefresh_ConcurrentReadersShareOneRefresh(t *testing.T) {
	f := newRefreshFixture(t)
	f.queue(t)
	f.hub.rootLedger()

	f.store.held.Store(true)
	f.store.rows.Store(2)
	f.clock.advance(ledgerFigureInterval)

	within(t, "32 readers during a refresh", func() bool {
		var wg sync.WaitGroup
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if r := f.hub.ledgerFigures(true).QueueTotal; r.value.Count != 1 || r.ageSec != 30 {
					t.Errorf("a reader got queue total %d, %d s old; want 1, 30 s old", r.value.Count, r.ageSec)
				}
				if r := f.hub.rootLedger(); r.value[0].CandidateFiles != 1 || r.ageSec != 30 {
					t.Errorf("a reader got candidate files %d, %d s old; want 1, 30 s old", r.value[0].CandidateFiles, r.ageSec)
				}
			}()
		}
		wg.Wait()
		return true
	})
	f.store.release <- struct{}{}
	f.store.release <- struct{}{}
	settle(t, f.hub)

	f.wantReads(t, "after 32 concurrent readers", 2)
	if n := f.store.rootReads.Load(); n != 2 {
		t.Errorf("the per-root figures have been read %d times, want 2", n)
	}
	if p := f.store.peak.Load(); p != 1 {
		t.Errorf("%d whole-ledger refreshes ran at once, want 1", p)
	}
}

// Time alone reads nothing, and a refresh that outlives its interval is not joined by a
// second one.
func TestFigureRefresh_NobodyAskingReadsNothingAndASlowRefreshIsNotDoubled(t *testing.T) {
	f := newRefreshFixture(t)
	f.queue(t)
	f.clock.advance(time.Hour)
	settle(t, f.hub)
	f.wantReads(t, "an hour with no reader", 1)
	f.queue(t)
	f.wantReads(t, "the reader after it", 2)

	f.store.held.Store(true)
	f.clock.advance(ledgerFigureInterval)
	f.queue(t)
	<-f.store.entered
	f.clock.advance(ledgerFigureInterval - time.Second)
	f.queue(t) // 59 s old: still answered at once
	f.store.release <- struct{}{}
	settle(t, f.hub)
	f.wantReads(t, "a refresh of 29 s", 3)
}

// At the maximum age the read waits: the reader is answered with figures read for it, one
// read serves everybody waiting, and it joins a refresh already running.
func TestFigureRefresh_AtTheMaximumAgeTheReaderWaits(t *testing.T) {
	t.Run("one second below it is served as it is", func(t *testing.T) {
		f := newRefreshFixture(t)
		f.queue(t)
		f.store.held.Store(true)
		f.clock.advance(ledgerFigureMaxAge - time.Second)
		f.wantQueue(t, "below the maximum", 1, 59)
		<-f.store.entered
		f.store.release <- struct{}{}
	})
	for _, away := range []time.Duration{ledgerFigureMaxAge, time.Hour} {
		t.Run("away for "+away.String(), func(t *testing.T) {
			f := newRefreshFixture(t)
			f.queue(t)
			f.store.held.Store(true)
			f.store.rows.Store(2)
			f.clock.advance(away)
			got := make(chan figureReading[store.RowTotal], 8)
			for range cap(got) {
				go func() { got <- f.hub.ledgerFigures(true).QueueTotal }()
			}
			<-f.store.entered
			f.store.release <- struct{}{}
			for range cap(got) {
				if r := within(t, "a waiting reader", func() figureReading[store.RowTotal] { return <-got }); r.value.Count != 2 || r.ageSec != 0 {
					t.Errorf("a reader was answered with %d, %d s old; want the fresh 2", r.value.Count, r.ageSec)
				}
			}
			f.wantReads(t, "8 readers at the maximum age", 2)
		})
	}
	t.Run("joining a refresh already running", func(t *testing.T) {
		f := newRefreshFixture(t)
		f.queue(t)
		f.store.held.Store(true)
		f.store.rows.Store(2)
		f.clock.advance(ledgerFigureInterval)
		f.queue(t)
		<-f.store.entered
		f.clock.advance(ledgerFigureInterval)
		got := make(chan figureReading[store.RowTotal], 1)
		go func() { got <- f.hub.ledgerFigures(true).QueueTotal }()
		f.store.release <- struct{}{}
		// Read at 30 s and answered at 60 s: the new value, and never as current.
		if r := within(t, "the joining reader", func() figureReading[store.RowTotal] { return <-got }); r.value.Count != 2 || r.ageSec != 30 {
			t.Errorf("the joining reader was answered with %d, %d s old; want 2, 30 s old", r.value.Count, r.ageSec)
		}
		f.wantReads(t, "a joined refresh", 2)
	})
}

// A failed refresh keeps the figures and their real age, says so once, and is not tried
// again until the interval has passed - below the maximum age and past it.
func TestFigureRefresh_AFailedRefreshKeepsTheFiguresAndSpendsItsInterval(t *testing.T) {
	f := newRefreshFixture(t)
	f.queue(t)
	f.store.fail.Store(true)
	f.store.rows.Store(2)

	f.clock.advance(ledgerFigureInterval)
	f.queue(t)
	settle(t, f.hub)
	perRefresh := len(f.logs.warns(t))
	if perRefresh != 8 {
		t.Errorf("a refresh whose 8 figures all failed logged %d warn records, want one each", perRefresh)
	}
	for range 5 {
		f.wantQueue(t, "after the failure", 1, 30)
	}
	f.wantReads(t, "inside the failed interval", 2)

	// Past the maximum the read waits for its own attempt, then the interval holds again.
	f.clock.advance(ledgerFigureInterval)
	for range 5 {
		f.wantQueue(t, "past the maximum age", 1, 60)
	}
	f.clock.advance(ledgerFigureInterval - time.Second)
	f.wantQueue(t, "past the maximum age, inside the interval", 1, 89)
	f.wantReads(t, "past the maximum age", 3)

	f.store.fail.Store(false)
	f.clock.advance(time.Second)
	f.wantQueue(t, "once the ledger reads again", 2, 0)
	if n := len(f.logs.warns(t)); n != 2*perRefresh {
		t.Errorf("two failed refreshes logged %d warn records, want %d", n, 2*perRefresh)
	}
}

// A panic in a refresh is off any request, where no router recovers it: it is logged, the
// figures stay, and the next interval refreshes.
func TestFigureRefresh_APanicIsLoggedAndTheFiguresStay(t *testing.T) {
	f := newRefreshFixture(t)
	f.queue(t)
	f.store.boom.Store(true)
	f.store.rows.Store(2)
	f.clock.advance(ledgerFigureInterval)
	f.queue(t)
	settle(t, f.hub)
	f.wantQueue(t, "after the panic", 1, 30)

	f.store.boom.Store(false)
	f.clock.advance(ledgerFigureInterval)
	f.wantQueue(t, "the next interval", 2, 0)
}

// A request that hangs up while its read runs does not fail that read for everybody else.
func TestFigureRefresh_ARequestThatHangsUpDoesNotEndTheRefresh(t *testing.T) {
	f := newRefreshFixture(t)
	f.store.held.Store(true)
	ctx, hangUp := context.WithCancel(context.Background())
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		req := httptest.NewRequest(http.MethodGet, "/api/queue", nil).WithContext(ctx)
		f.srv.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-f.store.entered
	hangUp()
	f.store.release <- struct{}{}
	within(t, "the abandoned request", func() bool { <-answered; return true })
	f.store.held.Store(false)
	f.wantQueue(t, "after the hang-up", 1, 0)
	f.wantReads(t, "after the hang-up", 1)
}

// Shutdown cancels a running refresh, and Wait does not return while its store read is still
// out: the caller closes the store next. What a cut-off read returned is neither kept nor
// logged as a failure of the ledger.
func TestFigureRefresh_ShutdownCancelsAndJoinsTheRefresh(t *testing.T) {
	for _, deaf := range []bool{false, true} {
		f := newRefreshFixture(t)
		f.queue(t)
		f.store.deaf.Store(deaf)
		f.store.held.Store(true)
		f.store.rows.Store(2)
		f.clock.advance(ledgerFigureInterval)
		f.queue(t)
		<-f.store.entered
		before := f.store.ended.Load()

		f.shutdown()
		waited := make(chan int64, 1)
		go func() { f.srv.Wait(); waited <- f.store.ended.Load() }()
		if deaf {
			// The read has not seen the cancellation; Wait can only return once it ends.
			f.store.release <- struct{}{}
		}
		ended := within(t, "Wait", func() int64 { return <-waited })
		if ended != before+1 {
			t.Errorf("deaf=%v: Wait returned with the refresh still reading the store", deaf)
		}
		f.wantQueue(t, "after the shutdown", 1, 30)
		if w := f.logs.warns(t); len(w) != 0 {
			t.Errorf("deaf=%v: a refresh cut off by the shutdown was logged as a failure: %v", deaf, w)
		}
	}
}

// No refresh starts once shutdown has begun, whichever half of it came first, and a reader
// past the maximum age is answered rather than left waiting for one.
func TestFigureRefresh_NoneStartsOnceShutdownHasBegun(t *testing.T) {
	for name, begin := range map[string]func(*refreshFixture){
		"the context is cancelled": func(f *refreshFixture) { f.shutdown() },
		"Wait has been called":     func(f *refreshFixture) { f.srv.Wait() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefreshFixture(t)
			f.queue(t)
			begin(f)
			f.clock.advance(ledgerFigureInterval)
			f.wantQueue(t, "expired", 1, 30)
			f.clock.advance(time.Hour)
			f.wantQueue(t, "past the maximum age", 1, 3630)
			if r := within(t, "a first read", f.hub.rootLedger); r.served {
				t.Error("figures never read are served as read")
			}
			f.srv.Wait()
			f.wantReads(t, "after shutdown began", 1)
			if n := f.store.rootReads.Load(); n != 0 {
				t.Errorf("%d per-root reads after shutdown began, want 0", n)
			}
		})
	}
}

// A stream is sent the figures a refresh behind one of its frames read, with no further
// engine event, and that frame starts no refresh of its own: a quiet engine with a
// subscriber does not poll the ledger.
func TestFigureRefresh_ASubscriberIsSentTheRefreshedFigures(t *testing.T) {
	f := newRefreshFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.hub.Run(ctx)
	sub, unsub := f.hub.Subscribe(ctx)
	defer unsub()
	frameFrom(t, sub, "the first frame")

	f.store.held.Store(true)
	f.store.rows.Store(2)
	f.clock.advance(ledgerFigureInterval)
	f.hub.Observe(engine.Event{Path: "/lib/done.mkv", Status: store.Done})
	was := frameFrom(t, sub, "the frame the transition published").QueueTotal
	want(t, "count in the transition's frame", was.Count, i64p(1))
	want(t, "age in the transition's frame", was.AgeSeconds, i64p(30))

	<-f.store.entered
	// The refresh takes longer than an interval: its own frame finds the figures due again.
	f.clock.advance(ledgerFigureInterval + time.Second)
	f.store.release <- struct{}{}
	now := frameFrom(t, sub, "the frame the refresh published").QueueTotal
	want(t, "count in the refresh's frame", now.Count, i64p(2))
	want(t, "age in the refresh's frame", now.AgeSeconds, i64p(31))
	f.wantReads(t, "after the refresh's frame", 2)
}
