package engine

// No swap overwrites or strands a live undo record (docs/undo.md#an-earlier-original-is-still-held).
//
// A record is keyed by the path its original was swapped out of, and it is the only thing that
// can restore or release that original. A second swap at that path would write its own record in
// its place, and one at a path the record's restore needs would make that restore refuse. So a
// file waits for as long as a live record names its path or the path its swap publishes to.
//
// It is asked three times. Before the claim, so nothing is encoded for a swap that cannot happen
// and the row of a finished swap is not given up for a wait. Once the target is known, before the
// encode. And right before the original is linked, with the paths locked (lockSwapPaths) from
// there until the record is written: the record is written after the rename, where a refusal by
// the store would come too late.
//
// The first asks by path, since it is asked of every file on every scan. The other two also find a
// record that knows the file by another name (recordAtThePlace).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
)

// recordInTheWay returns a live undo record that a swap of f, whose fingerprint is key, would
// overwrite or strand by writing to paths, or nil. An error is no answer, and licenses no swap.
//
// One record is not in the way: the one an interrupted run left for this very file, whose retained
// original is still another name for f. The swap retains that same link again and brings that
// record up to date. That holds only while the window is open; with it off the swap would write no
// record, and leave this one describing a file that is gone.
func recordInTheWay(ctx context.Context, r LedgerReader, cfg *config.Config, f, key string, paths ...string) (*store.Retained, error) {
	for _, p := range paths {
		rows, err := r.LiveRetentionsAt(ctx, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range rows {
			own := cfg.UndoEnabled() && rec.SourcePath == f &&
				filepath.Clean(rec.RetainedPath) == retainedPathFor(f, key) && sameRegularFile(f, rec.RetainedPath)
			if !own {
				return &rec, nil
			}
		}
	}
	return nil, nil
}

// recordAtThePlace returns a live undo record that knows one of paths by another name: through a
// link to its folder, or in another case on storage that ignores case. Such a record is always in
// the way, even one of this very file: a swap under this name would leave two records of one link,
// and the first to expire would remove what the other still promises. A record with the same file name
// in a folder that is there and cannot be looked at may be one: that is an error, and no answer.
func recordAtThePlace(ctx context.Context, r LedgerReader, paths ...string) (*store.Retained, error) {
	rows, err := r.ListRetained(ctx)
	if err != nil {
		return nil, err
	}
	var doubt error
	for _, rec := range rows {
		for _, named := range []string{rec.SourcePath, rec.SwappedPath} {
			for _, p := range paths {
				if filepath.Clean(named) == filepath.Clean(p) || !strings.EqualFold(filepath.Base(named), filepath.Base(p)) {
					continue
				}
				if sameEntry(named, p) {
					return &rec, nil
				}
				if _, err := os.Stat(filepath.Dir(named)); err != nil && !notThere(err) && doubt == nil {
					doubt = fmt.Errorf("the undo record of %s may be of this file under another name, and its folder cannot be looked at: %w",
						rec.SourcePath, err)
				}
			}
		}
	}
	return nil, doubt
}

// listedOnce asks the ledger for its undo records once and keeps the answer, for a pass that writes
// nothing and would ask again for every file.
type listedOnce struct {
	LedgerReader
	once sync.Once
	rows []store.Retained
	err  error
}

func (l *listedOnce) ListRetained(ctx context.Context) ([]store.Retained, error) {
	l.once.Do(func() { l.rows, l.err = l.LedgerReader.ListRetained(ctx) })
	return l.rows, l.err
}

// noRecords is a fresh install's ledger, which is not there yet.
type noRecords struct{ LedgerReader }

func (noRecords) ListRetained(context.Context) ([]store.Retained, error) { return nil, nil }

// ledger is what a job reads undo records through.
func (e *Engine) ledger() LedgerReader {
	if once := e.dryRecords.Load(); once != nil {
		return once
	}
	return e.Store
}

// recordInTheWay asks the engine's own ledger.
func (e *Engine) recordInTheWay(ctx context.Context, f, key string, paths ...string) (*store.Retained, error) {
	return recordInTheWay(ctx, e.Store, &e.Cfg, f, key, paths...)
}

// heldArgs is what the log says about a file that waits for rec: which record, where its original
// is, when its window closes and what happens next.
func (e *Engine) heldArgs(f string, rec *store.Retained) []any {
	next := "nothing to do: this file is taken on the first scan after that original is released or restored " +
		"(`holdfast restore " + rec.SourcePath + "`, which refuses once the file holdfast swapped in has been replaced)"
	if e.Cfg.UndoRetainEnabled() {
		next += "; undo_retain_until_played can hold it past its window, until " +
			utc(rec.RetainedAt+int64(e.Cfg.UndoRetainCeiling().Seconds())) + " at the latest"
	}
	closes := utc(rec.ExpiresAt)
	if rec.BeingReleased() {
		closes = "being released"
	}
	if kept := rec.Kept(); kept != "" {
		closes = "kept: " + string(kept)
		next = "the copy that original was swapped for is missing or damaged, so the original is kept until it is restored (with nothing at " +
			rec.SwappedPath + ", `holdfast restore " + rec.SourcePath + "`), deleted by hand, or another version is there"
	}
	return []any{"file", f, "record", rec.SourcePath, "swapped", rec.SwappedPath, "retained", rec.RetainedPath,
		"window_closes", closes, "next", next}
}

func utc(unix int64) string { return time.Unix(unix, 0).UTC().Format(time.RFC3339) }

// swapLeft reports whether f, at fingerprint key, is the very file rec's swap put there: the
// ordinary state of every swapped file for its whole window, and nothing to say on each scan.
func swapLeft(rec *store.Retained, f, key string) bool {
	return rec.SwappedPath == f && rec.SwappedFingerprint == key
}

// recordRetained writes the undo record of a swap that put a file at swapped, for the original of
// f held at retained, or says that it could not. "" is a swap that retained nothing.
func (e *Engine) recordRetained(ctx context.Context, f, swapped, retained string, sourceBytes int64) error {
	if retained == "" {
		return nil
	}
	err := e.undo().record(ctx, f, swapped, retained, sourceBytes)
	if err != nil {
		e.reportUnrecorded(ctx, f, retained, err)
	}
	return err
}

// stillTheOriginal reports whether f is the file this job encoded: its fingerprint is key and,
// where the undo window took a link of it, it is that link's file. Nothing else at the path is
// holdfast's to remove, and a path that cannot be read shows nothing.
func stillTheOriginal(f, key, retained string) bool {
	return probe.Fingerprint(f) == key && (retained == "" || sameRegularFile(f, retained))
}

// undoneAlready reports whether what the swap published is no longer there because it was taken
// back: nothing is at final, or, in place, the source is there again. `holdfast restore` in
// another process can do that as soon as the undo record is written.
func undoneAlready(f, key, final string) bool {
	return isGone(final) || (final == f && probe.Fingerprint(final) == key)
}

// reportUnrecorded says a swap ended with no record of the original it retained, whose bytes stay
// on disk where nothing restores or releases them. A record the ledger REFUSED, because a live
// one already names the path, is told apart from one that could not be written, and interrupted
// says beside either whether this job had been cancelled, so neither hides the other.
func (e *Engine) reportUnrecorded(ctx context.Context, f, retained string, err error) {
	args := []any{"file", f, "retained", retained, "err", err, "interrupted", ctx.Err() != nil}
	if errors.Is(err, store.ErrRetentionLive) {
		e.Log.Error("swapped, but the ledger refused to record the retained original: a live undo record already names "+
			"this path and was kept. Both originals are on disk, and `holdfast restore` knows only the recorded one", args...)
		return
	}
	e.Log.Warn("swapped, but could not record the retained original (it will not be released automatically until the record exists)", args...)
}

// sayNotRetained says that f, at fingerprint key, is skipped because its original could not be
// retained. It is a warning where a link that may be the last copy of an original is left behind, and
// where somebody has to change who owns or may write the files.
func (e *Engine) sayNotRetained(f, key, state string, err error) {
	if errors.Is(err, errLinkUnproven) {
		e.Log.Warn("skip (the original was linked, but the link or the source could not be read afterwards, so the link is kept - "+state+")",
			"file", f, "retained", retainedPathFor(f, key), "err", err)
		return
	}
	if path, ok := earlierOriginalAt(f, key); ok && errors.Is(err, errRetentionExists) {
		e.Log.Warn("skip (an earlier original is held under the name this file's would get, and it may be the last copy - "+state+")",
			"file", f, "retained", path, "err", err,
			"next", "unless `holdfast restore` lists it, move it back or remove it by hand; the file is taken on the next scan after that")
		return
	}
	say := e.Log.Info
	args := []any{"file", f, "err", err}
	if refused := (*linkRefusedError)(nil); errors.As(err, &refused) {
		if _, said := e.ownersSaid.LoadOrStore(refused.uid, true); !said {
			say = e.Log.Warn // once for each owner, since it is the same for all their files
			args = append(args, "owner", userName(refused.uid),
				"next", "run holdfast as the owner of these files, or give it write access to them, or set undo_window_hours: 0; "+
					"every other file of this owner it may not write to is skipped too")
		}
	}
	say("skip (the original could not be retained, so the swap could not be undone - "+state+")", args...)
}
