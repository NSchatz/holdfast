package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
)

// The watch over folders a later pass found, or no longer reads (Watches.follow).

// followRig is a started library with a started watch over it, on the stub event source.
func followRig(t *testing.T, bound int) (*rewalkRig, *Watches, *stubBackend) {
	t.Helper()
	r := newRewalkRig(t, func(c *config.Config) { watchedRoots(c, 0) })
	stub := newStubBackend()
	w := r.eng.NewWatches()
	w.mechanism = "inotify"
	w.maxDescriptors = bound
	w.newBackend = func() (watchBackend, error) { return stub, nil }
	w.start(context.Background())
	if !w.Watching(r.root) {
		t.Fatalf("the watch did not start:\n%s", r.logs)
	}
	return r, w, stub
}

// follows runs one pass, lets the watch follow it, and checks that it holds exactly want.
func (r *rewalkRig) follows(t *testing.T, when string, w *Watches, stub *stubBackend, want ...string) {
	t.Helper()
	r.pass(t)
	w.follow(context.Background())
	slices.Sort(want)
	if got := stub.current(); !slices.Equal(got, want) {
		t.Errorf("%s: the watch holds %v, want %v", when, got, want)
	}
	if got := w.Descriptors(); got != len(want) {
		t.Errorf("%s: the watch counts %d descriptors, want %d", when, got, len(want))
	}
}

func TestWatch_FollowsWhatThePassesRead(t *testing.T) {
	r, w, stub := followRig(t, 100)
	root, tv := r.root, filepath.Join(r.root, "tv")
	r.follows(t, "unchanged", w, stub, root, tv)

	show, nas := filepath.Join(tv, "show"), filepath.Join(root, "nas")
	r.film(t, "tv/show/e1.mkv")
	r.film(t, "nas/a.mkv")
	r.mount(nas, "nfs4")
	r.follows(t, "a new folder beside an undeclared mount", w, stub, root, tv, show)

	// What arrives there from now on is offered as it arrives.
	e2 := r.film(t, "tv/show/e2.mkv")
	w.observe(watchEvent{Path: e2})
	w.settleOnce()
	w.settleOnce()
	if got := offeredPaths(w); !slices.Equal(got, []string{e2}) {
		t.Errorf("the watch offered %v, want %s", got, e2)
	}

	if err := os.RemoveAll(show); err != nil {
		t.Fatal(err)
	}
	r.follows(t, "the folder deleted", w, stub, root, tv)

	back := moveOut(t, root)
	r.follows(t, "the root emptied", w, stub)
	if w.Watching(root) {
		t.Error("a root nobody is watching is reported as watched")
	}
	back()
	r.follows(t, "the root back", w, stub, root, tv)
}

// A folder inside a moved one keeps its descriptor under the old path until that is taken back,
// so every removal has to come first. And what is already held is registered again, because a
// folder that went and came back between two passes has lost its descriptor.
func TestWatch_FollowsAMoveAndRenewsWhatItHolds(t *testing.T) {
	r, w, stub := followRig(t, 100)
	root, tv := r.root, filepath.Join(r.root, "tv")
	r.film(t, "tv/b/season/e1.mkv")
	r.follows(t, "made", w, stub, root, tv, filepath.Join(tv, "b"), filepath.Join(tv, "b/season"))
	stub.reset()
	if err := os.Rename(filepath.Join(tv, "b"), filepath.Join(tv, "a")); err != nil {
		t.Fatal(err)
	}
	r.follows(t, "moved", w, stub, root, tv, filepath.Join(tv, "a"), filepath.Join(tv, "a/season"))
	ops := stub.done()
	lastRemoval, firstAddition := -1, len(ops)
	for i, op := range ops {
		if strings.HasPrefix(op, "remove") {
			lastRemoval = i
		} else if i < firstAddition {
			firstAddition = i
		}
	}
	if lastRemoval != 1 || firstAddition != 2 {
		t.Errorf("the watch did %v, want both removals first", ops)
	}
	if !slices.Contains(ops, "add "+tv) {
		t.Errorf("the watch did %v, want %s registered again", ops, tv)
	}
	// Nothing published, nothing done.
	stub.reset()
	w.follow(context.Background())
	if ops := stub.done(); len(ops) != 0 {
		t.Errorf("with no pass in between the watch did %v", ops)
	}
}

func TestWatch_TheBoundHoldsWhileItFollows(t *testing.T) {
	r, w, stub := followRig(t, 3)
	root, tv := r.root, filepath.Join(r.root, "tv")
	one, two := filepath.Join(tv, "1"), filepath.Join(tv, "2")
	r.film(t, "tv/1/a.mkv")
	r.film(t, "tv/2/b.mkv")
	r.follows(t, "past the bound", w, stub, root, tv, one)
	r.follows(t, "still past it", w, stub, root, tv, one)
	degraded := func() int {
		n := 0
		for _, rec := range jsonRecords(t, r.logs.String()) {
			if msg, _ := rec["msg"].(string); rec["level"] == "WARN" && strings.Contains(msg, "NO LONGER FULLY WATCHED") {
				n++
			}
		}
		return n
	}
	if n := degraded(); n != 1 {
		t.Errorf("%d warnings that the root is not fully watched over two passes, want one", n)
	}
	if err := os.RemoveAll(one); err != nil {
		t.Fatal(err)
	}
	r.follows(t, "with room again", w, stub, root, tv, two)

	// The host's own limit is said the same way, and a folder deleted meanwhile is no limit.
	w.maxDescriptors = 100
	three, four := filepath.Join(tv, "3"), filepath.Join(tv, "4")
	r.film(t, "tv/3/c.mkv")
	r.film(t, "tv/4/d.mkv")
	stub.fail(three, fs.ErrNotExist)
	r.follows(t, "one gone", w, stub, root, tv, two, four)
	if n := degraded(); n != 1 {
		t.Errorf("a deleted folder was reported as a limit (%d warnings)", n)
	}
	stub.fail(three, errors.New("no space left on device"))
	r.follows(t, "one refused", w, stub, root, tv, two, four)
	if n := degraded(); n != 2 {
		t.Errorf("%d warnings once the host refused a folder, want a second", n)
	}
}

// lockedBackend is an event source that holds its lock until its error is taken, as the
// platform's can: a registration waits for whoever reads the errors.
type lockedBackend struct {
	*stubBackend
	waiting  atomic.Bool
	entered  chan struct{}
	handOver chan struct{} // closed when the error is offered
	left     atomic.Bool
}

func (b *lockedBackend) Add(dir string) error {
	if b.waiting.CompareAndSwap(true, false) {
		close(b.entered)
		<-b.handOver
		b.errs <- errors.New("an error the source is still handing over")
		b.left.Store(true)
	}
	return b.stubBackend.Add(dir)
}

// Following a pass never stands in the way of the events it needs taken, and shutting down in
// the middle of it ends.
func TestWatch_FollowingDoesNotBlockTheEventSource(t *testing.T) {
	for _, stopping := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopping %v", stopping), func(t *testing.T) {
			r := newRewalkRig(t, func(c *config.Config) { watchedRoots(c, 0) })
			stub := &lockedBackend{stubBackend: newStubBackend(), entered: make(chan struct{}), handOver: make(chan struct{})}
			stub.errs = make(chan error)
			w := r.eng.NewWatches()
			w.mechanism = "inotify"
			w.newBackend = func() (watchBackend, error) { return stub, nil }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); w.Run(ctx) }()
			waitFor(t, "the watch to start", func() bool { return w.Descriptors() == 2 })

			stub.waiting.Store(true)
			r.film(t, "tv/show/e1.mkv")
			r.pass(t)
			select {
			case <-stub.entered:
			case <-time.After(watchDeadline):
				t.Fatal("the watch did not follow the pass")
			}
			if stopping {
				cancel()
				select { // time for a watch that does not wait to be gone when the error is offered
				case <-done:
				case <-time.After(200 * time.Millisecond):
				}
				close(stub.handOver)
			} else {
				close(stub.handOver)
				waitFor(t, "the watch to follow the pass", func() bool { return w.Descriptors() == 3 })
				cancel()
			}
			select {
			case <-done:
			case <-time.After(watchDeadline):
				t.Fatal("the watch did not stop")
			}
			if !stub.left.Load() {
				t.Error("the watch stopped without its registration, which waits for ever")
			}
			if !stub.isClosed() {
				t.Error("the event source was left open")
			}
		})
	}
}

// On the platform's own events: a film that lands in a folder a pass found is processed with no
// further pass, also where the folder was moved.
func TestWatch_AFilmInAFolderAPassFoundIsProcessed(t *testing.T) {
	if thisMechanism() == "" {
		t.Skip("this platform has no event source")
	}
	r := newRewalkRig(t, func(c *config.Config) { watchedRoots(c, 0) })
	w := r.eng.NewWatches()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the watch to start", func() bool { return w.Descriptors() == 2 })

	lands := func(dir, name string, descriptors int) {
		t.Helper()
		r.pass(t)
		waitFor(t, "the watch to follow the pass", func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.watched[r.root][filepath.Join(r.root, dir)]
		})
		film := r.film(t, filepath.Join(dir, name))
		waitFor(t, name+" to be processed", func() bool { _, row := ledgerRowFor(t, r.ts, film); return row })
		if got := w.Descriptors(); got != descriptors {
			t.Errorf("%d descriptors, want %d", got, descriptors)
		}
	}
	r.film(t, "tv/show/season/e1.mkv")
	lands("tv/show/season", "e2.mkv", 4)
	if err := os.Rename(filepath.Join(r.root, "tv/show"), filepath.Join(r.root, "tv/renamed")); err != nil {
		t.Fatal(err)
	}
	lands("tv/renamed/season", "e3.mkv", 4)
}
