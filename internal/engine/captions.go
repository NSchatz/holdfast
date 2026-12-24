package engine

// THE CLOSED CAPTIONS INSIDE THE VIDEO (docs/design/encode-plan.md#closed-captions). CEA-608 and
// CEA-708 captions are no stream, so no stream map carries them and no stream count misses them:
// the pictures hold them, and a re-encode keeps them only where the encoder writes them again.

import (
	"context"
	"fmt"

	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/hdr"
	"github.com/NSchatz/holdfast/internal/probe"
)

// What a row says of the captions its source's video carried, in the replacement. They are a wire
// format (store.Outcome.ClosedCaptions); a row says none of them where there was nothing to say.
const (
	CaptionsKept    = "kept"
	CaptionsLost    = "lost"
	CaptionsUnknown = "unknown"
)

// maxCaptionPairs is the most pairs ffmpeg writes on one picture whole: the message's count is
// five bits, and it cuts a larger one down to them
// (https://github.com/FFmpeg/FFmpeg/blob/5d4d3bdc61/libavcodec/atsc_a53.c#L59 ). A DVD puts a
// whole GOP's captions on one picture, so a GOP of more than 15 frames is past it.
const maxCaptionPairs = 31

// sourceCaptions is what is known of the captions inside a job's source before its encode is
// planned. The zero value is a source that carries none.
type sourceCaptions struct {
	probe.Captions
	// unknown says the source could not be read for them.
	unknown bool
}

// captionsIn reads the closed captions inside the film's video, for a job that re-encodes it. That
// is one read of the whole source, with nothing decoded. An error is a source whose captions are
// unknown, which is still encoded: the command line then asks for captions that may not be there,
// and that changes nothing where they are not.
func (e *Engine) captionsIn(ctx context.Context, f, codec string) (sourceCaptions, error) {
	if !probe.CanCarryCaptions(codec) {
		return sourceCaptions{}, nil
	}
	found, err := e.Probe.Captions(ctx, f, codec)
	return sourceCaptions{Captions: found, unknown: err != nil}, err
}

// CaptionPlan is what an encode does about the closed captions inside its source's video. The zero
// value is a source that carries none, and every copy, which takes them along with the pictures.
type CaptionPlan struct {
	// Source is what the source's video carries.
	Source probe.Captions
	// Unknown says that could not be read.
	Unknown bool
	// Keep declares that the command line tells the encoder to write them. The output fidelity
	// gate holds the output to it.
	Keep bool
}

// captionsFor is the caption plan of an encode by spec, and the one place it is derived. Captions
// the encoder could not write whole are not asked for: cut short, they would be read as garbage.
func captionsFor(spec encoder.Spec, in sourceCaptions) CaptionPlan {
	return CaptionPlan{
		Source: in.Captions, Unknown: in.unknown,
		Keep: spec.A53CC && (in.unknown || in.Pairs > 0) && in.Largest <= maxCaptionPairs,
	}
}

// whyLost says why the encode of this plan carries none of its source's captions.
func (c CaptionPlan) whyLost() string {
	if c.Source.Largest > maxCaptionPairs {
		return "the source holds more of them on one picture than ffmpeg writes on one"
	}
	return "this encoder writes none"
}

// args are the encoder options the plan's captions need, and none where it keeps none.
func (c CaptionPlan) args() []string {
	if !c.Keep {
		return nil
	}
	return []string{"-a53cc", "1"}
}

// carriedBy reports whether an output whose video holds out carries the source's captions: all of
// them, but for as many as the pictures a decoder may never show at the start of a stream hold.
func (c CaptionPlan) carriedBy(out probe.Captions) bool {
	return out.Pairs > 0 && out.Pairs >= c.Source.Pairs-c.Source.LeadPairs
}

// FieldClosedCaptions is the fidelity field a plan that keeps its source's closed captions adds.
const FieldClosedCaptions hdr.Field = "closed-captions"

// closedCaptions reads the captions the output carries, where its source carries any, records on
// the job what became of them, and - where the plan declares them kept - refuses an output without
// them. Of an encoder that is not told to write them it only records what it did.
func (e *Engine) closedCaptions(ctx context.Context, job *EncodePlan) ([]hdr.Mismatch, error) {
	plan := job.Video.Captions
	if plan.Source.Pairs == 0 && !plan.Unknown {
		return nil, nil
	}
	out, err := e.Probe.Captions(ctx, job.Output, job.Video.Codec)
	switch {
	case err != nil:
		job.captionsSeen = CaptionsUnknown
		if plan.Keep && !plan.Unknown {
			return nil, err
		}
	case plan.carriedBy(out):
		job.captionsSeen = CaptionsKept
	case plan.Unknown:
		job.captionsSeen = CaptionsUnknown
	default:
		job.captionsSeen = CaptionsLost
		if plan.Keep {
			return []hdr.Mismatch{{Field: FieldClosedCaptions,
				Want: fmt.Sprintf("the source's %d caption byte pairs, on %d pictures", plan.Source.Pairs, plan.Source.Messages),
				Got:  fmt.Sprintf("%d, on %d", out.Pairs, out.Messages)}}, nil
		}
	}
	return nil, nil
}
