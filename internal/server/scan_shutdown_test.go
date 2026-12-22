package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/store"
)

// The interleaving that let a scan outlive the shutdown join: Rescan is past its first
// look at the controller, inside the admission gate, when the shutdown begins and Wait
// returns. The gate is the seam that holds it there, so no timing is involved.
func TestController_RescanInFlightAcrossWaitIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{"base context cancelled", true},
		// Wait alone has to close the door: this case passes only on the closed state.
		{"Wait alone", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var scans atomic.Int32
			ctrl := NewController(ctx, func(context.Context) error { scans.Add(1); return nil }, discard())
			inGate, openGate := make(chan struct{}), make(chan struct{})
			ctrl.SetGate(func() (bool, string) {
				close(inGate)
				<-openGate
				return true, ""
			})

			type answer struct {
				started bool
				reason  string
			}
			got := make(chan answer)
			go func() {
				started, reason := ctrl.Rescan()
				got <- answer{started, reason}
			}()

			<-inGate
			if tc.cancel {
				cancel()
			}
			ctrl.Wait()
			close(openGate)

			if a := <-got; a.started || a.reason != "shutting down" {
				t.Errorf("Rescan after Wait returned = (%v, %q), want (false, \"shutting down\"): the caller "+
					"has already gone on to close the store", a.started, a.reason)
			}
			ctrl.wg.Wait() // join a wrongly admitted scan, so the count below is final
			if n := scans.Load(); n != 0 {
				t.Errorf("%d scan(s) ran after Wait returned, want none", n)
			}
			if ctrl.Scanning() {
				t.Error("a refused scan left the controller reporting one running")
			}
		})
	}
}

// Every caller is refused once the base context is cancelled, before Wait is reached: the
// scan loop and POST /api/rescan both go through the one admission.
func TestServer_NoScanAdmittedOnceShutdownBegins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var scans atomic.Int32
	st := newStore(t)
	ctrl := NewController(ctx, func(context.Context) error { scans.Add(1); return nil }, discard())
	srv := New(ctx, config.Config{}, secret.NewValue("tok"), secret.Value{}, st, ctrl,
		NewHub(st, ctrl, discard()), nil, discard())
	cancel()

	srv.StartScanLoop(ctx, 0)

	req := httptest.NewRequest(http.MethodPost, "/api/rescan", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var body rescanResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("POST /api/rescan answered %d %q: %v", rec.Code, rec.Body.String(), err)
	}
	if rec.Code != http.StatusConflict || body.Started || body.Reason != "shutting down" {
		t.Errorf("POST /api/rescan during shutdown = %d %+v, want 409, not started, \"shutting down\"", rec.Code, body)
	}

	srv.Wait()
	if n := scans.Load(); n != 0 {
		t.Errorf("%d scan(s) ran after shutdown began, want none", n)
	}
}

// A scan admitted before the shutdown is still joined, through its end hook. finished is a
// plain bool on purpose: under -race, a Wait that did not join the scan is a data race too.
func TestController_WaitJoinsTheAdmittedScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	ctrl := NewController(ctx, func(context.Context) error {
		close(started)
		<-release // deaf to the cancellation, as work that is still unwinding is
		return nil
	}, discard())
	finished := false
	ctrl.SetScanHooks(nil, func() { finished = true })

	if ok, reason := ctrl.Rescan(); !ok {
		t.Fatalf("Rescan refused outside shutdown: %q", reason)
	}
	<-started
	cancel()
	close(release)
	ctrl.Wait()
	if !finished {
		t.Error("Wait returned before the admitted scan ended")
	}
}

// The targeted-submission pool has the same shape: Run starts it on its own goroutine, so a
// shutdown can reach Wait first. A pool that starts after that would process a queued file
// nothing joins. The context stays live so that only Wait can be what stops it.
func TestSubmissions_RunAfterWaitStartsNoPool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	path := filepath.Join(root, "a.mkv")
	if err := os.WriteFile(path, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	cfg := config.Config{LibraryRoots: []string{root}, VideoExts: []string{"mkv"}, MaxFailures: 3}
	eng := engine.New(cfg, probe.New("", ""), engine.EncoderFunc(
		func(context.Context, string, string, *probe.VideoProps) error { return nil }), st, discard())
	var claimed atomic.Int32
	eng.Observer = func(engine.Event) {
		claimed.Add(1)
		cancel() // a pool that did start is stopped here, so the regression reds and never hangs
	}

	subs := eng.NewSubmissions(1, 1)
	if !subs.Offer(path) {
		t.Fatal("the queue refused the first path")
	}
	subs.Wait()
	subs.Run(ctx)

	if n := claimed.Load(); n != 0 {
		t.Errorf("the pool started after Wait returned and took a queued file (%d events)", n)
	}
	if subs.Pending() != 1 {
		t.Errorf("%d paths left in the queue, want the 1 nothing looked at", subs.Pending())
	}
}
