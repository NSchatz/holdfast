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
// A test cannot mount, so a mount is its files plus what the host says of their directory:
// unmounting moves the files aside and answers for the storage underneath, and mounting puts
// both back. The startup walk is the real one, over that host. No file here has a source's
// name, so a pass lists and prunes and never probes: these need no ffmpeg, and the rows are
// what the retention pass reads whatever the name.

const (
	diskRoot = "disk-root"
	diskNAS  = "disk-nas"
	diskBare = "disk-under-the-mountpoints"
)

type storageFixture struct {
	startup.Platform // the real host, for what the fixture does not answer

	eng  *Engine
	ts   *testStore
	logs *bytes.Buffer
	root string // a library root, itself a mount
	nas  string // a mount beneath it
	dir  string // an ordinary directory beneath it
	now  time.Time
	walk startup.Result

	disks   map[string]string // the storage by path, "device|filesystem" where those differ; the longest one holding a path answers
	idle    map[string]string // what a stat of an automount that is not mounted answers with; opening it mounts it
	inodes  map[string]string // a directory's inode, where it is not the one it started with
	sameAs  map[string]string // the directory a bind mount shows again
	mounted map[string]bool   // what the mount table lists
	inspect func(path string) error
	after   func(path string) // called when a path has been inspected, before the answer is used
	table   error             // why the mount table cannot be read
	asked   int               // how often the mount table was
	only    []string          // the roots a run for one file narrows the check to
}

// newStorageFixture builds a library with n files directly under each of the root, the nested
// mount and the ordinary directory (with n 0, an empty root and nothing else), a ledger row for
// every file and a retention bound of 1, and starts an engine over it.
func newStorageFixture(t *testing.T, n int, configure ...func(*storageFixture, *config.Config)) *storageFixture {
	t.Helper()
	f := prepareStorageFixture(t, n, configure...)
	f.start(t)
	return f
}

// prepareStorageFixture stops where the startup walk is done and the engine does not have it.
func prepareStorageFixture(t *testing.T, n int, configure ...func(*storageFixture, *config.Config)) *storageFixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "media")
	f := &storageFixture{
		Platform: startup.System(func(string) (string, error) { return "ext4", nil }, nil),
		logs:     &bytes.Buffer{}, root: root, nas: filepath.Join(root, "nas"), dir: filepath.Join(root, "films"),
		now: time.Now(), inodes: map[string]string{},
	}
	f.disks = map[string]string{f.root: diskRoot, f.nas: diskNAS}
	f.mounted = map[string]bool{f.root: true, f.nas: true}
	f.eng = buildEngine(t, "no-ffmpeg-is-run", "no-ffprobe-is-run", root, nil, func(c *config.Config) {
		c.HistoryRetentionRows = 1
		c.UndoWindowHours = 1
		for _, set := range configure {
			set(f, c)
		}
	})
	f.eng.Log = captureLogger(f.logs)
	f.eng.undoNow = func() time.Time { return f.now }
	f.eng.storage.host = func() startup.Platform { return f }
	f.ts = f.eng.Store.(*testStore)
	if err := os.MkdirAll(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{f.root, f.nas, f.dir} {
		f.fill(t, d, n)
	}
	f.walk = startup.Run(startup.Check{
		Roots:        f.eng.Cfg.LibraryRoots,
		ClassifyOnly: f.only,
		StateDir:     t.TempDir(),
		IsMediaFile:  func(string) bool { return false },
		Excluded:     f.eng.Cfg.DirectoryExcluded(),
		Platform:     f,
		Fresh:        func() startup.Platform { return f },
	})
	if !f.walk.Start {
		t.Fatalf("the startup check refused the fixture: %+v", f.walk.Causes)
	}
	return f
}

// start gives the engine the walk, and lets go of the listings that came with it: a later pass
// lists for itself, and that is the pass these cases are about.
func (f *storageFixture) start(t *testing.T) {
	t.Helper()
	f.eng.SetWalk(f.walk)
	f.eng.passListings()
}

// fill writes n files directly in d, each with its ledger row.
func (f *storageFixture) fill(t *testing.T, d string, n int) {
	t.Helper()
	for i := range n {
		mustWrite(t, fileIn(d, i))
		seedRowForRealFile(t, f.ts, fileIn(d, i), store.Skipped, &store.Outcome{Reason: SkipLowBitrate})
	}
}

func (f *storageFixture) Inspect(path string) (startup.Info, error) {
	return f.look(path, strings.HasPrefix(path, "/proc/self/fd/"))
}

func (f *storageFixture) look(path string, opened bool) (startup.Info, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return startup.Info{}, err
	}
	if f.inspect != nil {
		if err := f.inspect(path); err != nil {
			return startup.Info{}, err
		}
	}
	if f.after != nil {
		defer f.after(path)
	}
	if shown, ok := f.sameAs[path]; ok {
		path = shown
	}
	disk := "the-rest"
	for d := path; d != filepath.Dir(d); d = filepath.Dir(d) {
		if id, ok := f.disks[d]; ok {
			disk = id
			break
		}
	}
	if trigger, ok := f.idle[path]; ok && !opened {
		disk = trigger
	}
	dev, fsys, two := strings.Cut(disk, "|")
	if !two {
		fsys = dev
	}
	return startup.Info{IsDir: true, DevID: dev, Region: startup.Region{FS: fsys, Node: path + f.inodes[path]}}, nil
}

// ReadDir lists the real directory, and says it is what Inspect says of it once it is open.
func (f *storageFixture) ReadDir(path string) (startup.Info, []startup.Entry, error) {
	info, ents, err := f.Platform.ReadDir(path)
	if err == nil {
		info, err = f.look(path, true)
	}
	return info, ents, err
}

func (f *storageFixture) MountPoint(path string) (bool, error) {
	f.asked++
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	return f.mounted[path], f.table
}

func (f *storageFixture) Mounts() (map[string]string, error) {
	out := map[string]string{}
	for point, mounted := range f.mounted {
		if mounted {
			out[point] = "ext4"
		}
	}
	return out, f.table
}

func fileIn(dir string, i int) string { return filepath.Join(dir, "f"+strconv.Itoa(i)+".dat") }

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
	was := f.disks[dir]
	f.disks[dir] = diskBare
	return func() {
		f.disks[dir] = was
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
			f.inspect = staleAt(dir)
		}},
		{"the bare directory of the same filesystem, with a stray file", storageOther, func(t *testing.T, f *storageFixture, dir string) {
			moveOut(t, dir)
			f.inodes[dir] = "-bare"
			mustWrite(t, filepath.Join(dir, ".stray"))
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
		return f.eng.storage.confirmGone(f.eng.Log, f.nas, gone)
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
// A folder that is left with nothing in it is another matter: a bare mountpoint looks the same.
func TestStorage_AnOrdinaryDeletionIsStillADeletion(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run("folder removed "+strconv.FormatBool(removed), func(t *testing.T) {
			f := newStorageFixture(t, 3)
			r := f.retain(t, f.dir, "film.dat")
			mustRemove(t, fileIn(f.root, 0))
			moveOut(t, f.dir)
			if removed {
				mustRemove(t, f.dir)
			}
			f.pass(t)
			if got := f.rows(t, f.root); got != 2 {
				t.Errorf("%d rows in the root, want the 2 whose files are there", got)
			}
			// Neither a folder that no pass can list nor an empty one is evidence for the prune.
			if got := f.rows(t, f.dir); got != 3 {
				t.Errorf("%d rows for the emptied folder, want 3", got)
			}
			if got := f.hasRecord(t, r); got == removed {
				t.Errorf("the undo record was kept: %v, want %v", got, !removed)
			}
			if strings.Contains(f.logs.String(), awayText) {
				t.Errorf("an ordinary deletion was reported as missing storage:\n%s", f.logs)
			}
		})
	}
}

// A root that was empty from the start has not become empty, and proves no more for it: the drive
// may have been away when holdfast started.
func TestStorage_ARootEmptyFromTheStartIsNotNewlyEmpty(t *testing.T) {
	f := newStorageFixture(t, 0)
	for i := range 3 {
		seedRow(t, f.ts, fileIn(f.root, i), store.Skipped, &store.Outcome{Reason: SkipLowBitrate})
	}
	f.pass(t)
	if got := f.rows(t, f.root); got != 3 {
		t.Errorf("%d of 3 rows left:\n%s", got, f.logs)
	}
	if strings.Contains(f.logs.String(), awayText) {
		t.Errorf("a root that was empty all along was reported as changed:\n%s", f.logs)
	}
}

// A root that was empty at the start and has held files since has become empty.
func TestStorage_ARootFilledSinceTheStartAndEmptiedIsNewlyEmpty(t *testing.T) {
	f := newStorageFixture(t, 0)
	f.fill(t, f.root, 3)
	f.pass(t)
	moveOut(t, f.root)
	f.pass(t)
	if got := f.rows(t, f.root); got != 3 {
		t.Errorf("%d of 3 rows left after a root that had been filled listed nothing:\n%s", got, f.logs)
	}
}

// An automount that is not mounted answers a stat with its trigger. That is not other storage:
// looking inside mounts it, and what is deleted from it is deleted.
func TestStorage_AnIdleAutomountIsTheStorageItMounts(t *testing.T) {
	f := newStorageFixture(t, 3)
	f.idle = map[string]string{f.nas: "autofs-trigger"}
	f.pass(t)
	r := f.retain(t, f.nas, "film.dat")
	mustRemove(t, fileIn(f.nas, 0))
	mustRemove(t, r.RetainedPath)
	f.pass(t)
	if got := f.rows(t, f.nas); got != 2 || f.hasRecord(t, r) {
		t.Errorf("%d rows left, undo record kept %v; want the 2 whose files are there and no record", got, f.hasRecord(t, r))
	}
	if strings.Contains(f.logs.String(), awayText) {
		t.Errorf("an idle automount was reported as storage that went away:\n%s", f.logs)
	}
}

// Storage that returns while it is being looked at is not taken for another library: its
// identity and its listing are of one directory.
func TestStorage_StorageThatReturnsDuringTheLookIsStillItself(t *testing.T) {
	f := newStorageFixture(t, 3)
	real := filepath.Join(t.TempDir(), "nas")
	if err := os.Rename(f.nas, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.nas, 0o755); err != nil {
		t.Fatal(err)
	}
	f.disks[f.nas] = diskBare
	f.pass(t)
	f.after = func(path string) {
		if path != f.nas {
			return
		}
		f.after = nil
		mustRemove(t, f.nas)
		if err := os.Rename(real, f.nas); err != nil {
			t.Fatal(err)
		}
		f.disks[f.nas] = diskNAS
	}
	f.pass(t)
	mustRemove(t, fileIn(f.nas, 0))
	f.pass(t)
	if got := f.rows(t, f.nas); got != 2 {
		t.Errorf("%d rows on the returned mount, want the 2 whose files are there:\n%s", got, f.logs)
	}
}

// Storage that cannot even be opened, over a mountpoint that was bare at the start, has been
// seen all the same.
func TestStorage_StorageThatCannotBeOpenedOverABareStartIsRemembered(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a mode-000 directory still opens")
	}
	f := newStorageFixture(t, 0)
	f.disks[f.root] = diskNAS
	if err := os.Chmod(f.root, 0); err != nil {
		t.Fatal(err)
	}
	f.eng.storageGuard().beginPass(f.eng.Log)
	if err := os.Chmod(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	f.disks[f.root] = diskRoot
	if _, why := f.eng.storage.check(f.root); why != storageChanged {
		t.Errorf("the bare mountpoint is judged %q once other storage has been there, want %q", why, storageChanged)
	}
}

// A mount the startup walk met is no ordinary folder when it goes away, though the check has no
// record under its path.
func TestStorage_AMountWithoutARecordOfItsOwnIsNoOrdinaryFolder(t *testing.T) {
	beside := func(t *testing.T, f *storageFixture, name string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(f.root), 0o755); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(filepath.Dir(f.root), name)
	}
	link := func(t *testing.T, target, at string) {
		t.Helper()
		if err := os.Symlink(target, at); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, f *storageFixture, c *config.Config)
	}{
		{"broken at the start", func(_ *testing.T, f *storageFixture, _ *config.Config) { f.inspect = staleAt(f.nas) }},
		{"reached first through a link in another root", func(t *testing.T, f *storageFixture, c *config.Config) {
			first := beside(t, f, "first")
			if err := os.Mkdir(first, 0o755); err != nil {
				t.Fatal(err)
			}
			link(t, f.nas, filepath.Join(first, "link"))
			c.LibraryRoots = []string{first, f.root}
		}},
		{"recorded as a library root", func(t *testing.T, f *storageFixture, c *config.Config) {
			alias := beside(t, f, "alias")
			link(t, f.nas, alias)
			c.LibraryRoots = []string{f.root, alias}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newStorageFixture(t, 3, func(f *storageFixture, cfg *config.Config) { c.setup(t, f, cfg) })
			for _, rec := range f.walk.Records {
				if rec.Kind == startup.KindMount && rec.Path == f.nas {
					t.Fatal("the fixture's mount has a record of its own")
				}
			}
			r := f.retain(t, f.nas, "film.dat")
			f.inspect = nil
			f.unmount(t, f.nas)
			f.disks[f.nas], f.mounted[f.nas] = diskRoot, false
			f.pass(t)
			if got := f.rows(t, f.nas); got != 3 || !f.hasRecord(t, r) {
				t.Errorf("%d of 3 rows left, undo record kept %v; want all of them and the record:\n%s", got, f.hasRecord(t, r), f.logs)
			}
		})
	}
}

// A link into a mount dangles when that mount goes away, and the mount is not above it to be
// asked about. While the link is there the folder it led to is not taken as deleted.
func TestStorage_ALinkThatLeadsNowhereIsNoDeletedFolder(t *testing.T) {
	var first, link string
	f := newStorageFixture(t, 1, func(f *storageFixture, c *config.Config) {
		first = filepath.Join(filepath.Dir(f.root), "first")
		link = filepath.Join(first, "link")
		show := filepath.Join(f.nas, "show")
		mustWrite(t, filepath.Join(show, "a.dat"))
		mustWrite(t, filepath.Join(first, "b.dat"))
		if err := os.Symlink(show, link); err != nil {
			t.Fatal(err)
		}
		// A bind mount of the library's own filesystem, so the link shows no other device.
		f.disks[first], f.disks[f.nas], f.inodes[f.nas] = diskRoot, diskRoot, "-bound"
		c.LibraryRoots = []string{first, f.root}
	})
	r := f.retain(t, link, "film.dat")
	moveOut(t, f.nas)
	f.inodes[f.nas], f.mounted[f.nas] = "", false
	f.pass(t)
	if !f.hasRecord(t, r) {
		t.Errorf("the undo record of an original behind a link into a mount that is away was dropped:\n%s", f.logs)
	}
	mustRemove(t, link)
	f.pass(t)
	if f.hasRecord(t, r) {
		t.Errorf("the record was kept once the link itself had been deleted:\n%s", f.logs)
	}
}

// A mount that goes away between the look at a folder and the read of the mount table is not
// remembered as an ordinary folder: the table's answer was about what lay beneath it.
func TestStorage_AMountThatLeavesBeforeTheTableIsReadIsNotAnOrdinaryFolder(t *testing.T) {
	f := newStorageFixture(t, 1)
	f.inodes[f.dir], f.mounted[f.dir] = "-mounted", true
	f.after = func(path string) {
		if path == f.dir {
			f.after = nil
			f.inodes[f.dir], f.mounted[f.dir] = "", false
		}
	}
	if _, why := f.eng.storage.check(f.dir); !strings.HasPrefix(why, storageUnidentified) {
		t.Errorf("a folder that changed under the look is judged %q, want no answer", why)
	}
	f.inodes[f.dir], f.mounted[f.dir] = "-mounted", true
	if _, why := f.eng.storage.check(f.dir); why != storageOther {
		t.Errorf("the same mount, back again, is judged %q, want %q", why, storageOther)
	}
}

// Two storages at one path in one process: which of them a missing file was on is unknown, so
// nothing is concluded there again, whatever is there now.
func TestStorage_APathWhereStorageChangedProvesNothingAgain(t *testing.T) {
	// keeps runs a pass and wants every row and the record.
	keeps := func(t *testing.T, f *storageFixture, dir string, r store.Retained, when string) {
		t.Helper()
		f.pass(t)
		if got := f.rows(t, dir); got != 3 || !f.hasRecord(t, r) {
			t.Fatalf("%s: %d of 3 rows left, undo record kept %v; want all of them and the record:\n%s", when, got, f.hasRecord(t, r), f.logs)
		}
	}
	t.Run("a root that was bare at the start", func(t *testing.T) {
		f := newStorageFixture(t, 0)
		bare := f.disks[f.root]
		f.disks[f.root] = diskNAS
		f.fill(t, f.root, 3)
		r := f.retain(t, f.root, "film.dat")
		f.open(t, r)
		keeps(t, f, f.root, r, "mounted")
		f.now = f.now.Add(2 * time.Hour)
		f.unmount(t, f.root)
		f.disks[f.root] = bare
		for range 2 {
			keeps(t, f, f.root, r, "gone again")
		}
		if f.logged("INFO", backText) != 0 {
			t.Errorf("the bare mountpoint was reported as the storage being back:\n%s", f.logs)
		}
		if got := f.logged("WARN", awayText, storageChanged); got != 1 {
			t.Errorf("%d warnings that this will not clear, want 1:\n%s", got, f.logs)
		}
	})
	t.Run("one library in place of another", func(t *testing.T) {
		f := newStorageFixture(t, 0)
		mustWrite(t, filepath.Join(f.root, "first-library.dat"))
		f.pass(t)
		back := f.unmount(t, f.root)
		f.disks[f.root] = diskNAS
		f.fill(t, f.root, 3)
		r := f.retain(t, f.root, "film.dat")
		f.open(t, r)
		keeps(t, f, f.root, r, "the second library")
		f.now = f.now.Add(2 * time.Hour)
		moveOut(t, f.root)
		back()
		keeps(t, f, f.root, r, "the first library again")
	})
	late := []struct {
		name string
		disk string // of the mount that appears over the ordinary folder
		seen bool   // whether the mount table lists it
	}{
		{"a mount over a folder", "disk-late", true},
		{"a mount of the same filesystem over a folder", diskRoot, true},
		{"only the device is another", "disk-late|" + diskRoot, false},
		{"only the filesystem is another", diskRoot + "|disk-late", false},
	}
	for _, c := range late {
		t.Run(c.name, func(t *testing.T) {
			f := newStorageFixture(t, 0)
			f.fill(t, f.root, 1)
			if err := os.Mkdir(f.dir, 0o755); err != nil {
				t.Fatal(err)
			}
			f.rewalk(t)
			f.disks[f.dir], f.inodes[f.dir], f.mounted[f.dir] = c.disk, "-mounted", c.seen
			f.fill(t, f.dir, 3)
			// The record was there from the start, so no swap says anything about the mount:
			// only the pass that lists it does.
			r := f.retain(t, f.dir, "film.dat")
			r.ExpiresAt = f.now.Add(time.Hour).Unix()
			if err := f.ts.Retain(context.Background(), r); err != nil {
				t.Fatal(err)
			}
			keeps(t, f, f.dir, r, "mounted")
			f.now = f.now.Add(2 * time.Hour)
			moveOut(t, f.dir)
			f.disks[f.dir], f.inodes[f.dir], f.mounted[f.dir] = diskRoot, "", false
			for range 2 {
				keeps(t, f, f.dir, r, "gone again")
			}
			if got := f.logged("WARN", awayText); got != 1 {
				t.Errorf("%d warnings, want 1:\n%s", got, f.logs)
			}
		})
	}
}

// A mount that appears where the walk never listed is seen by the swap that retains an original
// there, and is one point however deep the swap was.
func TestStorage_AMountOnlyASwapHasSeenIsRemembered(t *testing.T) {
	for _, disk := range []string{"disk-late", diskRoot} {
		t.Run(disk, func(t *testing.T) {
			f := newStorageFixture(t, 3)
			made := filepath.Join(f.dir, "made-since")
			r := f.retain(t, filepath.Join(made, "2020", "x"), "film.dat")
			f.disks[made], f.inodes[made], f.mounted[made] = disk, "-mounted", true
			f.open(t, r)
			f.now = f.now.Add(2 * time.Hour)
			f.unmount(t, made)
			f.disks[made], f.inodes[made], f.mounted[made] = diskRoot, "", false
			f.pass(t)
			if !f.hasRecord(t, r) {
				t.Error("the undo record of an original on a mount that appeared after the start was dropped when that mount went away")
			}
			// Asked last: the question itself would have remembered the mount while it was there.
			if at, _ := f.eng.storage.check(filepath.Dir(r.SourcePath)); at != made {
				t.Errorf("the mount is reported at %q, want where it is mounted, %s", at, made)
			}
		})
	}
}

// What the walk saw is the start, not what is there when the engine is given it: the encoder
// checks and the store's migrations run in between.
func TestStorage_AMountLostBetweenTheWalkAndTheEngineIsAway(t *testing.T) {
	f := prepareStorageFixture(t, 3)
	r := f.retain(t, f.nas, "film.dat")
	mount := f.unmount(t, f.nas)
	f.start(t)
	f.pass(t)
	if got := f.rows(t, f.nas); got != 3 || !f.hasRecord(t, r) {
		t.Errorf("%d of 3 rows left, undo record kept %v; want all of them and the record", got, f.hasRecord(t, r))
	}
	mount()
	f.pass(t)
	if got := f.logged("INFO", backText, "path="+f.nas+" "); got != 1 {
		t.Errorf("%d lines say the storage the walk saw is back, want 1:\n%s", got, f.logs)
	}
}

// Storage the owner excluded is not asked about by a pass, so it cannot hold one up, and is not
// warned about. A record in it is kept without a word from the storage: nothing reads that folder.
func TestStorage_AnExcludedMountIsLeftAlone(t *testing.T) {
	f := newStorageFixture(t, 3, func(f *storageFixture, c *config.Config) { c.ExcludePaths = []string{"nas"} })
	f.inspect = func(p string) error {
		if p == f.nas || strings.HasPrefix(p, f.nas+"/") {
			t.Errorf("a pass asked the host about %s, which is excluded", p)
		}
		return nil
	}
	r := f.retain(t, f.nas, "film.dat")
	f.unmount(t, f.nas)
	f.disks[f.nas] = diskRoot
	for range 2 {
		f.pass(t)
	}
	if !f.hasRecord(t, r) {
		t.Error("the undo record of an original on an excluded mount that is away was dropped")
	}
	if strings.Contains(f.logs.String(), awayText) {
		t.Errorf("the owner was warned about storage they excluded:\n%s", f.logs)
	}
	if got := f.logged("INFO", "this run does not read the folder", storageUncovered); got != 1 {
		t.Errorf("%d lines say why the record is kept, want 1:\n%s", got, f.logs)
	}
}

// A run for one file checks only the root it is under, so another root that has stopped
// answering does not hold it up.
func TestStorage_ARunNarrowedToOneRootLeavesTheOthersAlone(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other")
	mustWrite(t, filepath.Join(other, "film.dat"))
	f := newStorageFixture(t, 1, func(f *storageFixture, c *config.Config) {
		c.LibraryRoots = []string{f.root, other}
		f.only = []string{f.root}
	})
	f.inspect = func(p string) error {
		if p == other || strings.HasPrefix(p, other+"/") {
			t.Errorf("the pass asked the host about %s, under a root this run did not check", p)
		}
		return nil
	}
	r := f.retain(t, other, "gone.dat")
	mustRemove(t, r.RetainedPath)
	f.pass(t)
	if !f.hasRecord(t, r) {
		t.Error("the undo record of a missing original under a root this run did not check was dropped")
	}
	if got := f.logged("INFO", "this run does not read the folder", storageUnchecked); got != 1 {
		t.Errorf("%d lines say that this run did not check the root, want 1:\n%s", got, f.logs)
	}
}

// A mount the walk declined for another reason, here a second view of a folder it had already
// listed, was never the library's storage: no change in it is news.
func TestStorage_AMountTheWalkDeclinedIsLeftAlone(t *testing.T) {
	f := newStorageFixture(t, 3, func(f *storageFixture, _ *config.Config) {
		f.sameAs = map[string]string{f.nas: f.dir}
	})
	if _, covered := f.walk.Storage.Directory(f.nas); covered {
		t.Fatal("the fixture's second view of a folder was covered")
	}
	f.pass(t)
	if strings.Contains(f.logs.String(), "this run does not read the folder") {
		t.Errorf("a mount holdfast does not read was reported with no record in it to keep:\n%s", f.logs)
	}
	r := f.retain(t, f.nas, "film.dat")
	mustRemove(t, r.RetainedPath)
	f.pass(t)
	if !f.hasRecord(t, r) {
		t.Error("the undo record of an original under a mount the walk declined was dropped")
	}
	if strings.Contains(f.logs.String(), awayText) {
		t.Errorf("a mount holdfast does not read was reported as storage that went away:\n%s", f.logs)
	}
}

// A folder an exclusion reaches is not read either when it was not there for the walk to meet.
func TestStorage_AnExcludedFolderTheWalkNeverMetKeepsItsRecord(t *testing.T) {
	f := newStorageFixture(t, 1, func(_ *storageFixture, c *config.Config) { c.ExcludePaths = []string{"later"} })
	r := f.retain(t, filepath.Join(f.root, "later"), "film.dat")
	mustRemove(t, r.RetainedPath)
	f.pass(t)
	if !f.hasRecord(t, r) {
		t.Error("the undo record of a missing original in a folder holdfast does not read was dropped")
	}
}

// A pattern that reaches the retention area itself says nothing about the folder it is in.
func TestStorage_AnExcludedRetentionAreaDoesNotKeepADeletedOriginalsRecord(t *testing.T) {
	f := newStorageFixture(t, 1, func(_ *storageFixture, c *config.Config) { c.ExcludePaths = []string{"**/" + UndoDirName} })
	r := f.retain(t, f.dir, "film.dat")
	mustRemove(t, r.RetainedPath)
	f.pass(t)
	if f.hasRecord(t, r) {
		t.Error("the record of a deleted original was kept")
	}
}

// A folder deleted and made again is another inode of the same storage. The mount table is what
// tells it from a mount, so nothing is concluded until that has been read, and it is asked once.
func TestStorage_AFolderMadeAgainIsAnOrdinaryFolder(t *testing.T) {
	f := newStorageFixture(t, 3)
	back := moveOut(t, f.dir)
	f.inodes[f.dir], f.table = "-again", startup.ErrMountInfoUnavailable
	f.pass(t)
	if got := f.rows(t, f.dir); got != 3 {
		t.Errorf("%d of 3 rows left while the mount table could not be read:\n%s", got, f.logs)
	}

	f.table, f.asked = nil, 0
	back()
	for range 3 {
		f.pass(t)
	}
	if f.asked != 1 {
		t.Errorf("the mount table was asked %d times about one folder over three passes, want 1", f.asked)
	}
	moveOut(t, f.dir)
	mustWrite(t, filepath.Join(f.dir, "other.dat"))
	f.pass(t)
	if got := f.rows(t, f.dir); got != 0 {
		t.Errorf("%d rows left for files deleted from the folder, want 0:\n%s", got, f.logs)
	}
}

// A directory whose storage cannot be read is not a directory known to be on the right one.
func TestStorage_AFolderWhoseStorageCannotBeReadIsNotEvidence(t *testing.T) {
	f := newStorageFixture(t, 3)
	r := f.retain(t, f.dir, "film.dat")
	moveOut(t, f.dir)
	f.inspect = staleAt(f.dir)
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

// `holdfast restore` runs on its own and has nothing recorded to compare with. Only the very
// file the swap left beside the original shows it the right storage.
func TestStorage_ARestoreDropsARecordOnlyBesideTheFileTheSwapLeft(t *testing.T) {
	cases := []struct {
		name string
		away func(t *testing.T, r store.Retained)
	}{
		{"nothing there", func(*testing.T, store.Retained) {}},
		{"another file at its path", func(t *testing.T, r store.Retained) { mustWrite(t, r.SwappedPath) }},
		{"a path that cannot be read", func(t *testing.T, r store.Retained) {
			if err := os.Symlink(r.SwappedPath, r.SwappedPath); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, r := newSwappedFixture(t)
			moveOut(t, f.newRoot)
			c.away(t, r)
			_, err := f.u.Restore(context.Background(), r.SourcePath)
			if !errors.Is(err, ErrRetentionStorageAway) || !strings.Contains(err.Error(), "the record is kept") {
				t.Errorf("Restore error = %v, want ErrRetentionStorageAway saying the record is kept", err)
			}
			if !f.kept(t, r.SourcePath) {
				t.Error("a restore with nothing to show it the right storage dropped the record")
			}
		})
	}

	t.Run("the swapped file in place", func(t *testing.T) {
		f, r := newSwappedFixture(t)
		mustRemove(t, r.RetainedPath)
		if _, err := f.u.Restore(context.Background(), r.SourcePath); !errors.Is(err, ErrUnrestorable) {
			t.Errorf("Restore error = %v, want ErrUnrestorable", err)
		}
		if f.kept(t, r.SourcePath) {
			t.Error("the record of an original deleted from beside its swapped file was kept")
		}
	})

	// The storage was away for the first look and came back before the swapped file was asked for.
	t.Run("the original back at the last look", func(t *testing.T) {
		f, r := newSwappedFixture(t)
		mustRemove(t, r.RetainedPath)
		f.u.beforeLastLook = func() { mustWrite(t, r.RetainedPath) }
		if _, err := f.u.Restore(context.Background(), r.SourcePath); !errors.Is(err, ErrRetentionStorageAway) {
			t.Errorf("Restore error = %v, want ErrRetentionStorageAway", err)
		}
		if !f.kept(t, r.SourcePath) {
			t.Error("the record of an original that is there was dropped")
		}
	})
}

// newSwappedFixture is an expired retention with the original and the file the swap left both on
// disk, the second under the fingerprint its record names.
func newSwappedFixture(t *testing.T) (*unrootedFixture, store.Retained) {
	t.Helper()
	f := newUnrootedFixture(t)
	r := f.retain(t, filepath.Join(f.newRoot, "film.mkv"), true)
	r.SwappedFingerprint = probe.Fingerprint(r.SwappedPath)
	if err := f.st.Retain(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return f, r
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

// open records r as the swap that just retained it would, its undo window opening now.
func (f *storageFixture) open(t *testing.T, r store.Retained) {
	t.Helper()
	if err := f.eng.undo().record(context.Background(), r.SourcePath, r.SwappedPath, r.RetainedPath, 1); err != nil {
		t.Fatal(err)
	}
}

// rewalk starts the fixture's engine again, as a new process would, over the library as it is.
func (f *storageFixture) rewalk(t *testing.T) {
	t.Helper()
	f.walk = startup.Run(startup.Check{
		Roots: []string{f.root}, StateDir: t.TempDir(), IsMediaFile: func(string) bool { return false }, Platform: f,
	})
	next := New(f.eng.Cfg, f.eng.Probe, f.eng.Enc, f.ts, f.eng.Log)
	next.undoNow, next.storage.host = f.eng.undoNow, f.eng.storage.host
	f.eng = next
	f.start(t)
}

func staleAt(dir string) func(string) error {
	return func(p string) error {
		if p == dir {
			return errors.New("stale file handle")
		}
		return nil
	}
}

func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}
