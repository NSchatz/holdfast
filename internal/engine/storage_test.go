package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// The missing-storage guard (storage.go): a file that is not there is taken as deleted only
// while the storage it was on is there.
//
// A test cannot mount, so a mount is its files plus an injected identity: unmounting moves the
// files aside and answers with the identity of the storage underneath, and mounting puts both
// back. No file here has a source's name, so a pass lists and prunes and never probes: these
// need no ffmpeg, and the rows are what the retention pass reads whatever the name.

const (
	diskRoot = "disk-root"
	diskNAS  = "disk-nas"
	diskBare = "disk-under-the-mountpoints"
)

type storageFixture struct {
	eng  *Engine
	ts   *testStore
	logs *bytes.Buffer
	root string            // a library root, itself a mount
	nas  string            // a mount beneath it
	dir  string            // an ordinary directory beneath it
	ids  map[string]string // storage identity by path; the longest one holding a path answers
	now  time.Time
}

// newStorageFixture builds a library with n files directly under each of the root, the nested
// mount and the ordinary directory, a ledger row for every one, and a retention bound of 1.
func newStorageFixture(t *testing.T, n int) *storageFixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "media")
	f := &storageFixture{
		logs: &bytes.Buffer{}, root: root, nas: filepath.Join(root, "nas"), dir: filepath.Join(root, "films"),
		now: time.Now(),
	}
	f.ids = map[string]string{f.root: diskRoot, f.nas: diskNAS}
	f.eng = buildEngine(t, "no-ffmpeg-is-run", "no-ffprobe-is-run", root, nil, func(c *config.Config) {
		c.HistoryRetentionRows = 1
		c.UndoWindowHours = 1
	})
	f.eng.Log = captureLogger(f.logs)
	f.eng.undoNow = func() time.Time { return f.now }
	f.eng.storage.identify = f.identify
	f.ts = f.eng.Store.(*testStore)
	for _, d := range []string{f.root, f.nas, f.dir} {
		if n == 0 { // the root alone, and nothing in it
			d = f.root
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			p := fileIn(d, i)
			mustWrite(t, p)
			seedRowForRealFile(t, f.ts, p, store.Skipped, &store.Outcome{Reason: SkipLowBitrate})
		}
	}
	f.eng.RecordStorage(startup.Result{Records: []startup.Record{
		{Kind: startup.KindMount, Path: f.nas},
	}})
	return f
}

func fileIn(dir string, i int) string { return filepath.Join(dir, "f"+strconv.Itoa(i)+".dat") }

func (f *storageFixture) identify(path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	for d := path; ; d = filepath.Dir(d) {
		if id, ok := f.ids[d]; ok {
			return id, nil
		}
		if d == filepath.Dir(d) {
			return "", errors.New("the fixture has no storage at " + path)
		}
	}
}

// retain records an expired retention of dir/name, its files on disk.
func (f *storageFixture) retain(t *testing.T, dir, name string) store.Retained {
	t.Helper()
	src := filepath.Join(dir, name)
	r := store.Retained{
		SourcePath: src, SwappedPath: src, RetainedPath: retainedPathFor(src, "10-1700000000"),
		SourceBytes: 1, SwappedFingerprint: "1:1700000001",
		RetainedAt: f.now.Add(-2 * time.Hour).Unix(), ExpiresAt: f.now.Add(-time.Hour).Unix(),
	}
	mustWrite(t, src)
	mustWrite(t, r.RetainedPath)
	if err := f.ts.Retain(context.Background(), r); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	return r
}

func (f *storageFixture) hasRecord(t *testing.T, r store.Retained) bool {
	t.Helper()
	_, ok, err := f.ts.GetRetained(context.Background(), r.SourcePath)
	if err != nil {
		t.Fatalf("GetRetained: %v", err)
	}
	return ok
}

// rows is how many ledger rows name a file directly in dir.
func (f *storageFixture) rows(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	for _, r := range terminalRows(t, f.ts) {
		if filepath.Dir(r.Path) == dir {
			n++
		}
	}
	return n
}

func (f *storageFixture) pass(t *testing.T) {
	t.Helper()
	if err := f.eng.RunOneshot(context.Background()); err != nil {
		t.Fatalf("RunOneshot: %v", err)
	}
}

// logged counts the lines at a level holding every one of the texts.
func (f *storageFixture) logged(level string, texts ...string) int {
	n := 0
line:
	for _, l := range strings.Split(f.logs.String(), "\n") {
		if !strings.Contains(l, "level="+level+" ") {
			continue
		}
		for _, s := range texts {
			if !strings.Contains(l, s) {
				continue line
			}
		}
		n++
	}
	return n
}

// moveOut empties dir, leaving it there, and returns what puts its contents back.
func moveOut(t *testing.T, dir string) (back func()) {
	t.Helper()
	aside := t.TempDir()
	move := func(from, to string) {
		ents, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if err := os.Rename(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	move(dir, aside)
	return func() { move(aside, dir) }
}

// unmount takes the storage at dir away, leaving its bare mountpoint, and returns the mount.
func (f *storageFixture) unmount(t *testing.T, dir string) (mount func()) {
	t.Helper()
	back := moveOut(t, dir)
	was := f.ids[dir]
	f.ids[dir] = diskBare
	return func() {
		f.ids[dir] = was
		back()
	}
}

const (
	awayText = "library storage is not what it was at the start"
	backText = "library storage is back"
)

// Each way a root or a mount can be away, on its own: every row and every undo record stays,
// and stays through a second pass.
func TestStorage_NothingIsConcludedWhileARootOrAMountIsAway(t *testing.T) {
	ways := []struct {
		name string
		why  string
		take func(t *testing.T, f *storageFixture, dir string)
	}{
		{"unmounted", storageOther, func(t *testing.T, f *storageFixture, dir string) { f.unmount(t, dir) }},
		{"on other storage that is not empty", storageOther, func(t *testing.T, f *storageFixture, dir string) {
			f.unmount(t, dir)
			mustWrite(t, filepath.Join(dir, "another-library.dat"))
		}},
		{"newly empty on the same identity", storageEmptied, func(t *testing.T, _ *storageFixture, dir string) { moveOut(t, dir) }},
		{"missing", storageMissing, func(t *testing.T, _ *storageFixture, dir string) {
			moveOut(t, dir)
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}},
		{"not a directory that lists", storageUnlisted, func(t *testing.T, _ *storageFixture, dir string) {
			moveOut(t, dir)
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, dir)
		}},
		{"not identifiable", storageUnidentified, func(t *testing.T, f *storageFixture, dir string) {
			moveOut(t, dir)
			inner := f.eng.storage.identify
			f.eng.storage.identify = func(p string) (string, error) {
				if p == dir {
					return "", errors.New("stale file handle")
				}
				return inner(p)
			}
		}},
	}
	for _, way := range ways {
		for _, at := range []string{"root", "nested mount"} {
			t.Run(way.name+"/"+at, func(t *testing.T) {
				f := newStorageFixture(t, 3)
				dir := f.root
				if at != "root" {
					dir = f.nas
				}
				r := f.retain(t, dir, "film.dat")
				way.take(t, f, dir)

				for range 2 {
					f.pass(t)
				}
				if got := f.rows(t, dir); got != 3 {
					t.Errorf("%d of 3 rows are left for files on storage that is away: those files are encoded again when it returns", got)
				}
				if !f.hasRecord(t, r) {
					t.Error("the undo record of an original on storage that is away was dropped: nothing can restore or release it again")
				}
				if got := f.logged("WARN", awayText, "path="+dir+" ", strings.TrimSuffix(way.why, ": ")); got != 1 {
					t.Errorf("%d warnings naming %s over two passes, want 1:\n%s", got, dir, f.logs)
				}
				if got := f.logged("WARN", awayText); got != 1 {
					t.Errorf("%d warnings in all, want the 1 for %s and none for what lies beneath it:\n%s", got, dir, f.logs)
				}
			})
		}
	}
}

// The storage goes away after the scan has listed it and before the prune decides.
func TestStorage_AMountThatVanishesBetweenTheScanAndThePruneKeepsItsRows(t *testing.T) {
	f := newStorageFixture(t, 3)
	f.eng.Store = &unmountBeforePrune{testStore: f.ts, unmount: func() { f.unmount(t, f.root) }}
	f.pass(t)
	if got := f.rows(t, f.root); got != 3 {
		t.Errorf("%d of 3 rows are left: the scan's listing was used as evidence after the storage had gone", got)
	}
}

type unmountBeforePrune struct {
	*testStore
	unmount func()
}

func (s *unmountBeforePrune) PruneTerminal(ctx context.Context, maxRows, maxFailures int, p store.Prunable) (store.Prune, error) {
	s.unmount()
	return s.testStore.PruneTerminal(ctx, maxRows, maxFailures, p)
}

// The storage changes state between the looks one decision is made of. Each case is one of the
// three things confirmGone does after the caller's own look.
func TestStorage_AMountThatMovesDuringTheDecisionIsNotADeletion(t *testing.T) {
	ask := func(f *storageFixture, gone func() bool) bool {
		return f.eng.storage.confirmGone(f.eng.Log, fileIn(f.nas, 0), gone)
	}
	t.Run("away when it is checked", func(t *testing.T) {
		f := newStorageFixture(t, 1)
		f.unmount(t, f.nas)
		if ask(f, func() bool { return true }) {
			t.Error("a file was taken as deleted from storage that is away")
		}
	})
	t.Run("back after the first look", func(t *testing.T) {
		f := newStorageFixture(t, 1)
		if ask(f, func() bool { return isGone(fileIn(f.nas, 0)) }) {
			t.Error("a file that is there again was taken as deleted")
		}
	})
	t.Run("away for the second look and back after it", func(t *testing.T) {
		f := newStorageFixture(t, 1)
		mount := f.unmount(t, f.nas)
		if ask(f, func() bool {
			defer mount()
			return isGone(fileIn(f.nas, 0))
		}) {
			t.Error("a file was taken as deleted on a look made while its storage was away")
		}
	})
	t.Run("away before the second look", func(t *testing.T) {
		f := newStorageFixture(t, 1)
		if ask(f, func() bool {
			f.unmount(t, f.nas)
			return isGone(fileIn(f.nas, 0))
		}) {
			t.Error("a file was taken as deleted on a look made after its storage had gone")
		}
	})
}

// One mount away changes nothing for its siblings.
func TestStorage_ANestedMountAwayLeavesItsSiblingsToCarryOn(t *testing.T) {
	f := newStorageFixture(t, 3)
	onNAS, beside := f.retain(t, f.nas, "a.dat"), f.retain(t, f.dir, "b.dat")
	f.unmount(t, f.nas)
	for i := range 3 {
		mustRemove(t, fileIn(f.dir, i))
	}
	mustRemove(t, beside.RetainedPath)
	f.pass(t)

	if got := f.rows(t, f.nas); got != 3 {
		t.Errorf("%d of 3 rows are left on the mount that is away", got)
	}
	if got := f.rows(t, f.dir); got != 0 {
		t.Errorf("%d rows are left for deleted files beside the mount that is away, want 0", got)
	}
	if !f.hasRecord(t, onNAS) {
		t.Error("the undo record on the mount that is away was dropped")
	}
	if f.hasRecord(t, beside) {
		t.Error("the undo record of a deleted original beside the mount that is away was kept")
	}
}

// Storage that comes back: nothing was lost, it is said once, and a file deleted after that is
// an ordinary deletion again.
func TestStorage_StorageThatComesBackIsEvidenceAgain(t *testing.T) {
	f := newStorageFixture(t, 3)
	r := f.retain(t, f.nas, "film.dat")
	mount := f.unmount(t, f.nas)
	f.pass(t)
	mount()
	mustRemove(t, r.RetainedPath)
	mustRemove(t, fileIn(f.nas, 0))
	for range 2 {
		f.pass(t)
	}
	if got := f.logged("INFO", backText, "path="+f.nas+" "); got != 1 {
		t.Errorf("%d lines say the storage is back over two passes, want 1:\n%s", got, f.logs)
	}
	if got := f.rows(t, f.nas); got != 2 {
		t.Errorf("%d rows on the returned mount, want the 2 whose files are there", got)
	}
	if f.hasRecord(t, r) {
		t.Error("the record of an original deleted from storage that is back was kept")
	}

	// And going away a second time is a second change, said again.
	f.unmount(t, f.nas)
	f.pass(t)
	if got := f.logged("WARN", awayText, "path="+f.nas+" "); got != 2 {
		t.Errorf("%d warnings for storage that went away twice, want 2", got)
	}
}

// What must not change: storage that is present, and files, or a whole folder, deleted from it.
func TestStorage_AnOrdinaryDeletionIsStillADeletion(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run("folder removed "+strconv.FormatBool(removed), func(t *testing.T) {
			f := newStorageFixture(t, 3)
			r := f.retain(t, f.dir, "film.dat")
			mustRemove(t, fileIn(f.root, 0))
			moveOut(t, f.dir)
			want := 0
			if removed {
				mustRemove(t, f.dir)
				want = 3 // a directory that no pass can list was never evidence for the prune
			}
			f.pass(t)
			if got := f.rows(t, f.root); got != 2 {
				t.Errorf("%d rows in the root, want the 2 whose files are there", got)
			}
			if got := f.rows(t, f.dir); got != want {
				t.Errorf("%d rows for the emptied folder, want %d", got, want)
			}
			if f.hasRecord(t, r) {
				t.Error("the undo record of an original the owner deleted with its folder was kept")
			}
			if strings.Contains(f.logs.String(), awayText) {
				t.Errorf("an ordinary deletion was reported as missing storage:\n%s", f.logs)
			}
		})
	}
}

// A root that was empty from the start has not become empty.
func TestStorage_ARootEmptyFromTheStartIsNotNewlyEmpty(t *testing.T) {
	f := newStorageFixture(t, 0)
	for i := range 3 {
		seedRow(t, f.ts, fileIn(f.root, i), store.Skipped, &store.Outcome{Reason: SkipLowBitrate})
	}
	f.pass(t)
	if got := f.rows(t, f.root); got != 1 {
		t.Errorf("%d rows, want the 1 history_retention_rows keeps", got)
	}
}

// A mount that appears after the start is not known storage, so nothing is concluded beneath
// it; and once a swap has retained an original there, its going away again keeps that record.
func TestStorage_AMountThatAppearsAfterTheStart(t *testing.T) {
	f := newStorageFixture(t, 3)
	deep := filepath.Join(f.dir, "2020", "x")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	f.ids[f.dir] = "disk-late"
	if at, _ := f.eng.storage.check(deep); at != f.dir {
		t.Errorf("the mount is reported at %q, want the directory it covers, %s", at, f.dir)
	}
	mustRemove(t, fileIn(f.dir, 0))
	f.pass(t)
	if got := f.rows(t, f.dir); got != 3 {
		t.Errorf("%d of 3 rows are left under a mount that covered their directory after the start", got)
	}

	r := f.retain(t, deep, "film.dat")
	if err := f.eng.undo().record(context.Background(), r.SourcePath, r.SwappedPath, r.RetainedPath, 1); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Hour)
	f.unmount(t, f.dir)
	f.ids[f.dir] = diskRoot // the directory underneath belongs to the root's own storage
	f.pass(t)
	if !f.hasRecord(t, r) {
		t.Error("the undo record of an original on a mount that appeared after the start was dropped when that mount went away")
	}
}

// A directory whose storage cannot be read is not a directory known to be on the right one.
func TestStorage_AFolderWhoseStorageCannotBeReadIsNotEvidence(t *testing.T) {
	f := newStorageFixture(t, 3)
	r := f.retain(t, f.dir, "film.dat")
	moveOut(t, f.dir)
	f.eng.storage.identify = func(p string) (string, error) {
		if p == f.dir {
			return "", errors.New("stale file handle")
		}
		return f.identify(p)
	}
	f.pass(t)
	if got := f.rows(t, f.dir); got != 3 || !f.hasRecord(t, r) {
		t.Errorf("%d of 3 rows left, undo record kept %v; want all of them and the record", got, f.hasRecord(t, r))
	}
}

// The free-space floor releases early, through the same path, and holds the same record.
func TestStorage_TheFreeSpaceFloorKeepsARecordWhoseStorageIsAway(t *testing.T) {
	f := newStorageFixture(t, 1)
	r := f.retain(t, f.nas, "film.dat")
	f.unmount(t, f.nas)
	u := f.eng.undo()
	u.Cfg.UndoRetainUntilPlayed, u.Cfg.UndoRetainMinFreeGB = 0.9, 1
	u.freeBytes = func(string) (uint64, error) { return 0, nil }
	u.fsID = func(string) (string, error) { return "one", nil }
	var rep ReleaseReport
	kept := u.enforceFloor(context.Background(), []store.Retained{r}, &rep)
	if len(kept) != 1 || rep.StorageAway != 1 || !f.hasRecord(t, r) {
		t.Errorf("held %d, storage away %d, record kept %v; want 1, 1 and true", len(kept), rep.StorageAway, f.hasRecord(t, r))
	}
}

// `holdfast restore` runs on its own and has nothing recorded to compare with. The file the
// swap left beside the original is what shows it the right storage.
func TestStorage_ARestoreKeepsTheRecordWhereTheSwappedFileIsMissingToo(t *testing.T) {
	f := newUnrootedFixture(t)
	r := f.retain(t, filepath.Join(f.newRoot, "film.mkv"), true)
	back := moveOut(t, f.newRoot)

	_, err := f.u.Restore(context.Background(), r.SourcePath)
	if !errors.Is(err, ErrRetentionStorageAway) || !strings.Contains(err.Error(), "the record is kept") {
		t.Fatalf("Restore error = %v, want ErrRetentionStorageAway saying the record is kept", err)
	}
	if !f.kept(t, r.SourcePath) {
		t.Fatal("a restore run while the storage was away dropped the record")
	}

	back()
	if err := os.Remove(r.RetainedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := f.u.Restore(context.Background(), r.SourcePath); !errors.Is(err, ErrUnrestorable) {
		t.Fatalf("Restore error = %v, want ErrUnrestorable once the swapped file shows the storage is there", err)
	}
	if f.kept(t, r.SourcePath) {
		t.Error("the record of an original deleted from beside its swapped file was kept")
	}
}

// A replaced file still gives up its old row, and a file that is there keeps its own.
func TestStorage_AReplacedFileGivesUpItsOldRow(t *testing.T) {
	f := newStorageFixture(t, 1)
	p := fileIn(f.root, 0)
	if err := os.WriteFile(p, []byte("a longer file"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedRowForRealFile(t, f.ts, p, store.Skipped, &store.Outcome{Reason: SkipLowBitrate})
	f.pass(t)
	rows := 0
	for _, r := range terminalRows(t, f.ts) {
		if r.Path == p {
			rows++
			if r.Fingerprint != probe.Fingerprint(p) {
				t.Errorf("the row left for the replaced file is the superseded one (%s)", r.Fingerprint)
			}
		}
	}
	if rows != 1 {
		t.Errorf("%d rows for the replaced file, want 1", rows)
	}
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}
