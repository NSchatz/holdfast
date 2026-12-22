package enginetest

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/engine"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// The targeted-submission pool has the shape of the scan controller, whose shutdown tests
// are in internal/server: Run starts it on its own goroutine, so a shutdown can reach Wait
// first. A pool that starts after that would process a queued file nothing joins. The
// context stays live so that only Wait can be what stops it.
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
