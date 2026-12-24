package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NSchatz/holdfast/internal/event"
	"github.com/NSchatz/holdfast/internal/store"
)

// Reporting caps. A library can hold hundreds of thousands of rows; the API never
// ships an unbounded payload. The queue (pending+active) and history (terminal)
// views are capped - documented as a known limitation (the API shows the most
// recent activity, not the entire ledger).
const (
	queueLimit   = 500
	historyLimit = 200
)

// activeAndPending are the non-terminal statuses shown in the "queue" view.
var activeAndPending = []store.Status{store.Pending, store.Probing, store.Encoding, store.Verifying}

// terminal are the statuses shown in the "history" view.
//
// The two FILESYSTEM-1 outcomes are here for a reason that is not cosmetic: a job
// parked indeterminate, or one applied despite an error, must be reported AS THE STATE
// IT IS IN. Leaving them out would have made a parked job - the one job in the whole
// report that is actually waiting for a human - the only job that never appears
// anywhere, which is the same failure as reporting it as a success.
//
// A dry run's recorded decision is here too, and the split it lands on is a partition of
// the whole vocabulary, so it goes in exactly one side. It is the terminal one: the
// decision is complete for that scan, and the operator reading it is comparing candidates
// against the skipped and the actually-reclaimed counts - which is this view. Serving it
// in the queue would say a worker is still examining a file nothing is examining.
var terminal = []store.Status{
	store.Done, store.Skipped, store.Failed, store.WouldTranscode,
	store.Indeterminate, store.AppliedDespiteError,
}

// jobDTO is the wire shape of one job row (a reporting projection of store.Job -
// fingerprint is intentionally omitted; it is an internal dedup key, not UI data).
//
// The outcome fields (TRANSCODE-13) are what makes `GET /api/history` honest: the
// README has always documented it as returning terminal jobs "with reason", and until
// now there was no reason field to return.
//
// The numeric outcome fields are POINTERS and are deliberately NOT `omitempty`: they
// serialize as an explicit JSON `null` when the fact was never recorded, so a client
// can tell "not recorded" from a real 0 and render it as such. Dropping the key (or
// emitting 0) would hand a client a fabricated fidelity score - precisely the overclaim
// the whole fidelity track exists to prevent.
type jobDTO struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Worker    string `json:"worker,omitempty"`
	FailCount int    `json:"fail_count"`
	UpdatedAt int64  `json:"updated_at"`

	// Reason: the error text for a failed job, or WHICH GUARD skipped a skipped one
	// (a stable token - see internal/event's Skip* constants).
	Reason string `json:"reason,omitempty"`
	// Encoder that ran (cpu / svtav1 / nvenc / …).
	Encoder string `json:"encoder,omitempty"`
	// Profile is the encode_profiles entry that supplied this job's settings, or
	// "" for the top-level settings.
	//
	// It is deliberately NOT `omitempty`, unlike Encoder beside it. "" is a REAL
	// value for this field - it says the top-level settings ran - so omitting the
	// key would leave a consumer unable to tell "this build does not report the
	// profile" from "no profile was used", which is exactly the distinction an
	// export exists to preserve. The key is always present; its value says which.
	Profile string `json:"profile"`
	// The VMAF pair and the model that produced it. A score is meaningless without its
	// model, so they travel together or not at all.
	VmafMean  *float64 `json:"vmaf_mean"`
	VmafMin   *float64 `json:"vmaf_min"`
	VmafModel string   `json:"vmaf_model,omitempty"`
	// What the comparison was made IN, and what it found in the colour planes
	// (GATE-4). VmafPixFmt is the single pixel format both streams were converted to
	// before scoring; VmafChromaMetric names the chroma metric and its unit.
	//
	// The two strings are `omitempty` - a row that recorded no comparison carries
	// neither key, exactly as vmaf_model already behaves, so a client never has to
	// decide what an empty string means. VmafChroma is a POINTER without omitempty,
	// following vmaf_mean/vmaf_min: it serializes as an explicit JSON null, which
	// states "not recorded" rather than leaving a client to infer it from a missing
	// key - and it is the field where the distinction bites hardest, because 0.0 dB
	// is an obliterated chroma plane and not an absence.
	VmafPixFmt       string   `json:"vmaf_pix_fmt,omitempty"`
	VmafChroma       *float64 `json:"vmaf_chroma"`
	VmafChromaMetric string   `json:"vmaf_chroma_metric,omitempty"`
	// Which video stream the comparison was made against, in the specifier vocabulary
	// the probes use ("v:0"). A source can carry more than one video stream, so this is
	// what lets a client line the score up against the file it was measured on.
	//
	// `omitempty`, on exactly the terms vmaf_model and vmaf_pix_fmt are: a row that
	// recorded no comparison carries no key at all, so a client never has to decide what
	// an empty string means, and no row is ever served a fabricated "v:0".
	VmafStream string `json:"vmaf_stream,omitempty"`
	// SourceCodec is what the source was in when the job was decided - the fact a
	// would-transcode row exists to carry, beside the size, so an operator can size the
	// job from the page instead of going and probing the files themselves.
	//
	// It is a POINTER and deliberately not omitempty, unlike the other strings here. Those
	// travel with a measurement whose absence the reader can already see (a row with no
	// vmaf_mean has no model either), while this one IS the fact: a candidate row that
	// simply dropped the key would leave a client deciding for itself whether the codec
	// was unrecorded or the field had gone away. An explicit JSON null says which, and
	// says it apart from a real empty string exactly as source_bytes' null is apart from
	// a real 0.
	SourceCodec *string `json:"source_codec"`
	// The sizes either side of the swap, and how long the encode took. On a
	// would-transcode row source_bytes is the size of the file that was decided and
	// output_bytes is null - nothing has encoded it, so there is no output to have a size.
	SourceBytes *int64 `json:"source_bytes"`
	OutputBytes *int64 `json:"output_bytes"`
	EncodeMs    *int64 `json:"encode_ms"`

	// The pixel dimensions either side of the job. POINTERS and deliberately not
	// omitempty, for the reason source_codec and the two profile fields are: they ARE the
	// fact rather than a companion to one, so a row that dropped the key would leave a
	// client deciding for itself whether nothing was recorded or the field had gone away.
	//
	// The null is the whole of it. A library root can band its thresholds by source height
	// now, so the resolution is what says which band a file was judged in - and 0 is a legal
	// pixel dimension for nothing, so a zero would be a resolution nobody measured. A row
	// written before these columns existed, one whose guard fired before any probe, and one
	// whose job produced no output each carry explicit nulls.
	SourceWidth  *int `json:"source_width"`
	SourceHeight *int `json:"source_height"`
	OutputWidth  *int `json:"output_width"`
	OutputHeight *int `json:"output_height"`

	// Live progress of a RUNNING encode (S0030). These are the only fields here that do
	// not come from the store: progress is state about a process, not a ledger fact, so
	// it is never persisted and a terminal row never carries it.
	//
	// They follow the same pointer discipline as the outcome fields above, for the same
	// reason and with a sharper edge: an encoder that has reported nothing yet, and a
	// source whose container reports no duration, are both UNRECORDED and go out as an
	// explicit null. A zero here would say "0% encoded" - a figure nobody measured, on
	// the one page an operator uses to decide whether the tool is working.
	//
	// They are carried for a job in `encoding` and for no other state. A row that has
	// moved on to verifying carries three nulls, because the encoder whose position this
	// was has exited and nothing is measuring the verify phase (that is out of scope by
	// the spec, and elapsed covers it).
	//
	// ProgressSeconds is the encoder's position in the source timeline; ProgressDuration
	// is the length it is measured against; ProgressFraction is the two divided, clamped
	// into [0,1], and present only when BOTH of the others are.
	ProgressSeconds  *float64 `json:"progress_seconds"`
	ProgressDuration *float64 `json:"progress_duration_seconds"`
	ProgressFraction *float64 `json:"progress_fraction"`

	// The source-mutation guard's achieved granularity for this job (FILESYSTEM-1):
	// which attributes it compared, the resolution of the timestamp it compared, and
	// which of the two documented residual windows applies to the storage it ran
	// against. The window is a CLASS LABEL naming a statement in the shipped
	// documentation, never a duration - the network one belongs to the client's
	// attribute cache and has no value anyone can honestly state.
	GuardAttributes     string `json:"guard_attributes,omitempty"`
	GuardTimeResolution string `json:"guard_time_resolution,omitempty"`
	GuardResidualWindow string `json:"guard_residual_window,omitempty"`
	// SwapCause names a swap failure's cause when it is one holdfast reports
	// distinctly - today only "cross-filesystem". Absent for every other failure.
	SwapCause string `json:"swap_cause,omitempty"`

	// Which library profile decided this file: the cleaned path of the root it was
	// enumerated under, and a digest of that root's resolved overridable knobs.
	//
	// Both are POINTERS and deliberately not omitempty, for the reason source_codec is:
	// they ARE the fact rather than a companion to one, so a row that simply dropped the
	// key would leave a client deciding for itself whether nothing was recorded or the
	// field had gone away. An explicit JSON null says which. A row written before
	// per-library profiles existed carries two nulls - never a fabricated root, and
	// never a digest of whatever the configuration says now.
	//
	// The digest travels WITH the root because the root alone stops being interpretable
	// the moment its profile is edited: the row would go on naming /mnt/tv while /mnt/tv
	// now means something else.
	LibraryRoot   *string `json:"library_root"`
	ProfileDigest *string `json:"profile_digest"`

	// Which source streams this job dropped, each by its source index, its type and its
	// language as the source tagged it.
	//
	// It is a POINTER TO A SLICE and deliberately not omitempty, because the two states a
	// bare array collapses are the whole point of the field. `null` is NOT RECORDED - a
	// row written before this build, or one that never reached a selection - and `[]` is
	// a job that applied a selection and dropped nothing. The dropped bytes are not
	// recoverable from the replacement, so a consumer that could not tell "this job kept
	// everything" from "nobody knows what this job kept" would be reading the only record
	// there is and getting it wrong.
	DroppedStreams *[]droppedStreamDTO `json:"dropped_streams"`

	// Whether this job's replacement was produced by DEINTERLACING the source, and the
	// filter and parameters that produced it.
	//
	// Both are POINTERS and deliberately NOT omitempty, on the same terms as source_codec
	// and the two profile fields: they ARE the fact rather than a companion to one, so a row
	// that dropped the key would leave a client deciding for itself whether nothing was
	// recorded or the field had gone away.
	//
	// The null is the whole of it here, more than anywhere else on this row. `null` is NOT
	// RECORDED - a row written before this build, one whose job never reached an encode -
	// and `false` is a job this build ran and did not deinterlace. Unmeasured and
	// measured-false are different facts about a source this tool has already deleted, and a
	// consumer that read the first as the second would be stating the provenance of a file
	// nobody established.
	Deinterlaced      *bool   `json:"deinterlaced"`
	DeinterlaceFilter *string `json:"deinterlace_filter"`

	// Whether this job's replacement was produced by SCALING THE PICTURE DOWN to a
	// configured `max_height`, and the resampler that did it. Same shape and same null rule
	// as the pair above, and the same reason for both: the pixels above the ceiling are not
	// in the replacement, and a consumer reading an unmeasured row as "not downscaled" would
	// be stating the provenance of a file nobody established. The dimensions it produced are
	// already on this row as output_width/output_height.
	Downscaled      *bool   `json:"downscaled"`
	DownscaleScaler *string `json:"downscale_scaler"`

	// The resolution the PERCEPTUAL COMPARISON was made at, which on a downscaling job is
	// the SOURCE's rather than the output's: such an output is scaled back up to meet the
	// source and scored there, against the source exactly as it is. Both are null on every
	// job that scaled nothing, whose comparison was made at the size output_width and
	// output_height already state.
	VmafScoredWidth  *int `json:"vmaf_scored_width"`
	VmafScoredHeight *int `json:"vmaf_scored_height"`

	// SelectionNotApplied names a part of the selection this job did NOT apply and why -
	// today only the never-a-silent-file fallback. VmafSkipped names why the perceptual
	// gate did not run. Both are stable tokens; both are absent when they do not apply,
	// exactly as swap_cause is.
	SelectionNotApplied string `json:"selection_not_applied,omitempty"`
	VmafSkipped         string `json:"vmaf_skipped,omitempty"`

	// What this job did to each audio track (docs/design/audio.md): re-encoded, kept,
	// added, a downmix added or not, or copied and why. A POINTER TO A SLICE and not
	// omitempty, on dropped_streams' terms: `null` is NOT RECORDED - every row of a job whose
	// configuration transformed no audio, and every row written before this field - and `[]`
	// is a job the audio keys applied to whose source carried no audio track.
	AudioTracks *[]audioTrackDTO `json:"audio_tracks"`

	// What this job did about its carried subtitle streams under `subtitle_sidecars: text`
	// (docs/design/subtitles.md#sidecars): per stream, the sidecar it published or the token
	// saying why it published none. Same null rule as dropped_streams: `null` is NOT
	// RECORDED (the key was off, or the row predates the field), `[]` a job whose source
	// carried no subtitle stream.
	SubtitleSidecars *[]sidecarDTO `json:"subtitle_sidecars"`

	// What this job did about its source's black bars under `crop: auto`
	// (docs/design/crop.md#crop): the rectangle kept, or the token saying why the whole frame
	// was. `null` is NOT RECORDED: the root does not crop, or the row predates the field.
	Crop *cropDTO `json:"crop"`

	// What became of the closed captions inside the source's video
	// (docs/design/encode-plan.md#closed-captions): `kept`, `lost` or `unknown`. Absent is NOT
	// RECORDED: the source carried none, its video was only copied, or the row predates the field.
	ClosedCaptions string `json:"closed_captions,omitempty"`

	// Priority is the queue priority the CONFIGURATION gives this file today
	// (docs/design/queue-order.md#priority): its deciding rule's, else its encode profile's,
	// else its root's, else 0. It is the one field here that is not read from the row - a
	// priority is on no row, by design - so it is filled in by the hub's resolver
	// (priority.go) and by nothing else.
	//
	// A POINTER and not omitempty: 0 is a real priority, the one every file has until a
	// configuration names another, so "not known" has to be an explicit null. It is null
	// where the path lies under no configured root, where the priority depends on a source
	// height the row does not record, and on every row projected with no resolver (the
	// export's, which reads a ledger and no configuration).
	//
	// DISPLAY ONLY. Nothing sets it through the API, and nothing reads it back.
	Priority *int `json:"priority"`
}

// cropDTO is one job's crop on the wire. `rect` (`W:H:X:Y`) and `frame` (`WxH`) are non-null
// where `applied` is true; `reason` and `detail` where it is false.
type cropDTO struct {
	Applied bool    `json:"applied"`
	Rect    *string `json:"rect"`
	Frame   *string `json:"frame"`
	Reason  *string `json:"reason"`
	Detail  *string `json:"detail"`
	// L5Zeroed is true where a Dolby Vision source was cropped to its RPU's own active area
	// and its L5 zeroed and gated (docs/design/crop.md#dolby-vision).
	L5Zeroed bool `json:"l5_zeroed"`
}

// cropRecordDTO carries the store's recorded/not-recorded distinction onto the wire.
func cropRecordDTO(c store.Crop) *cropDTO {
	if !c.Recorded() {
		return nil
	}
	r := c.Record()
	return &cropDTO{Applied: r.Applied, Rect: nullableText(r.Rect), Frame: nullableText(r.Frame),
		Reason: nullableText(r.Reason), Detail: nullableText(r.Detail), L5Zeroed: r.L5Zeroed}
}

// audioTrackDTO is one audio track on the wire. Every field a track may not have is an
// explicit null, never "" or 0: output_index is null for a downmix that was not added; codec,
// layout, sample_rate and bitrate_kbps for a track that was copied; loudness and the two LUFS
// figures for a track that was not normalised, achieved_lufs also where the gate did not get
// as far as measuring it. loudness is "linear" or "dynamic" as the encoder's own loudness
// report named it, or "not-recorded" where the filter ran and no report was read back.
type audioTrackDTO struct {
	SourceIndex  int      `json:"source_index"`
	OutputIndex  *int     `json:"output_index"`
	Action       string   `json:"action"`
	Reason       *string  `json:"reason"`
	Codec        *string  `json:"codec"`
	Layout       *string  `json:"layout"`
	SampleRate   *int     `json:"sample_rate"`
	BitrateKbps  *int     `json:"bitrate_kbps"`
	Loudness     *string  `json:"loudness"`
	MeasuredLUFS *float64 `json:"measured_lufs"`
	AchievedLUFS *float64 `json:"achieved_lufs"`
}

// audioTracksDTO carries the store's recorded/not-recorded distinction onto the wire.
func audioTracksDTO(a store.AudioTracks) *[]audioTrackDTO {
	if !a.Recorded() {
		return nil
	}
	positive := func(v int) *int {
		if v <= 0 {
			return nil
		}
		return &v
	}
	out := make([]audioTrackDTO, 0, len(a.Tracks()))
	for _, t := range a.Tracks() {
		out = append(out, audioTrackDTO{
			SourceIndex: t.SourceIndex, OutputIndex: t.OutputIndex, Action: t.Action,
			Reason: nullableText(t.Reason), Codec: nullableText(t.Codec), Layout: nullableText(t.Layout),
			SampleRate: positive(t.SampleRate), BitrateKbps: positive(t.BitrateKbps),
			Loudness: nullableText(t.Loudness), MeasuredLUFS: t.MeasuredLUFS, AchievedLUFS: t.AchievedLUFS,
		})
	}
	return &out
}

// sidecarDTO is one carried subtitle stream's sidecar record on the wire. Exactly one of
// `path` and `skipped` is non-null; `language` is null where the source wrote no tag;
// `events` is null where no count was established.
type sidecarDTO struct {
	Index     int     `json:"index"`
	Codec     string  `json:"codec"`
	Language  *string `json:"language"`
	Forced    bool    `json:"forced"`
	Path      *string `json:"path"`
	Skipped   *string `json:"skipped"`
	Detail    *string `json:"detail"`
	Events    *int    `json:"events"`
	FontsLost bool    `json:"fonts_lost"`
}

// sidecarsDTO carries the store's recorded/not-recorded distinction onto the wire.
func sidecarsDTO(s store.Sidecars) *[]sidecarDTO {
	if !s.Recorded() {
		return nil
	}
	list := s.List()
	out := make([]sidecarDTO, 0, len(list))
	for _, r := range list {
		out = append(out, sidecarDTO{Index: r.Index, Codec: r.Codec, Language: nullableText(r.Language),
			Forced: r.Forced, Path: nullableText(r.Path), Skipped: nullableText(r.Skipped),
			Detail: nullableText(r.Detail), Events: r.Events, FontsLost: r.FontsLost})
	}
	return &out
}

// droppedStreamDTO is one dropped stream on the wire. `language` is the tag AS THE SOURCE
// SPELLED IT and is null when the source carried none - never "", which a consumer would
// have to know a convention to read, and never a code nobody wrote.
type droppedStreamDTO struct {
	Index    int     `json:"index"`
	Type     string  `json:"type"`
	Language *string `json:"language"`
}

// droppedStreamsDTO carries the store's recorded/not-recorded distinction onto the wire:
// nil for a row that recorded nothing, and a (possibly empty) array for one that did.
func droppedStreamsDTO(d store.DroppedStreams) *[]droppedStreamDTO {
	if !d.Recorded() {
		return nil
	}
	out := make([]droppedStreamDTO, 0, d.Len())
	for _, s := range d.Streams() {
		out = append(out, droppedStreamDTO{Index: s.Index, Type: s.Type, Language: nullableText(s.Language)})
	}
	return &out
}

func toDTOs(jobs []store.Job) []jobDTO {
	out := make([]jobDTO, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, jobDTO{
			Path:      j.Path,
			Status:    string(j.Status),
			Worker:    j.Worker,
			FailCount: j.FailCount,
			UpdatedAt: j.UpdatedAt,

			Reason:           j.Outcome.Reason,
			Encoder:          j.Outcome.Encoder,
			Profile:          j.Outcome.Profile,
			VmafMean:         j.Outcome.VmafMean,
			VmafMin:          j.Outcome.VmafMin,
			VmafModel:        j.Outcome.VmafModel,
			VmafPixFmt:       j.Outcome.VmafPixFmt,
			VmafChroma:       j.Outcome.VmafChroma,
			VmafChromaMetric: j.Outcome.VmafChromaMetric,
			VmafStream:       j.Outcome.VmafStream,

			SourceCodec: nullableText(j.Outcome.SourceCodec),
			SourceBytes: j.Outcome.SourceBytes,
			OutputBytes: j.Outcome.OutputBytes,
			EncodeMs:    j.Outcome.EncodeMs,

			SourceWidth:  j.Outcome.SourceWidth,
			SourceHeight: j.Outcome.SourceHeight,
			OutputWidth:  j.Outcome.OutputWidth,
			OutputHeight: j.Outcome.OutputHeight,

			GuardAttributes:     j.Outcome.GuardAttributes,
			GuardTimeResolution: j.Outcome.GuardTimeResolution,
			GuardResidualWindow: j.Outcome.GuardResidualWindow,
			SwapCause:           j.Outcome.SwapCause,

			LibraryRoot:   nullableText(j.Outcome.LibraryRoot),
			ProfileDigest: nullableText(j.Outcome.ProfileDigest),

			Deinterlaced:      j.Outcome.Deinterlaced,
			DeinterlaceFilter: nullableText(j.Outcome.DeinterlaceFilter),

			Downscaled:       j.Outcome.Downscaled,
			DownscaleScaler:  nullableText(j.Outcome.DownscaleScaler),
			VmafScoredWidth:  j.Outcome.VmafScoredWidth,
			VmafScoredHeight: j.Outcome.VmafScoredHeight,

			DroppedStreams:      droppedStreamsDTO(j.Outcome.DroppedStreams),
			SelectionNotApplied: j.Outcome.SelectionNotApplied,
			VmafSkipped:         j.Outcome.VmafSkipped,
			AudioTracks:         audioTracksDTO(j.Outcome.AudioTracks),

			SubtitleSidecars: sidecarsDTO(j.Outcome.SubtitleSidecars),
			Crop:             cropRecordDTO(j.Outcome.Crop),
			ClosedCaptions:   j.Outcome.ClosedCaptions,
		})
	}
	return out
}

// nullableText carries the store's "" = NOT RECORDED onto the wire as an explicit JSON
// null. The store uses "" because an empty reason, encoder or codec carries no meaning of
// its own; a CLIENT should not have to know that convention, and a field that is the fact
// rather than a companion to one must be able to say "nobody recorded this" in a way that
// is not also a legal value.
func nullableText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// HistoryRowJSON marshals one ledger row into EXACTLY the object /api/history publishes
// for it - the same struct, the same field names, the same explicit nulls (LEDGER-5).
//
// It is exported for the `holdfast export` subcommand, and it is a function rather than a
// copied struct precisely so the two cannot drift: the export's format is defined as "what
// the API publishes for a row", and a duplicate DTO in cmd/holdfast would make that a
// promise nothing enforces. The pointer fields carry the whole point of the format - an
// unmeasured VMAF, size or duration is an explicit JSON null and never a 0, because a VMAF
// of 0.0 is a destroyed frame rather than a missing measurement, and a consumer of the
// export must be able to tell those apart exactly as a consumer of the API can.
//
// A terminal row carries no live progress, so the three progress fields go out as the same
// nulls /api/history sends for it. That is not an omission: they are part of the published
// row shape, and "not recorded" is the honest value for a job no encoder is running.
func HistoryRowJSON(j store.Job) ([]byte, error) {
	dtos := toDTOs([]store.Job{j})
	return json.Marshal(dtos[0])
}

// snapshot is the full state the SSE stream pushes and the read endpoints compose.
//
// BytesReclaimedLifetime is the DURABLE total a client leads with (TRANSCODE-14):
// it survives restarts, where BytesReclaimedSession - a per-PROCESS counter - resets to
// 0. It is computed WITHOUT the unbounded per-snapshot table scan the phase warned
// against: a one-time baseline (SUM over done rows, read once when the Hub is built) plus
// the session counter the engine already maintains with atomics. Because the baseline is
// read before this process encodes anything, and the session counter accrues exactly this
// process's Done reclaims, baseline + session is the true lifetime total with no double
// counting and O(1) per snapshot. BytesReclaimedSession is kept for continuity (the old
// header figure) and because it is the honest "this run" number.
//
// Aggregates carries the whole-ledger figures (DASH-7) - the ones Queue and History
// arithmetically cannot give, because those ship at most queueLimit / historyLimit rows
// while the table holds the operator's entire library.
//
// Now is the server's wall clock when the frame was built, in unix seconds. It is the
// BASIS for every in-state elapsed figure the page shows (S0030): a client derives
// elapsed from `now - updated_at` plus the time since the frame arrived, rather than
// ticking a counter of its own. That matters twice over - a browser throttles a
// background tab's timers under policies with no normative guarantee, so an accumulated
// counter drifts while a derived one cannot; and a client whose clock is skewed against
// the server's would otherwise render nonsense (or a negative age) from updated_at alone.
// QueueTotal and HistoryTotal are the totals the two capped tables were capped AGAINST
// (LEDGER-5). Queue and History ship at most queueLimit / historyLimit rows, and until now
// said nothing about what they were 500 and 200 OF - leaving a client to derive it from
// the summary counts, which is a different question (the summary counts every row in a
// status; the cap applies to the rows this response selected) and not one a client can
// answer correctly. Each total is counted over the MATCHING rows in the ledger and never
// over the rows returned, so asking for fewer rows than the cap reports the same total.
//
// BytesHeldByUndoWindow is space the swaps counted in the reclaimed figures have NOT
// yet returned to the filesystem (UNDO-6): while an original is retained, its bytes
// are still allocated under a second link, and they come back only when the window
// closes. It ships as its OWN figure, never folded into either reclaimed total,
// because a reclaimed number that quietly included space still being held would tell
// an operator a disk is free when it is not. It is a POINTER: null means the figure
// could not be read, which a reader must render as unavailable rather than as a
// zero that would read as "nothing is being held".
type snapshot struct {
	Summary                map[string]int `json:"summary"`
	Queue                  []jobDTO       `json:"queue"`
	History                []jobDTO       `json:"history"`
	QueueTotal             rowTotalDTO    `json:"queue_total"`
	HistoryTotal           rowTotalDTO    `json:"history_total"`
	BytesReclaimedSession  int64          `json:"bytes_reclaimed_session"`
	BytesReclaimedLifetime int64          `json:"bytes_reclaimed_lifetime"`
	BytesHeldByUndoWindow  *int64         `json:"bytes_held_by_undo_window"`
	Paused                 bool           `json:"paused"`
	Scanning               bool           `json:"scanning"`
	Now                    int64          `json:"now"`
	Aggregates             aggregatesDTO  `json:"aggregates"`
}

// aggregateUnavailable is the ONE text an unreadable figure ships, and it is a fixed
// string rather than the store's error on purpose. The read endpoints need no
// authorization and already return full media paths; they must not additionally start
// leaking whatever a driver put in an error message. The real error is logged, where an
// operator with server access can read it - the page is told only that the figure could
// not be read, which is the whole of what it needs to render honestly.
const aggregateUnavailable = "this figure could not be read from the ledger"

// bucketDTO is one keyed count - a status, or a skip guard's token (which /api/history
// already ships per row as `reason`, so the breakdown exposes no new kind of fact).
type bucketDTO struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

// The two aggregate wire shapes. Their field names FREEZE at the first published tag,
// so they are chosen to say what they mean without a legend:
//
//	available   - false when the figure could not be read; the page renders it as
//	              unavailable and keeps drawing everything else.
//	unavailable - why, in fixed words (see aggregateUnavailable); "" when available.
//	covers      - the SET the figure is over, always stated, never implied.
//	window      - "" for a figure over that whole set; otherwise the bound narrowing it.
//	counted     - rows that contributed a value.
//	excluded    - matching rows that recorded none, reported rather than dropped.
//	age_seconds - how old the value being served is, in whole seconds.
//
// age_seconds is an ADDED OPTIONAL FIELD and none of the frozen names above changed
// meaning, which is what makes this a non-breaking change to a published surface: every
// existing consumer reads exactly what it read before. In particular `window` still says
// what it has always said - "" for a figure over its whole set, otherwise the BOUND
// narrowing it - because a figure's currency is a fact about the READ and not about the
// population, and folding the two into one string would leave a consumer unable to tell a
// narrowed set from a stale value.
//
// It is a POINTER and deliberately not omitempty, the discipline every other fact-bearing
// field here keeps: 0 is a REAL value for it - a figure computed for this very frame - so
// a plain zero could not also mean "no value is being served". An unavailable figure
// carries an explicit null, because there is no value for an age to be the age OF.
//
// min/mean/max are pointers and deliberately NOT omitempty: they serialize as explicit
// null when nothing was recorded, the same discipline the per-row outcome fields keep,
// so a client can tell "no data" from a real 0 and can never render an average of zero
// for a library nobody measured.
type spreadDTO struct {
	Available   bool     `json:"available"`
	Unavailable string   `json:"unavailable"`
	Covers      string   `json:"covers"`
	Window      string   `json:"window"`
	AgeSeconds  *int64   `json:"age_seconds"`
	Counted     int64    `json:"counted"`
	Excluded    int64    `json:"excluded"`
	Min         *float64 `json:"min"`
	Mean        *float64 `json:"mean"`
	Max         *float64 `json:"max"`
}

// rowTotalDTO is the total a capped response was capped against (LEDGER-5). It carries the
// aggregates' envelope for exactly the same reason they do, and the one rule that matters
// here is the last field's:
//
//	available   - false when the total could not be read; the response still ships its
//	              rows and the page still draws them.
//	unavailable - why, in the same fixed words the aggregates use; "" when available.
//	covers      - the SET counted, always stated. Never the rows returned.
//	cap         - the row limit this response applied, so "of N" is beside "showing M".
//	age_seconds - how old the count being served is, on the terms spreadDTO states.
//	count       - a POINTER, and deliberately not omitempty: an unreadable total goes out
//	              as an explicit null, never as 0. A zero here would say "the ledger holds
//	              nothing", which is the one thing a figure that could not be read must not
//	              claim - and it is the claim a client would then render beside rows it can
//	              see with its own eyes.
//
// `cap` moves with the request and the age does not: the cap is what THIS response
// applied, while the count and its age are what the last refresh of the whole-ledger set
// read.
type rowTotalDTO struct {
	Available   bool   `json:"available"`
	Unavailable string `json:"unavailable"`
	Covers      string `json:"covers"`
	Cap         int    `json:"cap"`
	AgeSeconds  *int64 `json:"age_seconds"`
	Count       *int64 `json:"count"`
}

type breakdownDTO struct {
	Available   bool        `json:"available"`
	Unavailable string      `json:"unavailable"`
	Covers      string      `json:"covers"`
	Window      string      `json:"window"`
	AgeSeconds  *int64      `json:"age_seconds"`
	Counted     int64       `json:"counted"`
	Excluded    int64       `json:"excluded"`
	Buckets     []bucketDTO `json:"buckets"`
}

// aggregatesDTO is the published set. Every member is an aggregate - a count, a
// breakdown or a spread - and never a per-file datum: the figures widen what the
// unauthenticated read surface says about the LIBRARY, and nothing about a file that
// /api/queue and /api/history did not already say.
type aggregatesDTO struct {
	Outcomes     breakdownDTO `json:"outcomes"`
	SkipsByGuard breakdownDTO `json:"skips_by_guard"`
	SizeRatio    spreadDTO    `json:"size_ratio"`
	EncodeMs     spreadDTO    `json:"encode_ms"`
	VmafMean     spreadDTO    `json:"vmaf_mean"`
	VmafMin      spreadDTO    `json:"vmaf_min"`
}

// Hub is the event.Observer and the SSE fan-out. Engine workers call Observe
// (non-blocking); a single Run goroutine coalesces events, rebuilds the snapshot
// from the store (the source of truth), and broadcasts to subscribers. Decoupling
// this way is a hard requirement: an engine worker must NEVER block on a slow HTTP
// client, or the API could stall an encode.
type Hub struct {
	store store.Store
	ctrl  *Controller
	log   *slog.Logger

	// events is the non-blocking hand-off from engine workers to Run. Buffered and
	// coalesced: if it is full the event is dropped, because the next snapshot
	// re-reads full state anyway - granularity is lost, never correctness.
	events chan event.Event

	// bytesReclaimed accumulates the reclaimed-space total for this PROCESS, and
	// resets when the daemon does. Updated in Observe with atomics so it is never lost
	// even when the event is coalesced.
	bytesReclaimed atomic.Int64

	// reclaimedBaseline is the lifetime reclaimed total AS OF Hub construction - a
	// single SUM over the store's done rows, read once (never per snapshot). The
	// durable lifetime total this package publishes is reclaimedBaseline + bytesReclaimed:
	// the baseline is everything reclaimed before this process started, the counter is
	// what this process has reclaimed since, and the two never overlap because the
	// baseline is frozen at startup. Immutable after NewHub, so it needs no lock.
	reclaimedBaseline int64

	// progMu guards progress. It is deliberately NOT mu: mu is held across the whole
	// subscriber fan-out in broadcast, and an engine worker reporting progress must
	// never queue behind that.
	progMu sync.Mutex
	// progress is the live position of each RUNNING encode, keyed by job path. It is the
	// one piece of hub state that is not derived from the store, because it describes a
	// process rather than a row - so it is never persisted, it is dropped the moment the
	// job leaves `encoding` for ANY state (see Observe), and it is pruned against the
	// store's own encoding rows on every snapshot (a Done event names the POST-swap path,
	// so the pre-swap key would otherwise linger).
	progress map[string]event.Progress

	// figures is the whole-ledger figure set between refreshes - the six aggregates and
	// the two row totals, each held with the time it was read. See ledgerfigures.go for
	// what is in the set, what is deliberately not, and why the bound exists.
	figures ledgerCache

	// rootFigures is the per-root ledger read GET /api/summary publishes, held between
	// refreshes on the same interval (summary_roots.go). No frame carries it.
	rootFigures rootLedgerCache

	// refresher runs the refreshes of both sets, one at a time and off the request that
	// found them expired (figurerefresh.go).
	refresher figureRefresher

	// live says this process runs with `dry_run: false` (SetLiveEngine). The zero value
	// reports the per-status counts exactly as the ledger holds them.
	live atomic.Bool

	// now is the clock the frame's `now` basis and every figure's age are measured on.
	// It is a field rather than a direct time.Now call so a test can advance the clock
	// across the refresh interval without sleeping through it.
	now func() time.Time

	// priority answers a row's queue priority for display, set once with SetPriority
	// before serving. nil leaves every row's `priority` null.
	priority PriorityResolver

	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

// NewHub builds a Hub over the store and controller. It reads the durable lifetime
// reclaimed baseline ONCE here (a single SUM over done rows) - before the engine has
// encoded anything this process, so it captures exactly "everything reclaimed before
// now". A read error is non-fatal: the baseline falls back to 0 and the lifetime
// figure degrades to this-process-only until the next restart, which is a display
// nicety, never correctness - so a store hiccup must not stop the server coming up.
func NewHub(st store.Store, ctrl *Controller, log *slog.Logger) *Hub {
	if log == nil {
		log = slog.Default()
	}
	baseline, err := st.ReclaimedTotal(context.Background())
	if err != nil {
		log.Warn("reclaimed baseline read failed (lifetime total starts from this run only)", "err", err)
		baseline = 0
	}
	// The controller's base context is the server's lifetime: the one every scan is bound to.
	base := context.Background()
	if ctrl != nil && ctrl.baseCtx != nil {
		base = ctrl.baseCtx
	}
	return &Hub{
		refresher:         figureRefresher{base: base, landed: make(chan struct{}, 1)},
		store:             st,
		ctrl:              ctrl,
		log:               log,
		events:            make(chan event.Event, 256),
		subs:              make(map[chan []byte]struct{}),
		progress:          make(map[string]event.Progress),
		reclaimedBaseline: baseline,
		now:               time.Now,
	}
}

// ReclaimedLifetime is the durable lifetime reclaimed total: the startup baseline plus
// everything this process has reclaimed since. See snapshot for why this is O(1) and
// double-count-free.
func (h *Hub) ReclaimedLifetime() int64 { return h.reclaimedBaseline + h.bytesReclaimed.Load() }

// Observe implements event.Observer. It runs on an engine worker goroutine - and, for a
// progress report, on the goroutine draining a running encoder's progress pipe - so it
// only does cheap, non-blocking things: bump the reclaimed-bytes counter, record or drop
// the job's live progress, and hand the event to Run (dropping it if the buffer is full).
//
// The live-progress rule is deliberately narrow: an entry exists WHILE THE ENCODER IS
// RUNNING and at no other time. So any transition that is not into `encoding` drops it -
// not merely a terminal one. A position measured by a process that has exited describes
// nothing that is still happening, and the page would render it as a frozen percentage
// beside a state it does not describe: for the whole verify/VMAF phase, which on a
// feature-length source is the longest stretch an operator watches, and equally for a job
// RecoverStale returns to `pending`. The spec puts a verify figure out of scope ("the
// verifying state is covered by elapsed alone") and the page promises "no carry-over of
// the last figure"; both are the same rule, enforced here.
//
// Note the drop happens BEFORE the hand-off below, which may be dropped when the buffer
// is full. Losing an event costs granularity; losing this would leave a stale figure on
// the wire, which is correctness.
func (h *Hub) Observe(ev event.Event) {
	if n := ev.BytesReclaimed(); n > 0 {
		h.bytesReclaimed.Add(n)
	}
	switch {
	case ev.Progress != nil:
		h.setProgress(ev.Path, *ev.Progress)
	case ev.Status == store.Encoding:
		// Still encoding: whatever its encoder last reported still describes it.
	default:
		h.clearProgress(ev.Path)
	}
	select {
	case h.events <- ev:
	default: // buffer full: coalesce - the next broadcast re-reads full state
	}
}

func (h *Hub) setProgress(path string, p event.Progress) {
	if path == "" {
		return
	}
	h.progMu.Lock()
	h.progress[path] = p
	h.progMu.Unlock()
}

func (h *Hub) clearProgress(path string) {
	if path == "" {
		return // Trigger's synthetic event names no job
	}
	h.progMu.Lock()
	delete(h.progress, path)
	h.progMu.Unlock()
}

// liveProgressFor prunes the live progress table down to the jobs the STORE still has in
// `encoding` and returns what remains. The prune is what makes the live table's rule hold
// on its own rather than depending on every transition event arriving: the events channel
// drops when it is full, a Done event names the POST-swap path (so a container-changing
// swap would strand the source path's entry), and a job can leave `encoding` in the store
// without this process seeing the event at all.
//
// It prunes against `encoding` specifically, not against the whole active list, for the
// reason Observe spells out: the figure is a measurement taken by a process, and it is
// live only while that process is running. A verifying or re-pended row is an active row
// with NO progress figure - which the wire states as an explicit null, never as the
// finished encode's last percentage frozen in place.
func (h *Hub) liveProgressFor(jobs []store.Job) map[string]event.Progress {
	encoding := make(map[string]struct{}, len(jobs))
	for _, j := range jobs {
		if j.Status == store.Encoding {
			encoding[j.Path] = struct{}{}
		}
	}
	h.progMu.Lock()
	defer h.progMu.Unlock()
	for path := range h.progress {
		if _, ok := encoding[path]; !ok {
			delete(h.progress, path)
		}
	}
	out := make(map[string]event.Progress, len(h.progress))
	for path, p := range h.progress {
		out[path] = p
	}
	return out
}

// liveProgressCount is the number of jobs currently reporting live progress. Test-only
// accessor: "publishes no live progress entries" is otherwise invisible from outside,
// since an empty queue trivially carries no rows to hang a figure on.
func (h *Hub) liveProgressCount() int {
	h.progMu.Lock()
	defer h.progMu.Unlock()
	return len(h.progress)
}

// queueDTOs projects active jobs and annotates each with whatever live progress its
// encoder has reported. Both the SSE snapshot and GET /api/queue go through here, so the
// stream and the read endpoint cannot disagree about a running job.
func (h *Hub) queueDTOs(jobs []store.Job) []jobDTO {
	dtos := h.rowDTOs(jobs)
	live := h.liveProgressFor(jobs)
	for i := range dtos {
		p, ok := live[dtos[i].Path]
		if !ok {
			continue
		}
		applyProgress(&dtos[i], p)
	}
	return dtos
}

// applyProgress writes one live report onto a job's wire shape, clamping it into a range
// that can be rendered honestly.
//
// The clamps are not defensive noise. An encoder legitimately reports a position at or
// slightly past the source duration on its final report (a container's duration is
// itself an approximation), and an unclamped divide would publish "103% encoded"; a
// negative position - ffmpeg emits negative timestamps during pre-roll on some inputs -
// would publish a negative one. Neither is a figure an operator can act on. The fraction
// is published ONLY when the duration is known and positive: with no length to measure
// against there is no fraction to compute, and inventing one is the failure mode this
// whole surface exists to avoid.
func applyProgress(d *jobDTO, p event.Progress) {
	pos := p.PositionSec
	if !(pos > 0) { // also catches NaN
		pos = 0
	}
	if p.DurationSec == nil || !(*p.DurationSec > 0) {
		// No length to measure against: the position stands alone and there is no
		// fraction, because there is nothing to divide by.
		d.ProgressSeconds = &pos
		return
	}
	dur := *p.DurationSec
	if pos > dur {
		// At or past the end: report it as fully encoded. The position is clamped as
		// well as the fraction, so nothing on the wire reads past the length beside it.
		pos = dur
	}
	frac := pos / dur
	d.ProgressSeconds = &pos
	d.ProgressDuration = &dur
	d.ProgressFraction = &frac
}

// Trigger forces a broadcast without an engine event (used by the controller's
// onChange so a pause/scan-state flip reaches SSE clients promptly). Non-blocking.
func (h *Hub) Trigger() { h.Observe(event.Event{}) }

// BytesReclaimed returns the session reclaimed-space total.
func (h *Hub) BytesReclaimed() int64 { return h.bytesReclaimed.Load() }

// Run coalesces events and broadcasts snapshots until ctx is cancelled. Start it in
// a goroutine before serving.
func (h *Hub) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.refresher.landed:
			// The frame that found the figures expired went out with the previous ones, and
			// no other may follow for hours. This one carries the new ones. It may not start
			// a refresh itself: a stream nobody else feeds would then poll the ledger.
			h.broadcast(ctx, true)
		case ev := <-h.events:
			// Coalesce: drain everything queued so a burst of transitions produces
			// one broadcast, not one per event.
			//
			// progressOnly tracks whether EVERY event in this batch was a live progress
			// report. It is what AC-6 rests on: an encoder reports its position once a
			// second and none of those reports can move a whole-ledger figure, because
			// no row changed state. A batch carrying even one transition is not
			// progress-only, and the frame it produces refreshes the figure set on the
			// ordinary interval rule.
			progressOnly := ev.Progress != nil
			drained := true
			for drained {
				select {
				case ev := <-h.events:
					progressOnly = progressOnly && ev.Progress != nil
				default:
					drained = false
				}
			}
			h.broadcast(ctx, progressOnly)
		}
	}
}

// subscriberCount is how many SSE subscribers are registered right now.
func (h *Hub) subscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// broadcast builds the current snapshot and pushes it to every subscriber, dropping
// for any subscriber whose buffer is full (a slow client just gets the next one).
//
// THE SUBSCRIBER COUNT IS READ FIRST, and on zero this returns having read nothing.
// A snapshot is a store-derived value with no consumer but a subscriber: an engine
// running with nobody watching emits a progress report per second per encode, and
// building a frame for each of them spent roughly ten queries - several of them scans
// of the whole jobs table - on a value that was then discarded. An idle daemon now pays
// nothing, and the price of that is nothing: a subscriber that attaches later has its
// own first frame built for it at that moment (see Subscribe), so no client is ever
// served a frame that was built before it existed.
//
// progressOnly says the batch behind this frame was nothing but live progress reports.
// Such a frame publishes the whole-ledger figures it already has and refreshes none of
// them, whatever the interval says: the reports moved no row, so there is nothing for a
// scan of the ledger to find. The figures it carries keep their envelopes and their
// availability - a progress frame downgrades nothing.
func (h *Hub) broadcast(ctx context.Context, progressOnly bool) {
	if h.subscriberCount() == 0 {
		return
	}
	snap, err := h.buildSnapshot(ctx, !progressOnly)
	if err != nil {
		h.log.Warn("snapshot build failed (skipping broadcast)", "err", err)
		return
	}
	data, err := json.Marshal(snap)
	if err != nil {
		h.log.Warn("snapshot marshal failed", "err", err)
		return
	}
	h.mu.Lock()
	for ch := range h.subs {
		select {
		case ch <- data:
		default: // slow subscriber: drop this frame, it will get the next
		}
	}
	h.mu.Unlock()
}

// Subscribe registers a new SSE subscriber and returns its channel plus a cancel
// func to unregister it (call on connection close).
//
// It BUILDS THAT SUBSCRIBER'S FIRST FRAME HERE, on demand, and seeds the channel with
// it. That is what makes broadcast's zero-subscriber return safe: while nobody is
// watching, no frame exists, so a client attaching after an idle period must be given
// one built at the moment it attached rather than whatever the last broadcast produced.
// Registering BEFORE the build is deliberate - a transition that lands while the frame
// is being read still reaches this subscriber, where the reverse order would drop it.
//
// A build failure seeds nothing and is logged: the stream still opens, and the next
// engine transition delivers a frame. It is never fatal to the connection.
func (h *Hub) Subscribe(ctx context.Context) (<-chan []byte, func()) {
	ch := make(chan []byte, 4)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	cancel := func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
	data, err := h.SnapshotJSON(ctx)
	if err != nil {
		h.log.Warn("initial frame build failed (the stream opens without one)", "err", err)
		return ch, cancel
	}
	select {
	case ch <- data:
	default:
	}
	return ch, cancel
}

// SnapshotJSON returns the current snapshot as marshaled JSON (used for the initial
// SSE frame and reusable by handlers/tests). It is a frame built ON DEMAND, so it may
// refresh the whole-ledger figure set when the interval has elapsed.
func (h *Hub) SnapshotJSON(ctx context.Context) ([]byte, error) {
	snap, err := h.buildSnapshot(ctx, true)
	if err != nil {
		return nil, err
	}
	return json.Marshal(snap)
}

// buildSnapshot reads the store (the source of truth) plus the live control/counter
// state into a snapshot. Pure reads - it never mutates a row.
//
// The whole-ledger figure set comes from the cache, refreshed at most once per
// ledgerFigureInterval and usually behind the frame (refreshFigures), so the per-frame cost here is the summary, the two capped list
// reads and the undo window's held bytes - work bounded by what the frame ships and by
// what is currently retained, never by the ledger's history.
//
// mayRefresh false is a frame that must issue no whole-ledger query at all (a progress
// tick). It changes nothing about what the frame CARRIES: every figure keeps its
// envelope, its availability and its value, and states its age exactly as it does on any
// other frame.
func (h *Hub) buildSnapshot(ctx context.Context, mayRefresh bool) (snapshot, error) {
	figures := h.ledgerFigures(mayRefresh)
	sum, err := h.store.Summary(ctx)
	if err != nil {
		return snapshot{}, err
	}
	queue, err := h.store.List(ctx, activeAndPending, queueLimit)
	if err != nil {
		return snapshot{}, err
	}
	hist, err := h.store.List(ctx, terminal, historyLimit)
	if err != nil {
		return snapshot{}, err
	}
	return snapshot{
		Summary: h.reportedCounts(sum),
		Queue:   h.queueDTOs(queue),
		// History rows are terminal, so they are projected WITHOUT live progress - a
		// finished file carries the proof its swap was safe, never a running figure.
		History:                h.rowDTOs(hist),
		QueueTotal:             rowTotalOf(figures.QueueTotal, queueLimit),
		HistoryTotal:           rowTotalOf(figures.HistoryTotal, historyLimit),
		BytesReclaimedSession:  h.bytesReclaimed.Load(),
		BytesReclaimedLifetime: h.ReclaimedLifetime(),
		BytesHeldByUndoWindow:  h.heldByUndoWindow(ctx),
		Paused:                 h.ctrl.Paused(),
		Scanning:               h.ctrl.Scanning(),
		Now:                    h.now().Unix(),
		Aggregates:             aggregatesOf(figures),
	}, nil
}

// heldByUndoWindow reads the bytes the undo window is still holding. Unlike the
// reclaimed lifetime total this is NOT baselined at startup: a held figure that could
// not fall would keep reporting space as held after the release returned it, which is
// the opposite of the honesty it exists for. The read is a SUM over the retained
// table, which holds one row per original inside the window and nothing else - it is
// bounded by what is currently retained, not by the ledger's history.
//
// A read failure yields nil (rendered as unavailable) and never fails the snapshot:
// the same rule the whole-ledger aggregates follow, for the same reason - one
// unreadable figure must not blank a live page.
func (h *Hub) heldByUndoWindow(ctx context.Context) *int64 {
	held, err := h.store.HeldByUndoWindow(ctx)
	if err != nil {
		h.log.Warn("undo-window held-bytes read failed (reported as unavailable)", "err", err)
		return nil
	}
	return &held
}

// aggregatesOf projects the whole-ledger figure set onto the wire. It CANNOT fail the
// snapshot, and that is the point: buildSnapshot returns an error on any store read
// failure and broadcast then skips the frame entirely, so an aggregate read on that
// all-or-nothing path would let one unreadable figure blank the live page for every
// subscriber. Each figure carries its own failure instead, and an unreadable one is
// marked unavailable while the summary, the queue and the history still ship and the
// broadcast still fires.
func aggregatesOf(f ledgerSet) aggregatesDTO {
	return aggregatesDTO{
		Outcomes:     breakdownOf(f.Outcomes),
		SkipsByGuard: breakdownOf(f.SkipsByGuard),
		SizeRatio:    spreadOf(f.SizeRatio),
		EncodeMs:     spreadOf(f.EncodeMs),
		VmafMean:     spreadOf(f.VmafMean),
		VmafMin:      spreadOf(f.VmafMin),
	}
}

// rowTotalOf projects the total behind one cap onto the wire.
//
// Like the aggregates and for the same reason, it CANNOT fail the response that carries
// it: buildSnapshot returns an error on a store read failure and broadcast then skips the
// frame, and the read endpoints 500. A total that cannot be read must not cost an operator
// the rows they can otherwise see, so the failure is carried in this figure alone and
// rendered as unavailable. The real error is logged where an operator with server access
// can read it (see recordFigure); the unauthenticated response is told only that the
// figure could not be read, which is the whole of what a client needs to render honestly.
//
// The count is over the MATCHING rows, never over the rows returned. That is the whole
// point of the field: a total derived from the payload is the payload's own length.
// capApplied is this RESPONSE's cap and moves with the request; the count and its age are
// what the last refresh read.
func rowTotalOf(r figureReading[store.RowTotal], capApplied int) rowTotalDTO {
	out := rowTotalDTO{
		Available: r.served,
		Covers:    r.value.Coverage.Set,
		Cap:       capApplied,
	}
	if !r.served {
		out.Unavailable = aggregateUnavailable
		return out
	}
	n, age := r.value.Count, r.ageSec
	out.Count, out.AgeSeconds = &n, &age
	return out
}

// breakdownOf projects one keyed aggregate. A failed figure carries NO counts, NO buckets
// and NO age: an unreadable breakdown that reported zeros would be indistinguishable from
// a ledger in which nothing has happened yet, and an age is the age of a value there is
// none of.
func breakdownOf(r figureReading[store.Breakdown]) breakdownDTO {
	out := breakdownDTO{
		Available: r.served,
		Covers:    r.value.Coverage.Set,
		Window:    r.value.Coverage.Window,
	}
	if !r.served {
		out.Unavailable = aggregateUnavailable
		return out
	}
	b, age := r.value, r.ageSec
	out.AgeSeconds = &age
	out.Counted, out.Excluded = b.Counted, b.Excluded
	out.Buckets = make([]bucketDTO, 0, len(b.Buckets))
	for _, x := range b.Buckets {
		out.Buckets = append(out.Buckets, bucketDTO{Key: x.Key, Count: x.Count})
	}
	return out
}

// spreadOf projects one numeric aggregate. See breakdownOf - and note that min/mean/max
// stay nil on a failure as well as on an empty set, so a figure that could not be read
// never goes out as a number.
func spreadOf(r figureReading[store.Spread]) spreadDTO {
	out := spreadDTO{
		Available: r.served,
		Covers:    r.value.Coverage.Set,
		Window:    r.value.Coverage.Window,
	}
	if !r.served {
		out.Unavailable = aggregateUnavailable
		return out
	}
	s, age := r.value, r.ageSec
	out.AgeSeconds = &age
	out.Counted, out.Excluded = s.Counted, s.Excluded
	out.Min, out.Mean, out.Max = s.Min, s.Mean, s.Max
	return out
}
