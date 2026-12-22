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
	"syscall"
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
	stub.fail(three, syscall.ENOSPC)
	r.follows(t, "one refused", w, stub, root, tv, two, four)
	if n := degraded(); n != 2 {
		t.Errorf("%d warnings once the host refused a folder, want a second", n)
	}
	// Any other refusal is about that one folder: the next ones are watched all the same.
	five := filepath.Join(tv, "5")
	r.film(t, "tv/5/e.mkv")
	stub.fail(three, syscall.EACCES)
	r.follows(t, "one not readable", w, stub, root, tv, two, four, five)
	r.follows(t, "still not readable", w, stub, root, tv, two, four, five)
	if n := degraded(); n != 3 || !strings.Contains(r.logs.String(), "the platform's watch on a directory") {
		t.Errorf("%d warnings once a folder could not be read, want a third with its own reason:\n%s", n, r.logs)
	}
}

// What is held is seen to also past the folder that finds no room.
func TestWatch_WhatIsHeldIsRenewedAtTheBound(t *testing.T) {
	r, w, stub := followRig(t, 3)
	root, tv := r.root, filepath.Join(r.root, "tv")
	r.film(t, "tv/2/b.mkv")
	r.follows(t, "at the bound", w, stub, root, tv, filepath.Join(tv, "2"))
	r.film(t, "tv/1/a.mkv")
	r.film(t, "tv/11/a.mkv")
	stub.reset()
	r.follows(t, "past the bound", w, stub, root, tv, filepath.Join(tv, "2"))
	if ops := stub.done(); !slices.Contains(ops, "add "+filepath.Join(tv, "2")) {
		t.Errorf("the watch did %v, want the folder it holds registered again", ops)
	}
}

// The bound is one for every root, so a folder that moves from the last root to the first needs
// the last one's removals before the first one's additions.
func TestWatch_RoomIsMadeInEveryRootFirst(t *testing.T) {
	r := newRewalkRig(t, func(c *config.Config) {
		c.LibraryRoots = []string{filepath.Join(c.LibraryRoots[0], "tv"), filepath.Join(c.LibraryRoots[0], "xx")}
		for _, dir := range c.LibraryRoots {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mustWrite(t, filepath.Join(c.LibraryRoots[1], "old.mkv"))
		watchedRoots(c, 0)
	})
	stub := newStubBackend()
	w := r.eng.NewWatches()
	w.mechanism = "inotify"
	w.maxDescriptors = 3
	w.newBackend = func() (watchBackend, error) { return stub, nil }
	r.film(t, "xx/show/e1.mkv")
	r.pass(t)
	w.start(context.Background())
	first, last := filepath.Join(r.root, "tv"), filepath.Join(r.root, "xx")
	r.follows(t, "at the bound", w, stub, first, last, filepath.Join(last, "show"))
	if err := os.Rename(filepath.Join(last, "show"), filepath.Join(first, "show")); err != nil {
		t.Fatal(err)
	}
	r.follows(t, "moved to the first root", w, stub, first, last, filepath.Join(first, "show"))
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

// platformRig is a started library with a started watch on the platform's own events. The stub
// cannot stand in here: what is judged is which path the source reports a directory by.
func platformRig(t *testing.T) (*rewalkRig, *Watches) {
	t.Helper()
	if thisMechanism() == "" {
		t.Skip("this platform has no event source")
	}
	r := newRewalkRig(t, func(c *config.Config) { watchedRoots(c, 0) })
	w := r.eng.NewWatches()
	w.start(context.Background())
	t.Cleanup(func() { _ = w.Close() })
	return r, w
}

// reported writes a film and checks that the watch names it by the path it has now.
func reported(t *testing.T, r *rewalkRig, w *Watches, when, name string) {
	t.Helper()
	film := r.film(t, name)
	deadline := time.After(5 * time.Second)
	var got []string
	for {
		select {
		case ev := <-w.backend.Events():
			if ev.Path == film {
				return
			}
			got = append(got, ev.Path)
		case <-deadline:
			t.Fatalf("%s: a film at %s is not reported; the watch named %v", when, film, got)
		}
	}
}

func (r *rewalkRig) move(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(filepath.Join(r.root, from), filepath.Join(r.root, to)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // the source takes a move in on its own time
}

// A folder that moves after the walk and before the watch follows it is refused under its old
// path, and the source has to forget that path or it reports the folder by it for good.
func TestWatch_AFolderMovedBeforeItIsFollowedIsReportedWhereItIs(t *testing.T) {
	r, w := platformRig(t)
	r.film(t, "tv/b/season/e1.mkv")
	r.pass(t)
	w.follow(context.Background())
	reported(t, r, w, "before", "tv/b/season/e2.mkv")
	r.film(t, "tv/other/e1.mkv") // the walk publishes either way, and this makes it news
	r.pass(t)
	r.move(t, "tv/b", "tv/a")
	w.follow(context.Background())
	r.pass(t)
	w.follow(context.Background())
	reported(t, r, w, "after", "tv/a/season/e3.mkv")
}

// Two folders that swap names, and one whose name a new folder takes, are other directories at
// paths that are still covered.
func TestWatch_APathThatIsAnotherFolderNowIsRegisteredAnew(t *testing.T) {
	r, w := platformRig(t)
	r.film(t, "tv/a/season/e1.mkv")
	r.film(t, "tv/b/season/e1.mkv")
	r.pass(t)
	w.follow(context.Background())
	r.move(t, "tv/a", "tv/x")
	r.move(t, "tv/b", "tv/a")
	r.move(t, "tv/x", "tv/b")
	r.pass(t)
	w.follow(context.Background())
	reported(t, r, w, "swapped", "tv/a/season/e2.mkv")
	reported(t, r, w, "swapped", "tv/b/season/e2.mkv")

	r.move(t, "tv/b", "tv/0")
	r.film(t, "tv/b/season/e1.mkv")
	r.pass(t)
	w.follow(context.Background())
	reported(t, r, w, "made again", "tv/0/season/e3.mkv")
	reported(t, r, w, "made again", "tv/b/season/e3.mkv")
}

// fsnotify hands an error over while it holds the lock that registering and closing need, so
// neither may depend on anybody reading the errors: nobody does at the start and at the end.
func TestWatch_AnErrorNobodyTakesHoldsNothingUp(t *testing.T) {
	if thisMechanism() != "inotify" {
		t.Skip("the errors are inotify's: it refuses to take back a watch whose directory is gone")
	}
	b, err := newFSNotifyBackend()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mkdir := func(name string) string {
		dir := filepath.Join(root, name)
		if err := errors.Join(os.Mkdir(dir, 0o755), b.Add(dir)); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	busy := mkdir("busy")
	var dirs []string
	for i := range 2 * watchErrorBuffer {
		dirs = append(dirs, mkdir(fmt.Sprint(i)))
	}
	// With the queue full fsnotify stands still, and by the time it learns that these moved they
	// are gone. Each is one error.
	for i := range watchEventBuffer + 10 {
		mustWrite(t, filepath.Join(busy, fmt.Sprint(i)))
	}
	waitFor(t, "the event queue to fill", func() bool { return len(b.Events()) == watchEventBuffer })
	time.Sleep(50 * time.Millisecond) // for the two events that wait beside the queue
	for _, dir := range dirs {
		if err := errors.Join(os.Rename(dir, dir+"x"), os.Remove(dir+"x")); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		for range b.Events() {
		}
	}()
	waitFor(t, "an error", func() bool { return len(b.Errors()) > 0 })
	done := make(chan struct{})
	go func() { defer close(done); _ = b.Add(root); _ = b.Close() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the event source did not take a folder and close")
	}
}
