package engine

import (
	"context"
	"slices"

	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// What the FEED declines to spend a worker on (S0095 AC-9).
//
// A pause stops the feed where it stands and the files it never handed out stay pending, so
// the scan after a resume starts at the top of the configured order again and walks back
// over everything already decided. Claim turns each of those away - that is what a terminal
// row is for and nothing here changes it - but the walk costs an attribute read and a write
// transaction per file, on the single write connection the workers are using, before the
// answer comes back "no". On a library that is mostly done, that is the whole pass.
//
// So the feed asks the cheap question first: would Claim refuse this row? It is asked of the
// STORE, through the store's own predicates, so this is not a second opinion about what is
// terminal. Two rules keep it from ever being one:
//
//   - IT ONLY EVER DECLINES WHERE IT CAN PROVE A REFUSAL. A path under no configured root, a
//     row with no source height where the root's rules need one, an unreadable
//     fingerprint, a store that will not answer - each of them OFFERS the file and
//     lets ProcessFile and Claim decide it, which is the behaviour of the build before this
//     existed. A wrong hold-back leaves a file unprocessed; a wrong offer costs one claim
//     that is refused.
//   - IT DECIDES NOTHING ABOUT THE FILE. Nothing is written, no row moves, no verdict is
//     reached and no event is emitted. A declined candidate is simply not handed to a worker
//     this pass, and the next scan asks again.
//
// A ROOT THAT BANDS ITS FILES on the source height decides each one under the rule its height
// selects, and the claim reads that height off the file with a probe. The feed takes it from
// the row instead: the row stored the height the verdict was reached on, and its fingerprint
// says which file that was. The two agree because both conditions are checked - the row's own
// height selects the rule its recorded inputs are compared under, and the row counts only
// where its fingerprint is the file's now. A file whose bytes changed keys to no such row, a
// band whose edge moved past the height resolves to other inputs, and a row that stored no
// height answers nothing: each of those files is offered, and probed, as it always was.
//
// WHAT IT COSTS. One indexed read per candidate, and - only for a candidate that already has
// a row a refusal could come from - one attribute read to confirm the file is still the one
// that row describes. A candidate no row under its own name settles is asked about once more for each
// other name the walk met its folder by, which is none in a library without links and bind mounts.
// The pass stays linear in the number of candidates (performance PB4):
// there is no nesting, and the per-path profile resolution is memoized on what it
// actually depends on rather than recomputed per file.
type feedHoldOut struct {
	eng *Engine
	// inputs resolves the decision inputs in force for one row's path and stored source
	// height WITHOUT touching the file, or reports that they cannot be resolved without
	// one. nil disables the hold-out.
	inputs store.InputsForPath
	// passed counts what this pass declined to spend a worker on, for the one line that
	// says so out loud. It is written from the enumeration's own goroutine, which is the
	// only one that asks.
	passed int
}

// newFeedHoldOut builds the hold-out for one pass. The resolution it captures is a snapshot
// of the configuration in force, exactly as the pass's hold-back snapshot is: a pass reads
// its own configuration end to end.
func (e *Engine) newFeedHoldOut() *feedHoldOut {
	if e.Store == nil {
		return &feedHoldOut{eng: e}
	}
	return &feedHoldOut{eng: e, inputs: DecisionInputsPerPath(e.Cfg)}
}

// declines reports whether the feed should pass over this candidate rather than hand it to a
// worker. Every answer it cannot prove is false.
func (f *feedHoldOut) declines(ctx context.Context, path string) bool {
	if f == nil || f.inputs == nil {
		return false
	}
	if f.settled(ctx, path, path) {
		return true
	}
	// A row under another name the walk met refuses the claim as one under this name does.
	c := f.eng.coverage.Load()
	if c == nil || c.storage == nil {
		return false
	}
	names, _ := c.storage.OtherNames(path)
	return slices.ContainsFunc(names, func(name string) bool {
		return sameFile(path, name) && f.settled(ctx, path, name)
	})
}

// settled reports whether a row written under name would refuse the claim of the file at path as it is
// now, under the settings of path.
func (f *feedHoldOut) settled(ctx context.Context, path, name string) bool {
	inputs := func(_ string, height *int) (store.DecisionInputs, bool, bool) { return f.inputs(path, height) }
	held, err := f.eng.Store.TerminalHolds(ctx, name, inputs, mutableGuardSkips...)
	if err != nil {
		// The store is the authority and it did not answer, so nothing is concluded from
		// the silence: the file goes to a worker and the claim asks the same question where
		// a failure is already handled. Named, attempted, next (observability O4).
		f.eng.Log.Warn("the ledger could not be asked whether this file's recorded outcome still "+
			"holds, so the file is offered and the claim decides it as it always has",
			"dependency", "store", "attempted", "read the terminal rows recorded for this path",
			"next", "offer the file to a worker; nothing about it is decided here",
			"file", path, "recorded_as", name, "err", err)
		return false
	}
	if len(held) == 0 {
		return false
	}

	// There IS a row a refusal could come from, so - and only now - the one question left is
	// whether the file on disk is still the file that row describes. A row is keyed by the
	// source's size and modification time, so a file that has been re-downloaded or edited
	// keys to a row that does not exist and is claimed exactly as an unseen file is. This
	// read is what keeps that true; without it the hold-out would hold a CHANGED file out of
	// the pipeline for ever, which is the one failure it must not have.
	fi, err := f.eng.stat(path)
	if err != nil {
		// Nothing at the other end of this path, or this process may not look. The door says
		// so per file, in the words it has always said it in, so this says nothing and
		// offers.
		return false
	}
	now := probe.AttributesOf(fi).String()
	for _, fingerprint := range held {
		if fingerprint == now {
			// DEBUG per file and one INFO count per pass, exactly as the path filters
			// report what they kept out and for the same reason: one line per file is the
			// right detail when an operator is asking why a particular file was not
			// touched, and the wrong volume for the steady state this exists for, which is
			// a pass over a hundred thousand files that are all already decided.
			f.eng.Log.Debug("not offering (its recorded outcome still holds under the configuration "+
				"in force, so a worker would be turned away at the claim)", "file", path, "recorded_as", name)
			f.passed++
			return true
		}
	}
	return false
}

// report states what this pass declined to spend a worker on. An operator whose library is
// mostly done sees a scan that offers almost nothing and has to be able to tell "everything
// here is already decided" from "the scan is broken".
func (f *feedHoldOut) report() {
	if f == nil || f.passed == 0 {
		return
	}
	f.eng.Log.Info("this pass did not spend a worker on files whose recorded outcome still holds "+
		"under the configuration in force; each would have been turned away at the claim. A row is "+
		"re-opened by a configuration change it can reason about, or by the local `holdfast requeue` "+
		"(see docs/requeue.md)",
		"files_their_recorded_outcome_still_holds", f.passed)
}
