// Package store is the persistent, crash-safe job ledger: a SQLite/WAL table so a worker
// pool can claim files across goroutines with no risk of two workers encoding one source.
//
// It only ever records job STATE and never touches the filesystem. The only filesystem
// mutation in the program is the atomic same-directory rename in internal/engine, which
// runs solely after verifyAgainst passes. A crash mid-encode leaves a job stuck in an active
// state; RecoverStale resets it to pending on the next startup, the source untouched.
//
// Absence is REPRESENTABLE throughout, and must stay that way. Every numeric field that a
// measurement fills is a POINTER, and every string field uses "": 0 is a legal value for
// all of them, so a plain zero cannot mean "nobody measured this" - a VMAF of 0.0 is a
// destroyed frame. nil and "" mean NOT RECORDED, and a reader is required to render them
// as such rather than as a fabricated number.
package store

import (
	"context"
	"errors"
	"time"
)

// Status is a job's lifecycle state.
type Status string

// The full set of statuses. Pending is implicit: a path+fingerprint with no row.
// Probing/Encoding/Verifying are the active sub-states a worker moves through while it
// holds the claim. Done/Skipped/Failed are terminal, Failed retryable to a configured bound.
const (
	Pending   Status = "pending"
	Probing   Status = "probing"
	Encoding  Status = "encoding"
	Verifying Status = "verifying"
	Done      Status = "done"
	Skipped   Status = "skipped"
	Failed    Status = "failed"

	// Indeterminate is a swap that FAILED and whose outcome could not be established: the
	// re-stat could not be completed, or it completed without either confirming the source
	// untouched or establishing that the swap was applied. It is its own state because it
	// is neither a success nor "a failure that left the source intact", which is what
	// Failed means on the swap path. A job in this state is PARKED: both files are kept and
	// nothing is re-attempted, in this run or any later one, until an operator records a
	// determination.
	Indeterminate Status = "indeterminate"

	// WouldTranscode is a file a DRY RUN decided: it passed every guard, so a run with
	// dry-run disabled would have transcoded it. TERMINAL for that scan, because the
	// decision is taken and a row left under `probing` makes every figure that says what
	// the run CONCLUDED report nothing. RE-CLAIMABLE, and the only terminal state that is,
	// because this is a recorded decision about a scan and not a disposal of the file:
	// treating it as done is treated would silently skip every file a dry run examined for
	// ever once the operator turns dry-run off.
	WouldTranscode Status = "would-transcode"

	// AppliedDespiteError is a swap whose rename returned an error and whose post-failure
	// re-stat established that it NONETHELESS took effect - the hazard rename(2) documents
	// for NFS, where a retransmitted request reports a failure for an operation the server
	// already performed. It is established rather than unknown, so neither Indeterminate
	// nor Failed, and not Done because no durability fsync was ordered and the caller was
	// told it failed. It needs no operator action: the file at the source path IS the
	// replacement.
	AppliedDespiteError Status = "applied-despite-error"
)

// Terminal reports whether the attempt is over and the row is its record. It is NOT a
// synonym for "never claimed again": Failed may be retried by Claim and WouldTranscode is
// re-claimable, while Indeterminate and AppliedDespiteError never are.
func (s Status) Terminal() bool {
	switch s {
	case Done, Skipped, Failed, WouldTranscode, Indeterminate, AppliedDespiteError:
		return true
	default:
		return false
	}
}

// Active reports whether s is an in-progress sub-state a worker is holding. An active row
// left behind by a crashed worker is what RecoverStale resets to pending.
func (s Status) Active() bool {
	switch s {
	case Probing, Encoding, Verifying:
		return true
	default:
		return false
	}
}

// FailureClass says whether a terminal failure's verdict is a pure function of that
// job's inputs - the source bytes, the configuration and the pinned ffmpeg build - or
// whether a later attempt could reach a different one.
//
// It is a CLOSED vocabulary of exactly two values and, like the engine's skip tokens,
// it is a WIRE FORMAT: it is stored on the row, so renaming one changes what an
// operator's existing rows mean. It is NOT a status and NOT a guard token; a failure
// carries a class beside its reason, and nothing else does.
//
// It is what lets `max_failures` mean what it says. That bound buys re-attempts, and a
// re-attempt is only worth anything when the next one could come out differently: a
// size-increase reject on the same file under the same configuration will reject
// identically on attempt three, after another full encode. So the class decides whether
// the bound is spent one attempt at a time or all at once (see Finish).
//
// Anything outside the vocabulary is TRANSIENT, including the empty value a row written
// before the class existed carries. That is the fail-safe direction and the direction is
// not symmetric: the cost of a wrong "transient" is CPU, and the cost of a wrong
// "deterministic" is a file parked at its first failure that nobody revisits.
type FailureClass string

// The two failure classes. There is no third, and no "unknown": an unrecognised value
// resolves to Transient rather than becoming a state of its own (see Class).
const (
	// FailureTransient: a later attempt may reach a different verdict. A full disk, an
	// OOM-killed ffmpeg, a store error, an output that did not decode. Retried under
	// max_failures exactly as every failure has always been.
	FailureTransient FailureClass = "transient"

	// FailureDeterministic: the same source, the same configuration and the same
	// ffmpeg build will produce this same verdict, so the attempts max_failures would
	// buy are all spent reaching it again.
	FailureDeterministic FailureClass = "deterministic"
)

// Class resolves c to a member of the vocabulary. Exactly one value is deterministic;
// EVERYTHING else - the empty value, a token from a newer build, anything an operator or
// a repair script put in the column by hand - is transient, because retrying costs CPU
// and refusing to retry costs a file.
//
// It is applied on the way IN and on the way OUT (see Finish and outcomeScan.outcome),
// so a stored class is always one of the two and a read never hands a caller a value it
// would have to interpret for itself.
func (c FailureClass) Class() FailureClass {
	if c == FailureDeterministic {
		return FailureDeterministic
	}
	return FailureTransient
}

// Final reports whether c is the class whose verdict no re-attempt can change.
func (c FailureClass) Final() bool { return c.Class() == FailureDeterministic }

// Outcome is the durable PROOF of a terminal job's result - the facts the engine
// computed while deciding whether a swap was safe (TRANSCODE-13). Before this phase
// every one of them was computed and then thrown away, which is precisely why the
// ledger could not show fidelity, why a "reclaimed" total reset to zero on every
// restart, and why the API documented a failure `reason` field that did not exist.
//
// Absence is REPRESENTABLE, and must stay that way. Every numeric field is a POINTER
// for one reason: 0 is a legal value for all of them, so a plain zero cannot mean
// "nobody measured this". A VMAF of 0.0 is a destroyed frame, not a missing
// measurement. nil means NOT RECORDED, and a reader (the API, a client) is required to
// render it as such - never as 0, never as a fabricated score. The string fields use
// "" for the same purpose, unambiguously: an empty reason/encoder/model carries no
// meaning of its own.
type Outcome struct {
	// Reason is WHY the job reached this status. For Failed it is the error text (the
	// encode error, or the gate that rejected the output), and where that verdict is
	// FINAL it says so in front of that text rather than instead of it: an operator
	// reading the row learns both that it will not be tried again and what rejected it,
	// without going to the logs. For Skipped it is the name of the GUARD that fired - a
	// stable token from internal/event, not prose, so a UI can key off it. Done needs
	// no excuse and leaves it "".
	Reason string

	// FailureClass is whether this failure's verdict is a pure function of the job's
	// inputs (see FailureClass). It is meaningful on a FAILED row and is "not recorded"
	// on every other status, exactly as the fields below are on a row that never reached
	// the code that fills them.
	//
	// Absence is NOT representable in the way the numeric fields' absence is, and that
	// is deliberate rather than an oversight: there is no "unclassified" failure to
	// represent, because a class that could not be established IS the transient one.
	// A read therefore always yields a member of the vocabulary.
	FailureClass FailureClass

	// Encoder is the encoder key (cpu / svtav1 / nvenc / …) the job actually ran, set
	// on every row that reached the encoder at all - a failure is as worth attributing
	// to its encoder as a success is.
	Encoder string

	// Profile is the name of the encode_profiles entry that supplied this job's
	// settings, and "" when the top-level settings did - which is every row a
	// configuration without profiles can produce.
	//
	// It is on the row because Encoder alone stops answering "what ran" the moment
	// profiles exist. Two files in one run can be encoded by two different encoders
	// at two different quality targets in two different containers, and an operator
	// auditing a swap after the source is gone needs to know WHICH set of settings
	// decided it - including for a skip, where the profile is what decided that the
	// file was already at its target codec.
	//
	// "" is a real value here and not a missing measurement: it says the top-level
	// settings ran. It is stored as NULL like every other empty string in this
	// struct, and read back as "" - the two are the same statement for this field.
	Profile string

	// VmafMean and VmafMin are the pooled harmonic-mean and the worst-frame VMAF, and
	// VmafModel names the libvmaf model that produced them. The model is NOT decoration: a
	// score without the model and pooling behind it is not a number anyone can interpret.
	VmafMean  *float64
	VmafMin   *float64
	VmafModel string

	// VmafPixFmt is the single pixel format BOTH streams were converted to before they were
	// compared, named by holdfast and never left to libavfilter's negotiation: an 8-bit
	// source and its 10-bit replacement are routinely compared after a conversion, and
	// upconverting the reference is not the same measurement as downconverting the output.
	//
	// VmafChroma is the worst (sub)sampled frame's PSNR over the chroma planes and
	// VmafChromaMetric names what that number is. The VMAF model is luma-only, so this is
	// the ONLY figure on the row that says whether the colour survived.
	VmafPixFmt       string
	VmafChroma       *float64
	VmafChromaMetric string

	// VmafStream names WHICH video stream of each file the comparison was made against,
	// in the specifier vocabulary the probes use ("v:0"). It belongs on the row for the
	// reason VmafPixFmt does: a source can carry more than one video stream, and a score
	// that does not say which one it looked at cannot be lined up against the guards that
	// inspected the file. It is a stable token, treated as a wire format the way VmafModel
	// and VmafChromaMetric are.
	//
	// "" is NOT RECORDED, the rule every string here keeps: a row written before this
	// fact existed, and a job whose VMAF gate never ran, record no stream. It is NULL in
	// the column and absent on the wire; it is never a fabricated "v:0", which would claim
	// a comparison nobody made.
	VmafStream string

	// Deinterlaced says whether this job's replacement was produced by DEINTERLACING the
	// source, and DeinterlaceFilter names the filter and the parameters that produced it.
	//
	// They are on the row because a deinterlace is the one transformation this tool performs
	// that the replacement cannot be read back from: every other knob changes how the same
	// picture was encoded, and this one removes the fields the source carried. A row that
	// did not say so would leave an operator holding a file whose provenance is unstatable,
	// after the source it came from was deleted.
	//
	// Deinterlaced is a POINTER for the reason every measurement here is one, and here the
	// two states it separates are the whole point: nil is NOT RECORDED - a row written
	// before this build, or one whose job never reached an encode - and an explicit false is
	// a job this build ran and did not deinterlace. Unmeasured and measured-false are
	// different facts about a source that no longer exists, and a bare false would claim the
	// second about every row of the first.
	//
	// DeinterlaceFilter carries the WHOLE expression, mode and parity included, because
	// "yadif" alone is not a transformation: the same filter at a different mode is a
	// different one. "" is NOT RECORDED, the rule every string here keeps.
	Deinterlaced      *bool
	DeinterlaceFilter string

	// Downscaled says whether this job's replacement was produced by SCALING THE PICTURE
	// DOWN to a configured `max_height`, and DownscaleScaler names the resampler that did it.
	//
	// They are on the row for the reason the deinterlace pair above is, and the claim is
	// stronger: a downscale is the transformation this tool performs that the replacement
	// most plainly cannot be read back from, because the pixels above the ceiling are simply
	// not in it. A row that did not say so would leave an operator holding a smaller file
	// with nothing to say it was meant to be smaller, after the source was deleted.
	//
	// Downscaled is a POINTER on exactly Deinterlaced's terms: nil is NOT RECORDED - a row
	// written before this build, or one whose job never reached an encode - and an explicit
	// false is a job this build ran and did not scale.
	//
	// DownscaleScaler is the algorithm, not the filter expression: two resamplers produce two
	// different pictures from one source, so "scaled" with none named beside it does not say
	// what was done. The dimensions it produced are already on the row as OutputWidth and
	// OutputHeight, measured on the file the encoder wrote rather than restated from the
	// configuration. "" is NOT RECORDED, the rule every string here keeps.
	Downscaled      *bool
	DownscaleScaler string

	// VmafScoredWidth and VmafScoredHeight are the resolution the PERCEPTUAL COMPARISON was
	// made at, recorded only where it is not the output's own size - which is to say, only on
	// a job that scaled the picture down.
	//
	// Such a job's output is scaled back UP to the source's resolution and scored there,
	// against the source exactly as it is, so that the pooled statistics carry what the
	// downscale cost. The alternative - resampling the source down to meet the output - would
	// grade an encode against a reference degraded first, and there is nothing else on this
	// row from which a reader could tell those two apart. So the resolution travels with the
	// score, exactly as VmafPixFmt and VmafStream do.
	//
	// Both are nil on every job that scaled nothing: the comparison was made at the output's
	// own size, which OutputWidth and OutputHeight already state, and a second copy of an
	// unmoved fact on every row in the field is not evidence.
	VmafScoredWidth  *int
	VmafScoredHeight *int

	// SubtitleSidecars is what this job did about its carried subtitle streams under
	// `subtitle_sidecars: text`: per stream, the sidecar it published or the reason it
	// published none (docs/design/subtitles.md#sidecars). Its zero value is NOT RECORDED,
	// which is what a job with the key off, and every row written before the column
	// existed, carries.
	SubtitleSidecars Sidecars

	// SourceCodec is the video codec the SOURCE was in when this job was decided, as
	// ffprobe named it. It is recorded on a dry-run decision, whose whole purpose is to say
	// what a real run WOULD do to that file (an operator sizing the job needs to know what
	// is being re-encoded); on every skipped row decided off a probe snapshot, so the ledger
	// can say what a skipped source was without probing it again; and on a row that is
	// encoding or verifying, from the decision that admitted it. "" is NOT RECORDED: the
	// decision was taken before any snapshot, or the snapshot named no codec. A done or a
	// failed row records none.
	SourceCodec string

	// TargetPath is the path a replacement WOULD have been written to. It is recorded by a
	// dry-run decision, whose whole purpose is to say what a real run would do to that file:
	// the container extension is configurable, so a preview that named only the source
	// leaves an operator to re-resolve the layering themselves to learn which name the swap
	// would publish under.
	//
	// It is never a claim that a file is there. A would-transcode row reaches no encode and
	// no swap, so this names a path nothing has written; "" is NOT RECORDED, the rule every
	// string here keeps, and is what a row written before this fact existed carries.
	TargetPath string

	// SourceBytes and OutputBytes are the file sizes either side of the swap. BOTH are
	// persisted rather than only their difference, which is what makes a durable lifetime
	// reclaimed total derivable and lets a UI show before and after.
	SourceBytes *int64
	OutputBytes *int64

	// The pixel dimensions either side of the job: the SOURCE's, recorded on every row a
	// probe reached, and the OUTPUT's, recorded when a file was produced and measured.
	//
	// They are on the row because resolution decides things now. A rule bands a library by
	// source height, so the band a file was judged in is the difference between a threshold
	// that fits it and one that does not - and a row that did not say how tall its source
	// was would leave an operator inferring the band from the outcome, which is backwards.
	//
	// Pointers, like every other measurement here, and the rule is the strict one: 0 is a
	// legal pixel dimension for nothing, so a 0 could only ever be a fabrication. nil is NOT
	// RECORDED - a row written before these columns existed, a guard that fired before any
	// probe, a job that produced no output - and a reader renders it as such.
	SourceWidth  *int
	SourceHeight *int
	OutputWidth  *int
	OutputHeight *int

	// EncodeMs is the wall-clock encode duration in milliseconds.
	EncodeMs *int64

	// The source-mutation guard's achieved granularity, recorded when the guard RUNS
	// (immediately before the rename) and carried to this job's terminal row. All three are
	// "" on a job that never reached the guard.

	// GuardAttributes names the source attributes the guard compared, e.g. "size,mtime".
	GuardAttributes string

	// GuardTimeResolution is the resolution of the timestamp the guard compared, as a
	// duration ("1s" for the whole-second mtime this build stats). It is REQUIRED to carry
	// a duration: it is measured, and a build that dropped it would have thrown away the
	// one number that says how sharp the guard actually is.
	GuardTimeResolution string

	// GuardResidualWindow is a CLASS LABEL - which of the two residual windows the shipped
	// documentation states applies to this job's storage - and NEVER a duration. Storage
	// classified local takes the local one; storage that is not local, network-backed or
	// undetermined alike, takes the network one. A duration is refused here because the
	// network window belongs to the client's attribute cache and nfs(5) says only "Every
	// few seconds", naming no interval and no tunable, so any number would be invented.
	GuardResidualWindow string

	// SwapCause names the CAUSE of a swap failure when this build reports it distinctly -
	// today only SwapCauseCrossFilesystem. It is "" for every other failure, so that cause
	// is never attributed to a swap that failed for some other reason.
	SwapCause string

	// DroppedStreams is which source streams this job selected away, each by its source
	// index, its type and its language as the source tagged it. The dropped bytes are not
	// recoverable from the replacement, so this row is the only record there is.
	//
	// Its zero value is NOT RECORDED, and that is distinct from a recorded EMPTY set: a
	// row written before the column existed says nothing about what it dropped, while a
	// job that applied a selection and dropped nothing has said something. A reader must
	// ask Recorded before it renders either (see DroppedStreams).
	DroppedStreams DroppedStreams

	// SelectionNotApplied names a part of the stream selection this job did NOT apply,
	// and why - today only the never-a-silent-file fallback, when applying the audio
	// selection would have left the output with no audio at all. It is a stable token
	// (see engine.SelectionNotAppliedNoAudio), treated as a wire format the way the guard
	// tokens are, and "" is NOT RECORDED: the selection applied, or this row predates the
	// column.
	SelectionNotApplied string

	// VmafSkipped names why the perceptual gate did not run on a job that reached it -
	// today only a remux whose carried video streams were established to be identical to
	// the source's. It is a stable token (see engine.VmafSkippedRemuxOnly).
	//
	// A row that carries it records NO VMAF FIGURE OF ANY KIND: every VMAF field above is
	// nil or "", because nothing was measured. That is the distinction this column is for
	// - "the gate did not run, and here is why" is a statement, where a zeroed score
	// would be a fabricated measurement of a gate nobody ran.
	VmafSkipped string

	// DecisionInputs is what the decision that wrote this row READ from the
	// configuration, and it is what lets Claim re-derive the row rather than treat it
	// as a permanent answer (see DecisionInputs and Claim). Its zero value is NOT
	// RECORDED, which is what every row written before the column existed carries and
	// what a failure - a verdict the configuration did not determine - carries too.
	DecisionInputs DecisionInputs

	// AudioTracks is what this job did to each audio track: re-encoded, kept, added, a
	// downmix added or not, or copied and why, with what each encoded track was written as
	// and the loudness mode that ran (see AudioTrack and docs/design/audio.md). Its zero
	// value is NOT RECORDED, which is what every row of a job that transformed no audio
	// carries, exactly as every row written before the column existed does.
	AudioTracks AudioTracks

	// Crop is what this job did about cropping its source under `crop: auto`: the rectangle
	// kept, or the reason the whole frame was (see CropRecord and docs/design/crop.md). Its
	// zero value is NOT RECORDED, which is what every row of a job whose root does not crop
	// carries, exactly as every row written before the column existed does.
	Crop Crop

	// Decision names the library profile that decided this file. It is embedded so a
	// reader asks a row for o.LibraryRoot exactly as it asks for o.Encoder.
	Decision
}

// Decision names the library profile a row was decided under: which root's profile
// supplied the knobs the file was judged by, and what those knobs resolved to.
//
// It exists because a library root now carries its own encoder, crf, bitrate floor and
// VMAF floors, so "what was this file judged by" stopped being answerable from the
// configuration: the file has several profiles to choose from and the row had none. And
// it is a TYPE rather than two more strings in an argument list, because two adjacent
// strings is precisely the call that silently swaps, and a row naming its digest as its
// root would be worse than one naming neither.
//
// LibraryRoot is the CLEANED path of the root the file was enumerated under.
// ProfileDigest identifies that root's RESOLVED knob values, and it is what keeps the
// row interpretable after the profile has been edited: the path alone would go on naming
// a root that now means something else. Rows decided under identical resolved values
// carry the same digest; any different value carries a different one.
//
// "" is NOT RECORDED, the rule every string on an Outcome keeps, and it is what a row
// written by an earlier build reads as. It is never a fabricated root and never a digest
// of whatever the configuration happens to say now.
type Decision struct {
	LibraryRoot   string
	ProfileDigest string
}

// SourceFacts is what one probe snapshot read about a source: its video codec as ffprobe
// named it, and its coded dimensions. A skip recorded before the claim carries it, so the
// row says what the skipped file was.
//
// The zero value is NOTHING WAS READ, and each field keeps the rule every measurement on a
// row keeps: "" and nil are NOT RECORDED and are stored NULL. A snapshot that read a codec
// and no dimensions records exactly that.
type SourceFacts struct {
	Codec  string
	Width  *int
	Height *int
}

// DecisionFacts is what the decision that admitted one attempt to the encoder established,
// and what its row carries while it is encoding and verifying: the source's size, codec and
// dimensions, and the profile that decided it. Every field is one the decision already
// held; none is measured for this record.
//
// "" and nil are NOT RECORDED and are stored NULL, never "" and never 0.
type DecisionFacts struct {
	Source      SourceFacts
	SourceBytes *int64
	Decision    Decision
}

// GuardRestoredOriginal is the one skip-guard token this package has to know by name.
//
// Every other token in Outcome.Reason is opaque here: the store records which guard
// fired and never acts on it. This one is different because the store is where the
// action has to happen. A `skipped / restored-original` row is what stands between an
// operator's rescued bytes and the gates that passed the encode they rejected, so it is
// NEVER re-opened - not by a configuration change, not by a requeue, not by a row that
// records no inputs at all - and a rule enforced only in internal/engine would be a rule
// with one check in front of an irreversible act.
//
// internal/event defines its SkipRestoredOriginal as this constant, so there is exactly
// one spelling of a token that is a stored wire format.
const GuardRestoredOriginal = "restored-original"

// SwapCauseCrossFilesystem is the distinct, machine-readable cause for a swap that
// failed because the temp and the target are not on the same mounted filesystem
// (rename(2)'s EXDEV: "oldpath and newpath are not on the same mounted filesystem").
// It is a stable token, not prose - treat it as a wire format. holdfast does NOT copy,
// move or otherwise fall back across filesystems when it sees this; it reports it.
const SwapCauseCrossFilesystem = "cross-filesystem"

// The two residual-window CLASS LABELS, deliberately the same identifiers as the anchors
// the shipped documentation carries, so a reader can grep from a job's record to the
// statement that explains it.
const (
	ResidualWindowLocal   = "residual-window-local"
	ResidualWindowNetwork = "residual-window-network"
)

// Job is a read-only snapshot of one row, returned by List. It is a reporting view and
// never a handle the engine writes back through, so exposing it cannot affect file handling.
type Job struct {
	Path        string
	Fingerprint string
	Status      Status
	FailCount   int
	Worker      string // "" when the row carries no worker (e.g. a terminal row)
	UpdatedAt   int64  // unix seconds of the last state transition

	// Outcome is the recorded proof for a terminal row, all zero on a non-terminal one.
	Outcome Outcome

	// Stamp is the schema version this row was last written under. A row written before
	// the stamp existed carries none and reads as such rather than as a version; see
	// SchemaStamp for what an unrecognised one means. It is deliberately NOT part of the
	// published API or export shape: it says what a reader is holding, which is a
	// question about the record rather than about the job.
	Stamp SchemaStamp
}

// Coverage states the SET a published figure was computed over. It travels WITH the figure,
// never beside it in a comment, because a number whose set is unstated is one an operator
// reads as covering everything they own, and the queue and history views ship only the most
// recent rows.
//
// Set names the matching rows; Window is "" for a figure over that whole set and otherwise
// names the BOUND that narrows it. The descriptor is produced by the same function that
// runs the query, so a future bounded figure cannot ship without saying what bounds it.
type Coverage struct {
	Set    string
	Window string
}

// Bucket is one keyed count in a Breakdown (a status, or a skip guard's token).
type Bucket struct {
	Key   string
	Count int64
}

// Breakdown is a keyed count over every matching row in the table.
//
// Counted is the number of rows that contributed a key; Excluded is the number that
// recorded NO key and were left out rather than folded into an "other" bucket that would
// read as a real category. Counted == 0 means NO ROW CONTRIBUTED, which a reader must
// render as "no data" and never as a set of zero counts.
//
// Err is this aggregate's OWN failure, per-aggregate on purpose: the snapshot's summary,
// queue and history must still ship when one figure cannot be read, so it is rendered as
// unavailable rather than returned up a path that would suppress the whole frame.
type Breakdown struct {
	Coverage Coverage
	Buckets  []Bucket
	Counted  int64
	Excluded int64
	Err      error
}

// Spread is the shape of one numeric aggregate over every matching row: how many rows
// contributed a recorded value, how many were excluded for want of one, and the low, mean
// and high of what was recorded. Min, Mean and Max are nil exactly when Counted == 0.
//
// Deliberately min/mean/max and NOT a median or a percentile: those are version- and
// compile-flag-gated in SQLite (median() and percentile() need 3.51.0 built with
// SQLITE_ENABLE_PERCENTILE), and a query that resolves on the developer's build but not on
// the shipped image is a runtime failure on somebody else's machine. Everything here uses
// COUNT/MIN/AVG/MAX, which every SQLite build has.
//
// Err carries this aggregate's own failure; see Breakdown.
type Spread struct {
	Coverage Coverage
	Counted  int64
	Excluded int64
	Min      *float64
	Mean     *float64
	Max      *float64
	Err      error
}

// Aggregates is the whole-ledger report the API publishes: the figures the queue and
// history views cannot give, because those ship at most a few hundred rows while a library
// holds hundreds of thousands. Every field is computed INDEPENDENTLY and carries its own
// Err, so one unreadable figure cannot blank the live page.
type Aggregates struct {
	// Outcomes is the count of terminal rows per status, over the whole table.
	Outcomes Breakdown
	// SkipsByGuard breaks every skipped row down by the guard token that skipped it, so an
	// operator never has to read the logs to learn WHICH guard fired.
	SkipsByGuard Breakdown
	// SizeRatio is the spread of output size / source size over done rows.
	SizeRatio Spread
	// EncodeMs is the spread of wall-clock encode duration, in milliseconds.
	EncodeMs Spread
	// VmafMean and VmafMin are the spreads of the two pooled VMAF statistics each done row
	// recorded. A row that recorded neither is excluded and counted, never read as a zero.
	VmafMean Spread
	VmafMin  Spread
}

// Determination is what an operator decided about a parked job. There are exactly
// two, because there are exactly two things that could have happened to the rename.
type Determination string

// The two determinations an operator may record.
const (
	SwapWasApplied  Determination = "swap-was-applied"
	SourceIsIntact  Determination = "source-is-intact"
	determinationNo Determination = "" // still parked
)

// Valid reports whether d is one of the two determinations.
func (d Determination) Valid() bool { return d == SwapWasApplied || d == SourceIsIntact }

// Disposition is what happened to ONE of the two recorded paths when a parked job was
// resolved. Every resolution carries one for EACH path; a resolution that leaves either
// path without one is refused, because an unstated disposition is exactly the state in
// which nobody can say whether a file holdfast wrote is still out there.
type Disposition string

// The four dispositions.
const (
	// KeptInPlace: the file stays and later runs treat that path NORMALLY. It is never
	// legal for a recorded REPLACEMENT path: a file holdfast wrote is never handed back to
	// enumeration as if it were a source.
	KeptInPlace Disposition = "kept-in-place"
	// RetainedExcluded: the file stays and that path remains OUT of enumeration for as long
	// as the record survives.
	RetainedExcluded Disposition = "retained-excluded"
	// Deleted: removed, and only on the operator's explicit instruction.
	Deleted Disposition = "deleted"
	// Absent: there was no file there to dispose of.
	Absent Disposition = "absent"
)

// Valid reports whether d is one of the four dispositions.
func (d Disposition) Valid() bool {
	switch d {
	case KeptInPlace, RetainedExcluded, Deleted, Absent:
		return true
	default:
		return false
	}
}

// SwapIncident is the durable record of a swap that did not complete cleanly: what is
// needed to identify BOTH files without logs, plus the operator's determination once one is
// made.
//
// It lives in its own table rather than as more columns on the jobs row, and that is
// load-bearing: the jobs row is CLEARED by Claim and PRUNED after a successful transcode,
// while the exclusion a recorded replacement path carries has to outlive both, because the
// file holdfast wrote is still on disk regardless of what happens to the job that wrote it.
type SwapIncident struct {
	ID int64

	// SourcePath and SourceFingerprint are the job this incident belongs to.
	SourcePath        string
	SourceFingerprint string

	// ReplacementPath is the path holdfast last knows the replacement to be at, which after
	// a retained failure is the retained-replacement path rather than the in-flight temp.
	ReplacementPath string

	// SourceAttrs and ReplacementAttrs are the rename-invariant attribute records taken
	// BEFORE the rename was attempted, in probe.Attributes' "size:mtime" spelling. They are
	// what makes the two files identifiable from the record alone.
	SourceAttrs      string
	ReplacementAttrs string

	// ObservedAttrs is what the post-failure re-stat saw, "" when it could not be completed.
	// On an Outcome of AppliedDespiteError it is the evidence the applied case matched on.
	ObservedAttrs string

	// Outcome is Indeterminate or AppliedDespiteError.
	Outcome Status

	// SwapError is the error text the rename returned; SwapCause is
	// SwapCauseCrossFilesystem or "".
	SwapError string
	SwapCause string

	// StorageClass and StorageType are the classification of the source's storage
	// taken AT THE TIME OF THAT SWAP.
	StorageClass string
	StorageType  string

	CreatedAt int64

	// JobOutcome is the proof the pipeline had accumulated when the swap failed.
	// RecordSwapIncident writes it onto the JOB row in the same transaction as the
	// incident, so a parked job's row still carries what an ordinary terminal row would.
	JobOutcome *Outcome

	// --- the resolution half; every field is zero while the job is parked -------

	Resolution                      Determination
	ResolvedBy                      string // who made it: "operator"
	ResolvedAt                      int64
	ObservedAtResolutionSource      string
	ObservedAtResolutionReplacement string
	DispositionSource               Disposition
	DispositionReplacement          Disposition

	// RemovalError records that a removal the resolution licensed did NOT succeed. When it
	// is non-empty the replacement's disposition has been corrected away from Deleted, so
	// the surviving file is still held out of enumeration: a licensed removal that fails
	// must never leave a record claiming a deletion that did not happen.
	RemovalError string

	// Stamp is the schema version this incident was last written under. It matters most
	// here: an incident outlives the job that created it, so it is the record most likely
	// to be read by a build that is not the one which wrote it.
	Stamp SchemaStamp
}

// Parked reports whether this incident is a parked job: indeterminate, undetermined.
func (s SwapIncident) Parked() bool {
	return s.Outcome == Indeterminate && s.Resolution == determinationNo
}

// Resolution is the operator's instruction, as the store records it.
type Resolution struct {
	Determination          Determination
	By                     string
	ObservedSource         string
	ObservedReplacement    string
	DispositionSource      Disposition
	DispositionReplacement Disposition
	RemovalError           string
}

// Prune is what one retention pass actually did. It is returned rather than logged inside
// the store so the caller can report it: a prune is the one IRREVERSIBLE act in this
// package, and an operator is owed the count.
//
// Removed is how many terminal rows were deleted. ReclaimedCarried is the bytes those rows
// contributed to the lifetime reclaimed total, moved into the durable carry-forward BEFORE
// they were deleted, so the published total does not move. Kept is how many rows the pass
// EXAMINED and refused, because removing them would change what the engine does with a
// file; it counts examined rows rather than the whole table, so it is "what this pass
// refused", the figure that tells an operator why a table stayed large.
type Prune struct {
	Removed          int64
	ReclaimedCarried int64
	Kept             int64
}

// Prunable answers the one question the retention pass cannot answer for itself: may the
// terminal row for path+fingerprint be removed WITHOUT changing what the engine would do
// with that file?
//
// It exists because a terminal row is a DECISION and not only a record. Claim refuses a
// done or skipped row outright, and the skip guards that would re-derive the same verdict
// run after Claim under whatever configuration is current, so a pruned row re-derives its
// own verdict only while that configuration has not moved. Answering means knowing whether
// the file is still in the library, which is a question about the filesystem this package
// never touches, so the caller answers.
//
// TRUE means "removing this row can cause no encode". FALSE is the safe answer and must be
// the answer whenever the caller cannot tell.
type Prunable func(path, fingerprint string, s Status) bool

// RowTotal is a count of matching rows in the LEDGER, beside the capped rows a response
// ships: /api/queue and /api/history return at most a few hundred rows, and what they are a
// few hundred OF is not something a client can derive correctly.
//
// Err is this figure's OWN failure, carried the way an Aggregate carries one: a total that
// could not be read must be STATED as unreadable beside rows that still ship, never
// reported as a total of zero.
type RowTotal struct {
	Coverage Coverage
	Count    int64
	Err      error
}

// Retained is one original the undo window is holding: a SECOND LINK to the bytes a swap
// replaced, plus everything a restore needs to put them back safely. It does not live on a
// jobs row, which the swap itself prunes, so a retention recorded there would be deleted by
// the event it exists to undo.
//
// SourcePath is the path the original is restored TO. SwappedPath is what the swap
// produced: the same path for an in-place rename, a different one when the container
// extension changed. RetainedPath is the second link holding the original's bytes alive.
// SwappedFingerprint is the size:mtime of SwappedPath taken immediately after the swap, and
// a restore refuses when it disagrees with what is there NOW, so an operator can never
// overwrite content this tool did not write. SourceBytes is what the undo window is
// HOLDING: space a reclaimed figure must not count as returned, because it has not been.
// RestoredAt is nil until the original is put back, and a RELEASED retention is deleted
// outright, so "something is retained for this path" is exactly "a row exists whose
// RestoredAt is nil".
type Retained struct {
	SourcePath         string
	SwappedPath        string
	RetainedPath       string
	SourceBytes        int64
	SwappedFingerprint string
	RetainedAt         int64
	ExpiresAt          int64
	RestoredAt         *int64

	// Stamp is the schema version this retention was last written under, carried for the
	// reason every record carries one: a reader holding it can tell which build's
	// semantics filled it rather than inferring that from which fields are empty.
	Stamp SchemaStamp
}

// BeingReleased reports whether a release sweep has claimed the record and is removing its file. The
// claim is its time, negative, in ExpiresAt, which is then no expiry to show anybody.
func (r Retained) BeingReleased() bool { return r.ExpiresAt < 0 }

// KeptReason is why an original is kept past its undo window with no end set: the copy it was
// swapped for is not there to take its place (docs/undo.md#the-copy-is-looked-at-first).
type KeptReason string

const (
	KeptCopyMissing KeptReason = "copy-missing" // nothing is at the copy's path, nor beside it
	KeptCopyDamaged KeptReason = "copy-damaged" // what is there is empty, or much smaller than the copy was
)

// keptExpiry is the expiry that stands for each reason: a time no window reaches. A build that does
// not know them reads a window that is still open, and keeps the original too.
var keptExpiry = map[KeptReason]int64{KeptCopyMissing: 1 << 41, KeptCopyDamaged: 1<<41 + 1}

// Expiry is what ExpiresAt holds for an original kept for this reason.
func (k KeptReason) Expiry() int64 { return keptExpiry[k] }

// Kept is why the original is kept past its window for want of its copy, or "". ExpiresAt is then
// no expiry to show anybody.
func (r Retained) Kept() KeptReason {
	for k, at := range keptExpiry {
		if r.ExpiresAt == at {
			return k
		}
	}
	return ""
}

// KeptWithoutCopy counts the live retentions among rows that are kept for reason, and sums their
// bytes.
func KeptWithoutCopy(rows []Retained, reason KeptReason) (count, bytes int64) {
	for _, r := range rows {
		if r.RestoredAt == nil && r.Kept() == reason {
			count++
			bytes += r.SourceBytes
		}
	}
	return count, bytes
}

// ErrRetentionLive is Retain refusing to replace a live record of another original.
var ErrRetentionLive = errors.New("a live undo record already holds an earlier original of this path")

// HeldPastWindow counts the live retentions among rows whose undo window closed at or before now,
// and sums their bytes: what undo_retain_until_played is holding past the window
// (docs/undo.md#retain-until-played). A retention is in it from the second the window's own
// release would have released it.
func HeldPastWindow(rows []Retained, now int64) (count, bytes int64) {
	for _, r := range rows {
		if r.RestoredAt == nil && r.ExpiresAt <= now {
			count++
			bytes += r.SourceBytes
		}
	}
	return count, bytes
}

// PathExclusion is one path an operator has WITHHELD from the pipeline: runtime state this
// daemon holds, recorded in its own store and never in the configuration file.
//
// It is an instruction about a PATH rather than a record of a decision about some bytes,
// which is why it is not a jobs row: a jobs row is keyed (path, fingerprint), so changing
// the file would silently drop the withholding, and Claim and the prune both remove one.
//
// It only ever WITHHOLDS. Recording one takes a file out of the pipeline; removing one puts
// it back exactly where it was, and neither reaches a media file. That is what makes it
// reversible, and the reversal is the whole reason it may be recorded from a surface that
// is not a local command.
type PathExclusion struct {
	Path      string
	CreatedAt int64

	// Stamp is the schema version this record was last written under, carried for the
	// reason every record here carries one: a reader can tell which build's semantics
	// filled it rather than inferring that from which fields are empty.
	Stamp SchemaStamp
}

// Store is the persistent job ledger. Every method is safe for concurrent use by
// multiple workers (goroutines) within one process.
type Store interface {
	// RecoverStale resets any job left in an active state back to pending - the mark of a
	// prior crashed run, since a live worker holds its claim only for the duration of one
	// in-process call. Call once at startup, before any scan.
	RecoverStale(ctx context.Context) (int, error)

	// Claim atomically attempts to take ownership of path+fingerprint for worker.
	// Returns (true, nil) if the caller now owns the job (row moved to probing) and
	// (false, nil) if it does not: the job is done/skipped and its recorded decision
	// inputs still hold, failed and already at/over maxFailures (parked), or currently
	// active (held by another worker, or stale - see RecoverStale). A fresh
	// path+fingerprint with no row yields a claim.
	//
	// A done or skipped row is terminal only FOR THE CONFIGURATION IT WAS TAKEN UNDER.
	// current is what that configuration is now FOR THIS PATH - every decision input this
	// build offers, keyed by the configuration key holding it, each resolved through the
	// whole layering that decides this path - and a row whose recorded inputs no longer
	// match it, or which records none at all, is RE-OPENED: the file is offered to the
	// pipeline exactly as an unseen file is. Re-opening is not re-encoding; the guards
	// run again, and a file that reaches the same verdict reaches it in microseconds and
	// records the current inputs on the way.
	//
	// current is a parameter rather than a setting this package holds, for the reason
	// maxFailures is one on Finish: it is the caller's configuration, the caller is the
	// only thing that can see it, and a cached copy would answer a question about a
	// configuration nobody could prove was still in force.
	//
	// Three rows are never re-opened however far the configuration has moved, because
	// what holds each of them out is not a configuration question: Indeterminate,
	// AppliedDespiteError, and a Skipped row carrying GuardRestoredOriginal.
	//
	// A WouldTranscode row DOES yield a claim, and unconditionally. It records what a dry
	// run decided about that scan, not a disposal of the file, so the run that is allowed
	// to transcode must be able to pick the file up - otherwise turning dry-run off would
	// leave every file the dry run examined permanently untouched.
	//
	// supersede names the SKIP REASONS this claim may clear on its way through, and it is
	// how a MUTABLE guard is re-evaluated. A guard whose condition an operator or the world
	// fixes - a seed that finishes, a retention area that becomes writable, a withholding
	// that is lifted - parks its file behind a skipped row, and the caller reaching this
	// call at all is that guard saying the condition no longer holds. Where the row IS such
	// a skip, it is removed and the file is claimed exactly as an unseen file is; where it
	// is anything else, including a skip carrying a reason not named here, nothing is
	// written and the ordinary rules above decide.
	//
	// It belongs here and not in a ClearSkip beside the call because the status and the
	// reason are already read, inside the one transaction that decides claimability. A
	// caller clearing from outside has to guess, so it issues the delete for every file of
	// every pass - on a processed library that is one write per named reason per file per
	// scan, serialized on the single write connection, matching no row. Named here, the
	// write happens only where there is a row to write.
	//
	// Pass nothing to supersede no row, which is every caller but the scan's own pre-claim
	// path. A reason that would re-open a verdict about the FILE (its codec, its bitrate,
	// its shape) does not belong in it: those are real outcomes, re-opened by the decision
	// inputs above and by nothing else. GuardRestoredOriginal is refused outright by
	// reopens and must never be named here either.
	Claim(ctx context.Context, path, fingerprint, worker string, maxFailures int,
		current DecisionInputs, supersede ...string) (bool, error)

	// Reopen clears what ONE terminal row recorded about the configuration its decision
	// was taken under, so the next Claim reads that decision as one it cannot re-derive
	// and offers the file to the pipeline. It is the store half of `holdfast requeue`:
	// the lever for the rows a configuration change cannot reason about.
	//
	// It re-opens by the SAME mechanism a configuration change does rather than by
	// deleting the row, and that is load-bearing twice over. A deleted done row takes its
	// contribution to the lifetime reclaimed total with it, and a deleted failed row
	// takes the attempt accounting that parked it.
	//
	// clearFailures additionally resets the attempt count, which is what re-opens a row
	// parked at max_failures - the count is the only thing holding it (see Claim).
	//
	// It REFUSES the three rows that are never re-opened, in its own WHERE clause and not
	// on the caller's word: Indeterminate, AppliedDespiteError, and a Skipped row
	// carrying GuardRestoredOriginal. Reports whether a row actually moved, so a caller
	// counts what it changed rather than what it asked for.
	Reopen(ctx context.Context, path, fingerprint string, clearFailures bool) (bool, error)

	// RefusesClaim reports whether Claim, with the same arguments, would refuse because of the row
	// at path+fingerprint. It is a read. It is for a file that has a row under another name of
	// its folder: that row holds the file as if it were claimed under that name.
	RefusesClaim(ctx context.Context, path, fingerprint string, maxFailures int,
		current DecisionInputs, supersede ...string) (bool, error)

	// TerminalHolds reports which fingerprints recorded AT THIS PATH would turn a Claim
	// away because their row is terminal and its recorded decision inputs still match what
	// current resolves for the path. It is the read-only half of the question Claim answers, taken with the
	// same predicates, and it exists so a caller can decline to SPEND a worker on a file
	// the claim would refuse without holding a second copy of the re-opening rule.
	//
	// It is never a verdict. It writes nothing, moves no row and decides nothing about the
	// file: a caller that acts on it declines to offer a file this pass, and the next pass
	// asks again. Claim remains the only thing that admits a file to the pipeline.
	//
	// It answers about the PATH and returns the fingerprints, because a row is keyed by
	// path AND fingerprint: a file that has been edited or re-downloaded leaves its old
	// row behind and is claimed exactly as an unseen file is, so a caller may only act on
	// this where it can show the file still keys to one of the rows returned. An empty
	// result means no row here would refuse a claim on those grounds.
	//
	// current is asked ONCE PER ROW, with the source height THAT row stored, because under
	// a root whose rules band on the height the inputs in force depend on it. The height is
	// a fact about the file the row's fingerprint names and about no other, so an answer
	// taken from it is only ever returned under that fingerprint. A row that stores no
	// height (or a zero, which is no height) where one is needed is not a hold, and neither
	// is one whose path is under no configured root: current says so (determined, rooted)
	// and nothing is guessed in its place.
	//
	// supersede carries the same skip reasons Claim is passed, so a row a mutable guard
	// parked - one the claim would clear and re-claim - is not reported as a hold.
	TerminalHolds(ctx context.Context, path string, current InputsForPath,
		supersede ...string) ([]string, error)

	// SurveyDecisionInputs reports what the ledger says about the configuration its
	// terminal decisions were taken under, measured against current: how many done and
	// skipped rows record inputs that have moved, how many record none at all, and how
	// many still match. A run announces the first two before its scan so a re-derivation
	// is stated rather than discovered. A pure read.
	//
	// current is asked PER ROW, about that row's own path, because that is how a claim
	// asks it: the same file's inputs resolve differently under two library roots, and
	// again under an encode profile whose match selects it. A survey measuring the whole
	// ledger against one value would report a count no scan will act on. It is handed the
	// row's stored source height too, because a root that bands its files resolves each
	// one under the band its height selects (see InputsForPath).
	SurveyDecisionInputs(ctx context.Context, current InputsForPath) (DecisionInputsSurvey, error)

	// Advance records a non-terminal state transition for a job the caller already
	// holds (e.g. probing -> encoding -> verifying).
	Advance(ctx context.Context, path, fingerprint string, s Status) error

	// AdmitToEncoder moves a row the caller holds in probing to encoding and records, in the
	// same statement, the DECISION FACTS of the attempt that admitted it: what the source is
	// and which profile decided it. They are what an operator reads off the in-flight row,
	// and they stay on it through verifying until the terminal write, which defines the
	// row's whole proof as it always has.
	//
	// It writes the six decision columns and nothing else an outcome carries, and only onto a
	// row that is still probing: a row any other writer has since moved is left exactly as
	// that writer left it. One statement, so no reader sees an encoding row without its
	// facts or a probing row with them. A fact the decision did not establish is recorded
	// NULL, never "" and never 0.
	//
	// It is REPORTING. The caller survives its error and advances the row by Advance.
	AdmitToEncoder(ctx context.Context, path, fingerprint string, d DecisionFacts) error

	// Finish records a terminal outcome for path+fingerprint. Failed increments
	// fail_count (retry accounting); Done/Skipped do not.
	//
	// o is the proof of that outcome (TRANSCODE-13); nil records none. Finish always
	// writes the FULL outcome column set, so a nil o - or a nil field within it -
	// CLEARS the corresponding column. That is deliberate: a row's proof must always
	// describe its CURRENT status. A file that failed (reason recorded), was retried,
	// and then succeeded must not sit in the ledger as "done" with the old failure's
	// reason still attached to it.
	//
	// maxFailures is the attempt bound the caller is running under - the same bound it
	// passes to Claim, which is why it is a parameter here rather than a setting this
	// package holds. It governs ONE thing: a Failed row whose class is deterministic
	// spends the whole bound in this write instead of one attempt of it, because the
	// verdict is a pure function of inputs that have not moved and the remaining
	// attempts would each cost a full encode to reach it again. No new status and no
	// second parking mechanism: the row is an ordinary failed row that Claim then
	// refuses on the ordinary fail_count >= maxFailures rule, and the count is the only
	// thing holding it. A transient failure is unaffected, and so is every non-Failed
	// status; 0 or less means "no bound", under which nothing is parked early.
	Finish(ctx context.Context, path, fingerprint string, s Status, o *Outcome, maxFailures int) error

	// Delete removes the row for path+fingerprint, a no-op if absent. After a successful
	// transcode the pre-swap row is deleted, so the table does not accumulate one dangling
	// row per transcoded file. A row a restore wrote is left alone, here and in Finish: the
	// operator's act outranks whatever the job that swapped the file still has to write.
	Delete(ctx context.Context, path, fingerprint string) error

	// Get returns the current status and fail_count for path+fingerprint, and
	// whether a row exists at all (exists=false + status="" means never seen).
	Get(ctx context.Context, path, fingerprint string) (status Status, failCount int, exists bool, err error)

	// List returns job rows for reporting, in ListPage's order: newest-updated first, then
	// path, then fingerprint. A non-empty statuses filters to that set; limit > 0 caps the
	// result. It is a pure read, so no amount of API traffic can alter file handling.
	List(ctx context.Context, statuses []Status, limit int) ([]Job, error)

	// ListPage is one PAGE of the rows in a status set, in a TOTAL order: newest transition
	// first, then path ascending, then fingerprint ascending (history_page.go). It returns
	// at most limit rows strictly after the position given (the newest rows when after is
	// nil) and whether a further row follows them. A pure read, like List.
	ListPage(ctx context.Context, statuses []Status, after *PagePosition, limit int) (rows []Job, more bool, err error)

	// Summary counts rows per status; only statuses with at least one row appear.
	Summary(ctx context.Context) (map[Status]int, error)

	// ReclaimedTotal is the durable lifetime reclaimed-space total: the sum of
	// (source_bytes - output_bytes) over every Done row that recorded both, which is what a
	// reclaimed figure must be built on instead of a per-process counter that resets on
	// every restart. Rows carrying no sizes are not counted, never counted as zero. It sums
	// the live rows PLUS the durable carry-forward a prune leaves behind, so bounding the
	// ledger cannot make this figure run backwards.
	ReclaimedTotal(ctx context.Context) (int64, error)

	// PruneTerminal enforces a ledger retention of at most maxRows TERMINAL rows, deleting
	// the oldest beyond it. maxRows <= 0 is retention DISABLED and reads nothing.
	//
	// Three rules govern what it may take:
	//
	//  1. A row's contribution to the durable lifetime reclaimed total is CARRIED FORWARD
	//     into ledger_totals in the same transaction that deletes it, so the published
	//     total is identical either side of a prune, on the running server whose baseline
	//     is frozen at startup and after the restart that re-reads it.
	//  2. A row prunable says no to is KEPT. A terminal row is a decision the engine
	//     enforces through Claim, so removing the row of a file still in the library hands
	//     that file to the encoder whenever the configuration the verdict was taken under
	//     has since moved. Only the caller can see the library. A nil prunable keeps all.
	//  3. A FAILED row at maxFailures is PARKED: the engine refuses to claim it, and
	//     deleting it would reset that accounting and hand the file back to the encoder.
	//     The store can see this in its own columns, so it is refused here as well as by
	//     rule 2: the one irreversible act in this package does not rest on a single check.
	//
	// Rules 2 and 3 are counted in Prune.Kept and are why the ledger may sit ABOVE maxRows:
	// a retention that cannot be met without causing an encode is not met, and the count is
	// reported rather than hidden.
	//
	// The pass runs in BATCHES, each its own transaction: a 300,000-row ledger must not
	// hold the single serialized write connection for one enormous DELETE, and a failure
	// part way through leaves the rows it did not remove in place with the total already
	// correct for the rows it did.
	PruneTerminal(ctx context.Context, maxRows, maxFailures int, prunable Prunable) (Prune, error)

	// CountRows counts the rows matching statuses over the WHOLE table: the total a capped
	// response was capped against. It is its own read rather than a projection of Summary,
	// for the reason the aggregates are their own reads: /api/queue and /api/history must
	// still return their rows when this figure cannot be read.
	CountRows(ctx context.Context, statuses []Status) RowTotal

	// EachTerminal streams every terminal row, oldest transition first. A ledger that has
	// outgrown a capped API response has also outgrown a []Job, so rows are handed over one
	// at a time and never accumulated. fn's error stops the walk and is returned.
	EachTerminal(ctx context.Context, fn func(Job) error) error

	// Aggregates computes the published whole-ledger figures, each over EVERY matching row
	// and never over the capped rows List ships. It returns no error: every figure reports
	// its own failure in its Err, so one unreadable aggregate is rendered unavailable while
	// the snapshot carrying it still ships.
	Aggregates(ctx context.Context) Aggregates

	// RecordSkip persists a Skipped row carrying reason for a guard that fires BEFORE
	// Claim - today only the hardlink guard, whose decision must stay unclaimed (it
	// never enters the encode pipeline) yet must still be visible as a skip in the history
	// (TRANSCODE-14: "which guard fired"). It INSERTs a fresh skipped row, or converts
	// a pending row; it deliberately does NOT overwrite a row that already carries a
	// terminal outcome (done/failed/another skip), so a real proof is never clobbered
	// by a mutable guard. Reports changed=true only when it actually inserted/converted
	// a row (not on the idempotent re-run where the skipped row already exists), so a
	// caller emits an event - and a metrics/notify observer counts the skip - exactly
	// once, not once per scan.
	//
	// by is the library profile that decided the skip, recorded on the row for the same
	// reason Finish records it: a skipped row is a terminal record of a decision, and
	// the guard that produced this one (skip_hardlinked) is itself per root.
	//
	// profile is the name of the ENCODE profile that supplied the settings this guard was
	// decided against, "" when nothing matched. A row this writes is TERMINAL, so it owes
	// that attribution exactly as a row Finish writes does. The two are the only outcome
	// values this method carries, because they are the only ones that describe the SKIP
	// rather than an encode that never happened - and profile sits AFTER by rather than
	// beside reason on purpose: two adjacent strings is precisely the call that silently
	// swaps, and a row naming its guard as its profile would be worse than one naming
	// neither.
	//
	// src is what the probe snapshot ALREADY TAKEN for this file read about the source, and
	// its zero value where none was taken before the guard fired: the row then records NULL
	// for each of them, never "" and never 0. They describe the source and not an encode, so
	// they belong to this attempt exactly as the reason does.
	RecordSkip(ctx context.Context, path, fingerprint, reason string, by Decision, profile string, src SourceFacts) (changed bool, err error)

	// RecordRestored records that an operator put the original at path back: a skipped row
	// carrying GuardRestoredOriginal, which no claim and no requeue re-opens. Unlike RecordSkip it
	// REPLACES whatever row stands at that key. Every other row there is a verdict on the same
	// bytes that some later scan may take back - a mutable guard's, a failure with attempts left,
	// a decision whose settings moved - and the operator's own act outranks all of them.
	//
	// No library profile, encode profile or source fact is recorded: no profile judged the file
	// and nothing read it, and naming one would attribute the row to a decision nothing made.
	RecordRestored(ctx context.Context, path, fingerprint string) error

	// ClearSkip deletes the row ONLY when it is a Skipped row whose reason matches: one
	// mutable guard's parked file, released. The reason+status match is what keeps it from
	// ever touching a real outcome, and it is a no-op when no such row exists.
	//
	// THE SCAN NO LONGER ASKS IT. Every guard whose file it used to release now names its
	// reason to Claim's supersede instead, because the scan cannot know whether there is a
	// row here without reading one, and asking blind is a write statement per guard per
	// file per pass that matches nothing on a library with nothing to do. This stays as the
	// standalone primitive for a caller that wants exactly this one row gone and is not
	// also claiming the file.
	ClearSkip(ctx context.Context, path, fingerprint, reason string) error

	// RecordSwapIncident persists a swap that did not complete cleanly. It writes the
	// incident row AND moves the job row to the matching status in ONE transaction, so a
	// job can never sit in a state whose supporting facts were not written, or the reverse.
	// An error means NEITHER landed, which is the only condition under which the caller may
	// treat the outcome as unpersisted.
	RecordSwapIncident(ctx context.Context, in SwapIncident) error

	// ParkedIncidents returns every parked job - recorded indeterminate, no operator
	// determination yet - oldest first. A run reads this at startup to report them and
	// to hold both of each job's recorded paths back from the scan.
	ParkedIncidents(ctx context.Context) ([]SwapIncident, error)

	// ExcludedReplacementPaths returns every path a record carries as a job's replacement
	// path whose disposition is neither deleted nor absent: every path where a file
	// holdfast wrote may still be, none of which enumeration may treat as a source. The
	// exclusion is keyed to the EXISTENCE OF THE RECORD and not to the parked state, since
	// a replacement retained after a job is resolved is still a file holdfast wrote, and
	// enumerating it would queue a gate-passed encode as a source and leave a permanent
	// duplicate.
	ExcludedReplacementPaths(ctx context.Context) ([]string, error)

	// ResolveIncident records an operator's determination against a parked incident and
	// RELEASES the job: the incident keeps the durable record, and the jobs row is removed
	// so a later run treats that path as new work rather than as a job to re-park. Both
	// dispositions are required and a replacement path may never be kept-in-place.
	ResolveIncident(ctx context.Context, id int64, r Resolution) error

	// AmendReplacementDisposition corrects an already-recorded replacement disposition and
	// attaches the reason. It exists for one situation: the removal a resolution licensed
	// was ordered AFTER the record was made durable and then did not succeed. The record
	// must not go on claiming a deletion that did not happen, so the disposition moves back
	// to retained-excluded and the surviving file stays out of enumeration.
	AmendReplacementDisposition(ctx context.Context, id int64, d Disposition, removalErr string) error

	// IncidentByID returns one incident.
	IncidentByID(ctx context.Context, id int64) (SwapIncident, bool, error)

	// HeldByUndoWindow is the number of bytes the undo window is still HOLDING: the sum of
	// SourceBytes over every retention neither restored nor released. It is reported BESIDE
	// ReclaimedTotal and never folded into it, because a retained original's bytes have not
	// been returned to the filesystem and a reclaimed figure that counted them would tell an
	// operator space is free while it is not. It falls to zero as the releases run.
	HeldByUndoWindow(ctx context.Context) (int64, error)

	// HeldBySource returns every LIVE retention's source path and held bytes, source path
	// ascending: the rows HeldByUndoWindow sums, one by one, so a caller can split that
	// figure by library root. It is a read: it releases, restores and re-dates nothing.
	HeldBySource(ctx context.Context) ([]HeldSource, error)

	// RootTotals returns the per-root sizing figures of the ledger, one entry per RECORDED
	// library root (and one under "" for the rows that recorded none), root ascending: the
	// `would-transcode` candidates with and without a recorded source size, and the `done`
	// rows a projection can be measured on. It is whole-ledger work, so a caller that
	// publishes it bounds how often it is asked. It is a read and writes no row.
	RootTotals(ctx context.Context) ([]RootTotal, error)

	// Retain records one retained original, replacing a RESTORED record for the same source
	// path. A LIVE one is never replaced: it is the only thing that can restore or release the
	// original it names, so Retain changes nothing and returns ErrRetentionLive. The one live
	// record it does bring up to date is one naming the same retained file, which an
	// interrupted run leaves for the swap that finishes it.
	Retain(ctx context.Context, r Retained) error

	// GetRetained returns the retention record for path, which may be named EITHER by its
	// source path or by the path the swap produced: after a container-changing swap the
	// only name an operator can see in their library is the latter, and being asked to
	// restore the file that is actually there must not be a miss. Rows already restored ARE
	// returned, so a caller can report the restore rather than an absence; a released
	// retention is gone from the table entirely.
	GetRetained(ctx context.Context, path string) (r Retained, exists bool, err error)

	// LiveRetentionsAt returns every LIVE retention naming path, as the path its original was
	// swapped out of or as the path the swap produced, oldest expiry first. It is what stands
	// in front of a swap, asked once per file per scan, and unlike GetRetained it never answers
	// with a restored row that hides a live one.
	LiveRetentionsAt(ctx context.Context, path string) ([]Retained, error)

	// ListRetained returns every LIVE retention, oldest expiry first. It is what the release
	// sweep walks and what `holdfast restore` lists.
	ListRetained(ctx context.Context) ([]Retained, error)

	// MarkRestored stamps a retention as restored at unix second at. The row is KEPT: the
	// restore is a ledger fact, and deleting it would leave the ledger reporting only the
	// swap that has just been undone.
	MarkRestored(ctx context.Context, sourcePath string, at int64) error

	// DropRetained deletes the LIVE record of the original of sourcePath held at retainedPath: the
	// release sweep once the retained name is gone, and a restore that finds the original no
	// longer on disk. In both cases there is nothing left to restore, and a record that
	// promised one would be a promise the tool cannot keep. Both paths are matched, because a
	// caller acts on a record it read earlier: by now another process may have released that
	// original and swapped the next file there, and the record then at sourcePath is the only
	// thing that can restore or release THAT one. A record that is not the one meant is left.
	DropRetained(ctx context.Context, sourcePath, retainedPath string) error

	// SetRetentionExpiry changes the expiry of the live record r, and DropRetentionAsRead deletes
	// it, each only while the record is still exactly the one the caller read: the same swap, the
	// same retained path and the same expiry, not restored. False says it is not, and nothing was
	// changed. They are what a release sweep and a job that takes the same retained original again
	// settle it with, one process against another: whichever writes first, the other sees it.
	SetRetentionExpiry(ctx context.Context, r Retained, expiresAt int64) (bool, error)
	DropRetentionAsRead(ctx context.Context, r Retained) (bool, error)

	// SearchPath returns the rows in statuses whose PATH contains term, newest transition
	// first and capped at limit, together with how many matched over the WHOLE ledger.
	//
	// It is the query List cannot answer. List ships the most recent rows and nothing else,
	// so "find the row for THIS file" is unanswerable from it the moment a library outgrows
	// the cap - and that is the ordinary case, not the edge one. This searches every
	// matching row and reports the count beside the ones it ships, so a caller that took
	// the cap can say what it capped against.
	//
	// The match is a substring of the path, case-insensitively for ASCII, and the term is
	// taken as TEXT: a `%` or a `_` in it matches those characters and never a wildcard, so
	// a path is searched for rather than a pattern.
	//
	// The total is a RowTotal and carries its OWN failure, the way an aggregate does: a
	// count that could not be read is STATED as unreadable beside rows that still ship,
	// never reported as a total of zero. The returned error is the ROWS' failure alone.
	SearchPath(ctx context.Context, statuses []Status, term string, limit int) ([]Job, RowTotal, error)

	// ExcludePath records that path is WITHHELD from the pipeline, and reports whether the
	// record is new (recording a path already withheld changes nothing and says so).
	//
	// It is idempotent and it is reversible: the only thing it can do is take a file OUT of
	// the pipeline, and UnexcludePath puts it back. It writes no media file, offers nothing
	// to the encoder, and never touches the configuration file.
	ExcludePath(ctx context.Context, path string) (bool, error)

	// UnexcludePath removes a withholding, and reports whether a record actually went. The
	// path is eligible again on the next scan, exactly as it was before it was withheld:
	// the engine's guard clears its own stale row when the withholding is gone.
	UnexcludePath(ctx context.Context, path string) (bool, error)

	// HeldPaths returns every path the ledger holds a file by until somebody acts, whatever the
	// configuration says: withheld, restored, parked at maxFailures, or parked by a swap nobody can
	// vouch for. It reads the whole ledger, so it is for once per pass.
	HeldPaths(ctx context.Context, maxFailures int) ([]string, error)

	// ExcludedPaths returns every withholding in force, oldest first. It is what the
	// operator's own surface renders: a withholding nobody can see is a file that silently
	// stopped being worked on.
	ExcludedPaths(ctx context.Context) ([]PathExclusion, error)

	// PathIsExcluded reports whether path is withheld. It is the engine's own read, asked
	// per file at the door into the pipeline rather than off a snapshot taken when the run
	// began: a withholding recorded while a scan is under way holds for the rest of it.
	PathIsExcluded(ctx context.Context, path string) (bool, error)

	// HealthLedger is the library health sweep's record (docs/design/health-sweep.md).
	HealthLedger

	// PlaybackLedger is playback evidence's record (docs/design/playback-evidence.md).
	PlaybackLedger

	// Close releases the underlying database handle.
	Close() error
}

// HealthLedger is the health sweep's half of the store: the sweeps and the per-file checks
// they recorded. Nothing in the encode pipeline reads it.
type HealthLedger interface {
	// StartHealthSweep opens a new sweep, after dropping the checks of every sweep older
	// than the newest finished one.
	StartHealthSweep(ctx context.Context, at time.Time) (HealthSweep, error)
	// FinishHealthSweep marks a running sweep finished and writes its counts, keeping the
	// last results of the folders it did not read.
	FinishHealthSweep(ctx context.Context, id int64, at time.Time, unread HealthUnread) error
	// DropKeptHealthChecks drops what an interrupted FinishHealthSweep left in a sweep.
	DropKeptHealthChecks(ctx context.Context, id int64) error
	// LatestHealthSweep is the newest sweep, finished or not.
	LatestHealthSweep(ctx context.Context) (HealthSweep, bool, error)
	// LastFinishedHealthSweep is the newest sweep that ran to the end.
	LastFinishedHealthSweep(ctx context.Context) (HealthSweep, bool, error)
	// RecordHealthCheck writes, or replaces, one path's result in one sweep.
	RecordHealthCheck(ctx context.Context, c HealthCheck) error
	// HealthCheckOf is one path's result in one sweep, if it was checked.
	HealthCheckOf(ctx context.Context, sweepID int64, path string) (HealthCheck, bool, error)
	// HealthCountsOf counts one sweep's checks by result.
	HealthCountsOf(ctx context.Context, sweepID int64) (HealthCounts, error)
	// HealthProblems lists the files one sweep found corrupt, and the files and folders it
	// could not read.
	HealthProblems(ctx context.Context, sweepID int64, limit int) ([]HealthCheck, error)
}
