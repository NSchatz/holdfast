package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/NSchatz/holdfast/internal/audio"
	"github.com/NSchatz/holdfast/internal/chapters"
	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/crop"
	"github.com/NSchatz/holdfast/internal/deinterlace"
	"github.com/NSchatz/holdfast/internal/downscale"
	"github.com/NSchatz/holdfast/internal/hdr"
	"github.com/NSchatz/holdfast/internal/playability"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
	"github.com/NSchatz/holdfast/internal/timing"
	"github.com/NSchatz/holdfast/internal/vmaf"
)

// vmafProof is what the VMAF gate MEASURED - carried out of verifyAgainst rather than
// discarded, so the terminal ledger row can keep it (TRANSCODE-13). Its zero value
// means the gate did not run (VMAF disabled), which is why the scores are pointers:
// nil is "not measured", and 0.0 is a real, terrible score. Collapsing the two is
// exactly how a store ends up displaying a fabricated fidelity number. Every other field
// is a FACT ABOUT THE MEASUREMENT held to the same discipline: nobody reading a stored
// 98.4 without them can say which pixels were compared or whether the colour survived.
type vmafProof struct {
	Mean  *float64
	Min   *float64
	Model string

	// PixFmt is the pixel format BOTH streams were converted to before scoring, named by
	// holdfast rather than negotiated by libavfilter. "" means no measurement.
	PixFmt string
	// Stream names WHICH video stream of each file was compared, in the specifier
	// vocabulary the probes use (vmaf.ScoredStream). "" means no measurement, and is
	// never filled in with a default: a job whose gate never ran scored no stream.
	Stream string
	// ChromaMin is the worst (sub)sampled frame's chroma PSNR in dB, and ChromaMetric
	// names what that number is. nil/"" means no measurement, never a zero: 0.0 dB is
	// an obliterated plane, the most important thing this field could ever report.
	ChromaMin    *float64
	ChromaMetric string

	// Deinterlace is the filter expression the REFERENCE was produced from the source by,
	// and "" where the reference was the source as it is - which is every job that applied
	// no deinterlace, and every job whose gate did not run.
	//
	// It is recorded for the reason PixFmt is: it is part of what was measured. A
	// deinterlaced encode scored against its interlaced source scores like a damaged
	// encode, so a number with no reference named beside it cannot be read at all - and
	// this row outlives the source it describes.
	Deinterlace string

	// ScaledWidth and ScaledHeight are the resolution the comparison was made AT, and they
	// are nil on a job whose gate did not run. On an ordinary job they are the output's own
	// dimensions, because nothing was resampled; on a downscaling job they are the SOURCE's,
	// because the output was scaled back up to meet it.
	//
	// They are recorded for the reason PixFmt is: a pooled VMAF taken at 3840x2160 and one
	// taken at 1920x1080 are two measurements, and a row carrying neither cannot say which
	// it holds. Pointers, like every other measurement here: nil is "not measured" and 0
	// would be a resolution nobody scored at.
	ScaledWidth, ScaledHeight *int

	// Skipped names WHY the gate did not run on a job that reached it, and is "" on every
	// job whose gate ran. It is a stable token (see VmafSkippedRemuxOnly).
	//
	// A proof carrying it carries no figure at all - every field above is nil or "" -
	// which is the distinction it exists for: "the gate did not run, and here is why" is a
	// statement a reader can act on, where a zeroed score would be a fabricated
	// measurement of a gate nobody ran.
	Skipped string
}

// verifyAgainst checks a freshly-encoded temp before it may replace the source, and is the
// heart of the no-loss contract: the source is replaced only when this returns nil. Gates run
// cheap-to-expensive, so the full decode and VMAF (TRANSCODE-4) come last. It returns the VMAF
// proof, the GATE that refused and the CLASS of the rejection beside the pass/fail error, the
// proof on the REJECT paths too: a rejection whose score is thrown away re-commits the defect
// TRANSCODE-13 fixes.
//
// # The gate, and why it is produced HERE
//
// The gate is WHICH check refused, in the closed vocabulary the Gate* constants declare, and
// it is chosen at the line that returns the rejection for the same reason the class is: a
// consumer deriving it afterwards from the message would be matching on unbounded text that
// is reworded whenever the message is improved. It is "" beside a nil error - a job nothing
// refused was refused by no gate - and it changes nothing that is stored or decided: it
// travels out on the Event for the surfaces that count failures per gate.
//
// # The plan, and why every gate reads it
//
// job is THIS JOB's encode plan - the SAME value the encode's command line was built from,
// handed in rather than derived here - and every gate below reads what it checks off it: the
// source and the output it compares (job.Source, job.Output), the codec the output must be
// in, the streams it must carry, the deinterlace and the scale the perceptual gate
// reproduces, and the profile every floor comes from. That is the whole of why it is the one
// parameter: a gate that resolved any of those for itself - down to which file it measured -
// would be answering a different question than the encoder was asked, and the two answers
// would differ on exactly the file nobody tested (docs/design/encode-plan.md#encode-plan).
// The length gate's thresholds are the only ones not on the plan: its tolerance
// (duration_tolerance_sec) is a run-wide setting, read from the engine's configuration exactly
// as the stray-temp sweep that asks the same question reads it, its packet-count bound is a
// constant (lengthParity), and its timing check's tolerance is one tick of the coarser of the
// two files' own time bases (timingParity).
//
// job.Profile is the profile of the root the source was enumerated under: every threshold
// comes from it, so a film library and a grainy-anime library each meet the bar their
// operator set. WHAT the gates check never moves.
//
// # The class, and why it is produced HERE
//
// Most of what this function refuses is a pure function of three things that do not move
// between attempts: the source bytes, the configuration, and the pinned ffmpeg build. An
// output that came out bigger comes out bigger again, and retrying it buys a full encode, hours
// at preset slow, for a verdict that was final the first time - so each rejection says which
// kind it is and the recording site parks the final ones at once (see ProcessFile, store.Finish).
// The class travels WITH the verdict rather than being re-derived from the error text: a
// classifier matching on strings drifts silently, and a file that should park retries for ever.
//
// The class is meaningful ONLY beside a non-nil error. Every rejection this function does
// NOT classify explicitly is transient, the fail-safe direction: an unrecognised rejection
// costs CPU, where a wrongly-final one costs a file nobody revisits.
//
// job.Video.Codec is what THIS JOB's effective encoder produces - or, on a remux, what the
// source's video already was - rather than anything derived from the profile: a run can
// carry more than one target, and a check made against any other job's would reject an
// output that is exactly what this one's own settings asked for. job.Streams is the intended
// stream map gate 5 is checked against. job.Picture carries the deinterlace and the scale this
// job applied: the perceptual gate builds its reference through the filter the encoder ran,
// and scales the OUTPUT back up to the resolution of the file that is about to be deleted.
// A disabled filter and a disabled scale are the ordinary case and leave every gate below
// exactly as it was.
func (e *Engine) verifyAgainst(ctx context.Context, job *EncodePlan) (vmafProof, string, store.FailureClass, error) {
	var none vmafProof
	in, tmp := job.Source, job.Output
	prof, plan := job.Profile, job.Streams

	// THE SEAMS, announced before any gate runs: this is the plan the checks below read, and
	// the intended stream map inside it. The encode announced the ones its command line was
	// built from at its own seams, so a reader holding both can ask whether they were ONE
	// derivation (see Engine.planObserver and Engine.encodePlanObserver).
	e.observePlan(planStageVerify, plan)
	e.observeEncodePlan(planStageVerify, job)

	// 1. exists & non-empty. TRANSIENT: an empty temp is what a full disk, a killed ffmpeg
	// or a write that never landed leaves behind, none of them properties of the source.
	if probe.FileSize(tmp) <= 0 {
		return none, GateEncode, store.FailureTransient, fmt.Errorf("temp missing or empty")
	}

	// 2. output codec must be the codec THIS JOB produces, so a hardware or AV1 encode is
	// held to the same bar as CPU libx265 and two encoders in one run are each held to
	// their own. DETERMINISTIC: the job's encoder produces the codec it produces.
	//
	// A REMUX produces the codec it COPIED, which is the source's - the gate is unchanged,
	// it is the expectation that follows what the job was asked to do, and the plan declares
	// it (VideoPlan.Codec). Holding a remux to the configured target codec would reject every
	// remux there is, and lowering the gate to "whatever came out" would accept anything; the
	// source's own codec is the only expectation that is neither.
	wantCodec := job.Video.Codec
	if oc := e.Probe.VideoCodec(ctx, tmp); oc != wantCodec {
		return none, GateCodec, store.FailureDeterministic, fmt.Errorf("output codec is %q, not %s", oc, wantCodec)
	}

	// 3. length: the encode must not be truncated. lengthParity classifies its own two
	// rejections (both deterministic).
	if class, err := e.lengthParity(ctx, in, tmp); err != nil {
		return none, GateLength, class, err
	}

	// 4. size: reclaiming space is the whole point. DETERMINISTIC, and the headline case:
	// a source this configuration cannot beat produces the identical arithmetic every time.
	sin := probe.FileSize(in)
	sout := probe.FileSize(tmp)
	limit := float64(sin) * (1 - float64(prof.MinSavingsPercent)/100.0)
	if !(sout > 0 && float64(sout) <= limit && sout < sin) {
		return none, GateSize, store.FailureDeterministic, fmt.Errorf("size-increase reject (in=%dB out=%dB min_savings=%d%%)", sin, sout, prof.MinSavingsPercent)
	}

	// 5. THE INTENDED-STREAM CHECK: the output carries exactly the streams this job meant
	// it to carry, and nothing else. Size, duration and a clean decode can all pass while a
	// track was silently lost, and video is in the check with the most at stake - a second
	// angle or a cover picture can come out one stream short with every other check green.
	//
	// It REPLACES a per-type count that merely had not to fall below the source's, and it
	// is strictly stronger in both directions. A count passes an output that carries a
	// DIFFERENT stream of the same type, and it passes a selection that did not apply at
	// all; this rejects the first because the map names the language of each stream it
	// intends, and the second because an unintended stream present is a rejection here
	// where a count would have read it as "not fewer than the source".
	//
	// An output whose streams cannot be enumerated is REJECTED - AC-9's output half, and
	// the same posture the source half takes: an unknown shape is never read as the common
	// one, and the source is kept. DETERMINISTIC.
	outStreams, enumerated := e.Probe.Streams(ctx, tmp)
	if !enumerated {
		return none, GateStreamParity, store.FailureDeterministic, fmt.Errorf(
			"the output's streams could not be enumerated (ffprobe did not answer): refusing to "+
				"accept an output whose stream map cannot be checked against the %d stream(s) this job "+
				"intended to carry", len(plan.Intended()))
	}
	if err := plan.CheckOutputAdding(outStreams, job.addedStreams()); err != nil {
		return none, GateStreamParity, store.FailureDeterministic, err
	}

	// The two files' packet listings, each read at most once, by the first of the checks below
	// that needs it (the closed-GOP check inside the fidelity gate, the timing check, the copied
	// tracks and the playability gate's cold starts) and only where one of them runs. They belong
	// to this call: another attempt, or another file, has a listing of its own.
	source, listing := e.packetListings(job, outStreams)

	// 5a. CHAPTER PARITY: the output carries the source's chapter table - the same chapters,
	// titled and placed as the source's are - and every chapter the source places inside the
	// film lies inside the output (docs/design/swap.md#chapter-parity). Chapters are not a
	// stream, so the check above cannot count them, and nothing after it looks at them: an
	// output whose chapters were dropped or pushed past its end passes every other gate. A
	// remux is held to it too, since it copies the chapters exactly as an encode does.
	// DETERMINISTIC: the same source, configuration and ffmpeg build write the same table.
	if err := e.chapterParity(ctx, in, tmp); err != nil {
		return none, GateChapters, store.FailureDeterministic, err
	}

	// 5b. OUTPUT FIDELITY: the output carries what the plan declares it carries - the bit
	// depth and chroma subsampling of the pixel format it was encoded to, the colour tags it
	// was written with, and every HDR10 static-metadata block the source carries, with the
	// same values (docs/design/encode-plan.md#fidelity). None of these is visible to the
	// perceptual gate below: its model is luma-only and it scores pictures, not metadata, so
	// an output encoded 8-bit where the plan said 10, tagged bt709 over PQ samples, or
	// stripped of its mastering-display block can score like a faithful one and pass every
	// other gate. It runs here, before the full decode, because it costs one probe.
	//
	// Where the plan declares closed GOPs (x265_open_gop: false) the gate also holds the
	// output to them: no RASL picture, and every keyframe the container flags an IDR or BLA
	// picture (docs/design/encode-plan.md#closed-gop). That costs a read of the whole output,
	// paid only by a job that asked for closed GOPs.
	//
	// A REMUX is not held to it: it re-encodes nothing, and the bit-identity check below
	// holds its video to something strictly stronger. DETERMINISTIC: the same source,
	// configuration and ffmpeg build produce the same output, and it loses the same field;
	// TRANSIENT only where the closed-GOP read could not be run at all.
	if !job.Video.Copy {
		if class, err := e.outputFidelity(ctx, job, listing); err != nil {
			return none, GateFidelity, class, err
		}
	}

	// 5c. TIMING PARITY, the second half of gate 3 and under its token: the output's video is
	// presented at the source's own times - as many frames as a decoder shows of the source,
	// no more of them on one instant than the source has, and each where the source's frame at
	// the same place in presentation order is, within one tick of the coarser time base
	// (docs/design/swap.md#timing-parity). The
	// duration and packet counts above hold when an encode rounds a variable-frame-rate
	// source's timestamps onto one rate, and nothing below asks when a frame is shown. It runs
	// here rather than beside them because it lists every packet of both files, a read of each
	// whole file that every cheaper gate above may spare; it decodes nothing, so it still goes
	// before the decode. A REMUX is held to it as well: a copy carries timestamps exactly, and
	// the bit-identity check below compares bytes, not times. timingParity classifies its own
	// rejections.
	if class, err := e.timingParity(ctx, source, listing); err != nil {
		return none, GateLength, class, err
	}

	// 5d. THE COPIED TRACKS, the second half of gate 5 and under its token: every audio and
	// subtitle track the job copied has the source's own packets, as many and in the same order
	// (docs/design/swap.md#copied-tracks). Gate 5 above counts the output's streams and reads
	// their tags, and nothing else reads a copied track: one that stops half way, or holds nothing,
	// passes every other gate. It reads the two listings the timing check has just taken, so it
	// goes right after it and costs no run of its own. A REMUX copies its tracks as an encode does
	// and is held to it. copiedTracks classifies its own rejections.
	if class, err := e.copiedTracks(ctx, job, outStreams, source, listing); err != nil {
		return none, GateStreamParity, class, err
	}

	// 6. decode-integrity healthcheck on EVERY encode. TRANSIENT: an output that does not
	// fully decode is a damaged FILE, and a filled disk, a killed process or a flipped bit
	// are conditions of the run rather than properties of the source.
	if !e.Probe.DecodeOK(ctx, tmp) {
		return none, GateDecode, store.FailureTransient, fmt.Errorf("decode-integrity check failed (output does not fully decode)")
	}

	// 6a. THE DYNAMIC-HDR GATES, on a plan carrying Dolby Vision or HDR10+ and on no other:
	// the output's DOVI configuration record names the profile and compatibility id the plan
	// declares and every frame carries an RPU, and every frame carries HDR10+, as the plan
	// declares (docs/design/dynamic-hdr.md#gates). None of it is visible to any gate above or
	// to the perceptual gate below: an output that dropped its RPU decodes, scores and
	// carries its HDR10 blocks exactly like one that kept it. After the decode-integrity
	// check, because it is a decode of its own.
	if job.Metadata.DolbyVision || job.Metadata.HDR10Plus {
		if gate, class, err := e.dynamicGate(ctx, job); err != nil {
			return none, gate, class, err
		}
	}
	// 6a'. THE L5 GATE, on a job that cropped a Dolby Vision source to its RPU's own active
	// area and on no other: every output frame carries exactly one L5 and it is 0/0/0/0
	// (docs/design/crop.md#l5-gate). Beside the RPU-count gate above, which counts RPUs and
	// cannot see what an RPU says.
	if job.Picture.Crop.ZeroesL5() {
		if gate, class, err := e.l5Gate(ctx, job); err != nil {
			return none, gate, class, err
		}
	}

	// 6b. THE AUDIO GATES, on a plan that transforms audio and on no other: a full decode of
	// every output audio stream, and every transformed track held to its declaration - codec,
	// channels, layout and sample rate, a decoded length within two codec frames of its
	// source track's, and its integrated loudness within R 128's tolerance where it was
	// normalised (docs/design/audio.md#audio-gates). A plan that copies its audio is not
	// held to them: the copied tracks have been proven to be the source's own above, and a
	// decode here would refuse a job for damage its source already has.
	if job.AudioTracks.Transforms() {
		if gate, class, err := e.audioGates(ctx, job, outStreams); err != nil {
			return none, gate, class, err
		}
	}

	// 6c. THE CROP GATE, on a plan that crops and on no other: the output is the size the plan
	// declares, and the area the crop removed from the SOURCE is black on every frame,
	// measured again over the declared rectangle (docs/design/crop.md#crop-gate). A plan that
	// crops nothing is not held to it, so every job whose root does not crop is gated exactly
	// as it always was.
	if job.Picture.Crop.Applied() {
		if gate, class, err := e.cropGate(ctx, job); err != nil {
			return none, gate, class, err
		}
	}

	// 6d. THE PLAYABILITY GATE, on every encode: the output decoded the way a player or a
	// media server starts it, rather than linearly from its first frame as the decode-integrity
	// check above decodes it - from a cold start at a sample of its keyframes (and at the
	// keyframes followed by leading pictures), and cut into HLS-style segments each decoded on
	// its own (docs/design/swap.md#playability). An open-GOP output whose cold start fails
	// passes every gate above. After them, because it is a decode of the whole output again.
	// DETERMINISTIC where a decode ran and failed; TRANSIENT where a check could not be run.
	//
	// A REMUX is not held to it: its video is the source's own, bit for bit (the identity
	// check below), so it starts exactly as the source does, and refusing it would keep a
	// source with the same property.
	if !job.Video.Copy {
		if class, err := e.playabilityGate(ctx, job, listing); err != nil {
			return none, GatePlayability, class, err
		}
	}

	// 7. VMAF perceptual-quality gate, last because it costs a second full decode. The
	// structural checks prove the output exists, decodes and carries the tracks; VMAF proves
	// it still LOOKS like the source. Unavailable libvmaf or a failed measurement REJECTS.
	//
	// A REMUX declines it, and pays for the skip with a STRONGER check rather than with
	// nothing. The ordering below is the whole of that bargain and is not an implementation
	// detail: identity is established FIRST, the output is rejected when it cannot be, and
	// only then is the gate skipped. An implementation that skipped first and checked
	// loosely afterwards would have removed a gate.
	if job.Video.Copy {
		if err := e.videoIdentity(ctx, in, tmp); err != nil {
			// No member of the gate vocabulary names the remux identity check: it stands in
			// place of the perceptual gate on this path, and it is none of the three floors,
			// none of the structural gates, and not an unmeasured VMAF. So it is attributed
			// to the FALLBACK rather than to a gate it is not - which is what the fallback is
			// for - and the row's Reason still names the stream that differed.
			return none, GateOther, store.FailureDeterministic, err
		}
		// Nothing was measured, so NOTHING is reported: an empty proof carrying only the
		// reason the gate did not run. A zeroed score here would be a fabricated
		// measurement of a gate nobody ran, on the row an operator reads after the source
		// is gone.
		return vmafProof{Skipped: VmafSkippedRemuxOnly}, "", "", nil
	}
	if prof.VmafGate() {
		return e.vmafGate(ctx, tmp, in, prof, job.Picture.Deinterlace, job.Picture.Crop.Rect, job.Picture.Downscale)
	}
	return none, "", "", nil
}

// addedStreams are the streams the plan's audio adds after every carried one, each as the
// intended-map gate tallies it: an audio stream in its source track's language, carrying the
// commentary disposition only where it is a commentary track's kept re-encode.
func (p *EncodePlan) addedStreams() []probe.Stream {
	var added []probe.Stream
	for _, o := range p.AudioTracks.Ops {
		if !o.Appended() {
			continue
		}
		added = append(added, probe.Stream{Type: probe.TypeAudio, Language: o.Source.Language,
			Commentary: o.Source.Commentary && o.Action == audio.ActionAdded})
	}
	return added
}

// measureAudio is one full decode of one audio stream, through the test seam where one is set.
func (e *Engine) measureAudio(ctx context.Context, file, spec string, loudness bool) (audio.Measurement, error) {
	if e.audioMeasure != nil {
		return e.audioMeasure(ctx, file, spec, loudness)
	}
	return audio.Measure(ctx, e.Probe.FFmpeg, file, spec, loudness)
}

// audioGates hold every output audio stream of a job that transforms audio to its plan. The
// probe checks run first, then one decode per output stream. Classes: a stream that does not
// decode is TRANSIENT, as the video's decode-integrity check is; a track that is not what its
// plan declares, or decodes too short or too long, or misses the loudness target, is
// DETERMINISTIC - the same source, configuration and ffmpeg make the same track; a figure
// that could not be established is transient.
func (e *Engine) audioGates(ctx context.Context, job *EncodePlan, outStreams []probe.Stream) (string, store.FailureClass, error) {
	var observed []audio.Observed
	for _, s := range outStreams {
		if s.Type == probe.TypeAudio {
			observed = append(observed, audio.Observed{Codec: s.Codec, Channels: s.Channels, Layout: s.ChannelLayout, SampleRate: s.SampleRate})
		}
	}
	outputs := job.AudioTracks.Outputs()
	if len(observed) != len(outputs) {
		return GateAudio, store.FailureDeterministic, fmt.Errorf("the output carries %d audio stream(s) and its plan "+
			"declares %d. The source is kept", len(observed), len(outputs))
	}
	for _, o := range outputs {
		if !o.Transformed() {
			continue
		}
		if err := audio.CheckLayout(o, observed[o.Output]); err != nil {
			return GateAudio, store.FailureDeterministic, fmt.Errorf("audio channel check failed: %w. The source is kept", err)
		}
		if err := audio.CheckSampleRate(o, observed[o.Output]); err != nil {
			return GateAudio, store.FailureDeterministic, fmt.Errorf("audio sample-rate check failed: %w. The source is kept", err)
		}
	}
	sourceLen := map[int]float64{}
	for _, o := range outputs {
		spec := "0:a:" + strconv.Itoa(o.Output)
		m, err := e.measureAudio(ctx, job.Output, spec, o.Loudness != nil)
		if err != nil {
			if audio.IsDecodeError(err) {
				return GateDecode, store.FailureTransient, fmt.Errorf("audio decode-integrity check failed: %w. The source is kept", err)
			}
			return GateAudio, store.FailureTransient, fmt.Errorf("audio stream %s could not be measured: %w. The source is kept", spec, err)
		}
		if !o.Transformed() {
			continue
		}
		want, ok := sourceLen[o.Source.Index]
		if !ok {
			sm, err := e.measureAudio(ctx, job.Source, "0:"+strconv.Itoa(o.Source.Index), false)
			if err != nil {
				return GateAudio, store.FailureTransient, fmt.Errorf("the length of source stream %d could not be "+
					"established, so the length of its encode cannot be checked: %w. The source is kept", o.Source.Index, err)
			}
			want = sm.DurationSec
			sourceLen[o.Source.Index] = want
		}
		if err := audio.CheckDuration(o, want, m.DurationSec); err != nil {
			return GateAudio, store.FailureDeterministic, fmt.Errorf("audio duration check failed: %w. The source is kept", err)
		}
		if o.Loudness != nil {
			job.recordAchieved(o.Output, m.Loudness.InputI)
			if err := audio.CheckLoudness(m.Loudness.InputI); err != nil {
				return GateLoudness, store.FailureDeterministic, fmt.Errorf("loudness check failed on audio a:%d: %w. "+
					"The source is kept", o.Output, err)
			}
		}
	}
	return "", "", nil
}

// FidelityError is the output fidelity gate's rejection: every field the output does not
// carry as its plan declares, in the order the gate compares them.
type FidelityError struct {
	Mismatches []hdr.Mismatch
}

func (e *FidelityError) Error() string {
	parts := make([]string, len(e.Mismatches))
	for i, m := range e.Mismatches {
		parts[i] = m.String()
	}
	return "output fidelity: the output does not carry what the encode plan declares (" +
		strings.Join(parts, "; ") + "). The source is kept"
}

// FieldClosedGOP is the fidelity field a plan declaring closed GOPs adds: the output's GOP
// structure (docs/design/encode-plan.md#closed-gop).
const FieldClosedGOP hdr.Field = "closed-gop"

// closedGOPWant is what FieldClosedGOP holds an output to, as a mismatch names it.
const closedGOPWant = "closed GOPs (x265_open_gop: false): every keyframe an IDR or BLA picture and no RASL picture"

// outputFidelity holds the output to the plan's fidelity declaration. It reads the output in
// two probes (probe.OutputFacts): its stream-level pixel format, colour tags and side data,
// and its first decoded frame's colour tags and side data - the side data in the same flat
// form, and in the same frame-then-stream order, the guards read a source's in. Where the plan
// declares closed GOPs it reads the output's GOP structure too (closedGOP).
//
// Every mismatch is DETERMINISTIC, a GOP structure that could not be read off the file
// included; the one TRANSIENT refusal is a GOP read that could not be run at all, and only
// where no other field was found lost.
func (e *Engine) outputFidelity(ctx context.Context, job *EncodePlan, listing *packetListing) (store.FailureClass, error) {
	out := e.Probe.OutputFacts(ctx, job.Output)
	obs := hdr.Observed{
		PixFmt:   out.PixFmt,
		Stream:   hdr.Tags(out.Stream),
		Frame:    hdr.Tags(out.Frame),
		SideData: out.SideData,
	}
	m := job.Metadata.Fidelity.Check(obs)
	if job.Video.GOP.closed() {
		found, err := e.closedGOP(ctx, job.Output, listing)
		switch {
		case err != nil && !playability.IsFailure(err) && len(m) == 0:
			return store.FailureTransient, fmt.Errorf("output fidelity: the closed GOPs the plan declares could not "+
				"be checked: %w. The source is kept", err)
		case err != nil && !playability.IsFailure(err):
			// A field already found lost is a deterministic verdict whatever the GOP read could
			// not establish, and the refusal reports it.
		case err != nil:
			m = append(m, hdr.Mismatch{Field: FieldClosedGOP, Want: closedGOPWant, Got: "a GOP structure that could not be read (" + err.Error() + ")"})
		case found != "":
			m = append(m, hdr.Mismatch{Field: FieldClosedGOP, Want: closedGOPWant, Got: found})
		}
	}
	if len(m) > 0 {
		return store.FailureDeterministic, &FidelityError{Mismatches: m}
	}
	return "", nil
}

// playabilityChecker runs the playability checks with the binaries the prober runs.
func (e *Engine) playabilityChecker() playability.Checker {
	return playability.Checker{FFmpeg: e.Probe.FFmpeg, FFprobe: e.Probe.FFprobe}
}

// closed reports whether the plan declares closed GOPs, which the fidelity gate then holds the
// output to.
func (g GOP) closed() bool { return g.Set && !g.Open }

// readsOutputStream reports whether a gate of this job reads the output's packets as
// playability does: the closed-GOP check, or the playability gate's cold starts. It only decides
// what the one listing is read for; a gate that asks without it is answered by another listing.
func (p *EncodePlan) readsOutputStream() bool {
	return !p.Video.Copy && (p.Video.GOP.closed() || p.Profile.PlayabilityColdStartCount() > 0)
}

// packetListing is the packet listing of ONE file, for one run of a job's gates: one ffprobe over
// the file, read as it streams by the timing check's reader (probe.Timestamps), by the copied
// tracks' where the job copied any (probe.Track) and, where a gate needs it, by playability's
// (playability.Stream). Each reader classifies the listing itself - what it accepts, what it
// refuses and in which words - exactly as when each ran its own, and a listing that failed or
// stopped part-way is an error to all of them (docs/design/swap.md#one-listing).
//
// The listing is taken the first time a gate asks and handed back after that only while it
// still describes the file: the file on disk must be the one it was taken of (packetListing.of),
// and the run must not have been cancelled since. Anything else lists the file again, which is
// what each gate did when it had a listing of its own.
type packetListing struct {
	e    *Engine
	file string
	// source is whether the file is the job's source, which is never read for playability.
	source bool
	// both is whether the listing is read for playability too.
	both bool
	// streams are the file's own streams where the listing is read for the copied tracks too:
	// it then lists every one of them. nil lists the first video stream alone.
	streams []probe.Stream

	// of is the file as it was when the listing began, nil where no listing was taken of a file
	// that could be examined.
	of os.FileInfo

	// listed is what ffprobe said: the timing check's reading and the copied tracks'.
	listed probe.Packets

	// packets and packetsErr are playability's reading, where streamed says it was made.
	streamed   bool
	packets    *playability.Stream
	packetsErr error
}

// outputListing is file's listing, not taken yet. both says a gate will ask for playability's
// reading of it.
func (e *Engine) outputListing(file string, both bool) *packetListing {
	return &packetListing{e: e, file: file, both: both}
}

// sourceListing is a source's listing, not taken yet.
func (e *Engine) sourceListing(file string) *packetListing {
	return &packetListing{e: e, file: file, source: true}
}

// packetListings are the listings of a job's two files, not taken yet: of every stream where the
// job copied a track, and of the video alone where it did not.
func (e *Engine) packetListings(job *EncodePlan, outStreams []probe.Stream) (source, out *packetListing) {
	source, out = e.sourceListing(job.Source), e.outputListing(job.Output, job.readsOutputStream())
	if pairs, err := job.copiedPairs(outStreams); err == nil && len(pairs) > 0 {
		source.streams, out.streams = job.Streams.Intended(), outStreams
	}
	return source, out
}

// timestamps is the listing as the timing check reads it.
func (l *packetListing) timestamps(ctx context.Context) (probe.Timestamps, error) {
	if !l.current(ctx) {
		l.list(ctx)
	}
	return l.listed.Video, l.listed.VideoErr
}

// tracks is the listing as the copied tracks are read from it, by stream index.
func (l *packetListing) tracks(ctx context.Context) (map[int]probe.Track, error) {
	if !l.current(ctx) {
		l.list(ctx)
	}
	return l.listed.Tracks, l.listed.TracksErr
}

// stream is the listing as the closed-GOP check and the cold starts read it.
func (l *packetListing) stream(ctx context.Context) (*playability.Stream, error) {
	if !l.streamed || !l.current(ctx) {
		l.both = true
		l.list(ctx)
	}
	return l.packets, l.packetsErr
}

// current reports whether the listing taken still describes the file on disk: the same inode,
// size and modification time, at the resolution the filesystem keeps.
func (l *packetListing) current(ctx context.Context) bool {
	if l.of == nil || ctx.Err() != nil {
		return false
	}
	now, err := os.Stat(l.file)
	return err == nil && os.SameFile(l.of, now) && l.of.Size() == now.Size() && l.of.ModTime().Equal(now.ModTime())
}

// list runs the listing.
func (l *packetListing) list(ctx context.Context) {
	// Examined BEFORE the listing: a file rewritten while it was listed is not the file
	// examined here, and is listed again.
	of, err := os.Stat(l.file)
	if err != nil {
		of = nil
	}
	l.of, l.streamed, l.packets, l.packetsErr = of, l.both, nil, nil
	if !l.both {
		l.listed = l.run(ctx, nil, nil)
		return
	}
	var packets playability.Listing
	l.listed = l.run(ctx, &packets, packets.Messages())
	l.packets, l.packetsErr = packets.Stream(ctx, l.listed.Ran)
}

// run is the one ffprobe over the file: of every stream where the copied tracks are read too, and
// of the first video stream alone otherwise. An output is opened by its file: URL, as the
// playability gate opens it, and a source by its path.
func (l *packetListing) run(ctx context.Context, second, messages io.Writer) (got probe.Packets) {
	p := l.e.Probe
	switch {
	case l.streams != nil && l.source:
		return p.PacketsShared(ctx, l.file, l.streams, second, messages)
	case l.streams != nil:
		return p.PacketsShared(ctx, "file:"+l.file, l.streams, second, messages)
	case l.source:
		got.Video, got.VideoErr = p.VideoTimestamps(ctx, l.file)
	default:
		got.Video, got.Ran, got.VideoErr = p.VideoTimestampsShared(ctx, l.file, second, messages)
	}
	return got
}

// closedGOP reads file's HEVC GOP structure and holds it to a closed one: "" where it is
// closed, what it found otherwise (playability.ClosedGOP).
func (e *Engine) closedGOP(ctx context.Context, file string, listing *packetListing) (string, error) {
	s, err := listing.stream(ctx)
	if err != nil {
		return "", err
	}
	types, err := e.playabilityChecker().ReadGOP(ctx, file)
	if err != nil {
		return "", err
	}
	return playability.ClosedGOP(s, types), nil
}

// playabilityGate is gate 6d on its own: the output decoded from cold starts at its keyframes
// and segment by segment (playability.Checker.Check), under the root's playability keys. A
// decode that ran and failed is DETERMINISTIC - the same output fails the same way - and a
// check that could not be run is TRANSIENT.
func (e *Engine) playabilityGate(ctx context.Context, job *EncodePlan, listing *packetListing) (store.FailureClass, error) {
	o := playability.Options{ColdStarts: job.Profile.PlayabilityColdStartCount(), Segments: job.Profile.PlayabilitySegmentsOn()}
	if o.ColdStarts <= 0 && !o.Segments {
		return "", nil
	}
	var s *playability.Stream
	var err error
	if o.ColdStarts > 0 {
		s, err = listing.stream(ctx)
	}
	if err == nil {
		err = e.playabilityChecker().Check(ctx, job.Output, s, o)
	}
	switch {
	case err == nil:
		return "", nil
	case playability.IsFailure(err):
		return store.FailureDeterministic, fmt.Errorf("%w. The source is kept", err)
	}
	return store.FailureTransient, fmt.Errorf("%w. The source is kept", err)
}

// videoIdentity establishes that every video stream the output carries is IDENTICAL to
// the stream it came from. It is what pays for the skipped perceptual gate on a remux.
//
// Skipping a gate is only safe when the property that gate proved is established another
// way. VMAF proves an encode still looks like its source; bit-identity of the copied
// stream is strictly stronger than any perceptual score, and it is the property a stream
// copy is supposed to have. So this asks for it directly rather than assuming the copy
// copied.
//
// Every way of NOT establishing it rejects. An unreadable source, an unreadable output, a
// different number of video streams, one hash that differs - each leaves the output
// unproved, and an unproved output must not replace a file this tool is about to delete.
// The rejection names which stream differed, because "not identical" without it sends an
// operator to a diff they cannot run.
func (e *Engine) videoIdentity(ctx context.Context, in, out string) error {
	want, okIn := e.Probe.VideoStreamHashes(ctx, in)
	if !okIn {
		return fmt.Errorf("remux-only: the SOURCE's video streams could not be hashed, so this " +
			"output cannot be established as an identical copy - and the perceptual gate is skipped " +
			"on this path, so there is nothing else standing here. The source is kept")
	}
	got, okOut := e.Probe.VideoStreamHashes(ctx, out)
	if !okOut {
		return fmt.Errorf("remux-only: the OUTPUT's video streams could not be hashed, so it cannot " +
			"be established as an identical copy of the source - and the perceptual gate is skipped " +
			"on this path, so there is nothing else standing here. The source is kept")
	}
	if len(want) != len(got) {
		return fmt.Errorf("remux-only: the output carries %d video stream(s) and the source carries "+
			"%d - a remux copies the video, so a different count means the video was not copied. "+
			"The source is kept", len(got), len(want))
	}
	for i := range want {
		if want[i] != got[i] {
			return fmt.Errorf("remux-only: video stream v:%d is NOT identical to the source's "+
				"(source %s, output %s) - a remux re-encodes nothing, so a stream that changed was "+
				"not copied, and the perceptual gate that would have measured the difference is "+
				"skipped on this path. The source is kept", i, want[i], got[i])
		}
	}
	return nil
}

// lengthParity is gate 3 on its own: an encode of `in` must not be TRUNCATED. It is a named
// function because the stale-temp sweep asks the identical question of a temp it finds lying
// around (strayReplacementHold), and the two must not drift: that sweep's licence to delete
// rests on anything that ever passed THIS check still passing it.
//
// It measures length twice over, deliberately. Duration is the direct measure, used whenever
// both files report one; a container that reports none (MPEG-TS is the standing example) falls
// back to video-packet count, since transcoding preserves frame count and a truncated encode
// has far fewer packets. Neither measurable is a PASS: this gate cannot convict on evidence it
// does not have, and the layers around it cover that case. Both rejections are DETERMINISTIC.
func (e *Engine) lengthParity(ctx context.Context, in, out string) (store.FailureClass, error) {
	din, okIn := e.Probe.DurationSec(ctx, in)
	dout, okOut := e.Probe.DurationSec(ctx, out)
	if okIn && okOut {
		// Both durations known: strict parity - a truncated encode is shorter.
		if math.Abs(din-dout) > e.Cfg.DurationToleranceSec {
			return store.FailureDeterministic, fmt.Errorf("duration parity failed (in=%.3fs out=%.3fs tol=%gs)", din, dout, e.Cfg.DurationToleranceSec)
		}
		return "", nil
	}
	// Duration unknown: fall back to packet parity, enforced only when the source counts.
	pin, okp := e.Probe.PacketCount(ctx, in)
	pout, okpo := e.Probe.PacketCount(ctx, out)
	if okp && pin > 0 && okpo {
		// Same tolerance as the bash: |pin-pout| <= pin*0.02 + 2.
		if math.Abs(float64(pin-pout)) > float64(pin)*0.02+2 {
			return store.FailureDeterministic, fmt.Errorf("packet-count parity failed (in=%d out=%d - truncated encode?)", pin, pout)
		}
	}
	return "", nil
}

// timingParity is gate 3's timestamp half on its own: the video out lists is presented at the times
// of the video in lists
// (timing.Check). Where the output shows a different number of frames than the source has
// packets left to show, or a packet the source shows carries no timestamp, the source's first
// packets are decoded - one more ffprobe, on that path alone - so that only the packets a decoder
// really drops at its start are allowed for.
//
// A mismatch is DETERMINISTIC: the same source, configuration and ffmpeg build time the same
// frames the same way. A listing that is ffprobe's own answer but cannot be compared - no video
// stream, no time base, an output whose packets are not all timed - is deterministic for the
// same reason, and refused: an unknown timing is not a matching one. Only a listing ffprobe
// never produced (it could not run, was killed, or failed) is TRANSIENT, since that is a
// condition of the run.
//
// It is not part of lengthParity, which the stray-temp sweep also asks: the sweep's question is
// whether a temp is finished, and a stricter answer there would only license deleting more.
func (e *Engine) timingParity(ctx context.Context, in, out *packetListing) (store.FailureClass, error) {
	src, err := in.timestamps(ctx)
	if err != nil {
		return listingClass(err), fmt.Errorf("timing parity could not be established: the source's video "+
			"timestamps could not be listed (%v). The source is kept", err)
	}
	got, err := out.timestamps(ctx)
	if err != nil {
		return listingClass(err), fmt.Errorf("timing parity could not be established: the output's video "+
			"timestamps could not be listed (%v). The source is kept", err)
	}
	err = timing.Check(src, got, nil)
	var need *timing.NeedsStart
	if errors.As(err, &need) {
		start, serr := e.Probe.VideoStart(ctx, in.file, need.Packets)
		if serr != nil {
			return listingClass(serr), fmt.Errorf("timing parity could not be established: the source's first "+
				"%d video packets could not be decoded (%v). The source is kept", need.Packets, serr)
		}
		err = timing.Check(src, got, &start)
	}
	if err != nil {
		return store.FailureDeterministic, fmt.Errorf("%w. The source is kept", err)
	}
	return "", nil
}

// listingClass is the class of a packet listing that could not be compared: transient where
// ffprobe never answered, deterministic where it answered about the file.
func listingClass(err error) store.FailureClass {
	if errors.Is(err, probe.ErrTimestampsUnanswered) {
		return store.FailureTransient
	}
	return store.FailureDeterministic
}

// chapterParity is gate 5a on its own: out carries in's chapter table (chapters.Check). A
// table that cannot be read on either side REJECTS - an unknown table is not an empty one,
// and an output whose chapters cannot be compared must not replace a source that has them.
//
// A source whose OWN table is malformed (a chapter past its end, ending before it starts,
// overlapping the one before it) is not refused for it: the output reproducing that table
// exactly has damaged nothing, so parity passes it, and the defect is logged so the operator
// learns the table was already broken before the swap (docs/design/swap.md#chapter-parity).
func (e *Engine) chapterParity(ctx context.Context, in, out string) error {
	src, ok := e.Probe.Chapters(ctx, in)
	if !ok {
		return fmt.Errorf("chapter parity could not be established: the source's chapter table could not " +
			"be read (ffprobe did not answer). The source is kept")
	}
	got, ok := e.Probe.Chapters(ctx, out)
	if !ok {
		return fmt.Errorf("chapter parity could not be established: the output's chapter table could not " +
			"be read (ffprobe did not answer). The source is kept")
	}
	malformed, err := chapters.Check(src, got, e.Cfg.DurationToleranceSec)
	if err != nil {
		return fmt.Errorf("%w. The source is kept", err)
	}
	if len(malformed) > 0 && e.Log != nil {
		e.Log.Warn("the source's own chapter table is malformed; the output reproduces it exactly, so the "+
			"chapter gate passes it", "file", in, "defects", malformed)
	}
	return nil
}

// vmafGate measures the output (distorted) against the source (reference), in ONE pixel
// format holdfast names rather than one libavfilter negotiates, and rejects an encode on
// ANY of three independent conditions:
//
//  1. pooled harmonic mean < MinVmaf - the average is too low;
//  2. worst (sub)sampled frame < VmafMinPool - some part of the output collapsed, however
//     good the average is; and
//  3. worst (sub)sampled frame's chroma PSNR < VmafMinChroma - the COLOUR planes were
//     damaged, which (1) and (2) cannot see at all because the VMAF model extracts luma
//     features only.
//
// All three are needed. The mean is an average, so it hides local damage - Netflix documents
// exactly this ("mean pooling has the risk of hiding poor quality frames") - and measured on
// real libvmaf an encode with 4 of 240 frames destroyed to VMAF ~43 pools to ~97.5 and sails
// through (1) with every structural gate passing it too, after which the source would be
// swapped and DELETED. Only (2) sees it, and TestVmaf_MeanOnlyGateIsBlindToLocalDamage asserts
// that the mean-only gate accepts it, so the worst-frame test is not vacuous.
//
// The measured proof is returned on BOTH outcomes: a rejected encode is exactly the case where
// an operator most wants the numbers that rejected it, so it is persisted onto the failed row
// rather than living only in a log line. The three FLOORS are deterministic, as is a comparison
// format that cannot be named; the two rejections about the MEASUREMENT ITSELF, libvmaf missing
// from the build or a measurement that failed, are transient, since installing a libvmaf-capable
// build changes exactly the thing that rejected. Every floor is read off prof, so a root that
// set a stricter bar is held to its own and not the top-level one.
//
// The GATE it returns keeps the three floors apart - vmaf-mean, vmaf-min and vmaf-chroma are
// three different things to act on - and gives the three unmeasurable cases one token of their
// own (vmaf-unmeasured): those say the instrument was missing, not that the encode was bad.
// film is the deinterlace this job applied. Where it is set, the REFERENCE is produced from
// the source by that same filter at those same parameters before either stream is compared:
// the encode removed interlacing the source carried, so a score against the source as it is
// would measure the difference the FILTER made and read as a damaged encode. It is HANDED
// IN, never re-derived, and there is no path here that scores against an unfiltered
// reference when one was owed - a measurement that cannot be taken is a rejection, which is
// the same posture every other unmeasurable case in this function has.
//
// # Scoring a downscaled output
//
// shrink is the resolution ceiling this job applied. Where it scaled anything, the DISTORTED
// output is scaled back UP to the source's own resolution and the comparison is made there,
// against the source EXACTLY AS IT IS. The reference is never resampled to meet the output,
// and that direction is the whole safety property of this gate rather than a preference: the
// detail a downscale threw away is present in the source and absent from the up-scaled
// output, so the pooled statistics carry what it cost. Scale the reference down instead and
// the detail is gone from both sides, nothing measures its loss, every downscaled encode
// scores near the top of the scale, and the floors admit outputs they exist to refuse - after
// which the swap deletes the source and nothing can take the measurement again.
//
// The MODEL is resolved from the height the comparison is made at rather than from the
// output's own, for the same reason: on a downscaling job those are two different heights,
// and libvmaf's UHD model exists because a 4K comparison is not an HD one. On every other job
// they are the same number and this resolves exactly what it always did.
//
// # Scoring a cropped output
//
// cut is the rectangle of the source the encode kept, and the zero Rect where it kept the
// whole frame. Where it is set, the REFERENCE is put through the same crop, after the same
// deinterlace, in the order the encode ran them (referenceChain): the encode removed bars the
// source carried, so a score against the uncropped source would compare two pictures of
// different sizes - or, scaled to meet, two different pictures - and measure the crop rather
// than the encode. A crop is not a resampling: it keeps the source's own pixels, so cropping
// the reference loses nothing the encode did not also lose (docs/design/crop.md#reference).
func (e *Engine) vmafGate(ctx context.Context, distorted, reference string, prof config.Profile,
	film deinterlace.Filter, cut crop.Rect, shrink downscale.Scale) (vmafProof, string, store.FailureClass, error) {
	// The height the comparison is made at: the output's own on every job that scaled
	// nothing, which is the one probe this line has always taken, and the SOURCE's where the
	// distorted is about to be scaled back up to it. Nothing extra is probed on the ordinary
	// path - a job with no ceiling reaches resolveVmafModel with exactly the value it always
	// reached it with.
	scoredHeight := e.Probe.Height(ctx, distorted)
	if shrink.Enabled() {
		scoredHeight = shrink.ScoredHeight()
	}
	model := resolveVmafModel(prof.VmafModel, scoredHeight)

	// Name the comparison format BEFORE anything is measured, from the two streams' own pixel
	// formats: `pixel_format: auto` floors output depth at 10, so an 8-bit source routinely
	// meets a 10-bit output and leaving the conversion to libavfilter would make the score
	// depend on an undocumented choice nobody recorded. An unnameable pair is REJECTED.
	pixFmt, ok := vmaf.ComparisonFormat(e.Probe.PixFmt(ctx, reference), e.Probe.PixFmt(ctx, distorted))
	if !ok {
		return vmafProof{}, GateVmafUnmeasured, store.FailureDeterministic, fmt.Errorf(
			"cannot name a comparison pixel format for source pix_fmt %q and output pix_fmt %q "+
				"(refusing to score a pair whose comparison format would be chosen by filter negotiation)",
			e.Probe.PixFmt(ctx, reference), e.Probe.PixFmt(ctx, distorted))
	}

	// The one statement of how the thread count below was arrived at, made the first time
	// the gate is used and never again.
	e.announceVmafThreads()

	score := e.vmafScore
	if score == nil {
		if !vmaf.Available(ctx, e.Probe.FFmpeg) {
			return vmafProof{}, GateVmafUnmeasured, store.FailureTransient, fmt.Errorf("VMAF gate enabled but libvmaf is not available in the ffmpeg build (refusing to accept an unmeasured encode)")
		}
		score = func(ctx context.Context, req vmaf.Request) (vmaf.Result, error) {
			return vmaf.Score(ctx, e.Probe.FFmpeg, req)
		}
	}

	// This gate's share of the quota, taken out of what the gates scoring right now hold
	// and handed back when it returns (takeGateThreads). The only way it fails is the run
	// being cancelled while it waits, which is a measurement that did not happen and is
	// refused on the same terms as one that failed.
	threads, release, err := e.takeGateThreads(ctx, reference)
	if err != nil {
		return vmafProof{}, GateVmafUnmeasured, store.FailureTransient, fmt.Errorf("VMAF measurement did not start (refusing to accept an unmeasured encode): %w", err)
	}
	defer release()

	res, err := score(ctx, vmaf.Request{
		Distorted: distorted,
		Reference: reference,
		// The sampling interval, from the profile and from nothing else. It is the
		// operator's key (vmaf_subsample) and it changes WHAT THE FLOORS BOUND - a sampled
		// gate bounds the worst sampled frame and never sees the rest - so it is never
		// derived from this file's duration or size, nor from the CPU count or quota that
		// Threads below is derived from. The startup warning that says what the floors
		// then bound is config.Profile.warnings.
		Subsample: prof.VmafSubsample,
		// The thread share, from the CPU bandwidth this process is allowed divided across
		// the files in flight, and held inside the quota with every other gate's. It is a
		// speed knob only: which frames are scored is Subsample's business, and the figures
		// that come back are held thread-invariant by the vmaf package's own proof.
		Threads: threads,
		Model:   model,
		// The comparison format, named by holdfast rather than negotiated by libavfilter.
		PixelFormat: pixFmt,
		// The reference's chain: the transformation the ENCODE applied, reproduced on the
		// source. A SCALE never rides here (see internal/vmaf) - a reference resampled down
		// to meet a smaller output is a reference that lost the detail this gate exists to
		// measure, and the source is deleted on the strength of what comes back.
		ReferenceFilter: referenceChain(film.Spec, cut),
		// The distorted's chain: the up-scale back to the source's own resolution that a
		// downscaling job owes, and "" on every other job.
		DistortedFilter: shrink.ScoreSpec(),
	})
	if err != nil {
		// Nothing was measured, so there is nothing to record: an empty proof, NOT a zeroed
		// one. vmaf.Score already refuses a log missing ANY pooled statistic (TRANSCODE-11
		// for the luma pair, GATE-4 for the chroma planes), so this is never a partial one.
		//
		// A reference that could not be PRODUCED arrives here as exactly this error - the
		// filter is part of the scoring graph, so a graph ffmpeg cannot build is a
		// measurement that did not happen - and it is refused on the same terms. There is
		// deliberately no second attempt without the filter: that attempt would score this
		// encode against a source it no longer resembles and call the result a measurement.
		return vmafProof{}, GateVmafUnmeasured, store.FailureTransient, fmt.Errorf("VMAF measurement failed (refusing to accept an unmeasured encode): %w", err)
	}
	proof := vmafProof{
		Mean: &res.HarmonicMean, Min: &res.Min, Model: model,
		PixFmt: res.PixelFormat, ChromaMin: &res.ChromaMin, ChromaMetric: res.ChromaMetric,
		Stream: res.Stream, Deinterlace: res.ReferenceFilter,
	}
	// The deinterlace the reference was produced by is recorded on its own field; the crop that
	// follows it in the chain is recorded on the row's own crop record, so it is taken off here
	// rather than recorded as part of a deinterlace.
	if !cut.Empty() {
		proof.Deinterlace = strings.TrimSuffix(strings.TrimSuffix(res.ReferenceFilter, cut.Spec()), ",")
	}
	// The resolution the comparison was made at, recorded ONLY where the job scaled
	// something. On every other job it is the output's own size, which the row already
	// carries in output_width/output_height, and writing it twice would put a second number
	// on every row already in the field for a fact that has not moved. Here it is a fact
	// nothing else on the row states: the output is 1920x1080 and the comparison was made at
	// 3840x2160, and a reader with only the first cannot tell which of the two directions
	// this gate took.
	if shrink.Enabled() {
		w, h := shrink.ScoredWidth(), shrink.ScoredHeight()
		proof.ScaledWidth, proof.ScaledHeight = &w, &h
	}

	if res.HarmonicMean < prof.MinVmaf {
		return proof, GateVmafMean, store.FailureDeterministic, fmt.Errorf("VMAF below threshold (harmonic_mean=%.2f < min_vmaf=%.2f)", res.HarmonicMean, prof.MinVmaf)
	}
	// The worst-frame floor. On by default (vmaf_min_pool=60): a locally-broken
	// encode is invisible to the mean above and to every structural check, so this
	// is the only gate standing between it and the deletion of the source.
	if prof.VmafMinPool > 0 && res.Min < prof.VmafMinPool {
		return proof, GateVmafMin, store.FailureDeterministic, fmt.Errorf(
			"VMAF worst-frame below floor (min=%.2f < vmaf_min_pool=%.2f) - the encode is locally broken: "+
				"its average is fine (harmonic_mean=%.2f) but at least one frame collapsed, so the source is kept",
			res.Min, prof.VmafMinPool, res.HarmonicMean)
	}
	// The chroma floor (GATE-4). Everything above this line is LUMA: the VMAF model
	// extracts luma features only, so an output whose colour planes were flattened or
	// desaturated clears both floors above and every structural check too. Measured on
	// real libvmaf, a 15% chroma desaturation pools to a harmonic mean of ~99 with a
	// worst frame of ~97 while its chroma PSNR falls from ~40 dB to ~26 dB. Only this
	// sees it, and the reason NAMES the metric and the floor so an operator need not
	// go to the logs to learn which of three gates fired.
	if prof.VmafMinChroma > 0 && res.ChromaMin < prof.VmafMinChroma {
		return proof, GateVmafChroma, store.FailureDeterministic, fmt.Errorf(
			"chroma below floor (%s=%.2f < vmaf_min_chroma=%.2f) - the encode is damaged in its COLOUR "+
				"planes: its luma is fine (harmonic_mean=%.2f, worst frame=%.2f) and the VMAF model is "+
				"luma-only, so nothing else would have seen this; the source is kept",
			res.ChromaMetric, res.ChromaMin, prof.VmafMinChroma, res.HarmonicMean, res.Min)
	}
	return proof, "", "", nil
}

// resolveVmafModel maps the config VmafModel to a libvmaf model spec. The rule lives in
// internal/vmaf, beside the startup preflight that proves each candidate loads, and has to be
// ONE rule: a preflight checking other models than the gate resolves to passes, then dies hours
// into the run.
func resolveVmafModel(cfg string, height int) string {
	return vmaf.ResolveModel(cfg, height)
}
