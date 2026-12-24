package engine

// A file the scan has ALREADY DECIDED costs no probe, and a file it has not is never mistaken
// for one that it has. The second half is the one that matters: a wrong hold-out is a file
// that is silently never processed, so every state a row can be in and still leave its file
// claimable has a fixture here, and each names the fault it goes red on.
//
// What was OFFERED is read as what a worker was spent on (spentAWorker), and what was PROBED
// for ordering through the engine's orderFactsFn seam (factsBook). The last case counts every
// real ffprobe process instead.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// replaceBytes puts different bytes with a different modification time at path, which is what
// an upgrade or a re-rip looks like from here.
func replaceBytes(t *testing.T, path string) {
	t.Helper()
	was := probe.Fingerprint(path)
	if err := os.WriteFile(path, []byte("a different file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at(2026), at(2026)); err != nil {
		t.Fatal(err)
	}
	if probe.Fingerprint(path) == was {
		t.Fatal("the fixture did not change the file's key, so this case would prove nothing")
	}
}

// rowState is one state a file's row can be in, and whether a scan must still offer the file.
type rowState struct {
	name    string
	offered bool
	// seed puts the row in that state. inForce is what the configuration in force records
	// for the file, height the source height its row stores (nil for none).
	seed func(t *testing.T, st *testStore, path string, inForce store.DecisionInputs, height *int)
}

// seedAs is a state that is only a status and a reason over the inputs in force.
func seedAs(status store.Status, reason string) func(*testing.T, *testStore, string, store.DecisionInputs, *int) {
	return func(t *testing.T, st *testStore, path string, inForce store.DecisionInputs, height *int) {
		t.Helper()
		seedRowForRealFile(t, st, path, status, &store.Outcome{Reason: reason, DecisionInputs: inForce, SourceHeight: height})
	}
}

// rowStates is every state worth telling apart. A state with offered true is a file that
// would never be processed again if the hold-out took it for a decided one.
var rowStates = []rowState{
	{name: "decided-done", seed: seedAs(store.Done, "")},
	{name: "decided-skipped", seed: seedAs(store.Skipped, SkipAlreadyTargetCodec)},
	// An operator's rescued bytes: never re-opened, whatever the row records.
	{name: "restored-original", seed: func(t *testing.T, st *testStore, path string, in store.DecisionInputs, h *int) {
		seedAs(store.Skipped, store.GuardRestoredOriginal)(t, st, path, store.DecisionInputs{}, h)
	}},
	{name: "unseen", offered: true,
		seed: func(*testing.T, *testStore, string, store.DecisionInputs, *int) {}},
	{name: "changed-on-disk", offered: true,
		seed: func(t *testing.T, st *testStore, path string, in store.DecisionInputs, h *int) {
			seedAs(store.Done, "")(t, st, path, in, h)
			replaceBytes(t, path)
		}},
	{name: "settings-changed", offered: true,
		seed: func(t *testing.T, st *testStore, path string, _ store.DecisionInputs, h *int) {
			seedAs(store.Done, "")(t, st, path, store.InputsRead(map[string]string{InputCRF: "1"}), h)
		}},
	{name: "failed-once", offered: true, seed: seedAs(store.Failed, "rejected")},
	// Parked at its last attempt: the claim turns it away, and only the claim may say so.
	{name: "failed-parked", offered: true,
		seed: func(t *testing.T, st *testStore, path string, in store.DecisionInputs, h *int) {
			for range 3 {
				seedAs(store.Failed, "rejected")(t, st, path, in, h)
			}
		}},
	{name: "dry-run", offered: true, seed: seedAs(store.WouldTranscode, "")},
	{name: "requeued", offered: true,
		seed: func(t *testing.T, st *testStore, path string, in store.DecisionInputs, h *int) {
			seedAs(store.Done, "")(t, st, path, in, h)
			ok, err := st.Reopen(context.Background(), path, probe.Fingerprint(path), false)
			if err != nil || !ok {
				t.Fatalf("requeue %s: %v %v", path, ok, err)
			}
		}},
	// A condition that may have lifted (a seed that finished), not a verdict about the file.
	{name: "was-hardlinked", offered: true, seed: seedAs(store.Skipped, SkipHardlinked)},
	// Decided under another path, then moved here with its size and time intact.
	{name: "moved-here", offered: true,
		seed: func(t *testing.T, st *testStore, path string, in store.DecisionInputs, h *int) {
			was := filepath.Join(filepath.Dir(path), "elsewhere", filepath.Base(path))
			if err := os.MkdirAll(filepath.Dir(was), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, was); err != nil {
				t.Fatal(err)
			}
			seedAs(store.Done, "")(t, st, was, in, h)
			key := probe.Fingerprint(was)
			if err := os.Rename(was, path); err != nil {
				t.Fatal(err)
			}
			if probe.Fingerprint(path) != key {
				t.Fatal("the move changed the file's key, so this case would prove nothing")
			}
		}},
}

// scanStates writes one file per rowState under dir, seeds each and runs one scan pass. It
// returns the names a worker was spent on, in the order the feed offered them.
func scanStates(t *testing.T, cfg config.Config, dir string, book *factsBook,
	inForce store.DecisionInputs, height *int) []string {
	t.Helper()
	st := newTestStore(t, dir)
	for i, s := range rowStates {
		p := filepath.Join(dir, s.name+".mkv")
		// A distinct time each, so no file shares another's key; and a distinct bitrate, so
		// savings_per_hour has an order that is not the path's.
		mustWrite(t, p)
		if err := os.Chtimes(p, at(2000+i), at(2000+i)); err != nil {
			t.Fatal(err)
		}
		book.facts[p] = facts(9_000+1_000*((i*7)%len(rowStates)), 1920, 1080, 3600)
		s.seed(t, st, p, inForce, height)
	}
	spent := &spentAWorker{Store: st}
	eng := toollessEngine(t, cfg, spent, discardLogger())
	eng.orderFactsFn = book.probe
	eng.EnsureHoldBacks(context.Background())
	if _, err := eng.scanOnce(context.Background(), eng.passListings(), nil); err != nil {
		t.Fatalf("scanOnce: %v", err)
	}
	var got []string
	for _, p := range spent.spent() {
		got = append(got, strings.TrimSuffix(filepath.Base(p), ".mkv"))
	}
	return got
}

// assertStates holds what a pass offered and probed to what each state calls for: an offered
// file is offered once and probed perOffered times, a decided one neither.
func assertStates(t *testing.T, dir string, offered []string, book *factsBook, perOffered int) {
	t.Helper()
	for _, s := range rowStates {
		times := 0
		for _, o := range offered {
			if o == s.name {
				times++
			}
		}
		want, probes := 0, 0
		if s.offered {
			want, probes = 1, perOffered
		}
		if times != want {
			t.Errorf("%s: offered to a worker %d times, want %d", s.name, times, want)
		}
		if n := book.calls[filepath.Join(dir, s.name+".mkv")]; n != probes {
			t.Errorf("%s: probed %d times for its place in the queue, want %d", s.name, n, probes)
		}
	}
	t.Logf("%d ordering probes over %d files", book.total(), len(rowStates))
}

// TestDecided_SavingsPerHourProbesOnlyWhatItMayStillOffer counts the ordering's probes in one
// pass over a library holding every rowState: none for a decided file, and the one it always
// cost for every other, each of which is still offered.
//
// MUTATION: drop the to.decided question from candidateFor and the three decided files are
// probed; answer it without comparing the fingerprint, or without a row's recorded inputs,
// status or path, and the state of that name is not offered.
func TestDecided_SavingsPerHourProbesOnlyWhatItMayStillOffer(t *testing.T) {
	dir := t.TempDir()
	cfg := baseCfg(dir)
	cfg.QueueOrder = config.QueueOrderSavingsPerHour
	book := newFactsBook()
	offered := scanStates(t, cfg, dir, book, DecisionInputsFor(cfg), nil)
	assertStates(t, dir, offered, book, 1)
}

// TestDecided_AskingFirstChangesNeitherTheOrderNorWhatIsObserved compares the enumeration with
// the hold-out asked before the probe against the same one with it asked only at the offer,
// which is where it was asked before: the same files, in the same sequence, from the same
// observed directories. A directory whose every file is decided is still observed, or the
// retention pass would lose its evidence about it.
//
// MUTATION: return false from the offer closure for a decided candidate and the enumeration
// stops at the first one, short of both the files and the directories after it.
func TestDecided_AskingFirstChangesNeitherTheOrderNorWhatIsObserved(t *testing.T) {
	root, eng, book := savingsLibrary(t, config.QueueOrderSavingsPerHour, map[string]sourceFacts{
		"a/decided.mkv":    facts(30_000, 1920, 1080, 3600),
		"b/low.mkv":        facts(5_000, 1920, 1080, 3600),
		"b/decided.mkv":    facts(12_000, 1920, 1080, 3600),
		"c/high.mkv":       facts(20_000, 1920, 1080, 3600),
		"c/unreadable.mkv": {},
		"d/middle.mkv":     facts(9_000, 1920, 1080, 3600),
	})
	eng.SetCoverage([]string{filepath.Join(root, "a"), filepath.Join(root, "b"),
		filepath.Join(root, "c"), filepath.Join(root, "d")}, nil)
	for _, rel := range []string{"a/decided.mkv", "b/decided.mkv"} {
		seedRowForRealFile(t, eng.Store.(*testStore), filepath.Join(root, rel), store.Done,
			&store.Outcome{DecisionInputs: DecisionInputsFor(eng.Cfg)})
	}
	pass := func(first bool) ([]string, map[string]bool, int) {
		holdOut, before := eng.newFeedHoldOut(), book.total()
		declines := func(p string) bool { return holdOut.declines(context.Background(), p) }
		var got []string
		to := sink{offer: func(p string) bool {
			if !declines(p) {
				got = append(got, p)
			}
			return true
		}}
		if first {
			to.decided = declines
		}
		observed := eng.enumerateOrdered(eng.passListings(), to)
		if holdOut.passed != 2 {
			t.Errorf("asked first=%v: the pass counted %d files it passed over, want 2", first, holdOut.passed)
		}
		return relAll(t, root, got), observed, book.total() - before
	}
	late, lateObserved, lateProbes := pass(false)
	early, earlyObserved, earlyProbes := pass(true)
	want := []string{"c/high.mkv", "d/middle.mkv", "b/low.mkv", "c/unreadable.mkv"}
	if !slices.Equal(late, want) || !slices.Equal(early, want) {
		t.Errorf("offered\n  asked at the offer: %v\n  asked first:        %v\n  want:               %v", late, early, want)
	}
	if !maps.Equal(earlyObserved, lateObserved) || len(earlyObserved) != 4 {
		t.Errorf("observed %v asked first and %v asked at the offer, want the same four directories",
			earlyObserved, lateObserved)
	}
	if lateProbes != 6 || earlyProbes != 4 {
		t.Errorf("%d probes asked at the offer and %d asked first, want 6 and 4", lateProbes, earlyProbes)
	}
}

// TestDecided_PlanStillReadsEveryKey: the read-only plan pass reports on every file, so a
// decided one is in its report, in its place in the order, and its ordering probe is counted.
//
// MUTATION: ask the hold-out inside enumerateOrdered itself rather than through the scan's
// sink and the decided file leaves the report.
func TestDecided_PlanStillReadsEveryKey(t *testing.T) {
	root, eng, book := savingsLibrary(t, config.QueueOrderSavingsPerHour, map[string]sourceFacts{
		"a/low.mkv":     facts(5_000, 1920, 1080, 3600),
		"b/decided.mkv": facts(20_000, 1920, 1080, 3600),
	})
	seedRowForRealFile(t, eng.Store.(*testStore), filepath.Join(root, "b/decided.mkv"), store.Done,
		&store.Outcome{DecisionInputs: DecisionInputsFor(eng.Cfg)})
	pass := eng.Plan(context.Background(), PlanOptions{})
	var got []string
	for _, f := range pass.Files {
		got = append(got, f.Path)
	}
	if want := []string{"b/decided.mkv", "a/low.mkv"}; !slices.Equal(relAll(t, root, got), want) {
		t.Errorf("plan reported %v, want %v", relAll(t, root, got), want)
	}
	if book.total() != 2 {
		t.Errorf("plan took %d ordering probes, want one per file", book.total())
	}
}

// TestDecided_ALedgerThatWillNotAnswerHoldsNothingOut: an error is not a decision, so every
// file is probed and offered.
//
// MUTATION: return true from declines on a store error and nothing is offered.
func TestDecided_ALedgerThatWillNotAnswerHoldsNothingOut(t *testing.T) {
	root, eng, book := savingsLibrary(t, config.QueueOrderSavingsPerHour, map[string]sourceFacts{
		"decided.mkv": facts(9_000, 1920, 1080, 3600),
	})
	p := filepath.Join(root, "decided.mkv")
	seedRowForRealFile(t, eng.Store.(*testStore), p, store.Done, &store.Outcome{DecisionInputs: DecisionInputsFor(eng.Cfg)})
	spent := &spentAWorker{Store: silentLedger{eng.Store}}
	eng.Store = spent
	eng.Log = slog.New(slog.DiscardHandler)
	if _, err := eng.scanOnce(context.Background(), eng.passListings(), nil); err != nil {
		t.Fatalf("scanOnce: %v", err)
	}
	if got := spent.spent(); !slices.Equal(got, []string{p}) || book.total() != 1 {
		t.Errorf("offered %v after %d ordering probes, want %s offered after 1", got, book.total(), p)
	}
}

// silentLedger is a store that cannot say which rows still hold.
type silentLedger struct{ store.Store }

func (silentLedger) TerminalHolds(context.Context, string, store.InputsForPath, ...string) ([]string, error) {
	return nil, context.DeadlineExceeded
}

// ---- a root that bands its files by source height -----------------------------------

// edgeRoot is one root whose first rule takes a source of at most edge pixels high and
// encodes it at bandCRF, and whose own crf takes the rest.
func edgeRoot(root string, edge, bandCRF, rootCRF int, extra string) string {
	return fmt.Sprintf(`
  - path: %s
    crf: %d
    rules:
      - when: {max_source_height: %d}
        crf: %d
%s`, root, rootCRF, edge, bandCRF, extra)
}

// edgeCfg is edgeRoot's roots as a loaded configuration.
func edgeCfg(t *testing.T, order string, roots ...string) config.Config {
	t.Helper()
	return profileCfg(t, "library_roots:"+strings.Join(roots, "")+
		"\nqueue_order: "+order+"\nmin_bitrate_kbps: 0\nvmaf_enable: false\n")
}

// inputsAt is what an encode under cfg records for path at a source of that height: the
// values it was made with and never the rule LIST, which only the undetermined-height skip
// records - with it on the row, any edit to the rules would offer the file and no case below
// about an edge or a value would prove anything.
func inputsAt(t *testing.T, cfg config.Config, path string, height int) store.DecisionInputs {
	t.Helper()
	in, rooted, determined := DecisionInputsPerPath(cfg)(path, &height)
	if !rooted || !determined {
		t.Fatalf("no decision inputs for %s at %d", path, height)
	}
	read := map[string]string{}
	for _, k := range in.Keys() {
		if k != InputRules {
			read[k], _ = in.Value(k)
		}
	}
	return store.InputsRead(read)
}

// TestDecided_ABandedRootProbesOnlyWhatItMayStillOffer is the same library of every rowState
// under a root whose rules band on the source height: no worker, and so no ffprobe, is spent
// on a decided file, and every other one is offered. Where the band also names a priority the
// ordering's own probe goes the same way, under an order that needs a probe for nothing else.
//
// MUTATION: as TestDecided_SavingsPerHourProbesOnlyWhatItMayStillOffer; and resolve a banded
// root's inputs as undetermined whatever the row stores, and the decided files are offered.
func TestDecided_ABandedRootProbesOnlyWhatItMayStillOffer(t *testing.T) {
	for _, tc := range []struct {
		name, order, extra string
		perOffered         int
	}{
		{"path", config.QueueOrderPath, "", 0},
		{"path with a banded priority", config.QueueOrderPath, "        priority: 5\n", 1},
		{"largest with a banded priority", config.QueueOrderLargest, "        priority: 5\n", 1},
		{"savings_per_hour", config.QueueOrderSavingsPerHour, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := edgeCfg(t, tc.order, edgeRoot(dir, 576, 26, 22, tc.extra))
			book := newFactsBook()
			offered := scanStates(t, cfg, dir, book, inputsAt(t, cfg, dir+"/any.mkv", 480), ptr(480))
			assertStates(t, dir, offered, book, tc.perOffered)
		})
	}
}

// TestDecided_AStoredHeightIsUsedOnlyWhereItProvesTheRowStillHolds is every way a stored
// height could hold out a file the claim would take. Two roots: `a` encodes a source of at
// most 576 lines at crf 26 and the rest at 22; `b` at 30 and 24.
//
// MUTATION, by case: resolve a missing or a zero height as 0, which the band admits ("no
// height", "zero height"), or as the root's own profile ("no height, root's inputs"); resolve
// against the root's profile rather than the band ("band value edited"); resolve every row at
// a path with the first one's height ("another file's height"); hold on any fingerprint
// ("changed on disk"); or resolve by anything but the row's own path ("carried to another
// root").
func TestDecided_AStoredHeightIsUsedOnlyWhereItProvesTheRowStillHolds(t *testing.T) {
	_, roots := twoRoots(t, "a", "b")
	twoEdges := func(edge, bandCRF, rootCRF int) config.Config {
		return edgeCfg(t, config.QueueOrderPath, edgeRoot(roots[0], edge, bandCRF, rootCRF, ""),
			edgeRoot(roots[1], 576, 30, 24, ""))
	}
	asIs := twoEdges(576, 26, 22)
	a, b := filepath.Join(roots[0], "file.mkv"), filepath.Join(roots[1], "file.mkv")
	done := func(t *testing.T, st *testStore, path string, in store.DecisionInputs, height *int) {
		t.Helper()
		seedRowForRealFile(t, st, path, store.Done, &store.Outcome{DecisionInputs: in, SourceHeight: height})
	}
	at480, at1080 := inputsAt(t, asIs, a, 480), inputsAt(t, asIs, a, 1080)

	for _, tc := range []struct {
		name    string
		now     config.Config
		path    string
		offered bool
		seed    func(t *testing.T, st *testStore)
	}{
		{"in the band", asIs, a, false, func(t *testing.T, st *testStore) { done(t, st, a, at480, ptr(480)) }},
		{"above the band", asIs, a, false, func(t *testing.T, st *testStore) { done(t, st, a, at1080, ptr(1080)) }},

		{"no height", asIs, a, true, func(t *testing.T, st *testStore) { done(t, st, a, at480, nil) }},
		{"no height, root's inputs", asIs, a, true, func(t *testing.T, st *testStore) { done(t, st, a, at1080, nil) }},
		{"zero height", asIs, a, true, func(t *testing.T, st *testStore) { done(t, st, a, at480, ptr(0)) }},

		{"band value edited", twoEdges(576, 27, 22), a, true,
			func(t *testing.T, st *testStore) { done(t, st, a, at480, ptr(480)) }},
		{"band value edited, file above it", twoEdges(576, 27, 22), a, false,
			func(t *testing.T, st *testStore) { done(t, st, a, at1080, ptr(1080)) }},
		{"root value edited, file above the band", twoEdges(576, 26, 23), a, true,
			func(t *testing.T, st *testStore) { done(t, st, a, at1080, ptr(1080)) }},

		{"edge moved below the file", twoEdges(400, 26, 22), a, true,
			func(t *testing.T, st *testStore) { done(t, st, a, at480, ptr(480)) }},
		{"edge moved above the file", twoEdges(1080, 26, 22), a, true,
			func(t *testing.T, st *testStore) { done(t, st, a, at1080, ptr(1080)) }},
		{"edge moved, file still in the band", twoEdges(500, 26, 22), a, false,
			func(t *testing.T, st *testStore) { done(t, st, a, at480, ptr(480)) }},

		{"changed on disk", asIs, a, true, func(t *testing.T, st *testStore) {
			done(t, st, a, at480, ptr(480))
			replaceBytes(t, a)
		}},
		// The file now is 1080 lines and was decided under the band's crf, which is not what
		// its own height selects; the row for the file that is gone still holds. That file is 15
		// bytes and this one 16, so the ledger, in key order, answers with the old row first.
		{"another file's height", asIs, a, true, func(t *testing.T, st *testStore) {
			if err := os.WriteFile(a, []byte("fifteen bytes.."), 0o600); err != nil {
				t.Fatal(err)
			}
			done(t, st, a, at480, ptr(480))
			replaceBytes(t, a)
			done(t, st, a, at480, ptr(1080))
		}},
		{"moved to another root", asIs, b, true, func(t *testing.T, st *testStore) {
			done(t, st, a, at480, ptr(480))
			if err := os.Rename(a, b); err != nil {
				t.Fatal(err)
			}
		}},
		// The ledger carried with the file, as `holdfast reroot` does: the row is at the new
		// path and still records what the old root decided by.
		{"carried to another root", asIs, b, true, func(t *testing.T, st *testStore) {
			if err := os.Rename(a, b); err != nil {
				t.Fatal(err)
			}
			done(t, st, b, at480, ptr(480))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(b)
			mustWrite(t, a)
			st := newTestStore(t, roots[0])
			tc.seed(t, st)
			spent := &spentAWorker{Store: st}
			eng := toollessEngine(t, tc.now, spent, discardLogger())
			eng.EnsureHoldBacks(context.Background())
			if _, err := eng.scanOnce(context.Background(), eng.passListings(), nil); err != nil {
				t.Fatalf("scanOnce: %v", err)
			}
			var want []string
			if tc.offered {
				want = []string{tc.path}
			}
			if got := spent.spent(); !slices.Equal(got, want) {
				t.Errorf("a worker was spent on %v, want %v", got, want)
			}
		})
	}
}

// TestDecided_ARowUnderAnotherNameCountsToo is a folder with two names: the scan covers it by the
// link, and its film was decided under the folder's real name, as a submission decides it. The root
// bands on the source height, so a film that is offered is probed on every pass.
//
// MUTATION, by case: ask about the path's own rows only ("decided"); hold on any fingerprint
// ("changed on disk"); do not compare the two files ("the name leads to another film"); resolve the
// inputs by the row's own path ("the row's name has other settings").
func TestDecided_ARowUnderAnotherNameCountsToo(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		offered        bool
		change         func(t *testing.T, link, folder string)
	}{
		{name: "decided"},
		{name: "changed on disk", offered: true,
			change: func(t *testing.T, _, folder string) { replaceBytes(t, filepath.Join(folder, "film.mkv")) }},
		{name: "the name leads to another film", offered: true, change: func(t *testing.T, link, folder string) {
			if err := errors.Join(os.Rename(folder, folder+"-moved"), os.Remove(link), os.Symlink(folder+"-moved", link)); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(folder, "film.mkv"))
		}},
		{name: "the row's name has other settings", offered: true,
			settings: "encode_profiles:\n  - name: tv\n    match: \"**/tv/**\"\n    crf: 30\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			link, folder := filepath.Join(root, "a"), filepath.Join(root, "tv")
			real := filepath.Join(folder, "film.mkv")
			mustWrite(t, real)
			if err := os.Symlink(folder, link); err != nil {
				t.Fatal(err)
			}
			cfg := profileCfg(t, "library_roots:"+edgeRoot(root, 576, 26, 22, "")+
				"\nmin_bitrate_kbps: 0\nvmaf_enable: false\n"+tc.settings)
			st := newTestStore(t, root)
			seedRowForRealFile(t, st, real, store.Done,
				&store.Outcome{DecisionInputs: inputsAt(t, cfg, real, 480), SourceHeight: ptr(480)})
			spent := &spentAWorker{Store: st}
			eng := toollessEngine(t, cfg, spent, discardLogger())
			startOver(t, eng, root, newMountable())
			if tc.change != nil {
				tc.change(t, link, folder)
			}
			if declined := eng.newFeedHoldOut().declines(context.Background(), filepath.Join(link, "film.mkv")); declined == tc.offered {
				t.Errorf("the feed passes the film over = %v, want %v", declined, !tc.offered)
			}
			if tc.change != nil || tc.offered {
				return
			}
			eng.EnsureHoldBacks(context.Background())
			if _, err := eng.scanOnce(context.Background(), eng.passListings(), nil); err != nil {
				t.Fatalf("scanOnce: %v", err)
			}
			if got := spent.spent(); len(got) != 0 {
				t.Errorf("a worker was spent on %v, want none", got)
			}
		})
	}
}

// TestDecided_ASettledBandedLibraryRunsNoFfprobe counts every ffprobe PROCESS a pass starts,
// through the real one, over a banded root with a clip on each side of the edge: some to
// decide the two, none once both are decided (from the heights the engine itself recorded),
// and for a clip that arrives later or is replaced exactly what its first decision cost.
//
// MUTATION: resolve a banded root as undetermined whatever the row stores and the settled
// pass probes both clips again; hold on any fingerprint and the replaced clip is not probed.
func TestDecided_ASettledBandedLibraryRunsNoFfprobe(t *testing.T) {
	ffmpeg, ffprobe := tools(t)
	dir, scripts := t.TempDir(), t.TempDir()
	calls := filepath.Join(scripts, "calls")
	wrapper := filepath.Join(scripts, "ffprobe.sh")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nfor last; do :; done\nprintf '%s\\n' \"$last\" >> \""+
		calls+"\"\nexec \""+ffprobe+"\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Already in the target codec, so each is decided by a guard and nothing is encoded.
	small, large := filepath.Join(dir, "small.mkv"), filepath.Join(dir, "large.mkv")
	mkS0165Clip(t, ffmpeg, small, "hevc", "160x120")
	mkS0165Clip(t, ffmpeg, large, "hevc", "320x240")

	cfg := edgeCfg(t, config.QueueOrderPath, edgeRoot(dir, 150, 26, 22, ""))
	st := newTestStore(t, dir)
	eng := New(cfg, probe.New(ffmpeg, wrapper), refusingEncoder{t}, st, discardLogger())
	eng.EnsureHoldBacks(context.Background())
	pass := func(what string) map[string]int {
		t.Helper()
		if err := os.WriteFile(calls, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.scanOnce(context.Background(), eng.passListings(), nil); err != nil {
			t.Fatalf("%s: scanOnce: %v", what, err)
		}
		out, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		n := map[string]int{}
		for _, p := range strings.Fields(string(out)) {
			n[filepath.Base(p)]++
		}
		t.Logf("%s: ffprobe processes %v", what, n)
		return n
	}

	first := pass("first pass")
	for _, p := range []string{small, large} {
		out, status, found := outcomeFor(t, st, p)
		if !found || status != store.Skipped || out.Reason != SkipAlreadyTargetCodec {
			t.Fatalf("%s is %q (%s), want it skipped as already at target", p, status, out.Reason)
		}
	}
	each := first["small.mkv"]
	if each == 0 || first["large.mkv"] != each {
		t.Fatalf("the first pass ran %v, want the same number for each clip and at least one", first)
	}
	if n := pass("settled pass"); len(n) != 0 {
		t.Errorf("a pass over a settled library ran ffprobe: %v, want none", n)
	}

	mkS0165Clip(t, ffmpeg, filepath.Join(dir, "new.mkv"), "hevc", "160x120")
	mkS0165Clip(t, ffmpeg, large, "hevc", "160x120")
	if err := os.Chtimes(large, at(2026), at(2026)); err != nil {
		t.Fatal(err)
	}
	if n, want := pass("one new, one replaced"), map[string]int{"new.mkv": each, "large.mkv": each}; !maps.Equal(n, want) {
		t.Errorf("the pass ran %v, want %v", n, want)
	}
	if n := pass("settled again"); len(n) != 0 {
		t.Errorf("a pass over a settled library ran ffprobe: %v, want none", n)
	}
}
