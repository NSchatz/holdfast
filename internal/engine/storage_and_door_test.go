package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// opened answers for a directory held open as for its path, which mountable knows it by.
type opened struct{ *mountable }

func (o opened) Inspect(path string) (startup.Info, error) {
	if real, err := os.Readlink(path); err == nil && strings.HasPrefix(path, "/proc/self/fd/") {
		path = real
	}
	return o.mountable.Inspect(path)
}

// Two guards look at storage after the start. The door (storagedoor.go) refuses to process a
// file whose storage is not what the start accepted, and the missing-storage guard (storage.go)
// takes no missing file there as deleted. This takes both through real passes while one mount
// goes away and comes back and another appears late: at each step they name the same place,
// and after a restart nothing either of them held is left behind.
func TestStorageDoor_AndTheMissingStorageGuardTellOneStory(t *testing.T) {
	ctx := context.Background()
	eng, ts, rec, p, root := storageRig(t, []string{"nas", "films"}, func(c *config.Config) {
		c.HistoryRetentionRows = 1
		c.UndoWindowHours = 1
	})
	nas, films := filepath.Join(root, "nas"), filepath.Join(root, "films")
	now := time.Now()
	restart := func() {
		t.Helper()
		next := New(eng.Cfg, eng.Probe, eng.Enc, eng.Store, eng.Log)
		next.undoNow = func() time.Time { return now }
		next.storage.host = func() startup.Platform { return opened{p} }
		startOver(t, next, root, p)
		eng = next
	}
	pass := func() {
		t.Helper()
		if err := eng.RunOneshot(ctx); err != nil {
			t.Fatal(err)
		}
	}
	record := func(src string) (store.Retained, bool) {
		t.Helper()
		r, ok, err := ts.GetRetained(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		return r, ok
	}
	// holds wants a row, and an undo record or none, for src.
	holds := func(when, src string, wantRow, wantRecord bool) {
		t.Helper()
		_, row := ledgerRowFor(t, ts, src)
		if _, rec := record(src); row != wantRow || rec != wantRecord {
			t.Errorf("%s: %s has a row %v and an undo record %v, want %v and %v", when, filepath.Base(src), row, rec, wantRow, wantRecord)
		}
	}
	// warned counts the warnings of each guard, by the path each names.
	warned := func(logs *lockedBuffer) (door, guard map[string]int) {
		t.Helper()
		door, guard = map[string]int{}, map[string]int{}
		for _, r := range jsonRecords(t, logs.String()) {
			msg, _ := r["msg"].(string)
			at, _ := r["path"].(string)
			switch {
			case r["level"] != "WARN":
			case strings.HasPrefix(msg, "skip (this file's storage"):
				door[at]++
			case strings.HasPrefix(msg, awayText):
				guard[at]++
			}
		}
		return door, guard
	}

	a, b := rec.source(t, filepath.Join(nas, "a.mkv")), rec.source(t, filepath.Join(nas, "b.mkv"))
	c := rec.source(t, filepath.Join(films, "c.mkv"))
	p.mount(nas, "ext4")
	restart()
	pass()
	for _, src := range []string{a, b, c} {
		holds("processed", src, true, true)
	}

	// The mount goes away, and somebody writes a film into its bare mountpoint.
	now = now.Add(2 * time.Hour)
	back := moveOut(t, nas)
	p.unmount(nas)
	stray := rec.source(t, filepath.Join(nas, "stray.mkv"))
	sum := sha256f(t, stray)
	logs := captureLogs(eng)
	pass()
	pass()
	untouchedAndUnrecorded(t, ts, rec, stray, sum)
	holds("away", a, true, true)
	holds("away", b, true, true)
	holds("away", c, true, false) // beside it, the window closes as ever
	// The pass does not read the mountpoint at all, so nothing there reaches the door by itself,
	// and the guard's one warning is the only one.
	if door, guard := warned(logs); len(door) != 0 || len(guard) != 1 || guard[nas] != 1 {
		t.Errorf("over two passes the door warned of %v and the guard of %v, want none and one of %s:\n%s", door, guard, nas, logs.String())
	}
	submit(t, eng, stray)
	untouchedAndUnrecorded(t, ts, rec, stray, sum)

	// It comes back. Files on it are processed again. A file deleted from it meanwhile keeps its
	// row and record, because two storages have held files here, until a restart.
	mustRemove(t, stray)
	back()
	p.mount(nas, "ext4")
	gone, _ := record(a)
	mustRemove(t, a)
	mustRemove(t, gone.RetainedPath)
	d := rec.source(t, filepath.Join(nas, "d.mkv"))
	pass()
	holds("back", d, true, true)
	holds("back", b, true, false)
	holds("back", a, true, true)
	restart()
	pass()
	holds("restarted", a, false, false)
	holds("restarted", b, true, false)

	// Storage mounted late over a folder, while a file in it is being encoded.
	e := rec.source(t, filepath.Join(films, "e.mkv"))
	rec.after = func(in, _ string) {
		if in == e {
			p.mount(films, "nfs4")
		}
	}
	pass()
	rec.after = nil
	skippedForStorage(t, ts, e)
	back = moveOut(t, films) // what the mount hides
	logs = captureLogs(eng)
	pass()
	skippedForStorage(t, ts, e)
	holds("hidden", c, true, false)
	if _, guard := warned(logs); len(guard) != 1 || guard[films] != 1 {
		t.Errorf("the guard warned of %v, want once of %s", guard, films)
	}

	// It goes. The file is processed, its skip leaves nothing behind, and a file deleted from
	// the folder waits for a restart as before.
	back()
	p.unmount(films)
	mustRemove(t, c)
	pass()
	if row, ok := ledgerRowFor(t, ts, e); !ok || row.Status != store.Done {
		t.Errorf("the file the late mount held up is %s %q, want done", row.Status, row.Outcome.Reason)
	}
	holds("late mount gone", c, true, false)
	restart()
	pass()
	holds("restarted again", c, false, false)
	for _, r := range terminalRows(t, ts) {
		if r.Outcome.Reason == SkipStorageNotAccepted {
			t.Errorf("%s still has the skip its storage earned", r.Path)
		}
	}
}
