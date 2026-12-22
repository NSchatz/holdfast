package engine

// FindUnrecorded: which originals it calls unrecorded, and every case in which it must say it
// cannot tell. The fixtures are plain files over a real ledger: nothing here opens the media.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/startup"
	"github.com/NSchatz/holdfast/internal/store"
)

// keptLibrary is one library with one original, whose undo link has been taken.
type keptLibrary struct {
	t                    *testing.T
	root, src, key, kept string
	st                   *store.SQLite
	mounts               map[string]bool
	exclude              string
	now                  time.Time
}

const originalBytes = "the original, as it was before the swap"

func newKeptLibrary(t *testing.T, name string) *keptLibrary {
	t.Helper()
	l := &keptLibrary{t: t, root: filepath.Join(t.TempDir(), "media"), mounts: map[string]bool{},
		now: time.Now().Add(2 * UnrecordedSettle)}
	l.src = filepath.Join(l.root, "Film (2001)", name)
	l.write(l.src, originalBytes)
	l.key = probe.Fingerprint(l.src)
	l.kept = retainedPathFor(l.src, l.key)
	l.must(os.Mkdir(filepath.Dir(l.kept), 0o755))
	l.must(os.Link(l.src, l.kept))
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	l.must(err)
	t.Cleanup(func() { _ = st.Close() })
	l.st = st
	return l
}

func (l *keptLibrary) must(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

func (l *keptLibrary) write(p, body string) {
	l.t.Helper()
	l.must(os.MkdirAll(filepath.Dir(p), 0o755))
	l.must(os.WriteFile(p, []byte(body), 0o644))
}

func (l *keptLibrary) claim(path, key string) {
	l.t.Helper()
	ok, err := l.st.Claim(context.Background(), path, key, "w", 3, store.DecisionInputs{})
	if err != nil || !ok {
		l.t.Fatalf("claim %s: %v, %v", path, ok, err)
	}
}

func (l *keptLibrary) finish(path, key string, s store.Status, sourceBytes int64) {
	l.t.Helper()
	l.claim(path, key)
	l.must(l.st.Finish(context.Background(), path, key, s, &store.Outcome{SourceBytes: &sourceBytes}, 3))
}

// killedAfterSwap puts an encode over the source and leaves the row as the next start does.
func (l *keptLibrary) killedAfterSwap() {
	l.t.Helper()
	l.claim(l.src, l.key)
	_, err := l.st.RecoverStale(context.Background())
	l.must(err)
	l.replace(l.src, "the encode")
}

// replace swaps body in over path with a rename, as a swap does.
func (l *keptLibrary) replace(path, body string) {
	l.t.Helper()
	l.write(path+".tmp", body)
	l.must(os.Rename(path+".tmp", path))
}

// swapped is a finished swap whose undo record was never written.
func (l *keptLibrary) swapped(output string) {
	l.t.Helper()
	l.replace(output, "the encode")
	if output != l.src {
		l.must(os.Remove(l.src))
	}
	l.finish(output, probe.Fingerprint(output), store.Done, int64(len(originalBytes)))
}

func (l *keptLibrary) record(source, retained string) {
	l.t.Helper()
	l.must(l.st.Retain(context.Background(), store.Retained{SourcePath: source, SwappedPath: source,
		RetainedPath: retained, SourceBytes: int64(len(originalBytes)), SwappedFingerprint: "1:1", RetainedAt: 1, ExpiresAt: 2}))
}

// unclear is a swap whose outcome could not be established, as the engine records it.
func (l *keptLibrary) unclear() {
	l.t.Helper()
	l.claim(l.src, l.key)
	l.must(l.st.RecordSwapIncident(context.Background(), store.SwapIncident{SourcePath: l.src, SourceFingerprint: l.key,
		ReplacementPath: l.src + ".kept", SourceAttrs: l.key, ReplacementAttrs: "1:1", Outcome: store.Indeterminate}))
}

func (l *keptLibrary) settle() {
	l.t.Helper()
	parked, err := l.st.ParkedIncidents(context.Background())
	l.must(err)
	l.must(l.st.ResolveIncident(context.Background(), parked[0].ID, store.Resolution{Determination: store.SwapWasApplied,
		DispositionSource: store.KeptInPlace, DispositionReplacement: store.Absent}))
}

func (l *keptLibrary) walk() startup.Result {
	cfg := config.Config{LibraryRoots: []string{l.root}, VideoExts: []string{"mkv", "avi"}}
	if l.exclude != "" {
		cfg.ExcludePaths = []string{l.exclude}
	}
	return startup.Run(startup.Check{
		Roots: cfg.LibraryRoots, StateDir: l.t.TempDir(), Excluded: cfg.DirectoryExcluded(),
		IsMediaFile: func(base string) bool { return IsSourceName(base, cfg.VideoExts) },
		Platform: startup.System(func(string) (string, error) { return "ext4", nil },
			func(p string) (bool, error) { return l.mounts[p], nil }),
	})
}

func (l *keptLibrary) find() []UnrecordedOriginal {
	l.t.Helper()
	got, err := FindUnrecorded(context.Background(), l.walk(), l.st.UndoEvidence, l.now)
	l.must(err)
	return got
}

func (l *keptLibrary) one() UnrecordedOriginal {
	l.t.Helper()
	got := l.find()
	if len(got) != 1 {
		l.t.Fatalf("found %d file(s), want 1: %+v", len(got), got)
	}
	return got[0]
}

func (l *keptLibrary) wantUnsure(says string) {
	l.t.Helper()
	if u := l.one(); !strings.Contains(u.Unsure, says) || says == "" {
		l.t.Errorf("Unsure = %q, want it to say %q", u.Unsure, says)
	}
}

func TestFindUnrecorded_SaysWhatIsAtThePathItCameFrom(t *testing.T) {
	for name, tc := range map[string]struct {
		source string
		make   func(l *keptLibrary)
		at     AtSource
		output string // the extension of Output
		links  uint64
	}{
		"killed between the swap and its record": {"film.mkv", func(l *keptLibrary) { l.killedAfterSwap() }, AtOther, "", 1},
		"holdfast's output, in place":            {"film.mkv", func(l *keptLibrary) { l.swapped(l.src) }, AtOutput, ".mkv", 1},
		"holdfast's output, another container":   {"film.avi", func(l *keptLibrary) { l.swapped(stemOf(l.src) + ".mkv") }, AtOutput, ".mkv", 1},
		"the output was replaced since": {"film.mkv", func(l *keptLibrary) {
			l.swapped(l.src)
			l.replace(l.src, "a new download")
		}, AtOther, "", 1},
		"nothing": {"film.mkv", func(l *keptLibrary) {
			l.swapped(l.src)
			l.must(os.Remove(l.src))
		}, AtNothing, "", 1},
		"the same file, never swapped": {"film.mkv", func(l *keptLibrary) {
			l.claim(l.src, l.key)
			_, err := l.st.RecoverStale(context.Background())
			l.must(err)
		}, AtSame, "", 2},
		"a rename that reported an error": {"film.mkv", func(l *keptLibrary) {
			l.finish(l.src, l.key, store.AppliedDespiteError, 0)
			l.replace(l.src, "the encode")
		}, AtOther, "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			l := newKeptLibrary(t, tc.source)
			tc.make(l)
			u := l.one()
			if u.Unsure != "" {
				t.Fatalf("it cannot tell: %s", u.Unsure)
			}
			if u.Path != l.kept || u.From != l.src || u.Bytes != int64(len(originalBytes)) || u.Links != tc.links {
				t.Errorf("got %+v, want path %s from %s with %d link(s)", u, l.kept, l.src, tc.links)
			}
			if u.At != tc.at || filepath.Ext(u.Output) != tc.output {
				t.Errorf("at the source: %s (%s), want %s (%s)", u.At, u.Output, tc.at, tc.output)
			}
			if fi, err := os.Stat(u.Output); tc.output != "" && (err != nil || u.OutputBytes != fi.Size()) {
				t.Errorf("the output's size is given as %d: %v, %v", u.OutputBytes, fi, err)
			}
		})
	}
}

func TestFindUnrecorded_LeavesOutWhatALiveRecordNames(t *testing.T) {
	l := newKeptLibrary(t, "film.mkv")
	l.swapped(l.src)
	l.record(l.src, l.kept)
	if got := l.find(); len(got) != 0 {
		t.Errorf("a recorded original is reported: %+v", got)
	}
}

// The ledger is read after the walk, so what a daemon does in between is seen.
func TestFindUnrecorded_LeavesOutWhatIsSettledDuringTheReport(t *testing.T) {
	for name, meanwhile := range map[string]func(l *keptLibrary){
		"recorded": func(l *keptLibrary) { l.record(l.src, l.kept) },
		"released": func(l *keptLibrary) { l.must(os.Remove(l.kept)) },
	} {
		t.Run(name, func(t *testing.T) {
			l := newKeptLibrary(t, "film.mkv")
			l.swapped(l.src)
			got, err := FindUnrecorded(context.Background(), l.walk(), func(ctx context.Context, stems []string) (store.UndoEvidence, error) {
				meanwhile(l)
				return l.st.UndoEvidence(ctx, stems)
			}, l.now)
			if err != nil || len(got) != 0 {
				t.Errorf("got %+v, %v; want nothing", got, err)
			}
		})
	}
}

// An earlier build's name has no suffix, and is read as well.
func TestFindUnrecorded_ReadsTheNameOfAnEarlierBuild(t *testing.T) {
	l := newKeptLibrary(t, "film.part.1.mkv")
	earlier := legacyRetainedPathFor(l.src, l.key)
	l.must(os.Rename(l.kept, earlier))
	l.swapped(l.src)
	if u := l.one(); u.Unsure != "" || u.Path != earlier || u.From != l.src {
		t.Errorf("got %+v, want %s from %s", u, earlier, l.src)
	}
}

func TestFindUnrecorded_CannotTell(t *testing.T) {
	for name, tc := range map[string]struct {
		make func(l *keptLibrary)
		says string
	}{
		"a job is between its swap and its record": {func(l *keptLibrary) {
			l.claim(l.src, l.key)
			l.replace(l.src, "the encode")
		}, "a job at work"},
		"a job is at work on what is there now": {func(l *keptLibrary) {
			l.killedAfterSwap()
			l.claim(l.src, probe.Fingerprint(l.src))
		}, "a job at work"},
		"it changed a moment ago": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.now = time.Now()
		}, "less than"},
		"the clock is behind the storage's": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.now = time.Now().Add(-24 * time.Hour)
		}, "less than"},
		"a swap whose outcome is unknown": {func(l *keptLibrary) {
			l.finish(l.src, l.key, store.Indeterminate, 0)
			l.replace(l.src, "the encode")
		}, "holdfast resolve"},
		"a swap an operator has settled": {func(l *keptLibrary) {
			l.unclear()
			l.settle()
			l.replace(l.src, "the encode")
		}, "settled with `holdfast resolve` as swap-was-applied"},
		"a settled swap and one that is not": {func(l *keptLibrary) {
			l.unclear()
			l.settle()
			l.unclear()
			l.must(l.st.Delete(context.Background(), l.src, l.key)) // its row can go before it is settled
			l.replace(l.src, "the encode")
		}, "is not known yet"},
		"a live record holds another original of that path": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.record(l.src, l.kept+"-another")
		}, "holds another original"},
		"a ledger that never saw the file": {func(l *keptLibrary) {
			l.replace(l.src, "the encode")
		}, "another ledger"},
		// A new ledger scans what the old one swapped: it has a row at the path, of the encode.
		"a new ledger that has scanned the encode": {func(l *keptLibrary) {
			l.replace(l.src, "the encode")
			l.finish(l.src, probe.Fingerprint(l.src), store.Skipped, 0)
		}, "another ledger"},
		"a new ledger that has swapped the encode again": {func(l *keptLibrary) {
			l.replace(l.src, "the encode")
			l.finish(l.src, probe.Fingerprint(l.src), store.Done, int64(len("the first encode")))
		}, "another ledger"},
		"a ledger that skipped the original": {func(l *keptLibrary) {
			l.finish(l.src, l.key, store.Skipped, 0)
			l.replace(l.src, "the encode")
		}, "another ledger"},
		"a job that failed because another program replaced the file": {func(l *keptLibrary) {
			l.finish(l.src, l.key, store.Failed, 0)
			l.replace(l.src, "somebody else's")
		}, "the last job on this very file failed"},
		"a link made since the swap gives the scan another path": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.must(os.Symlink(filepath.Dir(l.src), filepath.Join(l.root, "A link")))
		}, "another ledger"},
		"a restored record names it": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.record(l.src, l.kept)
			l.must(l.st.MarkRestored(context.Background(), l.src, 3))
		}, "was restored"},
		"its folder moved, and the record names the old place": {func(l *keptLibrary) {
			l.swapped(l.src)
			old := filepath.Join(filepath.Dir(l.root), "old", "film.mkv")
			l.record(old, retainedPathFor(old, l.key))
		}, "holdfast reroot"},
		"the record names it by another path": {func(l *keptLibrary) {
			l.swapped(l.src)
			alias := filepath.Join(filepath.Dir(l.root), "alias")
			l.must(os.Symlink(l.root, alias))
			src := filepath.Join(alias, "Film (2001)", "film.mkv")
			l.record(src, retainedPathFor(src, l.key))
		}, "another path"},
		"the folder is a mount": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.mounts[filepath.Dir(l.kept)] = true
		}, "a link or a mount"},
		"the folder is a link": {func(l *keptLibrary) {
			l.swapped(l.src)
			area := filepath.Dir(l.kept)
			l.must(os.Rename(area, filepath.Join(l.root, "elsewhere")))
			l.must(os.Symlink(filepath.Join(l.root, "elsewhere"), area))
		}, "a link or a mount"},
		"the file was changed": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.write(l.kept, "something else")
		}, "not the one in its name"},
		"a name holdfast does not give": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.must(os.Rename(l.kept, filepath.Join(filepath.Dir(l.kept), "film.mkv")))
		}, "not one holdfast gives"},
		"a link in the folder": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.must(os.Remove(l.kept))
			l.must(os.Symlink(l.src, l.kept))
		}, "not a regular file"},
		"a link where it came from": {func(l *keptLibrary) {
			l.swapped(l.src)
			l.must(os.Remove(l.src))
			l.must(os.Symlink(l.kept, l.src))
		}, "a link, a folder"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newKeptLibrary(t, "film.mkv")
			tc.make(l)
			l.wantUnsure(tc.says)
		})
	}
}

// A copy of the library elsewhere has an original with the same name, and its own record. That
// record says nothing about this one.
func TestFindUnrecorded_ARecordOfAnotherFileWithTheSameNameIsNotAboutThisOne(t *testing.T) {
	l := newKeptLibrary(t, "film.mkv")
	l.swapped(l.src)
	copied := filepath.Join(filepath.Dir(l.root), "copy", "film.mkv")
	kept := retainedPathFor(copied, l.key)
	l.write(kept, originalBytes)
	l.record(copied, kept)
	if u := l.one(); u.Unsure != "" {
		t.Errorf("it cannot tell: %s", u.Unsure)
	}
}

// An earlier build's name and this one's can both be left for one original.
func TestFindUnrecorded_PairsTwoNamesOfOneFile(t *testing.T) {
	l := newKeptLibrary(t, "film.mkv")
	earlier := legacyRetainedPathFor(l.src, l.key)
	l.must(os.Link(l.src, earlier))
	l.swapped(l.src)
	got := l.find()
	if len(got) != 2 || got[0].Twin != got[1].Path || got[1].Twin != got[0].Path {
		t.Errorf("got %+v, want each to name the other", got)
	}
	l.must(os.Remove(earlier))
	l.must(os.Link(l.kept, filepath.Join(l.root, "a link of somebody else's")))
	if u := l.one(); u.Twin != "" || u.Links != 2 {
		t.Errorf("got %+v, want no twin", u)
	}
}

func TestFindUnrecorded_AnUnreadableLedgerMakesEveryFileUnsure(t *testing.T) {
	l := newKeptLibrary(t, "film.mkv")
	l.swapped(l.src)
	broken := errors.New("no ledger")
	got, err := FindUnrecorded(context.Background(), l.walk(),
		func(context.Context, []string) (store.UndoEvidence, error) { return store.UndoEvidence{}, broken }, l.now)
	if !errors.Is(err, broken) || len(got) != 1 || !strings.Contains(got[0].Unsure, "ledger could not be read") {
		t.Errorf("got %+v, %v", got, err)
	}
}

// It covers what a scan covers: through a link that stays in the library, and not in a folder
// exclude_paths reaches, which the walk names instead.
func TestFindUnrecorded_CoversWhatAScanCovers(t *testing.T) {
	l := newKeptLibrary(t, "film.mkv")
	folder, link := filepath.Dir(l.src), filepath.Join(l.root, "A link")
	l.must(os.Symlink(folder, link))
	l.src = filepath.Join(link, "film.mkv") // the walk reaches the folder by this name first
	l.swapped(l.src)
	if u := l.one(); u.Unsure != "" || u.From != l.src || u.At != AtOutput {
		t.Errorf("got %+v, want it once, by the path the scan uses", u)
	}
	l.exclude = "**/Film*/**"
	l.must(os.Remove(link))
	if got := l.find(); len(got) != 0 {
		t.Errorf("an excluded folder was read: %+v", got)
	}
	if un := l.walk().Uncovered; len(un) != 1 || un[0] != folder {
		t.Errorf("Uncovered = %q, want the excluded folder", un)
	}
}

func TestOriginOf_RefusesANameThatCanHaveComeFromTwoPaths(t *testing.T) {
	area := filepath.Join("/lib", UndoDirName)
	for _, name := range []string{
		"film.12-34.__undo__.holdfast-undo", // "film", or "film.holdfast-undo" as an earlier build named it
		"film.12-34.__undo__",
		"film.12-34.__undo__.mkv.bak",
		"film.12-34.__undo__x.mkv",
		"film.xx-34.__undo__.mkv.holdfast-undo",
		"12-34.__undo__.mkv",
		"film.mkv",
	} {
		if from, _, ok := originOf(filepath.Join(area, name)); ok {
			t.Errorf("%s was read as coming from %s", name, from)
		}
	}
	for _, src := range []string{"/lib/film.mkv", "/lib/a.b.12-34.mkv", "/lib/.film.mkv"} {
		for _, p := range []string{retainedPathFor(src, "12:-34"), legacyRetainedPathFor(src, "12:34")} {
			if from, _, ok := originOf(p); !ok || from != src {
				t.Errorf("%s was read as %q, %v; want %s", p, from, ok, src)
			}
		}
	}
}
