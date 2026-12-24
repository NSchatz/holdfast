package server

// A scan that a hold refuses or cuts short is put off, not lost (controller.go). Every case here
// runs the daemon's own scan loop in a synctest bubble. The clock is the bubble's and moves only
// when every goroutine in it waits, so a night outside the run window takes no time and nothing
// depends on how fast the machine is.
//
// The scan is a stand-in for the engine's pass: a library of files that each take as long as the
// case says, a question about the holds before each one, and CutShort where the answer is one.
// That the engine asks and says so is internal/engine's cutshort_test.go, and that the daemon
// joins the two is cmd/holdfast's holds_test.go.

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The holds as schedule.Scheduler words them.
const (
	outsideWindow = "outside run window 03:00-06:00"
	overLoad      = "cpu load 0.93/core over cap 0.80"
	streaming     = "media is currently streaming (Tautulli)"
)

// during answers hold from a moment until another, both counted from the start of the case.
func during(from, until time.Duration, hold string) func(time.Duration) string {
	return func(at time.Duration) string {
		if at >= from && at < until {
			return hold
		}
		return ""
	}
}

// heldLibrary is a daemon's scan loop over a library that is `left` files from being done.
type heldLibrary struct {
	ctrl *Controller
	// holds are asked in order, as the scheduler asks its signals: the first one in force answers.
	holds []func(at time.Duration) string
	// walk is how long a scan takes to reach its first file, and each how long one file takes.
	walk, each time.Duration

	began time.Time
	stop  context.CancelFunc
	loop  chan struct{} // closed when StartScanLoop has returned

	mu     sync.Mutex
	left   int
	starts []time.Duration
	hooks  []string
	logs   bytes.Buffer
}

func (l *heldLibrary) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.logs.Write(p)
}

func (l *heldLibrary) at() time.Duration { return time.Since(l.began) }

func (l *heldLibrary) hold() string {
	for _, h := range l.holds {
		if why := h(l.at()); why != "" {
			return why
		}
	}
	return ""
}

// scan is one pass of the stand-in engine.
func (l *heldLibrary) scan(ctx context.Context) error {
	l.mu.Lock()
	l.starts = append(l.starts, l.at())
	left := l.left
	l.mu.Unlock()
	wait := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	if !wait(l.walk) {
		return ctx.Err()
	}
	for ; left > 0; left-- {
		hold := l.hold()
		if l.ctrl.Paused() {
			hold = "paused"
		}
		if hold != "" {
			l.ctrl.CutShort(hold)
			return nil
		}
		if !wait(l.each) {
			return ctx.Err()
		}
		l.mu.Lock()
		l.left--
		l.mu.Unlock()
	}
	return nil
}

// run starts the daemon's scan loop. It must be called inside a bubble.
func (l *heldLibrary) run(t *testing.T, interval time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	l.began, l.stop, l.loop = time.Now(), cancel, make(chan struct{})
	log := slog.New(slog.NewTextHandler(l, nil))
	l.ctrl = NewController(ctx, l.scan, log)
	l.ctrl.SetGate(func() (bool, string) { hold := l.hold(); return hold == "", hold })
	hook := func(what string) { l.mu.Lock(); l.hooks = append(l.hooks, what); l.mu.Unlock() }
	l.ctrl.SetScanHooks(func() { hook("started") }, func() { hook("finished") })
	l.ctrl.SetScanHeldHook(func(hold string) { hook("held: " + hold) })
	srv := &Server{ctrl: l.ctrl, log: log}
	go func() { defer close(l.loop); srv.StartScanLoop(ctx, int(interval/time.Second)) }()
	t.Cleanup(func() {
		cancel()
		<-l.loop
		l.ctrl.Wait()
	})
	synctest.Wait()
}

// until moves the bubble's clock to a moment counted from the start of the case.
func (l *heldLibrary) until(at time.Duration) {
	time.Sleep(at - l.at())
	synctest.Wait()
}

// want checks when each scan started and how many files are left.
func (l *heldLibrary) want(t *testing.T, left int, starts ...time.Duration) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.starts)+len(starts) > 0 && !reflect.DeepEqual(l.starts, starts) {
		t.Errorf("at %v scans had started at %v, want %v", l.at(), l.starts, starts)
	}
	if l.left != left {
		t.Errorf("at %v %d file(s) are left, want %d", l.at(), l.left, left)
	}
}

func (l *heldLibrary) wantPutOffBy(t *testing.T, hold string) {
	t.Helper()
	if got := l.ctrl.PutOffBy(); got != hold {
		t.Errorf("at %v the scan is put off by %q, want %q", l.at(), got, hold)
	}
}

func TestPutOff_AScanStartsByItselfWhenItsHoldEnds(t *testing.T) {
	const h, m = time.Hour, time.Minute
	for _, tc := range []struct {
		name   string
		holds  []func(time.Duration) string
		starts []time.Duration
		// by is what the summary says at a moment while the scan waits.
		by map[time.Duration]string
	}{
		{"the window opens after the start", []func(time.Duration) string{during(0, 3*h, outsideWindow)},
			[]time.Duration{3 * h}, map[time.Duration]string{1 * h: outsideWindow}},
		{"the window closes in the middle", []func(time.Duration) string{during(30*m, 21*h, outsideWindow)},
			[]time.Duration{0, 21 * h}, map[time.Duration]string{20 * h: outsideWindow}},
		{"the load falls", []func(time.Duration) string{during(10*m, 2*h, overLoad)},
			[]time.Duration{0, 2 * h}, map[time.Duration]string{1 * h: overLoad}},
		{"the stream ends", []func(time.Duration) string{during(10*m, 95*m, streaming)},
			[]time.Duration{0, 95 * m}, map[time.Duration]string{1 * h: streaming}},
		// The scan before it started long enough ago, so nothing is waited for beyond the hold.
		{"the load falls right after the encode it held", []func(time.Duration) string{during(10*m, 22*m, overLoad)},
			[]time.Duration{0, 22 * m}, map[time.Duration]string{21 * m: overLoad}},
		{"two holds overlap at the start", []func(time.Duration) string{during(0, 3*h, outsideWindow), during(2*h, 5*h, overLoad)},
			[]time.Duration{5 * h}, map[time.Duration]string{150 * m: outsideWindow, 4 * h: overLoad}},
		{"two holds overlap in the middle", []func(time.Duration) string{during(1*h, 5*h, outsideWindow), during(10*m, 2*h, overLoad)},
			[]time.Duration{0, 5 * h}, map[time.Duration]string{50 * m: overLoad, 90 * m: outsideWindow, 4 * h: outsideWindow}},
		{"a hold begins and ends during one file", []func(time.Duration) string{during(2*m, 18*m, overLoad)},
			[]time.Duration{0}, map[time.Duration]string{10 * m: "", 19 * m: ""}},
		{"a hold comes when the library is done", []func(time.Duration) string{during(2*h, 5*h, streaming)},
			[]time.Duration{0}, map[time.Duration]string{3 * h: "", 6 * h: ""}},
	} {
		// The interval of a day never comes round in the 23 hours looked at: with it, as with
		// none, only what was put off starts.
		for _, interval := range []time.Duration{0, 24 * h} {
			t.Run(tc.name+", interval "+interval.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := &heldLibrary{holds: tc.holds, left: 3, each: 20 * m}
					l.run(t, interval)
					for at := time.Duration(0); at <= 23*h; at += m {
						l.until(at)
						if by, ok := tc.by[at]; ok {
							l.wantPutOffBy(t, by)
						}
					}
					l.want(t, 0, tc.starts...)
					l.wantPutOffBy(t, "")
				})
			})
		}
	}
}

func TestPutOff_ResumeStartsWhatThePauseCutShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const h, m, s = time.Hour, time.Minute, time.Second
		l := &heldLibrary{left: 3, each: 20 * m}
		l.run(t, 0)
		l.until(5 * m)
		l.ctrl.Pause()
		l.until(2 * h)
		l.want(t, 2, 0)
		l.wantPutOffBy(t, "paused")
		// At once, and not when the loop next asks.
		l.until(2*h + 30*s)
		l.ctrl.Resume()
		synctest.Wait()
		l.want(t, 2, 0, 2*h+30*s)
		l.wantPutOffBy(t, "")

		// With the library done nothing is put off, so a resume starts nothing.
		l.until(10 * h)
		l.ctrl.Pause()
		l.until(11 * h)
		l.ctrl.Resume()
		l.until(23 * h)
		l.want(t, 0, 0, 2*h+30*s)
	})
}

func TestPutOff_APauseAndAnotherHoldBothHaveToEnd(t *testing.T) {
	const h = time.Hour
	for _, tc := range []struct {
		name                  string
		pause, resume, starts time.Duration
	}{
		{"resumed before the window opens", 1 * h, 2 * h, 3 * h},
		{"resumed after the window opened", 1 * h, 4 * h, 4 * h},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &heldLibrary{holds: []func(time.Duration) string{during(0, 3*h, outsideWindow)}, left: 1}
				l.run(t, 0)
				l.until(tc.pause)
				l.ctrl.Pause()
				l.until(tc.resume)
				l.want(t, 1)
				l.ctrl.Resume()
				l.until(23 * h)
				l.want(t, 0, tc.starts)
			})
		})
	}
}

// The encode in flight outlives the pause, so the scan it cut short is still running at the
// resume. What follows waits for that scan and for the loop's next question, and not for
// scanSpacing: a person asked.
func TestPutOff_ResumedWhileTheScanItCutShortStillRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const m = time.Minute
		var starts []time.Duration
		began := time.Now()
		var ctrl *Controller
		ctx, cancel := context.WithCancel(t.Context())
		ctrl = NewController(ctx, func(context.Context) error {
			starts = append(starts, time.Since(began))
			if len(starts) == 1 {
				time.Sleep(2 * m)
				ctrl.CutShort("paused") // the feed stops; an encode runs on
				time.Sleep(150 * time.Second)
			}
			return nil
		}, discard())
		srv := &Server{ctrl: ctrl, log: discard()}
		loop := make(chan struct{})
		go func() { defer close(loop); srv.StartScanLoop(ctx, 0) }()
		time.Sleep(1 * m)
		ctrl.Pause()
		time.Sleep(2 * m)
		ctrl.Resume()
		time.Sleep(20 * m)
		cancel()
		<-loop
		ctrl.Wait()
		if want := []time.Duration{0, 5 * m}; !reflect.DeepEqual(starts, want) {
			t.Errorf("scans started at %v, want %v", starts, want)
		}
	})
}

// A load that is over the cap whenever a scan reaches its first file, and under it whenever the
// loop asks. Every scan is walked for nothing, so they must not follow one another at the pace
// of the question.
func TestPutOff_AHoldThatFlapsDoesNotStartScanAfterScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const h, m, s = time.Hour, time.Minute, time.Second
		flaps := func(at time.Duration) string {
			if at < 3*h && at%m >= 10*s {
				return overLoad
			}
			return ""
		}
		l := &heldLibrary{holds: []func(time.Duration) string{flaps}, left: 2, walk: 20 * s, each: 5 * m}
		l.run(t, 0)
		l.until(3*h - s)
		var want []time.Duration
		for at := time.Duration(0); at < 3*h; at += scanSpacing {
			want = append(want, at)
		}
		l.want(t, 2, want...)
		// It settles: the next scan gets through, and it is the last.
		l.until(23 * h)
		l.want(t, 0, append(want, 3*h)...)
	})
}

// However many scans a hold refused, one is owed; and an interval goes on as it always did.
func TestPutOff_OneScanStandsForAllThatWereRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const h, m = time.Hour, time.Minute
		l := &heldLibrary{holds: []func(time.Duration) string{during(0, 5*h+30*m, outsideWindow)}, left: 2, each: m}
		l.run(t, h)
		l.until(8*h + 30*m)
		l.want(t, 0, 5*h+30*m, 6*h, 7*h, 8*h)
		l.mu.Lock()
		defer l.mu.Unlock()
		if n := strings.Count(l.logs.String(), "refused a library scan"); n != 1 {
			t.Errorf("the refusal was logged %d times, want once:\n%s", n, l.logs.String())
		}
	})
}

// A tick that a hold refuses while a scan is running owes nothing: that scan looks at the whole
// library, and it is the one to say so if the hold cuts it short.
func TestPutOff_ARefusalDuringAScanOwesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const h, m = time.Hour, time.Minute
		l := &heldLibrary{holds: []func(time.Duration) string{during(30*m, 105*m, overLoad)}, left: 1, each: 90 * m}
		l.run(t, h)
		l.until(110 * m)
		l.want(t, 0, 0)
		l.wantPutOffBy(t, "")
	})
}

func TestPutOff_AShutdownIsNoHold(t *testing.T) {
	const h, m = time.Hour, time.Minute
	t.Run("while a scan is put off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := &heldLibrary{holds: []func(time.Duration) string{during(0, 3*h, outsideWindow)}, left: 3}
			l.run(t, 0)
			l.until(1 * h)
			l.ctrl.Pause()
			l.stop()
			synctest.Wait()
			select {
			case <-l.loop:
			default:
				t.Error("the scan loop outlived the shutdown")
			}
			l.ctrl.Wait()
			l.until(4 * h)
			l.ctrl.Resume()
			l.ctrl.StartPutOff()
			l.until(23 * h)
			l.want(t, 3)
		})
	})
	t.Run("while a scan runs", func(t *testing.T) {
		var logs bytes.Buffer
		var ctrl *Controller
		ctx, cancel := context.WithCancel(context.Background())
		ctrl = NewController(ctx, func(ctx context.Context) error {
			cancel()
			ctrl.CutShort(overLoad) // the hold that the engine meets on its way out
			return ctx.Err()
		}, slog.New(slog.NewTextHandler(&logs, nil)))
		hold := ""
		ctrl.SetGate(func() (bool, string) { return hold == "", hold })
		if started, reason := ctrl.Rescan(); !started {
			t.Fatalf("the scan was refused: %s", reason)
		}
		ctrl.Wait()
		hold = overLoad
		ctrl.Rescan() // and the one that a request meets
		if by := ctrl.PutOffBy(); by != "" || strings.Contains(logs.String(), "starts by itself") {
			t.Errorf("after the shutdown a scan is put off by %q, and the log promises one:\n%s", by, logs.String())
		}
	})
}

// What is told of a scan that a hold cut short: the hold, that the work waits and that it goes on
// by itself, and never that the library is done.
func TestPutOff_WhatIsSaidOfAScanCutShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const h, m = time.Hour, time.Minute
		l := &heldLibrary{holds: []func(time.Duration) string{during(10*m, 2*h, overLoad)}, left: 3, each: 20 * m}
		l.run(t, 0)
		l.until(1 * h)
		l.mu.Lock()
		first := l.logs.String()
		l.mu.Unlock()
		for _, want := range []string{"starts by itself when the hold ends", overLoad} {
			if !strings.Contains(first, want) {
				t.Errorf("the log of the scan that was cut short does not say %q:\n%s", want, first)
			}
		}
		if strings.Contains(first, "scan finished") {
			t.Errorf("the log calls a scan finished that a hold cut short:\n%s", first)
		}
		l.until(23 * h)
		l.mu.Lock()
		defer l.mu.Unlock()
		if want := []string{"started", "held: " + overLoad, "started", "finished"}; !reflect.DeepEqual(l.hooks, want) {
			t.Errorf("the scan hooks were called %q, want %q", l.hooks, want)
		}
		if n := strings.Count(l.logs.String(), "scan finished"); n != 1 {
			t.Errorf("%d scans were logged as finished, want 1:\n%s", n, l.logs.String())
		}
	})
}

// Whichever hold refuses a scan, the daemon is told, so that it drops what it had got ready for
// that scan: the pause as well as the gate, and no other refusal.
func TestPutOff_EveryHoldThatRefusesAScanIsToldToTheHook(t *testing.T) {
	refused, hold, running := 0, outsideWindow, make(chan struct{})
	ctrl := NewController(t.Context(), func(context.Context) error { <-running; return nil }, discard())
	ctrl.SetGate(func() (bool, string) { return hold == "", hold })
	ctrl.SetScanRefusedHook(func() { refused++ })
	want := func(when string, n int) {
		t.Helper()
		if refused != n {
			t.Errorf("%s: the hook has been called %d time(s), want %d", when, refused, n)
		}
	}
	ctrl.Rescan()
	want("outside the window", 1)
	hold = ""
	ctrl.Pause()
	ctrl.Rescan()
	want("paused, inside the window", 2)
	ctrl.Resume()
	if started, reason := ctrl.Rescan(); started || reason != "already scanning" {
		t.Fatalf("the resume started no scan: another was answered %v %q", started, reason)
	}
	close(running)
	ctrl.Wait()
	ctrl.Rescan()
	want("already scanning, then shutting down", 2)
}

// The operator's own request is refused as it always was, and it is remembered.
func TestPutOff_TheSummaryNamesTheHold(t *testing.T) {
	h := newHarness(t, "secret")
	hold := outsideWindow
	h.ctrl.SetGate(func() (bool, string) { return hold == "", hold })
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	summary := func() map[string]any {
		var got map[string]any
		getJSON(t, ts.URL+"/api/summary", &got)
		return got
	}

	if v, there := summary()["scan_put_off_by"]; !there || v != nil {
		t.Fatalf("scan_put_off_by = %v (there: %v) before anything was refused, want null", v, there)
	}
	if code, body := post(t, ts.URL+"/api/rescan", "secret"); code != http.StatusConflict ||
		!strings.Contains(body, outsideWindow) {
		t.Fatalf("POST /api/rescan outside the window = %d %s, want 409 with the hold", code, body)
	}
	if v := summary()["scan_put_off_by"]; v != outsideWindow {
		t.Fatalf("scan_put_off_by = %v, want %q", v, outsideWindow)
	}
	hold = ""
	h.ctrl.StartPutOff()
	<-h.scanStarted
	if got := summary(); got["scan_put_off_by"] != nil || got["scanning"] != true {
		t.Errorf("with the scan running scan_put_off_by = %v, scanning = %v, want null and true",
			got["scan_put_off_by"], got["scanning"])
	}
	h.scanRelease <- struct{}{}
	h.ctrl.Wait()
}
