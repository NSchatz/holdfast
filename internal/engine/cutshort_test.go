package engine

// A pass that a hold (the operator's pause, run_window, max_load, a stream) makes leave files
// for a later scan says so through CutShort. Nothing else starts that scan: with
// scan_interval_sec at its default of 0 no tick comes that would find the files. These cases
// hold the pass to both halves: it says so once, wherever Paused made it leave a file, and it
// says nothing where it left none to a hold.

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldPass is fourDirs' library over one worker, with the holds in the case's hands.
type heldPass struct {
	*testing.T
	e      *Engine
	a      *arrivals
	dirs   []string
	files  []string // the three sources, in hand-out order
	paused atomic.Bool
	said   atomic.Int32
}

func newHeldPass(t *testing.T) *heldPass {
	t.Helper()
	root, dirs := fourDirs(t)
	p := &heldPass{T: t, dirs: dirs}
	for _, i := range []int{0, 2, 3} {
		p.files = append(p.files, filepath.Join(dirs[i], "Source.mkv"))
	}
	p.e, p.a = streamEngine(t, root, dirs, 1)
	p.e.Paused = p.paused.Load
	p.e.CutShort = func() { p.said.Add(1) }
	return p
}

// scan runs one pass, and checks which files its worker began and how often CutShort has been
// called by the end of it.
func (p *heldPass) scan(ctx context.Context, began []string, said int32) {
	p.Helper()
	before := len(p.a.paths())
	if _, err := p.e.scanOnce(ctx, p.e.passListings(), nil); err != ctx.Err() {
		p.Errorf("scanOnce returned %v, want %v", err, ctx.Err())
	}
	if got := p.a.paths()[before:]; !reflect.DeepEqual(got, began) {
		p.Errorf("the pass began %v, want %v", got, began)
	}
	if got := p.said.Load(); got != said {
		p.Errorf("CutShort has been called %d time(s), want %d", got, said)
	}
}

// await waits for what another goroutine closes, and fails the case where it never does.
func (p *heldPass) await(c <-chan struct{}, what string) {
	p.Helper()
	select {
	case <-c:
	case <-time.After(streamWait):
		p.Errorf("%s did not happen within %s", what, streamWait)
	}
}

// inFile runs then on the feed's goroutine as it lists dir, with the worker inside the file
// called `during`, where it stays until then has returned.
func (p *heldPass) inFile(during, dir string, then func()) {
	inside, leave := make(chan struct{}), make(chan struct{})
	var in, out sync.Once
	p.a.after(func(path string) {
		if path == during {
			in.Do(func() { close(inside) })
			p.await(leave, "the feed's listing of "+dir)
		}
	})
	p.e.readDirFn = func(d string) ([]os.DirEntry, error) {
		if d == dir {
			out.Do(func() {
				p.await(inside, "the worker's start on "+during)
				then()
				close(leave)
			})
		}
		return os.ReadDir(d)
	}
}

func TestCutShort_IsSaidOnceWhereTheFeedStops(t *testing.T) {
	for _, point := range stopPoints {
		t.Run("a hold begins "+point.name, func(t *testing.T) {
			p := newHeldPass(t)
			p.inFile(p.files[0], p.dirs[point.stopAt], func() { p.paused.Store(true) })
			p.scan(context.Background(), p.files[:1], 1)
			// The scan after the hold leaves nothing and says nothing.
			p.paused.Store(false)
			p.scan(context.Background(), p.files, 1)
		})
	}
}

// afterTheLastQuestion runs then while the worker is inside the library's second file and the
// feed has asked for the last time: it holds the third file out and waits for the worker.
func (p *heldPass) afterTheLastQuestion(then func()) {
	inside, asked := make(chan struct{}), make(chan struct{})
	var in, ask sync.Once
	var listed atomic.Bool
	p.a.after(func(path string) {
		if path == p.files[1] {
			in.Do(func() {
				close(inside)
				p.await(asked, "the feed's question about the last file")
				then()
			})
		}
	})
	p.e.readDirFn = func(dir string) ([]os.DirEntry, error) {
		if dir == p.dirs[3] {
			p.await(inside, "the worker's start on the second file")
			listed.Store(true)
		}
		return os.ReadDir(dir)
	}
	p.e.Paused = func() bool {
		held := p.paused.Load()
		if listed.Load() {
			ask.Do(func() { close(asked) })
		}
		return held
	}
}

// The feed asks before it hands a file out and then waits for a worker, which may take hours. A
// hold that begins meanwhile stops that file at the worker. Here it is the last of the library,
// so the feed has nothing left to ask about and only the worker can say it.
func TestCutShort_IsSaidOfTheLastFileHeldBackAtTheWorker(t *testing.T) {
	p := newHeldPass(t)
	p.afterTheLastQuestion(func() { p.paused.Store(true) })
	p.scan(context.Background(), p.files[:2], 1)
	p.paused.Store(false)
	p.scan(context.Background(), p.files, 1)
}

// A hold that begins and ends while the worker is inside a file delays nothing: nobody asked
// meanwhile, the pass goes on to its last file, and no other scan is owed.
func TestCutShort_IsNotSaidOfAHoldThatEndsDuringOneFile(t *testing.T) {
	p := newHeldPass(t)
	p.afterTheLastQuestion(func() {
		p.paused.Store(true)
		p.paused.Store(false)
	})
	p.scan(context.Background(), p.files, 0)
}

// A shutdown is no hold, though one may be in force as it comes; and neither is the bound a run
// was given.
func TestCutShort_IsNotSaidOfAShutdownOrABound(t *testing.T) {
	t.Run("shutdown", func(t *testing.T) {
		p := newHeldPass(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p.inFile(p.files[0], p.dirs[1], func() {
			cancel()
			p.paused.Store(true)
		})
		p.scan(ctx, p.files[:1], 0)
	})
	t.Run("shutdown as the worker asks", func(t *testing.T) {
		p := newHeldPass(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p.afterTheLastQuestion(func() { p.paused.Store(true) })
		ask := p.e.Paused
		p.e.Paused = func() bool {
			held := ask()
			if held {
				cancel()
			}
			return held
		}
		p.scan(ctx, p.files[:2], 0)
	})
	t.Run("bound", func(t *testing.T) {
		root, _ := fourDirs(t)
		cfg := baseCfg(root)
		cfg.Workers = 1
		e := toollessEngine(t, cfg, newTestStore(t, root), discardLogger())
		var said atomic.Int32
		e.Paused = func() bool { return false }
		e.CutShort = func() { said.Add(1) }
		if err := e.RunBounded(context.Background(), Bound{Limit: 1}); err != nil {
			t.Fatalf("RunBounded: %v", err)
		}
		if rows, err := e.Store.List(context.Background(), nil, 0); err != nil || len(rows) != 1 {
			t.Fatalf("the bounded pass decided %d file(s) (%v), want 1 of the 3", len(rows), err)
		}
		if got := said.Load(); got != 0 {
			t.Errorf("CutShort was called %d time(s) for a pass that its bound ended", got)
		}
	})
}

// The first scan after a start takes the startup walk's listings and lists nothing itself. Where
// a hold put that scan off they may be hours old, so the daemon drops them and the scan lists for
// itself: a file that arrived meanwhile is found.
func TestDropWalkListings_TheScanThatWasPutOffListsForItself(t *testing.T) {
	p := newHeldPass(t)
	walked := func() {
		p.e.carried.Store(newListings(nil))
		for _, dir := range p.dirs {
			ents, err := p.e.listDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			p.e.carried.Load().put(dir, listed{entries: ents})
		}
	}
	walked()
	late := filepath.Join(p.dirs[3], "Zlate.mkv")
	mustWrite(t, late)
	p.scan(context.Background(), p.files, 0) // as the walk saw the library
	walked()
	if err := os.Rename(late, filepath.Join(p.dirs[3], "Zlater.mkv")); err != nil {
		t.Fatal(err)
	}
	p.e.DropWalkListings()
	p.scan(context.Background(), append(p.files[:3:3], filepath.Join(p.dirs[3], "Zlater.mkv")), 0)
}
