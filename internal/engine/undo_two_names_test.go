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

	r.eng.Store = askedTogether{r.ts}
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

// askedTogether answers as the ledger does for two jobs that ask about each other's name before
// either has claimed: no row is in the way yet.
type askedTogether struct{ store.Store }

func (askedTogether) RefusesClaim(context.Context, string, string, int, store.DecisionInputs, ...string) (bool, error) {
	return false, nil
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

// eachName runs a case with the verdict written under one name of the folder and the film offered
// under the other, both ways round.
func eachName(t *testing.T, run func(t *testing.T, r *undoRig, written, offered string)) {
	t.Helper()
	for _, name := range []string{"written under the link", "written under the real folder"} {
		t.Run(name, func(t *testing.T) {
			r, linked, real := twoNames(t)
			r.restart(t, nil)
			if name == "written under the link" {
				run(t, r, linked, real)
			} else {
				run(t, r, real, linked)
			}
		})
	}
}

func TestTwoNames_AWithheldFilmIsWithheldUnderBoth(t *testing.T) {
	eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
		if _, err := r.ts.ExcludePath(context.Background(), written); err != nil {
			t.Fatal(err)
		}
		r.process(t, offered)
		if encoded(r.rec, offered) {
			t.Error("a film an operator withheld was encoded under its other name")
		}
		if row, ok := ledgerRowFor(t, r.ts, offered); !ok || row.Outcome.Reason != SkipOperatorExcluded {
			t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipOperatorExcluded)
		}
		if !strings.Contains(r.logs.String(), `"withheld_as":"`+written+`"`) {
			t.Errorf("the log does not say which name was withheld:\n%s", r.logs)
		}
		if _, err := r.ts.UnexcludePath(context.Background(), written); err != nil {
			t.Fatal(err)
		}
		r.process(t, offered)
		if codecOf(t, r.ffprobe, offered) != "hevc" {
			t.Error("the film stayed out once it was no longer withheld")
		}
	})
}

func TestTwoNames_ARestoredOriginalIsNotEncodedUnderTheOther(t *testing.T) {
	eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
		h := r.swap(t, written)
		if _, err := r.eng.Restore(context.Background(), written); err != nil {
			t.Fatal(err)
		}
		r.process(t, offered)
		if encoded(r.rec, offered) || sha256f(t, offered) != h.sum {
			t.Error("an original an operator put back was encoded again under its other name")
		}
	})
}

func TestTwoNames_AParkedFailureIsParkedUnderBoth(t *testing.T) {
	eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
		tries := 0
		r.eng.Enc = EncoderFunc(func(context.Context, string, string, *probe.VideoProps) error {
			tries++
			return errors.New("this film cannot be encoded")
		})
		for range r.eng.Cfg.MaxFailures + 1 {
			r.process(t, written)
		}
		want := tries
		if row, ok := ledgerRowFor(t, r.ts, written); !ok || row.Status != store.Failed || want == 0 {
			t.Fatalf("the fixture's film is %s (found %v) after %d tries, want it parked", row.Status, ok, want)
		}
		r.process(t, offered)
		if tries != want {
			t.Error("a parked film was tried again under its other name")
		}
	})
}

// A ledger that cannot answer for the other name leaves the film alone, and a file that is no
// longer the same one under both names is not held by the other's row.
func TestTwoNames_WhereTheOtherNameSaysNothing(t *testing.T) {
	r, linked, real := twoNames(t)
	r.restart(t, nil)
	r.eng.Store = unansweringStore{r.ts}
	r.process(t, real)
	if encoded(r.rec, real) {
		t.Error("a film was encoded though the ledger could not say what is recorded for it")
	}
	r.eng.Store = r.ts

	if _, err := r.ts.ExcludePath(context.Background(), linked); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(r.root, "elsewhere", "film.mkv")
	r.rec.source(t, elsewhere)
	if err := errors.Join(os.Remove(filepath.Dir(linked)), os.Symlink(filepath.Dir(elsewhere), filepath.Dir(linked))); err != nil {
		t.Fatal(err)
	}
	r.process(t, real)
	if codecOf(t, r.ffprobe, real) != "hevc" {
		t.Error("a film was held back by a name that leads to another film now")
	}
}

// unansweringStore cannot say what a row under another name would do.
type unansweringStore struct{ store.Store }

func (unansweringStore) RefusesClaim(context.Context, string, string, int, store.DecisionInputs, ...string) (bool, error) {
	return false, errors.New("disk I/O error")
}
