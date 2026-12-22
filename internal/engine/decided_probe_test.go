package engine

// A file the scan has ALREADY DECIDED costs no probe, and a file it has not is never mistaken
// for one that it has. The second half is the one that matters: a wrong hold-out is a file
// that is silently never processed, so every state a row can be in and still leave its file
// claimable has a fixture here, and each names the fault it goes red on.
//
// What was OFFERED is read as what a worker was spent on (spentAWorker), and what was PROBED
// for ordering through the engine's orderFactsFn seam (factsBook).

import (
	"context"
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
	eng.Coverage = []string{filepath.Join(root, "a"), filepath.Join(root, "b"),
		filepath.Join(root, "c"), filepath.Join(root, "d")}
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

func (silentLedger) TerminalHolds(context.Context, string, store.DecisionInputs, ...string) ([]string, error) {
	return nil, context.DeadlineExceeded
}
