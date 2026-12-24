package engine

// Retention past the undo window (docs/undo.md#retain-until-played, issue #200 proposal E).
//
// The undo window closes on a clock. A replacement that passed every gate can still fail real
// players, and in issue #200 the first failed playback came three days after the swap, a day
// after the 24-hour window had released the original. With undo_retain_until_played written, an
// original whose window has closed is kept until ONE of:
//
//   - the playback evidence records a session on the swapped file past that fraction of it, and
//     the file is not a suspected stall (internal/playback.RetentionVerdict);
//   - undo_retain_ceiling_hours have passed since the swap;
//   - the filesystem holding it has less than undo_retain_min_free_gb free, and it is among the
//     oldest originals held past their window there (enforceFloor).
//
// Every decision here is a DELAY of a release the window would otherwise make, never an earlier
// one: an original still inside its window is untouched by all three, and evidence that cannot be
// read, or a source that has never answered, holds an original to the ceiling. The evidence is
// what the playback poll recorded in the ledger; this reads the ledger and asks no media server
// anything.

import (
	"cmp"
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/NSchatz/holdfast/internal/diskfree"
	"github.com/NSchatz/holdfast/internal/playback"
	"github.com/NSchatz/holdfast/internal/store"
)

// releaseReason is why a retention is being released.
type releaseReason int

const (
	releaseNotYet       releaseReason = iota // held past its window: nothing has released it yet
	releaseWindowClosed                      // the undo window closed, with no retention past it
	releasePlayed                            // a recorded playback passed the fraction
	releaseCeiling                           // the ceiling passed
	releaseFloor                             // the free-space floor was breached
)

// String names a reason the way the log does.
func (why releaseReason) String() string {
	switch why {
	case releasePlayed:
		return "played past undo_retain_until_played"
	case releaseCeiling:
		return "undo_retain_ceiling_hours passed"
	case releaseFloor:
		return "below undo_retain_min_free_gb"
	case releaseWindowClosed:
		return "undo window closed"
	}
	return "held"
}

// count adds one released original to the reason's figure.
func (rep *ReleaseReport) count(why releaseReason) {
	switch why {
	case releasePlayed:
		rep.ReleasedPlayed++
	case releaseCeiling:
		rep.ReleasedCeiling++
	case releaseFloor:
		rep.ReleasedFloor++
	}
}

// retentionHold is one pass's view of the evidence, built once and asked once per original whose
// window has closed.
type retentionHold struct {
	fraction float64
	ceiling  int64 // seconds after the swap
	rules    playback.Rules
	now      int64
	// byFile is the recorded sessions by swapped file; nil when they could not be read.
	byFile map[[2]string][]store.PlaybackSession
	// unread is why the evidence could not be read, "" when it was.
	unread string
	// stale is why the evidence read may be behind - no poll has read the history to its end
	// yet, or the newest poll failed - "" when it is current. It changes no decision (absent
	// evidence already holds an original), and is said so an operator knows why one is held.
	stale string
}

// retentionHold reads the evidence for this pass, or returns nil when undo_retain_until_played is
// not written: the window then closes exactly as it always has.
func (u *UndoWindow) retentionHold(ctx context.Context, now int64) *retentionHold {
	if !u.Cfg.UndoRetainEnabled() {
		return nil
	}
	h := &retentionHold{
		fraction: u.Cfg.UndoRetainUntilPlayed,
		ceiling:  int64(u.Cfg.UndoRetainCeiling().Seconds()),
		rules:    playback.RulesFor(&u.Cfg),
		now:      now,
	}
	source := strings.TrimSpace(u.Cfg.PlaybackSource)
	poll, polled, err := u.Store.PlaybackPollOf(ctx, source)
	switch {
	case err != nil:
		h.stale = "the playback poll state could not be read: " + err.Error()
	case polled && poll.LastFailure != "":
		h.stale = "the newest playback poll of " + source + " failed (" + poll.LastFailure + ")"
	case !polled || poll.CoveredThrough == 0:
		h.stale = "no playback poll has read the " + source + " history to its end yet"
	}
	sessions, err := u.Store.PlaybackEvidence(ctx)
	if err != nil {
		h.unread = "the recorded playback sessions could not be read: " + err.Error()
		return h
	}
	h.byFile = playback.SessionsByFile(sessions)
	return h
}

// decide is what releases one original whose window has closed, or releaseNotYet.
func (h *retentionHold) decide(r store.Retained) releaseReason {
	if h.now >= r.RetainedAt+h.ceiling {
		return releaseCeiling
	}
	if h.byFile == nil {
		return releaseNotYet
	}
	ans := playback.RetentionVerdict(h.byFile[[2]string{r.SwappedPath, r.SwappedFingerprint}], h.fraction, h.rules, h.now)
	if ans.Release {
		return releasePlayed
	}
	return releaseNotYet
}

// report totals what the pass kept and says, once per pass, why the evidence could not hold up
// its end. held is every original past its window this pass kept.
func (h *retentionHold) report(log *slog.Logger, held []store.Retained, rep *ReleaseReport) {
	rep.EvidenceUnread = h.unread
	for _, r := range held {
		rep.HeldPastWindow++
		rep.HeldPastWindowBytes += r.SourceBytes
	}
	if rep.ReleasedPlayed > 0 || rep.ReleasedCeiling > 0 {
		log.Info("undo retention: released original(s) held past their undo window",
			"played_past_fraction", rep.ReleasedPlayed, "ceiling_passed", rep.ReleasedCeiling)
	}
	if rep.HeldPastWindow == 0 {
		return
	}
	switch {
	case h.unread != "":
		log.Warn("undo retention: the playback evidence could not be read, so every original past its undo window "+
			"is held to undo_retain_ceiling_hours and none is released early",
			"held", rep.HeldPastWindow, "held_bytes", rep.HeldPastWindowBytes, "reason", h.unread)
	case h.stale != "":
		log.Warn("undo retention: the playback evidence may be behind, so an original past its undo window is "+
			"released only on a playback already recorded, or at undo_retain_ceiling_hours",
			"held", rep.HeldPastWindow, "held_bytes", rep.HeldPastWindowBytes, "reason", h.stale)
	default:
		log.Info("undo retention: holding original(s) past their undo window until a recorded playback passes "+
			"undo_retain_until_played or undo_retain_ceiling_hours passes",
			"held", rep.HeldPastWindow, "held_bytes", rep.HeldPastWindowBytes)
	}
}

// areaParent is the directory holding a retention's area: the source's own directory, which
// outlives the area (pruneUndoDir removes an area once it is empty).
func areaParent(r store.Retained) string { return filepath.Dir(filepath.Dir(r.RetainedPath)) }

func (u *UndoWindow) readFree(path string) (uint64, error) {
	if u.freeBytes != nil {
		return u.freeBytes(path)
	}
	return diskfree.Bytes(path)
}

func (u *UndoWindow) readFSID(path string) (string, error) {
	if u.fsID != nil {
		return u.fsID(path)
	}
	return diskfree.ID(path)
}

// enforceFloor releases, on each filesystem with less than undo_retain_min_free_gb free, the
// originals held past their window there, oldest retention first, until the free space is back
// at the floor or none is left; each at warn. It re-reads the free space after every release
// rather than trusting the size it removed, because a release frees nothing when another name
// still holds the data. An original still inside its window is never among them, and a
// filesystem whose identity or free space cannot be read releases nothing.
//
// It returns the originals still held.
func (u *UndoWindow) enforceFloor(ctx context.Context, held []store.Retained, rep *ReleaseReport) []store.Retained {
	floor := u.Cfg.UndoRetainMinFreeBytes()
	if floor == 0 || len(held) == 0 {
		return held
	}
	byFS := map[string][]store.Retained{}
	var keep []store.Retained
	for _, r := range held {
		id, err := u.readFSID(areaParent(r))
		if err != nil {
			u.Log.Warn("undo retention: could not identify the filesystem holding a retained original, so the "+
				"free-space floor does not release it", "path", r.SourcePath, "err", err)
			keep = append(keep, r)
			continue
		}
		byFS[id] = append(byFS[id], r)
	}
	ids := make([]string, 0, len(byFS))
	for id := range byFS {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		rs := byFS[id]
		slices.SortStableFunc(rs, func(a, b store.Retained) int {
			return cmp.Or(cmp.Compare(a.RetainedAt, b.RetainedAt), strings.Compare(a.SourcePath, b.SourcePath))
		})
		i := 0
		for ; i < len(rs) && ctx.Err() == nil; i++ {
			free, err := u.readFree(areaParent(rs[i]))
			if err != nil {
				u.Log.Warn("undo retention: could not read the free space on a filesystem holding originals past "+
					"their undo window, so the floor releases none of them this pass", "path", areaParent(rs[i]), "err", err)
				break
			}
			if free >= floor {
				break
			}
			switch u.settle(ctx, rs[i], releaseFloor, rep) {
			case releasedFreed, releasedShared: // said only of one that went; what was kept says why itself
				u.Log.Warn("undo retention: free space was below undo_retain_min_free_gb, so the oldest original held "+
					"past its undo window on this filesystem was released before a playback or the ceiling released it",
					"path", rs[i].SourcePath, "retained_at", rs[i].RetainedAt, "free_bytes", free, "floor_bytes", floor)
			case releasedFailed, releasedUnrooted, releasedStorageAway, releasedNotYet:
				keep = append(keep, rs[i]) // its record stays, and so does what it holds
			}
		}
		keep = append(keep, rs[i:]...)
	}
	return keep
}

// reportFloorUnmet says that free space is below the floor on a filesystem where originals are kept
// for want of their copy: no pass gives that space back. kept is those of this pass.
func (u *UndoWindow) reportFloorUnmet(kept []store.Retained) {
	floor := u.Cfg.UndoRetainMinFreeBytes()
	n, bytes := 0, int64(0)
	for _, r := range kept {
		if free, err := u.readFree(areaParent(r)); err == nil && free < floor {
			n++
			bytes += r.SourceBytes
		}
	}
	if n > 0 {
		u.Log.Warn("undo retention: free space is below undo_retain_min_free_gb, and no release will change that: the original(s) "+
			"still held there are kept because the copy they were swapped for is missing or damaged",
			"kept", n, "kept_bytes", bytes, "floor_bytes", floor,
			"next", "`holdfast restore` lists them; put each one back, or delete it by hand")
	}
}
