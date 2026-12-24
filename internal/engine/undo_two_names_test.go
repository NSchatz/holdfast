package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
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
	r.eng.Store = withheldUnknown{r.ts, linked}
	r.process(t, real)
	if encoded(r.rec, real) {
		t.Error("a film was encoded though the ledger could not say whether its other name is withheld")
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

// withheldUnknown cannot say whether one path is withheld.
type withheldUnknown struct {
	store.Store
	path string
}

func (s withheldUnknown) PathIsExcluded(ctx context.Context, path string) (bool, error) {
	if path == s.path {
		return false, errors.New("disk I/O error")
	}
	return s.Store.PathIsExcluded(ctx, path)
}

// park records a film as failed for good under path.
func (r *undoRig) park(t *testing.T, path string, times int) {
	t.Helper()
	ctx, key := context.Background(), probe.Fingerprint(path)
	for range times {
		if ok, err := r.ts.Claim(ctx, path, key, "w0", r.eng.Cfg.MaxFailures, store.DecisionInputs{}); !ok || err != nil {
			t.Fatalf("claim: %v %v", ok, err)
		}
		if err := r.ts.Finish(ctx, path, key, store.Failed, &store.Outcome{Reason: "cannot be encoded"}, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// Every name is asked, not only the first other one.
func TestTwoNames_AThirdNameCountsToo(t *testing.T) {
	for name, hold := range map[string]func(t *testing.T, r *undoRig, path string){
		"withheld": func(t *testing.T, r *undoRig, path string) {
			if _, err := r.ts.ExcludePath(context.Background(), path); err != nil {
				t.Fatal(err)
			}
		},
		"parked": func(t *testing.T, r *undoRig, path string) { r.park(t, path, r.eng.Cfg.MaxFailures) },
	} {
		t.Run(name, func(t *testing.T) {
			r, linked, real := twoNames(t)
			third := filepath.Join(r.root, "b", "film.mkv")
			if err := os.Symlink(filepath.Dir(real), filepath.Dir(third)); err != nil {
				t.Fatal(err)
			}
			for _, held := range []string{linked, third} {
				r.restart(t, nil)
				r.ts = newTestStore(t, t.TempDir())
				r.eng.Store = r.ts
				hold(t, r, held)
				r.process(t, real)
				if encoded(r.rec, real) {
					t.Errorf("held as %s, and encoded as %s", held, real)
				}
			}
		})
	}
}

// A row under another name refuses a file only where it would refuse it under its own.
func TestTwoNames_TheOtherNamesRowIsReadAsItsOwnWouldBe(t *testing.T) {
	taken := func(t *testing.T, r *undoRig, path, why string) {
		t.Helper()
		r.process(t, path)
		if !encoded(r.rec, path) {
			t.Error("the film was held back by " + why)
		}
	}
	t.Run("a condition that has passed", func(t *testing.T) {
		eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
			ctx, key := context.Background(), probe.Fingerprint(written)
			if ok, err := r.ts.Claim(ctx, written, key, "w0", r.eng.Cfg.MaxFailures, store.DecisionInputs{}); !ok || err != nil {
				t.Fatalf("claim: %v %v", ok, err)
			}
			if err := r.ts.Finish(ctx, written, key, store.Skipped,
				&store.Outcome{Reason: SkipHardlinked, DecisionInputs: DecisionInputsFor(r.eng.Cfg)}, 0); err != nil {
				t.Fatal(err)
			}
			taken(t, r, offered, "a seed that has finished")
		})
	})
	t.Run("a failure with attempts left", func(t *testing.T) {
		eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
			r.park(t, written, 1)
			taken(t, r, offered, "one failure of several")
		})
	})
	t.Run("a verdict of this configuration, and of another", func(t *testing.T) {
		eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
			r.restart(t, func(c *config.Config) { c.MinBitrateKbps = 1 << 30 })
			r.process(t, written)
			if row, ok := ledgerRowFor(t, r.ts, written); !ok || row.Outcome.Reason != SkipLowBitrate {
				t.Fatalf("the fixture's film is %s %q (found %v)", row.Status, row.Outcome.Reason, ok)
			}
			r.process(t, offered)
			if _, ok := ledgerRowFor(t, r.ts, offered); ok {
				t.Error("a decided film was decided again under its other name")
			}
			r.restart(t, nil)
			taken(t, r, offered, "a verdict of another configuration")
		})
	})
}

// awayName is a film whose folder has a second name on a mount of its own.
func awayName(t *testing.T) (r *undoRig, name, real string) {
	t.Helper()
	r = newUndoRig(t, nil, "tv", "zlinks")
	links := filepath.Join(r.root, "zlinks")
	if err := errors.Join(os.Symlink(filepath.Join(r.root, "tv"), filepath.Join(links, "tv")),
		os.WriteFile(filepath.Join(links, "notes.txt"), []byte("notes"), 0o600)); err != nil {
		t.Fatal(err)
	}
	real = r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	r.p.mount(links, "") // a mount that was always there, of the same filesystem
	r.restart(t, nil)
	r.eng.storage.host = func() startup.Platform { return opened{r.p} }
	return r, filepath.Join(links, "tv", "film.mkv"), real
}

// A name that cannot be looked at still holds its file, and one that is gone does not.
func TestTwoNames_ANameThatCannotBeLookedAtStillHolds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lose  func(t *testing.T, r *undoRig, links string)
		holds bool
	}{
		{"its folder cannot be read", func(t *testing.T, r *undoRig, links string) {
			if os.Geteuid() == 0 {
				t.Skip("root may look into any directory")
			}
			if err := os.Chmod(links, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(links, 0o755) })
		}, true},
		{"its storage is away, and the mountpoint is bare", func(t *testing.T, r *undoRig, links string) {
			moveOut(t, links)
			r.p.unmount(links)
		}, true},
		{"its storage is away, and the mountpoint with it", func(t *testing.T, r *undoRig, links string) {
			if err := os.Rename(links, filepath.Join(t.TempDir(), "links")); err != nil {
				t.Fatal(err)
			}
			r.p.unmount(links)
		}, true},
		{"other storage is in its place", func(t *testing.T, r *undoRig, links string) {
			moveOut(t, links)
			r.p.mount(links, "ext4")
			mustWrite(t, filepath.Join(links, "other.txt"))
		}, true},
		{"its link was the last thing in the folder", func(t *testing.T, r *undoRig, links string) {
			mustRemove(t, filepath.Join(links, "tv"))
			mustRemove(t, filepath.Join(links, "notes.txt"))
		}, true},
		{"its link was removed", func(t *testing.T, r *undoRig, links string) { mustRemove(t, filepath.Join(links, "tv")) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range []string{"withheld", "parked"} {
				r, name, real := awayName(t)
				if kind == "parked" {
					r.park(t, name, r.eng.Cfg.MaxFailures)
				} else if _, err := r.ts.ExcludePath(context.Background(), name); err != nil {
					t.Fatal(err)
				}
				other := r.rec.source(t, filepath.Join(filepath.Dir(real), "other.mkv"))
				tc.lose(t, r, filepath.Dir(filepath.Dir(name)))
				r.process(t, real)
				if encoded(r.rec, real) == tc.holds {
					t.Errorf("%s: encoded = %v", kind, !tc.holds)
				}
				if _, row := ledgerRowFor(t, r.ts, real); row == tc.holds {
					t.Errorf("%s: a row for the film = %v, want one only where it was taken", kind, row)
				}
				if said := strings.Contains(r.logs.String(), "that name cannot be looked at now"); said != tc.holds {
					t.Errorf("%s: the log says so = %v, want %v", kind, said, tc.holds)
				}
				if r.process(t, other); !encoded(r.rec, other) {
					t.Errorf("%s: a film nothing is recorded for waited too", kind)
				}
			}
		})
	}
}

// A second mount of a folder can take its mountpoint with it. That is no removed link.
func TestTwoNames_AMountThatTookItsMountpointWithItIsAway(t *testing.T) {
	r, linked, _ := twoNames(t)
	r.restart(t, nil)
	mustRemove(t, filepath.Dir(linked))
	if g := r.eng.storageGuard(); !g.nameGone(linked) {
		t.Fatal("the fixture's link is not gone")
	}
	g := r.eng.storageGuard()
	g.mounted[filepath.Dir(linked)] = true
	if g.nameGone(linked) {
		t.Error("a name on a mount that is away was taken for a removed one")
	}
	// One that appeared after the start is known as a point.
	delete(g.mounted, filepath.Dir(linked))
	g.update(filepath.Dir(linked), func(p *storagePoint) { p.changed = true })
	if g.nameGone(linked) {
		t.Error("a name on a mount that came after the start and is away was taken for a removed one")
	}
	// An ordinary folder with nothing left in it may be a mountpoint nobody knows of.
	plain := filepath.Join(r.root, "plain")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if g.nameGone(filepath.Join(plain, "film.mkv")) {
		t.Error("an empty folder was taken for proof that a name was removed")
	}
	mustWrite(t, filepath.Join(plain, "other.txt"))
	if !g.nameGone(filepath.Join(plain, "film.mkv")) {
		t.Error("a name that was removed from an ordinary folder still counts")
	}
}

// The folder a mount is in can have names too, and the walk met the mount under one of them. It left
// with its mountpoint, and a film held by a path through another of those names is still held.
func TestTwoNames_AMountMetUnderAnotherNameIsAway(t *testing.T) {
	for _, tc := range []struct {
		name  string
		early string // a link to tv that is there at the start, so that the walk covers tv by it
		late  string // one made after it
		held  string // what the withheld path calls tv
		mount string // where in tv the mount is
		goes  string // what in tv goes away with it
		root  bool   // the library root is a link
	}{
		{"the mount's folder has one name", "", "", "tv", "drive", "drive", false},
		{"the walk met the mount through a link", "m", "", "tv", "drive", "drive", false},
		{"the folder it was mounted in went too", "m", "", "tv", "nas/drive", "nas", false},
		{"the path goes through a link the walk did not take", "zz", "", "zz", "drive", "drive", false},
		{"the path goes through a link made since", "", "new", "new", "nas/drive", "nas", false},
		{"the library root is a link", "", "", "tv", "drive", "drive", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUndoRig(t, nil, "films", filepath.Join("tv", tc.mount))
			if tc.root {
				link := filepath.Join(t.TempDir(), "library")
				if err := os.Symlink(r.root, link); err != nil {
					t.Fatal(err)
				}
				r.root = link
			}
			tv := filepath.Join(r.root, "tv")
			mustWrite(t, filepath.Join(tv, "notes.txt"))
			mounts := []string{filepath.Join(tv, tc.mount)}
			if err := os.Symlink(filepath.Join(r.root, "films"), filepath.Join(mounts[0], "films")); err != nil {
				t.Fatal(err)
			}
			if tc.early != "" {
				link := filepath.Join(r.root, tc.early)
				if err := os.Symlink(tv, link); err != nil {
					t.Fatal(err)
				}
				mounts = append(mounts, filepath.Join(link, tc.mount)) // the same mount, as the walk can meet it
			}
			for _, at := range mounts {
				r.p.mount(at, "")
			}
			real := r.rec.source(t, filepath.Join(r.root, "films", "film.mkv"))
			r.restart(t, nil)
			r.eng.storage.host = func() startup.Platform { return opened{r.p} }
			if tc.late != "" {
				if err := os.Symlink(tv, filepath.Join(r.root, tc.late)); err != nil {
					t.Fatal(err)
				}
			}
			held := filepath.Join(r.root, tc.held, tc.mount, "films", "film.mkv")
			if _, err := r.ts.ExcludePath(context.Background(), held); err != nil {
				t.Fatal(err)
			}
			if r.process(t, real); encoded(r.rec, real) {
				t.Fatal("the film is not held while the mount is there")
			}
			if err := os.Rename(filepath.Join(tv, tc.goes), filepath.Join(t.TempDir(), "gone")); err != nil {
				t.Fatal(err)
			}
			for _, at := range mounts {
				r.p.unmount(at)
			}
			if r.process(t, real); encoded(r.rec, real) {
				t.Error("a withheld film was encoded because the mount its other name is on went away")
			}
		})
	}
}

// A submission is of one film, by one name, and what turns it away can be a row under another. It says
// which, as it says it of a row of its own.
func TestTwoNames_ASubmissionSaysWhichNameHoldsTheFilm(t *testing.T) {
	const settled, away = "its recorded outcome still holds out", "that name cannot be looked at now"
	said := func(t *testing.T, r *undoRig, level, msg, key, name string) (n int) {
		t.Helper()
		for _, line := range jsonRecords(t, r.logs.String()) {
			if text, _ := line["msg"].(string); line["level"] == level && strings.Contains(text, msg) && line[key] == name {
				n++
			}
		}
		return n
	}
	// A submission goes by the folder's real path, and a scan writes under the name the walk covered.
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("decided, a row of its own = %v", own), func(t *testing.T) {
			r, linked, real := twoNames(t)
			r.restart(t, nil)
			written, heldAs := linked, linked
			if own {
				written, heldAs = real, ""
			}
			seedRowForRealFile(t, r.ts, written, store.Skipped,
				&store.Outcome{Reason: SkipLowBitrate, DecisionInputs: DecisionInputsFor(r.eng.Cfg)})
			res := submit(t, r.eng, real).Results()[0]
			if encoded(r.rec, real) || !res.HeldByTerminalRow() || res.HeldAs != heldAs || res.Before != store.Skipped {
				t.Errorf("the result does not show the row that holds the film: %+v", res)
			}
			if n := said(t, r, "INFO", settled, "recorded_as", written); n != 1 {
				t.Errorf("%d line(s) name that row, want one:\n%s", n, r.logs)
			}
		})
	}
	t.Run("in progress", func(t *testing.T) {
		r, linked, real := twoNames(t)
		r.restart(t, nil)
		if ok, err := r.ts.Claim(context.Background(), linked, probe.Fingerprint(real), "w9", 1, store.DecisionInputs{}); !ok || err != nil {
			t.Fatalf("claim: %v %v", ok, err)
		}
		res := submit(t, r.eng, real).Results()[0]
		if res.HeldByTerminalRow() || res.HeldAs != linked || !res.Before.Active() {
			t.Errorf("the result does not show the job that has the film: %+v", res)
		}
	})
	t.Run("its storage is away", func(t *testing.T) {
		r, name, real, _ := heldNames(t, "withheld", nil)
		r.process(t, real) // a scan, which warns of a name once
		for range 2 {
			submit(t, r.eng, real)
		}
		if n := said(t, r, "WARN", away, "name", name); n != 3 {
			t.Errorf("%d warning(s) name the path, want one for the scan and one for each submission", n)
		}
	})
}

// The walk's mounts are kept, also one it declined because it had covered that folder already.
func TestTwoNames_ADeclinedMountIsRemembered(t *testing.T) {
	r, _, real := twoNames(t)
	folder := filepath.Dir(real)
	r.p.mount(folder, "")
	r.restart(t, nil)
	g := r.eng.storageGuard()
	if _, point := g.point(folder); point {
		t.Fatal("the fixture's mount was covered, so another rule holds it")
	}
	if err := os.Rename(folder, filepath.Join(t.TempDir(), "tv")); err != nil {
		t.Fatal(err)
	}
	r.p.unmount(folder)
	if g.nameGone(real) {
		t.Error("a name on a declined mount that is away was taken for a removed one")
	}
}

// A row under the other name that is about an earlier file there is not the named file's.
func TestTwoNames_RequeueLeavesTheRowOfAnEarlierFile(t *testing.T) {
	r, linked, real := twoNames(t)
	ctx := context.Background()
	r.park(t, real, r.eng.Cfg.MaxFailures)
	if ok, err := r.ts.Claim(ctx, linked, "1:1", "w0", 1, store.DecisionInputs{}); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := r.ts.Finish(ctx, linked, "1:1", store.Skipped, &store.Outcome{Reason: SkipLowBitrate}, 0); err != nil {
		t.Fatal(err)
	}
	res, err := Requeue(ctx, r.ts, RequeueSelector{Path: real}, r.eng.Cfg.MaxFailures)
	if err != nil || !slices.Equal(res.Reopened, []string{real}) || len(res.Unsure) != 0 {
		t.Errorf("re-opened %v, unsure %v, %v; want only the row of the file as it is now", res.Reopened, res.Unsure, err)
	}
}

// Requeueing one path re-opens what holds the same file under its other names.
func TestTwoNames_RequeueReopensEveryName(t *testing.T) {
	r, linked, real := twoNames(t)
	ctx := context.Background()
	r.restart(t, nil)
	copied := filepath.Join(r.root, "films", "film.mkv")
	if err := errors.Join(os.MkdirAll(filepath.Dir(copied), 0o755), os.Link(real, copied)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{linked, real, copied} {
		r.park(t, p, r.eng.Cfg.MaxFailures)
	}
	res, err := Requeue(ctx, r.ts, RequeueSelector{Path: linked}, r.eng.Cfg.MaxFailures)
	if err != nil || !slices.Equal(res.Reopened, []string{linked, real}) || len(res.Unsure) != 0 {
		t.Fatalf("re-opened %v, unsure %v, %v; want both names of the film and not its copy", res.Reopened, res.Unsure, err)
	}
	// With its folder: an empty one could be a mountpoint, and the copy's row would hold the film.
	if err := os.RemoveAll(filepath.Dir(copied)); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.RunOneshot(ctx); err != nil {
		t.Fatal(err)
	}
	if codecOf(t, r.ffprobe, real) != "hevc" {
		t.Error("the requeued film was not taken by the next scan")
	}
}

// A row that can be of the same film, under a name that is not there, is named and left.
func TestTwoNames_RequeueNamesARowItCannotPlace(t *testing.T) {
	r, linked, real := twoNames(t)
	r.restart(t, nil)
	r.park(t, linked, r.eng.Cfg.MaxFailures)
	r.park(t, real, r.eng.Cfg.MaxFailures)
	mustRemove(t, filepath.Dir(linked))
	res, err := Requeue(context.Background(), r.ts, RequeueSelector{Path: real}, r.eng.Cfg.MaxFailures)
	if err != nil || !slices.Equal(res.Reopened, []string{real}) || !slices.Equal(res.Unsure, []string{linked}) {
		t.Errorf("re-opened %v, unsure %v, %v", res.Reopened, res.Unsure, err)
	}
}

// A row holdfast never re-opens holds the file, whatever its other rows say. So re-opening those would
// be a success for nothing, and none is touched.
func TestTwoNames_RequeueOfAFileAProtectedRowHolds(t *testing.T) {
	eachName(t, func(t *testing.T, r *undoRig, written, offered string) {
		ctx, limit := context.Background(), r.eng.Cfg.MaxFailures
		r.park(t, offered, limit)
		// One of an earlier file at the same path says nothing about this one.
		if err := r.ts.RecordRestored(ctx, offered, "1:1"); err != nil {
			t.Fatal(err)
		}
		if res, err := Requeue(ctx, r.ts, RequeueSelector{Path: offered}, limit); err != nil || !slices.Equal(res.Reopened, []string{offered}) {
			t.Fatalf("re-opened %v, %v; want the row of the file as it is now", res.Reopened, err)
		}
		r.park(t, offered, limit)
		if err := r.ts.RecordRestored(ctx, written, probe.Fingerprint(offered)); err != nil {
			t.Fatal(err)
		}
		res, err := Requeue(ctx, r.ts, RequeueSelector{Path: offered}, limit)
		var nothing ErrNothingReopened
		if !errors.As(err, &nothing) || len(res.Reopened) != 0 {
			t.Fatalf("re-opened %v, %v; want a refusal, since the film stays held", res.Reopened, err)
		}
		if msg := err.Error(); !strings.Contains(msg, "still holds this file") || strings.Contains(msg, "every row") {
			t.Errorf("the refusal does not say what holds the film: %s", msg)
		}
		if !slices.ContainsFunc(res.Protected, func(p ProtectedRow) bool { return p.Path == written }) {
			t.Errorf("the row that holds the film is not named: %v", res.Protected)
		}
		if rows, err := r.ts.List(ctx, []store.Status{store.Failed}, 0); err != nil || len(rows) != 1 || rows[0].FailCount < limit {
			t.Errorf("the refusal changed the parked row: %+v, %v", rows, err)
		}
	})
}

// Where the named path itself cannot be looked at, its own rows still say which file was there. A row
// of that size and time under another name can be of the same one.
func TestTwoNames_RequeueOfAPathThatIsNotThere(t *testing.T) {
	r, linked, real := twoNames(t)
	r.restart(t, nil)
	r.park(t, linked, r.eng.Cfg.MaxFailures)
	r.park(t, real, r.eng.Cfg.MaxFailures)
	namesake := r.rec.source(t, filepath.Join(r.root, "films", "film.mkv"))
	if err := os.Chtimes(namesake, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	r.park(t, namesake, r.eng.Cfg.MaxFailures)
	mustRemove(t, filepath.Dir(linked))
	res, err := Requeue(context.Background(), r.ts, RequeueSelector{Path: linked}, r.eng.Cfg.MaxFailures)
	if err != nil || !slices.Equal(res.Reopened, []string{linked}) || !slices.Equal(res.Unsure, []string{real}) {
		t.Errorf("re-opened %v, unsure %v, %v; want the row of the film's other name told of", res.Reopened, res.Unsure, err)
	}
}

// Names that are cut off are said once, and what they could have told is not known.
func TestTwoNames_TooManyNamesAreSaidOnce(t *testing.T) {
	r, _, real := twoNames(t)
	for i := range 40 {
		if err := os.Symlink(filepath.Dir(real), filepath.Join(r.root, fmt.Sprintf("l%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	r.restart(t, nil)
	for range 2 {
		r.eng.otherNames(context.Background(), r.eng.coverage.Load(), real)
	}
	if n := strings.Count(r.logs.String(), "than holdfast follows"); n != 1 {
		t.Errorf("said %d time(s), want once", n)
	}
	// A mount can have been met under any of the names that were not followed.
	if r.eng.storageGuard().nameGone(filepath.Join(filepath.Dir(real), "Show", "film.mkv")) {
		t.Error("a name that is not there was taken for a removed one, though not every name of its folder was asked about")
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

// heldNames is a film in tv that the ledger holds by zlinks/tv, a link on a mount of its own, and an
// engine that started while that mount was away. back brings it back.
func heldNames(t *testing.T, kind string, change func(*config.Config)) (r *undoRig, name, real string, back func()) {
	t.Helper()
	r, name, real = awayName(t)
	ctx := context.Background()
	var err error
	switch kind {
	case "withheld":
		_, err = r.ts.ExcludePath(ctx, name)
	case "restored":
		err = r.ts.RecordRestored(ctx, name, probe.Fingerprint(name))
	default:
		r.park(t, name, r.eng.Cfg.MaxFailures)
	}
	if err != nil {
		t.Fatal(err)
	}
	links := filepath.Dir(filepath.Dir(name))
	putBack := moveOut(t, links)
	r.p.unmount(links)
	r.restart(t, change)
	r.eng.storage.host = func() startup.Platform { return opened{r.p} }
	return r, name, real, func() {
		putBack()
		r.p.mount(links, "")
	}
}

// A start made while the storage of a name is away does not meet that name. What the ledger holds
// by it still holds the film, once the storage is back too.
func TestTwoNames_AStartWhileANameIsAwayForgetsNothing(t *testing.T) {
	for _, kind := range []string{"withheld", "restored", "parked"} {
		t.Run(kind, func(t *testing.T) {
			r, name, real, back := heldNames(t, kind, nil)
			unrelated := r.rec.source(t, filepath.Join(filepath.Dir(real), "other.mkv"))
			namesake := filepath.Join(r.root, "films", "film.mkv")
			r.replace(t, namesake)
			for range 2 {
				r.process(t, real)
			}
			if _, row := ledgerRowFor(t, r.ts, real); encoded(r.rec, real) || row {
				t.Errorf("encoded = %v, a row = %v; want the film left for the next scan", encoded(r.rec, real), row)
			}
			warned := 0
			for _, line := range jsonRecords(t, r.logs.String()) {
				if line["level"] == "WARN" && line["name"] == name {
					warned++
					if next, _ := line["next"].(string); !strings.Contains(next, "stop withholding that path") {
						t.Errorf("the warning does not name that way out: %q", next)
					}
					if msg, _ := line["msg"].(string); strings.Contains(msg, "every other film with this file name") != (kind == "withheld") {
						t.Errorf("the warning says %q", msg)
					}
				}
			}
			if warned != 1 {
				t.Errorf("%d warnings name the path, want one", warned)
			}
			if r.process(t, unrelated); !encoded(r.rec, unrelated) {
				t.Error("a film with another file name waited too")
			}
			// Only a withholding records nothing to tell another film of this name by.
			if r.process(t, namesake); encoded(r.rec, namesake) == (kind == "withheld") {
				t.Errorf("another film with this file name: encoded = %v", encoded(r.rec, namesake))
			}
			back()
			r.process(t, real)
			if encoded(r.rec, real) {
				t.Error("the film was encoded once the storage of the name was back")
			}
			if kind == "withheld" {
				if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Outcome.Reason != SkipOperatorExcluded {
					t.Errorf("row = %s %q (found %v), want %s", row.Status, row.Outcome.Reason, ok, SkipOperatorExcluded)
				}
				if r.process(t, namesake); !encoded(r.rec, namesake) {
					t.Error("the other film with this file name still waited")
				}
			}
		})
	}
}

func TestTwoNames_ADryRunLeavesTheFilmOfANameThatIsAway(t *testing.T) {
	r, _, real, _ := heldNames(t, "withheld", func(c *config.Config) { c.DryRun = true })
	r.process(t, real)
	if row, ok := ledgerRowFor(t, r.ts, real); ok {
		t.Errorf("the dry run says %s %q of a film a run would leave", row.Status, row.Outcome.Reason)
	}
}

// Where the folder of a name is deleted from storage that is present, the name holds nothing.
func TestTwoNames_ADeletedFolderHoldsNoFilmOfTheSameName(t *testing.T) {
	for _, tc := range []struct {
		name string
		path func(r *undoRig, linked, real string) string // the folder that is withheld in, then deleted
	}{
		{"in the folder as the walk covered it", func(_ *undoRig, linked, _ string) string { return filepath.Join(filepath.Dir(linked), "Show") }},
		{"in the folder as the walk declined it", func(_ *undoRig, _, real string) string { return filepath.Join(filepath.Dir(real), "Show") }},
		{"in an excluded folder", func(r *undoRig, _, _ string) string { return filepath.Join(r.root, "skipped", "Show") }},
		{"outside the library", func(r *undoRig, _, _ string) string { return filepath.Join(filepath.Dir(r.root), "old", "Show") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, linked, real := twoNames(t)
			mustWrite(t, filepath.Join(r.root, "skipped", "keep.txt"))
			show := tc.path(r, linked, real)
			if _, err := r.ts.ExcludePath(context.Background(), filepath.Join(show, "S01E01.mkv")); err != nil {
				t.Fatal(err)
			}
			offered := r.rec.source(t, filepath.Join(r.root, "films", "S01E01.mkv"))
			r.restart(t, func(c *config.Config) { c.ExcludePaths = []string{"**/skipped/**"} })
			if exists(show) {
				t.Fatal("the fixture's folder is not deleted")
			}
			r.process(t, offered)
			if codecOf(t, r.ffprobe, offered) != "hevc" {
				t.Errorf("a deleted film holds another one with its file name:\n%s", r.logs)
			}
		})
	}
}

// A hard-linked copy in another folder is a file of its own, and what holds it does not hold this one.
func TestTwoNames_AHeldCopyIsNotAName(t *testing.T) {
	r, _, real := twoNames(t)
	copied := filepath.Join(r.root, "films", "film.mkv")
	if err := errors.Join(os.MkdirAll(filepath.Dir(copied), 0o755), os.Link(real, copied)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ts.ExcludePath(context.Background(), copied); err != nil {
		t.Fatal(err)
	}
	r.restart(t, nil)
	same, unsure, err := r.eng.otherNames(context.Background(), r.eng.coverage.Load(), real)
	if err != nil || slices.Contains(same, copied) || slices.Contains(unsure, copied) {
		t.Errorf("same %v, unsure %v, %v; want the copy in neither", same, unsure, err)
	}
}

// heldCounted counts the reads of what the ledger holds, and can fail them.
type heldCounted struct {
	store.Store
	n   atomic.Int32
	err error
}

func (h *heldCounted) HeldPaths(ctx context.Context, maxFailures int) ([]string, error) {
	h.n.Add(1)
	if h.err != nil {
		return nil, h.err
	}
	return h.Store.HeldPaths(ctx, maxFailures)
}

func TestTwoNames_TheHeldPathsAreReadOncePerPass(t *testing.T) {
	r, _, real := twoNames(t)
	for _, name := range []string{"one.mkv", "two.mkv", "three.mkv"} {
		r.rec.source(t, filepath.Join(filepath.Dir(real), name))
	}
	r.restart(t, nil)
	h := &heldCounted{Store: r.ts, err: errors.New("disk I/O error")}
	r.eng.Store = h
	for _, want := range []int32{1, 2} {
		if err := r.eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := h.n.Load(); n != want {
			t.Errorf("read %d times after %d pass(es) over four films", n, want)
		}
		if codec := codecOf(t, r.ffprobe, real); (codec == "hevc") != (want == 2) {
			t.Errorf("pass %d left the film as %s; want it taken only once the ledger can answer", want, codec)
		}
		h.err = nil
	}
}

// A name nobody can look at is a warning once, and a film can wait for it long after. So each pass
// says how many do.
func TestTwoNames_APassSaysHowManyFilmsWait(t *testing.T) {
	r, name, real, back := heldNames(t, "withheld", nil)
	mustWrite(t, filepath.Join(filepath.Dir(real), "other.mkv"))
	mustWrite(t, filepath.Join(r.root, "films", "film.mkv")) // another film, with the withheld one's name
	r.restart(t, func(c *config.Config) { c.MinBitrateKbps = 1 << 30 })
	r.eng.storage.host = func() startup.Platform { return opened{r.p} }
	said := func() (films []any) {
		t.Helper()
		if err := r.eng.RunOneshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, line := range jsonRecords(t, r.logs.String()) {
			if line["one_of_those_names"] == name {
				films = append(films, line["films"])
			}
		}
		return films
	}
	said()
	if got := said(); !slices.Equal(got, []any{2.0, 2.0}) {
		t.Errorf("two passes left two films each and said %v", got)
	}
	back()
	if got := said(); len(got) != 2 {
		t.Errorf("a pass that left none said so: %v", got)
	}
}

// A pass reads the held paths once. A file that comes after it is asked about as the ledger stands
// then.
func TestTwoNames_AFileOutsideAPassIsAskedAboutAfresh(t *testing.T) {
	r, _, real := twoNames(t)
	ctx := context.Background()
	r.restart(t, func(c *config.Config) { c.MinBitrateKbps = 1 << 30 }) // nothing is worth an encode
	if err := r.eng.RunOneshot(ctx); err != nil {
		t.Fatal(err)
	}
	late := filepath.Join(r.root, "late", "film.mkv") // a name this start did not meet
	if err := os.Symlink(filepath.Dir(real), filepath.Dir(late)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ts.ExcludePath(ctx, late); err != nil {
		t.Fatal(err)
	}
	r.process(t, real)
	if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Outcome.Reason != SkipOperatorExcluded {
		t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipOperatorExcluded)
	}
}

// One entry in two cases, as on storage that ignores case. A hard link in the same folder stands in
// for it.
func TestTwoNames_AFilmWithheldInAnotherCaseIsWithheld(t *testing.T) {
	r, _, real := twoNames(t)
	upper := filepath.Join(filepath.Dir(real), "FILM.mkv")
	if err := os.Link(real, upper); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ts.ExcludePath(context.Background(), upper); err != nil {
		t.Fatal(err)
	}
	r.restart(t, func(c *config.Config) { c.MinBitrateKbps = 1 << 30 })
	r.process(t, real)
	if row, ok := ledgerRowFor(t, r.ts, real); !ok || row.Outcome.Reason != SkipOperatorExcluded {
		t.Errorf("row = %s %q (found %v), want skipped %s", row.Status, row.Outcome.Reason, ok, SkipOperatorExcluded)
	}
}

// A link that leads to another folder now. The folder it led to at the start is no evidence for
// that one.
func TestTwoNames_ALinkThatLeadsElsewhereIsNoRemovedName(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	link, elsewhere := filepath.Join(r.root, "z"), filepath.Join(t.TempDir(), "elsewhere")
	mustWrite(t, filepath.Join(elsewhere, "notes.txt"))
	if err := os.Symlink(filepath.Join(r.root, "tv"), link); err != nil {
		t.Fatal(err)
	}
	real := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	r.restart(t, nil)
	if _, err := r.ts.ExcludePath(context.Background(), filepath.Join(link, "film.mkv")); err != nil {
		t.Fatal(err)
	}
	mustRemove(t, link)
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	r.process(t, real)
	if encoded(r.rec, real) {
		t.Errorf("a withheld film was encoded: its other name was taken for a removed one\n%s", r.logs)
	}
}

// Storage that goes away between the two looks takes its names with it.
func TestTwoNames_StorageThatGoesAwayDuringTheLookIsAway(t *testing.T) {
	r, linked, _ := twoNames(t)
	r.restart(t, nil)
	r.eng.storage.host = func() startup.Platform { return opened{r.p} }
	g, folder := r.eng.storageGuard(), filepath.Dir(linked)
	gone := filepath.Join(folder, "gone.mkv")
	if !g.nameGone(gone) {
		t.Fatal("the fixture's name is not gone")
	}
	r.p.onInspect = func(path string) {
		if path == folder {
			r.p.mount(folder, "nfs4")
		}
	}
	if g.nameGone(gone) {
		t.Error("a name was taken for a removed one although its storage went away during the look")
	}
}
