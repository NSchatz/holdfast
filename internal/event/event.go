// Package event is what the engine tells its observers: the Event it emits, the live
// Progress one may carry, and the closed vocabularies a skipped or a failed job is reported
// under. It is a leaf so that a package which only reads events (the HTTP surface, the
// metrics, the notifications, the media-server clients) does not depend on internal/engine,
// and a change to the engine does not re-run that package's tests. internal/engine
// re-exports all of it under the same names.
package event

import (
	"github.com/NSchatz/holdfast/internal/store"
)

// Progress is one live report from a RUNNING encoder: how far through the source it has
// got. It is live state about a process, never a ledger fact, so nothing here is persisted.
//
// PositionSec is the position in the SOURCE timeline, in seconds. DurationSec is the
// length it is measured against, or nil when the container reports none. nil is UNKNOWN
// and must be rendered as such: a zero would read as an encode complete the instant it
// starts.
type Progress struct {
	PositionSec float64
	DurationSec *float64
}

// Event is a job-state change the engine emits to an optional Observer: a copy of
// already-committed facts. Emission sits beside the store writes, never in place of
// them, and nothing is read back, so no observer can slow, stall or alter file handling.
type Event struct {
	// Path is the FINAL post-swap path for a Done event, the source path otherwise.
	Path string
	// Status is the job's new state.
	Status store.Status
	// Worker owns the transition, "" when a skip was decided before any claim.
	Worker string

	// Gate is WHICH gate or stage rejected this job, on a FAILED event and on no other
	// (see the Gate* constants). It is decided at the line that refused the job and
	// carried out from there, never read back off the Reason text: a consumer that
	// classified failures by matching on an error message would drift the moment one was
	// reworded, and the message is unbounded where this is a closed vocabulary.
	//
	// It rides the EVENT rather than the Outcome deliberately. The Outcome is the durable
	// row, and this is an observer's label: carrying it here answers "what rejected this"
	// for the live surfaces without changing the shape of anything stored.
	//
	// "" is "not attributed", which a consumer counts under GateOther rather than dropping
	// - a failure that vanished from a per-gate count would make those counts disagree
	// with the failure count beside them.
	Gate string

	// Outcome is the proof of a TERMINAL transition and nil on every other event. It is
	// the SAME value handed to Store.Finish, so an observer and the ledger cannot drift
	// apart. A nil numeric in it is "not recorded", never 0, and Done is emitted exactly
	// once, so a consumer may sum across Done events without double-counting.
	Outcome *store.Outcome

	// Progress, when non-nil, makes this a live report rather than a state TRANSITION:
	// the job has not moved. These carry no Outcome and count towards nothing, so a
	// consumer switching on Status is unaffected and must stay that way. Not persisted:
	// after a restart an in-flight job simply has no progress reported yet.
	Progress *Progress
}

// BytesReclaimed is the space a successful swap freed, derived from the Outcome rather
// than carried as a second field so the event and the ledger cannot disagree about it.
// It is 0 for any event that did not record both sizes, and never negative: the clamp
// means a bug in the strictly-smaller gate cannot make a reclaimed total run backwards.
func (e Event) BytesReclaimed() int64 {
	if e.Outcome == nil || e.Outcome.SourceBytes == nil || e.Outcome.OutputBytes == nil {
		return 0
	}
	n := *e.Outcome.SourceBytes - *e.Outcome.OutputBytes
	if n < 0 {
		return 0
	}
	return n
}

// Observer receives engine Events. It MUST be non-blocking and safe for concurrent
// calls: several workers emit at once, and one that blocked here would stall an encode.
// nil disables emission.
type Observer func(Event)
