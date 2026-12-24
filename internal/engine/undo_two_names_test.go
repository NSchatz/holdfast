package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// One film under two names: a folder and a link to it, both inside the library. Two jobs on it
// hold one link to its original between them, and its record knows it by one of the names.

// twoNames is a library whose folder tv is also reachable as a, holding one film.
func twoNames(t *testing.T) (r *undoRig, linked, real string) {
	t.Helper()
	r = newUndoRig(t, nil, "tv")
	if err := os.Symlink(filepath.Join(r.root, "tv"), filepath.Join(r.root, "a")); err != nil {
		t.Fatal(err)
	}
	real = r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	written(t, real, time.Unix(1_700_000_001, 0)) // a file written now holds a release back by itself
	return r, filepath.Join(r.root, "a", "film.mkv"), real
}

// Another job swaps the film under its other name while this one is between its link and its swap,
// and has not recorded the original yet. This one finds another file at its source and gives up. The
// ledger names nothing, so only the file at the source says whose link that is.
func TestUndoTwoNames_AJobThatGivesUpKeepsTheOtherJobsOriginal(t *testing.T) {
	r, linked, real := twoNames(t)
	sum, key := sha256f(t, real), probe.Fingerprint(real)
	r.restart(t, nil)
	other, link := r.eng.undo(), ""
	r.eng.hookAfterRetain = func(string) (err error) {
		link, err = other.retain(context.Background(), linked, key)
		r.replace(t, linked)
		return err
	}
	r.process(t, real)
	if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Status != store.Failed || link == "" {
		t.Fatalf("the fixture's job is %s (found %v), want it given up", row.Status, ok)
	}
	if !exists(link) || sha256f(t, link) != sum {
		t.Fatalf("the original is gone: %s", link)
	}
	if err := other.record(context.Background(), linked, linked, link, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.Restore(context.Background(), linked); err != nil || sha256f(t, real) != sum {
		t.Errorf("the original did not come back: %v", err)
	}
}

// Two jobs of one process on one film write a working file each and take turns at the swap. The one
// that waited then finds the other's record, and leaves the film alone.
func TestUndoTwoNames_TwoJobsTakeTurns(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	r.restart(t, nil)

	both, outs := make(chan struct{}), make(chan string, 2)
	var encoding, retaining atomic.Int32
	r.eng.Enc = EncoderFunc(func(ctx context.Context, from, to string, props *probe.VideoProps) error {
		outs <- filepath.Base(to)
		if encoding.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(s0163Guard):
			return errors.New("the two jobs never encoded together")
		}
		return r.rec.Encode(ctx, from, to, props)
	})
	waiting, overlapped := newCloseOnce(), newCloseOnce()
	r.eng.hookTargetWait = func(string) { waiting.close() }
	r.eng.hookAfterRetain = func(string) error {
		if retaining.Add(1) > 1 {
			overlapped.close()
			return nil
		}
		select {
		case <-waiting.ch:
		case <-overlapped.ch:
			t.Error("both jobs were between their link and their swap at once")
		case <-time.After(s0163Guard):
			t.Error("the second job never came to the swap")
		}
		return nil
	}
	done := make(chan error, 2)
	for i, f := range []string{linked, real} {
		go func() { done <- r.eng.ProcessFile(context.Background(), []string{"w0", "w1"}[i], f) }()
	}
	if err := errors.Join(<-done, <-done); err != nil {
		t.Fatal(err)
	}
	if a, b := <-outs, <-outs; strings.EqualFold(a, b) {
		t.Errorf("both jobs wrote %s", a)
	}
	rec := onlyRetained(t, r.ts)
	if sha256f(t, rec.RetainedPath) != sum {
		t.Error("the record does not hold the original")
	}
	if waited := map[string]string{linked: real, real: linked}[rec.SourcePath]; waited == "" {
		t.Errorf("the record is for %s", rec.SourcePath)
	} else {
		r.skippedAsHeld(t, waited)
	}
}

// A new film waits for the earlier original whichever name its record has, and is not encoded.
func TestUndoTwoNames_ANewFilmWaitsForARecordUnderTheOtherName(t *testing.T) {
	for name, pick := range map[string]func(linked, real string) (swapped, offered string){
		"recorded by the link":        func(l, r string) (string, string) { return l, r },
		"recorded by the real folder": func(l, r string) (string, string) { return r, l },
	} {
		t.Run(name, func(t *testing.T) {
			r, linked, real := twoNames(t)
			swapped, offered := pick(linked, real)
			r.restart(t, nil)
			h := r.swap(t, swapped)
			next := r.replace(t, offered)
			r.forget()
			r.process(t, offered)
			r.waits(t, offered, next, h)
			// Nothing else in the folder waits with it.
			beside := r.rec.source(t, filepath.Join(filepath.Dir(offered), "beside.mkv"))
			r.process(t, beside)
			if codecOf(t, r.ffprobe, beside) != "hevc" {
				t.Error("another film in the folder was held back too")
			}
		})
	}
}

// Storage that ignores case gives one entry two names. A hard link beside the film stands in for
// that here: one folder, one file, and names that differ only in case.
func TestUndoTwoNames_CaseAloneIsOnePlaceOnlyForOneFile(t *testing.T) {
	r, _, real := twoNames(t)
	upper, other := filepath.Join(r.root, "a", "FILM.mkv"), filepath.Join(r.root, "tv", "Film.mkv")
	if err := errors.Join(os.Link(real, upper), os.WriteFile(other, []byte("another film"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if !sameEntry(real, upper) || sameEntry(real, other) {
		t.Errorf("one file = %v, another file = %v; want only the first to be the same entry", sameEntry(real, upper), sameEntry(real, other))
	}
	if placeKey(real) != placeKey(upper) {
		t.Error("two jobs on one entry would hold two keys")
	}
	unlocked := make(chan struct{})
	go func() { r.eng.lockSwapPaths(upper, real)(); close(unlocked) }()
	select {
	case <-unlocked:
	case <-time.After(s0163Guard):
		t.Fatal("a swap that changes only the case waits for itself")
	}
}

// The link is the window's whole promise. Without it at the swap, nothing is swapped.
func TestUndoTwoNames_NothingIsSwappedWithoutTheLink(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	for name, lose := range map[string]func(link string) error{
		// Another process took the same link under the film's other name, and gave up its swap.
		"given up under the other name": func(link string) error {
			r.eng.undo().discard(context.Background(), linked, retainedPathFor(linked, probe.Fingerprint(real)))
			if exists(link) {
				t.Error("the fixture's link is still there")
			}
			return nil
		},
		"another file in its place": func(link string) error {
			return errors.Join(os.Remove(link), os.WriteFile(link, []byte("another file"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r.restart(t, nil)
			r.forget()
			link := ""
			r.eng.hookAfterRetain = func(l string) error { link = l; return lose(l) }
			r.process(t, real)
			if link == "" || sha256f(t, real) != sum {
				t.Fatalf("link %q: the original was swapped away with nothing holding it", link)
			}
			if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
				t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipUndoRetentionFailed)
			}
			if !strings.Contains(r.logs.String(), link) {
				t.Error("the log does not name the link")
			}
			_ = os.Remove(link)
		})
	}
	r.restart(t, nil)
	r.forget()
	r.process(t, real)
	if codecOf(t, r.ffprobe, real) != "hevc" {
		t.Error("the file was not taken once nothing was wrong")
	}
}

// A record can know the folder by a link that was removed since. Nobody can say then that it does
// not name this file's link, so the link stays and the film is not swapped, until the window closes.
func TestUndoTwoNames_ARecordUnderARemovedLinkHoldsUntilItsWindowCloses(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	key := probe.Fingerprint(real)
	recorded, link := retainedPathFor(linked, key), retainedPathFor(real, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(real, link),
		r.eng.undo().record(context.Background(), linked, linked, recorded, probe.FileSize(real)),
		os.Remove(filepath.Dir(linked))); err != nil {
		t.Fatal(err)
	}
	expires := time.Unix(onlyRetained(t, r.ts).ExpiresAt, 0)
	r.restart(t, windowOff)
	r.process(t, real)
	if !exists(link) || sha256f(t, real) != sum || encoded(r.rec, real) {
		t.Fatalf("link there = %v; an original a record may promise was removed or swapped away", exists(link))
	}
	if logs := r.logs.String(); !strings.Contains(logs, linked) || !strings.Contains(logs, "after its undo window closes") {
		t.Errorf("the log names neither the record nor what ends the wait:\n%s", logs)
	}
	r.eng.undoNow = func() time.Time { return expires }
	r.eng.ReleaseExpired(context.Background())
	if n := len(retainedRows(t, r.ts)); n != 0 {
		t.Fatalf("%d record(s) after the window closed", n)
	}
	r.process(t, real)
	if codecOf(t, r.ffprobe, real) != "hevc" {
		t.Error("the film was held after its window closed")
	}
}

// With the window on, a leftover under an earlier build's name raises the same doubt. It is found
// before the encode, not after one on every scan.
func TestUndoTwoNames_DoubtAboutAnEarlierBuildsLinkCostsNoEncode(t *testing.T) {
	r, linked, real := twoNames(t)
	key := probe.Fingerprint(real)
	link := legacyRetainedPathFor(real, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(real, link),
		r.eng.undo().record(context.Background(), linked, linked, legacyRetainedPathFor(linked, key), 1),
		os.Remove(filepath.Dir(linked))); err != nil {
		t.Fatal(err)
	}
	r.restart(t, nil)
	r.process(t, real)
	if encoded(r.rec, real) || !exists(link) {
		t.Errorf("encoded = %v, link there = %v; want no encode and the link kept", encoded(r.rec, real), exists(link))
	}
	if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
		t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipUndoRetentionFailed)
	}
}

// An operator can make the retention area a link to another folder. Tidying up must not remove it:
// it is the way to every original behind it.
func TestUndoLeftover_AnAreaThatIsALinkIsNotTidiedAway(t *testing.T) {
	r := newUndoRig(t, nil, "tv", "originals")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	area := filepath.Join(filepath.Dir(src), UndoDirName)
	if err := os.Symlink(filepath.Join(r.root, "originals"), area); err != nil {
		t.Fatal(err)
	}
	link := ""
	r.eng.hookAfterRetain = func(l string) error { link = l; return errors.New("given up") }
	r.process(t, src)
	if link == "" || exists(link) {
		t.Fatalf("the fixture's job left its link %q", link)
	}
	if fi, err := os.Lstat(area); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the operator's link is gone: %v", err)
	}
}

// A record whose own folder is there, without a retention area, promises nothing about this link.
func TestUndoTwoNames_ARecordOfAFolderInSightLeavesNoDoubt(t *testing.T) {
	r := newUndoRig(t, windowOff, "tv", "films")
	src, link := r.leftover(t, retainedPathFor)
	other := filepath.Join(r.root, "films", "film.mkv")
	if err := r.eng.undo().record(context.Background(), other, other, retainedPathFor(other, probe.Fingerprint(src)), 1); err != nil {
		t.Fatal(err)
	}
	r.process(t, src)
	if codecOf(t, r.ffprobe, src) != "hevc" || exists(link) {
		t.Error("the record of another folder held the film back")
	}
}

// With the window off a leftover link is removed before the swap. One a live record names under
// the folder's other name is no leftover.
func TestUndoTwoNames_ALinkRecordedUnderTheOtherNameIsNoLeftover(t *testing.T) {
	r, linked, real := twoNames(t)
	sum := sha256f(t, real)
	key := probe.Fingerprint(real)
	recorded := retainedPathFor(linked, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(recorded), 0o755), os.Link(real, recorded),
		r.eng.undo().record(context.Background(), linked, linked, recorded, probe.FileSize(real))); err != nil {
		t.Fatal(err)
	}
	r.restart(t, windowOff)
	r.process(t, real)
	if !exists(recorded) || sha256f(t, recorded) != sum || sha256f(t, real) != sum {
		t.Errorf("link there = %v; a promised original was removed or swapped away", exists(recorded))
	}
}

// Every hard link to a film is one inode, and each has a retained link of its own. A record of one
// says nothing about the other's, in another folder or beside it.
func TestUndoTwoNames_ACopysRecordIsNotThisLinks(t *testing.T) {
	r, _, real := twoNames(t)
	key := probe.Fingerprint(real)
	mine := retainedPathFor(real, key)
	for name, other := range map[string]string{
		"another folder": retainedPathFor(filepath.Join(r.root, "seed", "film.mkv"), key),
		"another name":   retainedPathFor(filepath.Join(r.root, "tv", "film copy.mkv"), key),
	} {
		t.Run(name, func(t *testing.T) {
			for _, p := range []string{mine, other} {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(real, p); err != nil && !errors.Is(err, os.ErrExist) {
					t.Fatal(err)
				}
			}
			if sameEntry(mine, other) || !sameEntry(mine, retainedPathFor(filepath.Join(r.root, "a", "film.mkv"), key)) {
				t.Error("want one name in one folder to match under both its paths, and nothing else")
			}
		})
	}
}

// A swap that changes the container writes to two paths, and a record can know either by its other
// name.
func TestUndoTwoNames_ASwapToAnotherContainerAsksAboutBothPaths(t *testing.T) {
	t.Run("a new film where the first swap published", func(t *testing.T) {
		r, linked, real := twoNames(t)
		r.restart(t, nil)
		h := r.swap(t, filepath.Join(filepath.Dir(linked), "clip.avi"))
		offered := filepath.Join(filepath.Dir(real), "clip.mkv")
		if !exists(offered) {
			t.Fatal("the fixture's swap did not change the container")
		}
		sum := r.replace(t, offered)
		r.process(t, offered)
		r.waits(t, offered, sum, h)
	})
	t.Run("a new film that would publish where the original belongs", func(t *testing.T) {
		r, linked, real := twoNames(t)
		r.restart(t, nil)
		mustRemove(t, real)
		h := r.swap(t, linked)
		mustRemove(t, real)
		offered := r.rec.source(t, filepath.Join(filepath.Dir(real), "film.avi"))
		sum := sha256f(t, offered)
		r.process(t, offered)
		r.waits(t, offered, sum, h)
	})
}

func TestUndoTwoNames_NoContainerIsChangedWithoutTheLink(t *testing.T) {
	r, _, real := twoNames(t)
	src := r.rec.source(t, filepath.Join(filepath.Dir(real), "clip.avi"))
	r.restart(t, nil)
	r.eng.hookAfterRetain = os.Remove
	r.process(t, src)
	if exists(filepath.Join(filepath.Dir(real), "clip.mkv")) || !exists(src) {
		t.Error("the film was swapped with nothing holding the original")
	}
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
		t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipUndoRetentionFailed)
	}
}

// unlisted cannot list the undo records.
type unlisted struct{ store.Store }

func (unlisted) ListRetained(context.Context) ([]store.Retained, error) {
	return nil, errors.New("disk I/O error")
}

func TestUndoTwoNames_NothingIsSwappedWhileTheRecordsCannotBeListed(t *testing.T) {
	r, _, real := twoNames(t)
	r.restart(t, nil)
	r.eng.Store = unlisted{r.ts}
	r.process(t, real)
	if row, ok := ledgerRowFor(t, r.ts, real); encoded(r.rec, real) || !ok || row.Status != store.Pending {
		t.Errorf("encoded = %v, row = %s (found %v); want no encode and the job back in the queue", encoded(r.rec, real), row.Status, ok)
	}
}

// A swap nobody can vouch for drops the record it knows of even where the records cannot be listed.
func TestUndoTwoNames_AnUnlistedLedgerStillDropsTheJobsOwnRecord(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src, link := r.leftover(t, retainedPathFor)
	if err := r.eng.undo().record(context.Background(), src, src, link, probe.FileSize(src)); err != nil {
		t.Fatal(err)
	}
	r.eng.renameFn = func(string, string) error { r.eng.Store = unlisted{r.ts}; return errSwap }
	r.eng.fsLookup = lookups("nfs")
	r.process(t, src)
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Status != store.Indeterminate {
		t.Fatalf("the fixture's swap is %s (found %v), want %s", row.Status, ok, store.Indeterminate)
	}
	if n := len(retainedRows(t, r.ts)); n != 0 || !exists(link) {
		t.Errorf("%d live record(s), link there = %v; want no record that would delete the link", n, exists(link))
	}
}

// A folder's other name goes away and comes back while a record knows the film by it. The film waits
// all the while, and its original is whole when the record's window has closed.
func TestUndoTwoNames_ANameThatComesBackFindsItsOriginal(t *testing.T) {
	r, linked, real := twoNames(t)
	ctx, sum, key := context.Background(), sha256f(t, real), probe.Fingerprint(real)
	link := retainedPathFor(real, key)
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Link(real, link),
		r.eng.undo().record(ctx, linked, linked, retainedPathFor(linked, key), probe.FileSize(real))); err != nil {
		t.Fatal(err)
	}
	expires := time.Unix(onlyRetained(t, r.ts).ExpiresAt, 0)
	mustRemove(t, filepath.Dir(linked))
	r.restart(t, nil)
	for _, when := range []string{"away", "back"} {
		if when == "back" {
			if err := os.Symlink(filepath.Dir(real), filepath.Dir(linked)); err != nil {
				t.Fatal(err)
			}
		}
		r.process(t, real)
		if encoded(r.rec, real) || !exists(link) || sha256f(t, real) != sum {
			t.Fatalf("name %s: encoded = %v, link there = %v", when, encoded(r.rec, real), exists(link))
		}
	}
	r.eng.undoNow = func() time.Time { return expires }
	r.eng.ReleaseExpired(ctx)
	r.process(t, real)
	if codecOf(t, r.ffprobe, real) != "hevc" {
		t.Error("the film was held after that record's window closed")
	}
	r.eng.ReleaseExpired(ctx)
	if rec := onlyRetained(t, r.ts); rec.SourcePath != real || sha256f(t, rec.RetainedPath) != sum {
		t.Errorf("the record of the swap is %+v, want the original of %s", rec, real)
	}
}

// A record's folder that cannot be read may be this film's under another name.
func TestUndoTwoNames_ARecordInAFolderThatCannotBeReadIsDoubt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may look into any directory")
	}
	r := newUndoRig(t, nil, "tv", "films", "gone")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	other := filepath.Join(r.root, "films", "inner", "film.mkv")
	gone := filepath.Join(r.root, "gone", "film.mkv")
	if err := errors.Join(os.Mkdir(filepath.Dir(other), 0o755),
		r.eng.undo().record(context.Background(), other, other, retainedPathFor(other, "1:1"), 1),
		r.eng.undo().record(context.Background(), gone, gone, retainedPathFor(gone, "1:2"), 1),
		os.Remove(filepath.Dir(gone))); err != nil {
		t.Fatal(err)
	}
	r.restart(t, nil)
	films := filepath.Join(r.root, "films")
	t.Cleanup(func() { _ = os.Chmod(films, 0o755) })
	if err := os.Chmod(films, 0); err != nil {
		t.Fatal(err)
	}
	r.process(t, src)
	if encoded(r.rec, src) || !strings.Contains(r.logs.String(), other) {
		t.Errorf("encoded = %v; want the film to wait and the log to name the record", encoded(r.rec, src))
	}
	if err := os.Chmod(films, 0o755); err != nil {
		t.Fatal(err)
	}
	r.process(t, src)
	if codecOf(t, r.ffprobe, src) != "hevc" {
		t.Error("the film still waited once the folder could be read, or for a folder that is gone")
	}
}

// Some mounts give two names of one file different file numbers. That is found out once, and before
// anything is encoded.
func TestUndoTwoNames_LinksThatShowTwoFilesCostNoEncode(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	dir, tests := filepath.Join(r.root, "tv"), 0
	films := []string{r.rec.source(t, filepath.Join(dir, "one.mkv")), r.rec.source(t, filepath.Join(dir, "two.mkv"))}
	r.eng.lookAtLink = func(p string) (os.FileInfo, error) {
		if strings.HasSuffix(p, ".link") {
			tests++
			return os.Lstat(films[0]) // another file
		}
		return os.Lstat(p)
	}
	for _, f := range films {
		r.process(t, f)
		if row, ok := ledgerRowFor(t, r.ts, f); encoded(r.rec, f) || !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
			t.Errorf("encoded = %v, row = %s %q (found %v)", encoded(r.rec, f), row.Status, row.Outcome.Reason, ok)
		}
	}
	if n := strings.Count(r.logs.String(), "serverino"); n != 1 || tests != 1 {
		t.Errorf("%d warning(s) after %d test(s), want one of each for one file system", n, tests)
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != len(films) {
		t.Errorf("the test left something behind: %v %v", ents, err)
	}
	r.restart(t, windowOff)
	r.eng.lookAtLink = func(p string) (os.FileInfo, error) { t.Error("asked with the window off"); return os.Lstat(p) }
	r.process(t, films[0])
	if codecOf(t, r.ffprobe, films[0]) != "hevc" {
		t.Error("a file was held back with the window off")
	}
}

// A working file stays held under the path it was picked by, whatever folder is there now.
func TestUndoTwoNames_AWorkingPathIsHeldThoughItsFolderChanged(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scratch")
	path := filepath.Join(dir, "film.mkv")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !holdWorkingPath(path) {
		t.Fatal("a free path was not given")
	}
	defer releaseWorkingPath(path)
	if err := errors.Join(os.Rename(dir, dir+"-old"), os.Mkdir(dir, 0o755)); err != nil {
		t.Fatal(err)
	}
	if !workingPathHeld(path) || holdWorkingPath(path) {
		t.Error("another job was given the path of a job in flight")
	}
}

// The key two jobs share and the comparison of two names take the same letters for one.
func TestUndoTwoNames_OneFoldingForKeysAndNames(t *testing.T) {
	names := []string{"\u03c3", "\u03c2", "\u03a3", "k", "K", "\u212a", "s", "\u017f", "\u01c4", "\u01c5", "\u01c6", "i", "I", "\u0130", "\u0131"}
	for _, a := range names {
		for _, b := range names {
			if (foldName(a) == foldName(b)) != strings.EqualFold(a, b) {
				t.Errorf("%q and %q: one key = %v, one name = %v", a, b, foldName(a) == foldName(b), strings.EqualFold(a, b))
			}
		}
	}
}

// countedList counts how often the undo records are listed.
type countedList struct {
	store.Store
	n atomic.Int32
}

func (c *countedList) ListRetained(ctx context.Context) ([]store.Retained, error) {
	c.n.Add(1)
	return c.Store.ListRetained(ctx)
}

// A plan and a dry run say what a run would do about a link that cannot be taken, and list the undo
// records once however many files there are.
func TestUndoTwoNames_APlanAndADryRunAskOnceAndSayWhatARunWould(t *testing.T) {
	r := newUndoRig(t, nil, "tv", "stuck")
	stuck := r.rec.source(t, filepath.Join(r.root, "stuck", "film.mkv"))
	for _, name := range []string{"one.mkv", "two.mkv", "three.mkv"} {
		r.rec.source(t, filepath.Join(r.root, "tv", name))
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(stuck), UndoDirName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.restart(t, func(c *config.Config) { c.DryRun = true })
	counted := &countedList{Store: r.ts}
	for _, ledger := range []LedgerReader{counted, nil} {
		for _, f := range r.eng.Plan(context.Background(), PlanOptions{Ledger: ledger}).Files {
			if (f.Path == stuck) != (f.Guard == SkipUndoRetentionFailed) {
				t.Errorf("the plan reports %s as %q", f.Path, f.Guard)
			}
		}
	}
	if n := counted.n.Load(); n != 1 {
		t.Errorf("the plan listed the records %d times", n)
	}
	r.restart(t, func(c *config.Config) { c.DryRun = true })
	counted = &countedList{Store: r.ts}
	r.eng.Store = counted
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := counted.n.Load(); n > 2 { // the release sweep's own, and one for all files
		t.Errorf("a dry run over four files listed the records %d times", n)
	}
	if row, ok := ledgerRowFor(t, r.ts, stuck); !ok || row.Outcome.Reason != SkipUndoRetentionFailed {
		t.Errorf("the dry run says %s %q (found %v) of a file whose original cannot be kept", row.Status, row.Outcome.Reason, ok)
	}
	if row, ok := ledgerRowFor(t, r.ts, filepath.Join(r.root, "tv", "one.mkv")); !ok || row.Status != store.WouldTranscode {
		t.Errorf("the dry run says %s (found %v) of a file nothing is wrong with", row.Status, ok)
	}
}
