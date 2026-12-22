package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/store"
)

// A folder with nothing in it proves nothing (emptyAbove): a start knows no more of a drive that
// was away than that a folder is empty.

const keptText = "nothing there shows whether they were deleted"

// takeAway leaves the bare mountpoint of the storage at dir, which holdfast has yet to look at.
// Beneath a root that is a folder like any other, on the root's own storage.
func (f *storageFixture) takeAway(t *testing.T, dir string) (mount func()) {
	t.Helper()
	back, disk := moveOut(t, dir), f.disks[dir]
	delete(f.mounted, dir)
	delete(f.disks, dir)
	if dir == f.root {
		f.disks[dir] = diskBare
	}
	return func() {
		f.disks[dir], f.mounted[dir] = disk, true
		back()
	}
}

func TestStorage_AStartOverABareMountpointKeepsRowsAndRecords(t *testing.T) {
	for _, c := range []struct {
		name string
		root bool // the library root is away, and not only the mount beneath it
		ran  bool // this build ran with the storage there before; otherwise it is the first start after an upgrade
	}{
		{"a root, restarted", true, true},
		{"a nested mount, restarted", false, true},
		{"a root, first start after an upgrade", true, false},
		{"a nested mount, first start after an upgrade", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := prepareStorageFixture(t, 3)
			away := f.nas
			if c.root {
				away = f.root
			}
			show := filepath.Join(away, "show")
			f.fill(t, show, 3)
			if c.ran {
				f.start(t)
				f.pass(t)
			}
			direct, deep := f.retain(t, away, "film.dat"), f.retain(t, show, "ep.dat")
			mount := f.takeAway(t, away)

			f.rewalk(t)
			for range 3 {
				f.pass(t)
			}
			if got := f.rows(t, away); got != 3 {
				t.Errorf("%d of 3 rows left for the files directly in it", got)
			}
			if got := f.rows(t, show); got != 3 {
				t.Errorf("%d of 3 rows left for the files in a folder of it", got)
			}
			if !f.hasRecord(t, direct) || !f.hasRecord(t, deep) {
				t.Errorf("undo records kept: directly in it %v, in a folder of it %v; want both",
					f.hasRecord(t, direct), f.hasRecord(t, deep))
			}
			if got := f.logged("INFO", keptText, "folder="+away+" "); got != 1 {
				t.Errorf("the folder was reported %d times over three passes, want 1:\n%s", got, f.logs)
			}

			mount()
			f.rewalk(t)
			f.pass(t)
			if f.hasRecord(t, direct) || f.hasRecord(t, deep) {
				t.Error("an expired original that is back on disk was not released")
			}
			if _, err := os.Stat(deep.RetainedPath); err == nil {
				t.Error("the released original is still on disk")
			}
		})
	}
}

// What an ordinary user meets: every film in a folder deleted and the folder kept, or the folder
// deleted and its parent left empty. Both look like a bare mountpoint, and neither may be called
// one, be reported on every pass, or hold up a film that is downloaded again.
func TestStorage_APlainDeletionThatLeavesAnEmptyFolderEndsByItself(t *testing.T) {
	for _, parent := range []bool{false, true} {
		name := "the folder is kept"
		if parent {
			name = "the folder is deleted and its parent is empty"
		}
		t.Run(name, func(t *testing.T) {
			f := prepareStorageFixture(t, 3)
			dir := f.dir
			if parent {
				dir = filepath.Join(f.dir, "alien")
				moveOut(t, f.dir)
			}
			f.fill(t, dir, 3)
			f.rewalk(t)
			r := f.retain(t, dir, "film.dat")
			moveOut(t, dir)
			if parent {
				mustRemove(t, dir)
			}
			for range 3 {
				f.pass(t)
			}
			if !f.hasRecord(t, r) || f.rows(t, dir) != 3 {
				t.Errorf("record kept %v, %d of 3 rows; want all of them", f.hasRecord(t, r), f.rows(t, dir))
			}
			if got := f.logged("INFO", keptText, "folder="+f.dir+" "); got != 1 {
				t.Errorf("reported %d times over three passes, want 1", got)
			}
			// (A folder the start covered and no pass can list has a warning of its own.)
			if n := f.logged("WARN", ""); n != f.logged("WARN", "a directory could not be listed") ||
				strings.Contains(f.logs.String(), "library storage") {
				t.Errorf("a plain deletion was reported as missing storage:\n%s", f.logs)
			}

			// Downloaded again under the same name: the record makes it wait, for one pass.
			ctx := context.Background()
			mustWrite(t, r.SourcePath)
			if held, err := f.eng.recordInTheWay(ctx, r.SourcePath, "1:1", r.SourcePath); err != nil || held == nil {
				t.Fatalf("the case rests on a live record making the file wait: %v, %v", held, err)
			}
			f.pass(t)
			if held, err := f.eng.recordInTheWay(ctx, r.SourcePath, "1:1", r.SourcePath); err != nil || held != nil {
				t.Errorf("a film downloaded again still waits for the record of the deleted one: %v, %v", held, err)
			}
			if !parent {
				if got := f.rows(t, dir); got != 0 {
					t.Errorf("%d rows left for deleted files once the folder holds something, want 0", got)
				}
			}

			// Emptied again, it is said again.
			f.retain(t, dir, "film.dat")
			moveOut(t, f.dir)
			f.pass(t)
			if got := f.logged("INFO", keptText, "folder="+f.dir+" "); got != 2 {
				t.Errorf("reported %d times after it was filled and emptied again, want 2", got)
			}
		})
	}
}

// A ledger over its bound only by rows whose absence proves nothing is not reported per pass.
func TestStorage_RowsKeptForAnEmptyFolderAreNotCountedOnEveryPass(t *testing.T) {
	f := newStorageFixture(t, 0)
	for i := range 3 {
		seedRow(t, f.ts, fileIn(f.root, i), store.Skipped, &store.Outcome{Reason: SkipLowBitrate})
	}
	for range 3 {
		f.pass(t)
	}
	if got := f.logged("INFO", "ledger"); got != 1 || f.logged("INFO", keptText) != 1 {
		t.Errorf("%d lines about the ledger over three passes, want the one about the folder:\n%s", got, f.logs)
	}
}

func TestStorage_WhatCountsAsAFileInAFolder(t *testing.T) {
	for name, counts := range map[string]bool{
		"film.mkv": true, "film.nfo": true, "alien": true, ".film.mkv": true,
		UndoDirName: false, "film.__transcoding__.mkv.holdfast-part": false, "film.__holdfast-replacement__.mkv": false,
		".DS_Store": false, "._film.mkv": false, ".keep": false, ".Trash-1000": false, "lost+found": false,
		"Thumbs.db": false, "desktop.ini": false, "$RECYCLE.BIN": false, "System Volume Information": false,
		"@eaDir": false, "#recycle": false,
	} {
		t.Run(name, func(t *testing.T) {
			f := newStorageFixture(t, 1, func(_ *storageFixture, c *config.Config) { c.VideoExts = []string{"mkv"} })
			r := f.retain(t, f.dir, "film.dat")
			moveOut(t, f.dir)
			if err := os.Mkdir(filepath.Join(f.dir, name), 0o755); err != nil {
				t.Fatal(err)
			}
			f.pass(t)
			if got := !f.hasRecord(t, r); got != counts {
				t.Errorf("a folder that holds only %q was taken as evidence: %v, want %v", name, got, counts)
			}
		})
	}
}

// More litter than one read of the folder returns does not hide the file behind it.
func TestStorage_AFileAmongMuchLitterIsFound(t *testing.T) {
	f := newStorageFixture(t, 1)
	r := f.retain(t, f.dir, "film.dat")
	moveOut(t, f.dir)
	for i := range 200 {
		mustWrite(t, filepath.Join(f.dir, "._"+filepath.Base(fileIn(f.dir, i))))
	}
	f.pass(t)
	if !f.hasRecord(t, r) {
		t.Error("a folder of litter was taken as evidence")
	}
	mustWrite(t, filepath.Join(f.dir, "other.dat"))
	f.pass(t)
	if f.hasRecord(t, r) {
		t.Error("the one file among the litter was not found")
	}
}

// The folder is looked at on both sides of the last look for the file.
func TestStorage_AFolderThatIsEmptyOnEitherSideOfTheLookProvesNothing(t *testing.T) {
	for _, emptyAtFirst := range []bool{true, false} {
		f := newStorageFixture(t, 3)
		var back func()
		if emptyAtFirst {
			back = moveOut(t, f.dir)
		}
		looked := false
		got := f.eng.storageGuard().confirmGone(f.eng.Log, f.dir, func() bool {
			looked = true
			if !emptyAtFirst {
				moveOut(t, f.dir) // and what was on it is not there to be found
			} else {
				back()
			}
			return true
		})
		if got {
			t.Errorf("empty before the look %v: a missing file was taken as deleted", emptyAtFirst)
		}
		if looked == emptyAtFirst {
			t.Errorf("empty before the look %v, and the file was looked for: %v", emptyAtFirst, looked)
		}
	}
}

// A root that goes away between the check of the storage and the look at the folder is not
// climbed past: what is above a library root says nothing about it.
func TestStorage_AFolderAboveTheLibraryRootIsNoEvidence(t *testing.T) {
	f := newStorageFixture(t, 1)
	g := f.eng.storageGuard()
	mustWrite(t, filepath.Join(filepath.Dir(f.root), "other.dat"))
	if err := os.Rename(f.root, f.root+"-away"); err != nil {
		t.Fatal(err)
	}
	if at, why := g.emptyAbove(f.dir); at != f.root || why != storageMissing {
		t.Errorf("emptyAbove = %q, %q; want the root, missing", at, why)
	}
}

// A folder that cannot be listed is not known to hold anything.
func TestStorage_AFolderThatCannotBeListedProvesNothing(t *testing.T) {
	f := newStorageFixture(t, 1)
	if err := os.Remove(fileIn(f.dir, 0)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.dir, f.dir); err != nil { // ELOOP, which holds for root too
		t.Fatal(err)
	}
	if at, why := f.eng.storageGuard().emptyAbove(f.dir); at != f.dir || !strings.HasPrefix(why, storageUnlisted) {
		t.Errorf("emptyAbove = %q, %q; want the folder, not listed", at, why)
	}
}
