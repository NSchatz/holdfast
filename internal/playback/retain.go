package playback

import (
	"github.com/NSchatz/holdfast/internal/store"
)

// Retention past the undo window (docs/undo.md#retain-until-played) asks the evidence one
// question about a swapped file: has it been played far enough, by a session this ledger
// recorded, that its original may go? Everything here reads recorded sessions and nothing else;
// no evidence is never a yes.

// RetentionAnswer is what the evidence says about releasing one swapped file's original.
type RetentionAnswer struct {
	// Release is true only when a recorded session played the file past the fraction AND the
	// file is not a suspected stall.
	Release bool
	// PlayedPast is how many recorded sessions played the file past the fraction.
	PlayedPast int
	// Stalled is whether the sessions on the file are a suspected stall under the rules the
	// report derives under (Derive). A stall holds the original whatever else played it: in
	// issue #200 the film played to the end on one client and stalled on three others.
	Stalled bool
}

// playedPast reports whether one session played the file past fraction of it: it ended at or
// past that fraction, or within the end margin of the end, so a long film's credits do not hold
// it below the mark - the same reading Derive gives a play-through. A session with no offset or no
// positive duration played nothing past anything.
func (r Rules) playedPast(s store.PlaybackSession, fraction float64) bool {
	if s.OffsetMS == nil || s.DurationMS == nil || *s.DurationMS <= 0 {
		return false
	}
	off, dur := *s.OffsetMS, *s.DurationMS
	return float64(off) >= fraction*float64(dur) || dur-off <= r.EndMargin.Milliseconds()
}

// RetentionVerdict answers for the sessions recorded on one swapped file (one path and the
// fingerprint of the bytes swapped in there), at unix second now. r is the rules the report
// derives its verdicts under, so a file /api/playback calls a suspected stall is one whose
// original this never releases; fraction is undo_retain_until_played.
func RetentionVerdict(sessions []store.PlaybackSession, fraction float64, r Rules, now int64) RetentionAnswer {
	var a RetentionAnswer
	for _, s := range sessions {
		if r.playedPast(s, fraction) {
			a.PlayedPast++
		}
	}
	a.Stalled = Derive(sessions, true, r, now).Verdict == SuspectStall
	a.Release = a.PlayedPast > 0 && !a.Stalled
	return a
}

// SessionsByFile groups the recorded sessions (PlaybackEvidence's order) by the swapped file
// they played: path, then the fingerprint of the bytes swapped in there.
func SessionsByFile(sessions []store.PlaybackSession) map[[2]string][]store.PlaybackSession {
	out := map[[2]string][]store.PlaybackSession{}
	for k, ss := range groups(sessions) {
		out[[2]string{k.path, k.fingerprint}] = ss
	}
	return out
}
