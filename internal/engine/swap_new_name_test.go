package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/fsclass"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// A swap into another container publishes under a name that was free when the job looked. The
// copy back from a scratch directory, the metadata and the flushes come after that look, and take
// minutes for a large film: what arrives at the name meanwhile is somebody else's only copy.

// newNameRig is a library with one film.mp4 to become film.mkv, over a scratch directory. The
// newcomer's bytes are written to film.mkv once the copy lies beside the source.
func newNameRig(t *testing.T, newcomer string) (r *undoRig, src, final string) {
	t.Helper()
	scratch := t.TempDir()
	r = newUndoRig(t, func(c *config.Config) { c.ScratchDir = scratch }, "tv")
	src = r.rec.source(t, filepath.Join(r.root, "tv", "film.mp4"))
	final = filepath.Join(r.root, "tv", "film.mkv")
	r.eng.afterCopyBack = func(string) error {
		if newcomer == "" {
			return nil
		}
		return os.WriteFile(final, []byte(newcomer), 0o644)
	}
	return r, src, final
}

// withoutNoReplace is a filesystem that has no rename that refuses to replace.
func withoutNoReplace(string, string) error { return errNoReplaceUnsupported }

func TestSwapNewName_AFileThatArrivesAfterTheLookIsNeverReplaced(t *testing.T) {
	for name, noReplace := range map[string]func(string, string) error{
		"the kernel refuses":              nil,
		"looked at again, where it can't": withoutNoReplace,
	} {
		t.Run(name, func(t *testing.T) {
			const newcomer = "imported while the encode ran"
			r, src, final := newNameRig(t, newcomer)
			r.eng.noReplaceFn = noReplace
			key, sum := probe.Fingerprint(src), sha256f(t, src)
			if err := r.eng.ProcessFile(context.Background(), "w0", src); err != nil {
				t.Fatalf("ProcessFile: %v", err)
			}
			if !encoded(r.rec, src) {
				t.Fatal("nothing was encoded, so the rename was never reached")
			}
			if b, err := os.ReadFile(final); err != nil || string(b) != newcomer {
				t.Fatalf("the file that arrived is %q (%v), want its own bytes", b, err)
			}
			if !exists(src) || sha256f(t, src) != sum {
				t.Fatal("the source is not as it was")
			}
			if got := listDir(t, filepath.Dir(src)); len(got) != 2 {
				t.Errorf("the folder holds %v, want the two films alone", got)
			}
			if link, ok := RetainedLink(src, key); ok {
				t.Errorf("a link to the original was left at %s", link)
			}
			if recs, err := r.ts.ListRetained(context.Background()); err != nil || len(recs) != 0 {
				t.Errorf("undo records %v (%v), want none", recs, err)
			}
			row, ok := ledgerRowFor(t, r.ts, src)
			if !ok || row.Status != store.Skipped || row.Outcome.Reason != SkipTargetAppeared || row.FailCount != 0 {
				t.Errorf("row = %s %q, %d failures (found %v), want skipped %q and none", row.Status, row.Outcome.Reason,
					row.FailCount, ok, SkipTargetAppeared)
			}
			r.warnedOf(t, src, "another file appeared at the target")

			// The next scan looks again: no encode while the file is there, and a swap once it is gone.
			r.restart(t, nil)
			if err := r.eng.RunOneshot(context.Background()); err != nil {
				t.Fatal(err)
			}
			if row, _ = ledgerRowFor(t, r.ts, src); encoded(r.rec, src) || row.Outcome.Reason != SkipTargetExists {
				t.Errorf("the next scan: encoded %v, row %s %q, want %q and no encode", encoded(r.rec, src), row.Status,
					row.Outcome.Reason, SkipTargetExists)
			}
			if b, _ := os.ReadFile(final); string(b) != newcomer {
				t.Error("the next scan touched the file that arrived")
			}
		})
	}
}

// Once the file that arrived is gone again, the next scan takes the film.
func TestSwapNewName_TheFilmIsOfferedAgain(t *testing.T) {
	r, src, final := newNameRig(t, "for a moment only")
	r.process(t, src)
	if row, ok := ledgerRowFor(t, r.ts, src); !ok || row.Outcome.Reason != SkipTargetAppeared {
		t.Fatalf("row = %+v, want %q", row, SkipTargetAppeared)
	}
	if err := os.Remove(final); err != nil {
		t.Fatal(err)
	}
	r.restart(t, nil)
	if err := r.eng.RunOneshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(src) || !exists(final) {
		t.Errorf("the folder holds %v, want the film under its new name alone", listDir(t, filepath.Dir(src)))
	}
}

// With nothing at the name the swap is what it was, with either rename: one file under the new
// name, the original kept and recorded.
func TestSwapNewName_AFreeNameIsTaken(t *testing.T) {
	for name, noReplace := range map[string]func(string, string) error{"in one step": nil, "looked at first": withoutNoReplace} {
		t.Run(name, func(t *testing.T) {
			r, src, final := newNameRig(t, "")
			r.eng.noReplaceFn = noReplace
			sum := sha256f(t, src)
			r.process(t, src)
			if exists(src) || codecOf(t, r.ffprobe, final) != "hevc" {
				t.Fatalf("the folder holds %v, want the encode under its new name alone", listDir(t, filepath.Dir(src)))
			}
			recs, err := r.ts.ListRetained(context.Background())
			if err != nil || len(recs) != 1 || recs[0].SourcePath != src || recs[0].SwappedPath != final || sha256f(t, recs[0].RetainedPath) != sum {
				t.Errorf("undo records %+v (%v), want the original's one", recs, err)
			}
		})
	}
}

// A swap in place replaces its own source and nothing else. It never asks for the other rename.
func TestSwapNewName_InPlaceIsTheOrdinaryRename(t *testing.T) {
	r := newUndoRig(t, nil, "tv")
	src := r.rec.source(t, filepath.Join(r.root, "tv", "film.mkv"))
	r.eng.noReplaceFn = func(string, string) error {
		t.Error("an in-place swap asked for a rename that never replaces")
		return errNoReplaceUnsupported
	}
	r.process(t, src)
	if codecOf(t, r.ffprobe, src) != "hevc" {
		t.Error("the source was not replaced")
	}
}

// The rename's other outcomes go the way they always did. A rename that answers EEXIST after it
// happened, as a request repeated over a network can, is not a file of somebody else.
func TestSwapNewName_OtherOutcomesKeepTheirMeaning(t *testing.T) {
	exist := &os.LinkError{Op: "rename", Err: syscall.EEXIST}
	for name, tc := range map[string]struct {
		rename func(string, string) error
		moved  bool
	}{
		"it failed":                               {failingRename(errSwap), false},
		"it happened and said it failed":          {applyingRename(errSwap), true},
		"it happened and said something is there": {applyingRename(exist), true},
	} {
		t.Run(name, func(t *testing.T) {
			r, src, final := newNameRig(t, "")
			r.eng.renameFn = tc.rename
			r.eng.fsLookup = lookups("ext4")
			sum := sha256f(t, src)
			r.process(t, src)
			if !exists(src) || sha256f(t, src) != sum {
				t.Fatal("the source is not as it was")
			}
			if exists(final) != tc.moved {
				t.Errorf("the replacement at its new name: %v, want %v", exists(final), tc.moved)
			}
			row, ok := ledgerRowFor(t, r.ts, src)
			if !ok || row.Status != store.Failed || !strings.Contains(row.Outcome.Reason, "swap failed") {
				t.Errorf("row = %s %q (found %v), want the failure of a rename", row.Status, row.Outcome.Reason, ok)
			}
		})
	}
}

// The rename itself, on the filesystem the tests run on.
func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for path, text := range map[string]string{a: "a", b: "b"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// ext4 has the rename that never replaces: there the smaller guard is not what runs.
	if on, err := fsclass.LookupType(dir); err == nil && on == "ext4" {
		if err := renameNoReplace(a, b); !errors.Is(err, syscall.EEXIST) {
			t.Errorf("on ext4, onto a file: %v, want EEXIST from the kernel", err)
		}
	}
	e := &Engine{}
	if err := e.renameToNewName(a, b); !targetTaken(err, a) {
		t.Errorf("onto a file: %v, want that something is there", err)
	}
	if got, _ := os.ReadFile(b); string(got) != "b" {
		t.Errorf("the file there is now %q", got)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if err := e.renameToNewName(a, b); err != nil {
		t.Errorf("to a free name: %v", err)
	}
	if err := e.renameToNewName(a, b); !errors.Is(err, os.ErrNotExist) || targetTaken(err, a) {
		t.Errorf("of a file that is gone: %v, want that it is not there", err)
	}
	// Nobody can say what is under a name whose folder is a file: nothing is renamed onto it.
	e.noReplaceFn = withoutNoReplace
	if err := os.WriteFile(a, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.renameToNewName(a, filepath.Join(b, "c")); !errors.Is(err, syscall.ENOTDIR) || !exists(a) {
		t.Errorf("under a file: %v, want ENOTDIR and nothing renamed", err)
	}
}
