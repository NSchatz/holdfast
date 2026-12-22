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
	mustRemove(t, copied)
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

// Names that are cut off are said once.
func TestTwoNames_TooManyNamesAreSaidOnce(t *testing.T) {
	r, _, real := twoNames(t)
	for i := range 40 {
		if err := os.Symlink(filepath.Dir(real), filepath.Join(r.root, fmt.Sprintf("l%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	r.restart(t, nil)
	for range 2 {
		r.eng.otherNames(r.eng.coverage.Load(), real)
	}
	if n := strings.Count(r.logs.String(), "than holdfast follows"); n != 1 {
		t.Errorf("said %d time(s), want once", n)
	}
}
