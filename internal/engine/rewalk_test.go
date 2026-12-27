package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// Folders made after the start (rewalk.go), through real passes. A film here is a file with a
// source's name and no video in it: a pass that finds one writes it a ledger row, whatever the
// probe then says, and a pass that does not find one writes none.

const leftOutText = "a library folder is left out of the scan"

// rewalkRig is an engine over a started library holding root/tv/old.mkv, its first pass done.
type rewalkRig struct {
	*mountable
	eng  *Engine
	ts   *testStore
	logs *lockedBuffer
	root string
	// onList, when non-nil, is called after each listing a walk makes.
	onList func(dir string)
	mu     sync.Mutex
	listed map[string]int
}

func newRewalkRig(t *testing.T, mutate func(*config.Config)) *rewalkRig {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &rewalkRig{mountable: newMountable(), root: root, listed: map[string]int{}}
	r.eng, r.ts = buildEngineAndStore(t, "no-ffmpeg-is-run", "no-ffprobe-is-run", root, nil, func(c *config.Config) {
		c.HistoryRetentionRows = 1
		if mutate != nil {
			mutate(c)
		}
	})
	r.logs = captureLogs(r.eng)
	r.eng.storage.host = func() startup.Platform { return opened{r.mountable} }
	r.film(t, "tv/old.mkv")
	startOver(t, r.eng, root, r)
	r.pass(t)
	return r
}

func (r *rewalkRig) ReadDir(dir string) (startup.Info, []startup.Entry, error) {
	info, ents, err := r.mountable.ReadDir(dir)
	r.mu.Lock()
	r.listed[dir]++
	then := r.onList
	r.mu.Unlock()
	if then != nil {
		then(dir)
	}
	return info, ents, err
}

// film writes one film and returns its path.
func (r *rewalkRig) film(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(r.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path)
	return path
}

func (r *rewalkRig) pass(t *testing.T) {
	t.Helper()
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// found checks that a pass did, or did not, find each film.
func (r *rewalkRig) found(t *testing.T, when string, want bool, films ...string) {
	t.Helper()
	for _, f := range films {
		if _, row := ledgerRowFor(t, r.ts, f); row != want {
			t.Errorf("%s: %s was found %v, want %v:\n%s", when, f, row, want, r.logs)
		}
	}
}

// said counts the log lines at a level about a path, "" for any level, starting with text.
func (r *rewalkRig) said(t *testing.T, level, path, text string) int {
	t.Helper()
	n := 0
	for _, rec := range jsonRecords(t, r.logs.String()) {
		msg, _ := rec["msg"].(string)
		if (level == "" || rec["level"] == level) && rec["path"] == path && len(msg) >= len(text) && msg[:len(text)] == text {
			n++
		}
	}
	return n
}

func TestRewalk_AFolderMadeBetweenPassesIsFoundByTheNext(t *testing.T) {
	r := newRewalkRig(t, nil)
	r.found(t, "first pass", true, filepath.Join(r.root, "tv/old.mkv"))
	film := r.film(t, "tv/new show/season 1/e1.mkv")
	clear(r.listed)
	engineListed := 0
	r.eng.readDirFn = func(dir string) ([]os.DirEntry, error) { engineListed++; return os.ReadDir(dir) }
	r.pass(t)
	r.found(t, "second pass", true, film)

	// One listing of each folder for the whole pass, the walk, the sweep and the scan together.
	if engineListed != 0 || len(r.listed) != 4 {
		t.Errorf("the walk listed %v and the scan %d more folders, want 4 and none", r.listed, engineListed)
	}
	for dir, n := range r.listed {
		if n != 1 {
			t.Errorf("%s was listed %d times in one pass", dir, n)
		}
	}

	// A film deleted from it is an ordinary deletion, and its row goes.
	second := r.film(t, "tv/new show/season 1/e2.mkv")
	r.pass(t)
	mustRemove(t, film)
	r.pass(t)
	r.found(t, "deleted", false, film)
	r.found(t, "deleted", true, second)
}

// Rows go by the name a folder is read by. A link that sorts before it, made between two passes,
// must not rename it: an original the operator restored would be a new file to the next pass.
func TestRewalk_ALinkThatSortsFirstDoesNotRenameAFolder(t *testing.T) {
	r := newRewalkRig(t, nil)
	tv, link := filepath.Join(r.root, "tv"), filepath.Join(r.root, "a-tv")
	old := r.film(t, "tv/restored.mkv") // no pass has seen it yet
	if _, err := r.ts.RecordSkip(t.Context(), old, probe.Fingerprint(old), SkipRestoredOriginal, store.Decision{}, "", store.SourceFacts{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tv, link); err != nil {
		t.Fatal(err)
	}
	kept := func(when string, also string) {
		t.Helper()
		r.pass(t)
		r.found(t, when, true, also)
		r.found(t, when, false, filepath.Join(link, filepath.Base(old)), filepath.Join(link, filepath.Base(also)))
		if row, _ := ledgerRowFor(t, r.ts, old); row.Outcome.Reason != SkipRestoredOriginal {
			t.Errorf("%s: the restored original's row says %q", when, row.Outcome.Reason)
		}
	}
	kept("linked", r.film(t, "tv/new.mkv"))

	// Also where the folder itself was made again since the last pass, with its files moved over.
	aside := filepath.Join(r.root, "z-aside")
	for _, err := range []error{os.Rename(tv, aside), os.Mkdir(tv, 0o755), os.Rename(filepath.Join(aside, filepath.Base(old)), old)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	kept("made again", r.film(t, "tv/newer.mkv"))

	// The name goes. The files are read under the one that is left, and judged as new ones.
	if err := os.Rename(tv, filepath.Join(r.root, "shows")); err != nil {
		t.Fatal(err)
	}
	r.pass(t)
	r.found(t, "renamed", true, filepath.Join(r.root, "shows", filepath.Base(old)))
}

// Storage a start would refuse the run for is left out, said once, and holds up nothing else.
func TestRewalk_AnUndeclaredMountIsLeftOutAndSaidOnce(t *testing.T) {
	r := newRewalkRig(t, nil)
	nas := filepath.Join(r.root, "nas")
	onNAS := r.film(t, "nas/films/a.mkv")
	r.mount(nas, "nfs4")
	beside := r.film(t, "movies/b.mkv")
	for range 3 {
		r.pass(t)
	}
	r.found(t, "mounted", false, onNAS)
	r.found(t, "mounted", true, beside)
	if all, warned := r.said(t, "", nas, leftOutText), r.said(t, "WARN", nas, leftOutText); all != 1 || warned != 1 {
		t.Errorf("over three passes %d lines and %d warnings, want one warning:\n%s", all, warned, r.logs)
	}
	for _, rec := range jsonRecords(t, r.logs.String()) {
		if rec["path"] == nas && rec["declaration"] != nas {
			t.Errorf("the warning does not carry the declaration: %v", rec)
		}
	}
	// A file submitted there is refused too, and that is not a second warning.
	submit(t, r.eng, onNAS)
	r.found(t, "submitted", false, onNAS)
	if n := r.said(t, "WARN", nas, ""); n != 1 {
		t.Errorf("%d warnings about %s once a file there was submitted, want the one", n, nas)
	}

	r.unmount(nas)
	r.pass(t)
	r.found(t, "unmounted", true, onNAS)
	if n := r.said(t, "INFO", nas, "a library folder that was left out is read again"); n != 1 {
		t.Errorf("%d lines say that %s is read again, want one", n, nas)
	}
}

// A mount that arrives in a new folder is read, and from then on held to like one the start met:
// while it is away nothing in its bare mountpoint is taken for the library and no row is
// dropped, and it is read again once it is back.
func TestRewalk_AMountThatArrivesLeavesAndReturns(t *testing.T) {
	r := newRewalkRig(t, nil)
	disk := filepath.Join(r.root, "disk")
	a, b, c := r.film(t, "disk/a.mkv"), r.film(t, "disk/b.mkv"), r.film(t, "disk/films/c.mkv")
	r.mount(disk, "ext4")
	r.pass(t)
	r.found(t, "arrived", true, a, b, c)

	back := moveOut(t, disk)
	r.unmount(disk)
	stray := r.film(t, "disk/stray.mkv")
	r.pass(t)
	r.pass(t)
	r.found(t, "away", true, a, b, c)
	r.found(t, "away", false, stray)
	if all, out := r.said(t, "WARN", disk, ""), r.said(t, "", disk, leftOutText); all != 1 || out != 1 {
		t.Errorf("%d warnings about %s and %d lines that it is left out over two passes, want one each:\n%s", all, disk, out, r.logs)
	}

	mustRemove(t, stray)
	back()
	r.mount(disk, "ext4")
	d := r.film(t, "disk/films/d.mkv")
	r.pass(t)
	r.found(t, "back", true, a, b, c, d)

	// Two storages have been seen there, so a missing file proves nothing until a restart.
	mustRemove(t, a)
	r.pass(t)
	r.found(t, "deleted", true, a)
}

// A mount over a folder the start covered is not what the start accepted, local or not.
func TestRewalk_AMountOverACoveredFolderWaitsForARestart(t *testing.T) {
	r := newRewalkRig(t, nil)
	tv := filepath.Join(r.root, "tv")
	r.mount(tv, "ext4")
	film := r.film(t, "tv/new.mkv")
	r.pass(t)
	r.pass(t)
	r.found(t, "mounted over", false, film)
	if all, out := r.said(t, "WARN", tv, ""), r.said(t, "", tv, leftOutText); all != 1 || out != 1 {
		t.Errorf("%d warnings about %s and %d lines that it is left out, want one each:\n%s", all, tv, out, r.logs)
	}
}

func TestRewalk_AnExcludedFolderStaysOut(t *testing.T) {
	r := newRewalkRig(t, func(c *config.Config) { c.ExcludePaths = []string{"**/samples/**"} })
	film := r.film(t, "tv/new/samples/s.mkv")
	beside := r.film(t, "tv/new/e1.mkv")
	r.pass(t)
	r.found(t, "excluded", false, film)
	r.found(t, "excluded", true, beside)
	samples := filepath.Dir(film)
	if r.listed[samples] != 0 || r.said(t, "WARN", samples, "") != 0 {
		t.Errorf("the excluded folder was listed %d times and warned of %d times", r.listed[samples], r.said(t, "WARN", samples, ""))
	}
}

// A root that lists nothing and did before is left out until it holds something: nothing on it
// is taken as deleted, and one warning says so.
func TestRewalk_AnEmptiedRootIsLeftOutUntilItHoldsSomething(t *testing.T) {
	r := newRewalkRig(t, nil)
	old := filepath.Join(r.root, "tv/old.mkv")
	second := r.film(t, "tv/second.mkv")
	r.pass(t)
	back := moveOut(t, r.root)
	r.pass(t)
	r.pass(t)
	r.found(t, "emptied", true, old, second)
	if cov := r.eng.coverage.Load(); len(cov.dirs) != 0 {
		t.Errorf("an emptied root is still covered: %v", cov.dirs)
	}
	if n := r.said(t, "WARN", r.root, ""); n != 1 {
		t.Errorf("%d warnings about the emptied root, want one:\n%s", n, r.logs)
	}
	back()
	film := r.film(t, "movies/new.mkv")
	r.pass(t)
	r.found(t, "back", true, old, second, film)
}

// Submissions run while a walk does. They go by the coverage in force, and the walk's
// replaces it whole.
func TestRewalk_SubmissionsDuringTheWalk(t *testing.T) {
	r := newRewalkRig(t, nil)
	var films []string
	for _, name := range []string{"tv/a/1.mkv", "tv/b/2.mkv", "movies/3.mkv", "movies/x/y/4.mkv"} {
		films = append(films, r.film(t, name))
	}
	var submitted sync.WaitGroup
	var once sync.Once
	r.onList = func(dir string) {
		once.Do(func() {
			submitted.Add(1)
			go func() {
				defer submitted.Done()
				submit(t, r.eng, films...) // on as many workers as there are films
			}()
			submitted.Wait() // the walk holds nothing they need
			for _, f := range films {
				if _, row := ledgerRowFor(t, r.ts, f); !row {
					t.Errorf("%s was not processed while a walk was under way", f)
				}
			}
		})
	}
	stop := make(chan struct{})
	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-stop:
				return
			default:
				r.eng.HealthSources(nil, func(string) bool { return true })
			}
		}
	}()
	r.pass(t)
	close(stop)
	readers.Wait()
	r.found(t, "submitted", true, films...)
	for _, f := range films {
		if !slices.Contains(r.eng.coverage.Load().dirs, filepath.Dir(f)) {
			t.Errorf("%s is not covered after the pass", filepath.Dir(f))
		}
	}
}

// A shutdown during a walk ends the pass there: nothing the walk had found is published, and
// nothing is offered.
func TestRewalk_AShutdownDuringTheWalkPublishesNothing(t *testing.T) {
	r := newRewalkRig(t, nil)
	film := r.film(t, "a-first/new.mkv")
	was := r.eng.coverage.Load()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.onList = func(dir string) {
		if dir == filepath.Dir(film) {
			cancel()
		}
	}
	r.eng.readDirFn = func(dir string) ([]os.DirEntry, error) {
		t.Errorf("the pass went on to %s", dir)
		return os.ReadDir(dir)
	}
	ended := make(chan error, 1)
	go func() { ended <- r.eng.RunOneshot(ctx) }()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the pass ended with %v, want %v", err, context.Canceled)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the pass did not end")
	}
	if r.eng.coverage.Load() != was {
		t.Error("an interrupted walk was published")
	}
	r.found(t, "interrupted", false, film)
	r.onList, r.eng.readDirFn = nil, nil
	r.pass(t)
	r.found(t, "the next pass", true, film)
}

// The whole way, with a real encode: a film in a folder made while serve runs is replaced.
func TestRewalk_AFilmInANewFolderIsEncodedByTheNextPass(t *testing.T) {
	eng, ts, rec, _, root := storageRig(t, []string{"tv"}, nil)
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	src := rec.source(t, filepath.Join(root, "tv", "new show", "e1.mkv"))
	if err := eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !ledgerHas(t, ts, store.Done, "e1.mkv") || codecOf(t, eng.Probe.FFprobe, src) != "hevc" {
		t.Error("a film in a folder made between two passes was not encoded by the second")
	}
}

// lateMount mounts storage at a path no pass has read, with n films and an expired undo record.
func (f *storageFixture) lateMount(t *testing.T, disk string, n int) (string, store.Retained) {
	t.Helper()
	late := filepath.Join(f.root, "late")
	if err := os.MkdirAll(late, 0o755); err != nil {
		t.Fatal(err)
	}
	f.disks[late], f.inodes[late], f.mounted[late] = disk, "-mounted", true
	f.fill(t, late, n)
	r := f.retain(t, late, "film.dat")
	r.ExpiresAt = f.now.Add(time.Hour).Unix() // open until a case lets the time go by
	if err := f.ts.Retain(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	return late, r
}

// A mount a walk accepted is known to the guard from then on: present, a missing file on it is a
// deletion, and away, everything beneath it is kept, although no pass covers it then.
func TestRewalk_AnAcceptedMountIsHeldToAsTheStartsAre(t *testing.T) {
	for _, disk := range []string{"disk-late", diskRoot} {
		t.Run(disk, func(t *testing.T) {
			f := newStorageFixture(t, 3)
			late, r := f.lateMount(t, disk, 4)
			// The undo window can ask about it before the walk of the same pass has met it.
			if _, why := f.eng.storage.check(late); why != storageOther {
				t.Fatalf("before a walk the mount is judged %q, want %q", why, storageOther)
			}
			f.pass(t)
			if at, why := f.eng.storage.check(late); why != "" {
				t.Fatalf("accepted by a pass, it is still held at %s: %s", at, why)
			}
			mustRemove(t, fileIn(late, 0))
			f.pass(t)
			if got := f.rows(t, late); got != 3 {
				t.Errorf("%d rows after one of 4 files was deleted, want 3:\n%s", got, f.logs)
			}

			f.now = f.now.Add(2 * time.Hour)
			mount := f.unmount(t, late)
			f.mounted[late] = false
			for range 2 {
				f.pass(t)
				if got := f.rows(t, late); got != 3 || !f.hasRecord(t, r) {
					t.Fatalf("away: %d of 3 rows left, undo record kept %v; want all of them and the record:\n%s", got, f.hasRecord(t, r), f.logs)
				}
			}
			if got := f.logged("WARN", awayText, "path="+late+" "); got != 1 {
				t.Errorf("%d warnings that %s is away, want one:\n%s", got, late, f.logs)
			}

			mount()
			f.mounted[late] = true
			mustRemove(t, fileIn(late, 1))
			f.pass(t)
			if got := f.rows(t, late); got != 2 || f.hasRecord(t, r) {
				t.Errorf("back: %d rows, undo record kept %v; want 2 and the record released:\n%s", got, f.hasRecord(t, r), f.logs)
			}
		})
	}
}

// Where a missing file may have been on something else than the mount, accepting it proves nothing.
func TestRewalk_AnAcceptedMountDoesNotAnswerForWhatWasThereBefore(t *testing.T) {
	for name, before := range map[string]func(t *testing.T, f *storageFixture, late string){
		"other storage": func(_ *testing.T, f *storageFixture, late string) {
			f.disks[late], f.inodes[late], f.mounted[late] = "disk-first", "-first", true
		},
		"a folder it hides": func(_ *testing.T, f *storageFixture, late string) {
			f.disks[late], f.inodes[late], f.mounted[late] = diskRoot, "", false
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStorageFixture(t, 3)
			late := filepath.Join(f.root, "late")
			if err := os.Mkdir(late, 0o755); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(late, "first.dat"))
			before(t, f, late)
			f.eng.storage.check(late) // as the swap of a submitted file does
			late, r := f.lateMount(t, "disk-late", 3)
			f.pass(t)
			f.now = f.now.Add(2 * time.Hour)
			mustRemove(t, fileIn(late, 0))
			mustRemove(t, r.RetainedPath)
			f.pass(t)
			if got := f.rows(t, late); got != 3 || !f.hasRecord(t, r) {
				t.Errorf("%d of 3 rows left, undo record kept %v; want all of them and the record:\n%s", got, f.hasRecord(t, r), f.logs)
			}
		})
	}
}

// The drive that holds a link goes away, and the folder it led to is still there. Read under its
// own name, what the operator restored or withheld by the link's name would be a new file.
func TestRewalk_ALinkOnADriveThatIsAwayKeepsItsName(t *testing.T) {
	for _, bare := range []bool{true, false} {
		t.Run(fmt.Sprintf("bare mountpoint %v", bare), func(t *testing.T) {
			r := newRewalkRig(t, nil)
			drive := filepath.Join(r.root, "a-links")
			link := filepath.Join(drive, "films")
			own := r.film(t, "films/restored.mkv")
			named := filepath.Join(link, "restored.mkv")
			if err := errors.Join(os.Mkdir(drive, 0o755), os.Symlink(filepath.Dir(own), link)); err != nil {
				t.Fatal(err)
			}
			r.mount(drive, "ext4")
			if _, err := r.ts.RecordSkip(t.Context(), named, probe.Fingerprint(own), SkipRestoredOriginal, store.Decision{}, "", store.SourceFacts{}); err != nil {
				t.Fatal(err)
			}
			r.pass(t)
			r.found(t, "read through the link", false, own)

			aside := filepath.Join(t.TempDir(), "drive")
			if err := os.Rename(drive, aside); err != nil {
				t.Fatal(err)
			}
			r.unmount(drive)
			if bare {
				if err := os.Mkdir(drive, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			other := r.film(t, "tv/other.mkv")
			r.pass(t)
			r.pass(t)
			r.found(t, "away", false, own)
			r.found(t, "away", true, other)
			if n := r.said(t, "WARN", filepath.Dir(own), leftOutText); n != 1 {
				t.Errorf("%d warnings that %s is left out, want one:\n%s", n, filepath.Dir(own), r.logs)
			}

			if bare {
				mustRemove(t, drive)
			}
			if err := os.Rename(aside, drive); err != nil {
				t.Fatal(err)
			}
			r.mount(drive, "ext4")
			fresh := r.film(t, "films/fresh.mkv")
			r.pass(t)
			r.found(t, "back", true, filepath.Join(link, filepath.Base(fresh)))
			r.found(t, "back", false, own, fresh)
			if row, _ := ledgerRowFor(t, r.ts, named); row.Outcome.Reason != SkipRestoredOriginal {
				t.Errorf("the restored original's row says %q", row.Outcome.Reason)
			}
		})
	}
}

// A root that the start read through a link in another root, and that is read by its own name
// since, is judged like any other root.
func TestRewalk_ARootReadByItsOwnNameSinceIsKnownToTheGuard(t *testing.T) {
	var link string
	f := newStorageFixture(t, 3, func(f *storageFixture, c *config.Config) {
		first := filepath.Join(filepath.Dir(f.root), "first")
		link = filepath.Join(first, "link")
		if err := errors.Join(os.MkdirAll(first, 0o755), os.Symlink(f.root, link)); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(first, "beside.dat"))
		c.LibraryRoots = []string{first, f.root}
	})
	mustRemove(t, link)
	f.pass(t)
	mustRemove(t, fileIn(f.root, 0))
	f.pass(t)
	if at, why := f.eng.storage.check(f.root); why != "" {
		t.Errorf("the root is held at %s: %s", at, why)
	}
	if got := f.rows(t, f.root); got != 2 {
		t.Errorf("%d rows after one of 3 files was deleted, want 2:\n%s", got, f.logs)
	}
	f.unmount(t, f.root)
	f.pass(t)
	if got := f.rows(t, f.root); got != 2 {
		t.Errorf("%d of 2 rows left once the root was away:\n%s", got, f.logs)
	}
}

// Where that link's own root is away, the root it led to is left out and that is said: at the start
// it was read, so nothing the start said covers it.
func TestRewalk_ARootWhoseNameIsAwayIsSaidToBeLeftOut(t *testing.T) {
	var first, link string
	f := newStorageFixture(t, 1, func(f *storageFixture, c *config.Config) {
		first = filepath.Join(filepath.Dir(f.root), "first")
		link = filepath.Join(first, "link")
		if err := errors.Join(os.MkdirAll(first, 0o755), os.Symlink(f.root, link)); err != nil {
			t.Fatal(err)
		}
		c.LibraryRoots = []string{first, f.root}
	})
	f.unmount(t, first)
	f.pass(t)
	f.pass(t)
	if n := f.logged("WARN", leftOutText, "it was read under "+link); n != 1 {
		t.Errorf("%d warnings that the root is left out, want one:\n%s", n, f.logs)
	}
}

// Storage A, then B, then A again before any walk has met either: a missing file may have been
// on B, so accepting A proves nothing.
func TestRewalk_AMountThatWasReplacedInBetweenIsNotAccepted(t *testing.T) {
	f := newStorageFixture(t, 3)
	late, _ := f.lateMount(t, "disk-late", 3)
	for _, disk := range []string{"disk-late", "disk-other", "disk-late"} {
		f.disks[late] = disk
		f.eng.storage.check(late)
	}
	f.pass(t)
	mustRemove(t, fileIn(late, 0))
	f.pass(t)
	if got := f.rows(t, late); got != 3 {
		t.Errorf("%d of 3 rows left:\n%s", got, f.logs)
	}
}

// Only the walk has seen a mount over a folder that is left out for it. It is gone by the next
// pass, and a file missing then may have been on it.
func TestRewalk_AMountOnlyTheWalkHasSeenIsRemembered(t *testing.T) {
	f := newStorageFixture(t, 3)
	f.pass(t)
	f.disks[f.dir], f.inodes[f.dir], f.mounted[f.dir] = "disk-late", "-mounted", true
	f.pass(t)
	delete(f.disks, f.dir)
	f.inodes[f.dir], f.mounted[f.dir] = "", false
	mustRemove(t, fileIn(f.dir, 0))
	f.pass(t)
	if got := f.rows(t, f.dir); got != 3 {
		t.Errorf("%d of 3 rows left:\n%s", got, f.logs)
	}
}

// What a place has come to prove nothing about is not looked at again: it may be a mount that no
// longer answers. A named pipe nobody writes to stands in for one, since opening it waits too.
func TestRewalk_AMountTheGuardGaveUpOnIsNotOpened(t *testing.T) {
	f := newStorageFixture(t, 1)
	late := filepath.Join(f.root, "late")
	if err := syscall.Mkfifo(late, 0o600); err != nil {
		t.Fatal(err)
	}
	f.eng.storage.update(late, func(p *storagePoint) { p.changed = true })
	answered := make(chan string, 1)
	go func() { _, why := f.eng.storage.check(late); answered <- why }()
	select {
	case why := <-answered:
		if why != storageOther {
			t.Errorf("it is judged %q, want %q", why, storageOther)
		}
	case <-time.After(10 * time.Second):
		t.Error("the guard waits for a mount that does not answer")
	}
}

// walked is an undoRig whose engine has made its first pass, and looks at mounts as a test lays them.
func walked(t *testing.T, change func(*config.Config), films ...string) *undoRig {
	t.Helper()
	r := newUndoRig(t, nil)
	for _, name := range films {
		r.rec.source(t, filepath.Join(r.root, name))
	}
	r.restart(t, change)
	r.eng.storage.host = func() startup.Platform { return opened{r.p} }
	r.scan(t)
	return r
}

func (r *undoRig) scan(t *testing.T) {
	t.Helper()
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A folder made after the start can have two names at once: a pass reads it under a link, and a
// submission uses its own. Both are one film to every question about it, as names the start met are.
func TestRewalk_AFilmHasEveryNameALaterWalkMet(t *testing.T) {
	lowBitrate := func(c *config.Config) { c.MinBitrateKbps = 1 << 30 }
	late := func(t *testing.T, change func(*config.Config)) (r *undoRig, linked, real string) {
		r = walked(t, change, "tv/old.mkv")
		linked, real = filepath.Join(r.root, "a-new", "film.mkv"), filepath.Join(r.root, "new", "film.mkv")
		if err := errors.Join(os.Mkdir(filepath.Dir(real), 0o755), os.Symlink(filepath.Dir(real), filepath.Dir(linked))); err != nil {
			t.Fatal(err)
		}
		return r, linked, real
	}
	t.Run("a verdict is not reached twice", func(t *testing.T) {
		r, linked, real := late(t, lowBitrate)
		r.rec.source(t, real)
		r.scan(t)
		if row, ok := ledgerRowFor(t, r.ts, linked); !ok || row.Outcome.Reason != SkipLowBitrate {
			t.Fatalf("the fixture's film is %s %q (found %v)", row.Status, row.Outcome.Reason, ok)
		}
		submit(t, r.eng, real)
		if row, ok := ledgerRowFor(t, r.ts, real); ok {
			t.Errorf("a film decided as %s was decided again as %s: %s %q", linked, real, row.Status, row.Outcome.Reason)
		}
	})
	t.Run("a withholding made while a pass is under way", func(t *testing.T) {
		r, linked, real := late(t, nil)
		r.scan(t)
		r.rec.source(t, real)
		r.eng.heldPaths.Store(&heldPaths{}) // what a pass reads once, and has read by now
		if _, err := r.eng.heldByName(t.Context(), linked); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ts.ExcludePath(t.Context(), real); err != nil {
			t.Fatal(err)
		}
		if r.process(t, linked); encoded(r.rec, linked) {
			t.Error("a film withheld under its folder's own name was encoded under the link's")
		}
	})
}

// A second mount of a folder, met since the start, can go away and take its mountpoint along. That is
// no removed link: what the ledger holds a film by under it still counts.
func TestRewalk_AMountReadUnderAnotherNameIsAwayWithItsMountpoint(t *testing.T) {
	for _, mount := range []bool{true, false} {
		t.Run(fmt.Sprintf("a mount %v", mount), func(t *testing.T) {
			r := walked(t, nil, "tv/old.mkv")
			second, film := filepath.Join(r.root, "z-second"), filepath.Join(r.root, "tv", "film.mkv")
			// A link stands in for the bind mount, which a test cannot make: one folder at two paths.
			if err := os.Symlink(filepath.Dir(film), second); err != nil {
				t.Fatal(err)
			}
			if mount {
				r.p.mount(second, "")
			}
			r.scan(t)
			if _, err := r.ts.ExcludePath(t.Context(), filepath.Join(second, "film.mkv")); err != nil {
				t.Fatal(err)
			}
			mustRemove(t, second)
			r.p.unmount(second)
			r.rec.source(t, film)
			r.scan(t)
			if encoded(r.rec, film) == mount {
				t.Errorf("encoded = %v, want %v:\n%s", !mount, !mount, r.logs)
			}
		})
	}
}

// A folder the start read under a link, and declined by its own name, is read under a newer link once
// the first is gone. Whether a file is gone from it is asked of the name it is read by now.
func TestRewalk_ADeletedFilmHoldsNothingUnderANameThatChanged(t *testing.T) {
	r, linked, real := twoNames(t)
	r.restart(t, nil)
	r.eng.storage.host = func() startup.Platform { return opened{r.p} }
	r.scan(t)
	deleted := filepath.Join(filepath.Dir(real), "S01E01.mkv")
	if _, err := r.ts.ExcludePath(t.Context(), deleted); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(filepath.Dir(linked)), os.Symlink(filepath.Dir(real), filepath.Join(r.root, "b"))); err != nil {
		t.Fatal(err)
	}
	r.scan(t)
	other := r.rec.source(t, filepath.Join(r.root, "films", "S01E01.mkv"))
	r.scan(t)
	if !encoded(r.rec, other) {
		t.Errorf("a deleted film holds another one with its file name:\n%s", r.logs)
	}
}
