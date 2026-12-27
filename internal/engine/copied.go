package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/NSchatz/holdfast/internal/audio"
	"github.com/NSchatz/holdfast/internal/probe"
	"github.com/NSchatz/holdfast/internal/store"
	"github.com/NSchatz/holdfast/internal/trackcopy"
)

// copiedTracks is the second half of gate 5 on its own: every audio and subtitle track this job
// copied is the source's own (trackcopy.Check). source and out are the two files' listings, which
// the timing check has read already: comparing the tracks costs no run of its own, except where
// the packets of a pair differ and only what they hold can tell - one ffmpeg run over each file
// then, whatever the number of tracks.
//
// A track that was compared and is not the source's is DETERMINISTIC: the same source,
// configuration and ffmpeg build copy it the same way. A listing ffprobe did not produce, or a
// file ffmpeg did not read whole, says nothing about the output and is TRANSIENT.
func (e *Engine) copiedTracks(ctx context.Context, job *EncodePlan, outStreams []probe.Stream, source, out *packetListing) (store.FailureClass, error) {
	pairs, err := job.copiedPairs(outStreams)
	if err != nil {
		return store.FailureDeterministic, fmt.Errorf("%w. The source is kept", err)
	}
	if len(pairs) == 0 {
		return "", nil
	}
	from, err := source.tracks(ctx)
	if err != nil {
		return listingClass(err), fmt.Errorf("the copied tracks could not be compared: the source's packets could not "+
			"be listed (%v). The source is kept", err)
	}
	to, err := out.tracks(ctx)
	if err != nil {
		return listingClass(err), fmt.Errorf("the copied tracks could not be compared: the output's packets could not "+
			"be listed (%v). The source is kept", err)
	}
	for i := range pairs {
		pairs[i].Source.Packets = from[pairs[i].Source.Stream.Index]
		pairs[i].Output.Packets = to[pairs[i].Output.Stream.Index]
	}
	err = trackcopy.Check(pairs, nil)
	var need *trackcopy.NeedsContent
	if errors.As(err, &need) {
		var content trackcopy.Content
		if content.Source, err = e.Probe.ContentHashes(ctx, job.Source, need.Source); err != nil {
			return store.FailureTransient, fmt.Errorf("the copied tracks could not be compared: what the source's hold "+
				"could not be read (%v). The source is kept", err)
		}
		if content.Output, err = e.Probe.ContentHashes(ctx, job.Output, need.Output); err != nil {
			return store.FailureTransient, fmt.Errorf("the copied tracks could not be compared: what the output's hold "+
				"could not be read (%v). The source is kept", err)
		}
		err = trackcopy.Check(pairs, &content)
	}
	if err != nil {
		return store.FailureDeterministic, fmt.Errorf("a copied track is not the source's: %w. The source is kept", err)
	}
	return "", nil
}

// copiedPairs pairs every audio and subtitle track the plan copies with the output stream that
// is its copy, their packets not read yet. The output carries the tracks of a type in the
// source's order, whatever container it is and whatever was selected away, and the tracks the
// plan adds come after them. A track the plan re-encodes in its own place keeps the place and is
// no pair.
func (p *EncodePlan) copiedPairs(outStreams []probe.Stream) ([]trackcopy.Pair, error) {
	encoded := map[int]bool{}
	for _, o := range p.AudioTracks.Ops {
		if o.Action == audio.ActionReencoded {
			encoded[o.Source.Index] = true
		}
	}
	out := map[string][]probe.Stream{}
	for _, s := range outStreams {
		out[s.Type] = append(out[s.Type], s)
	}
	var pairs []trackcopy.Pair
	at := map[string]int{}
	for _, s := range p.Streams.Intended() {
		if s.Type != probe.TypeAudio && s.Type != probe.TypeSubtitle {
			continue
		}
		i := at[s.Type]
		at[s.Type]++
		if s.Type == probe.TypeAudio && encoded[s.Index] {
			continue
		}
		if i >= len(out[s.Type]) {
			return nil, fmt.Errorf("a copied track is missing: the output has %d %s streams, and the source's stream %d "+
				"has to be one more", len(out[s.Type]), s.Type, s.Index)
		}
		pairs = append(pairs, trackcopy.Pair{Position: p.Streams.position(s),
			Source: trackcopy.Track{Stream: s}, Output: trackcopy.Track{Stream: out[s.Type][i]}})
	}
	return pairs, nil
}

// position is s's place among the source's streams of its type, from 1, the ones this plan
// selected away counted.
func (p *StreamPlan) position(s probe.Stream) int {
	n := 1
	for _, l := range [][]probe.Stream{p.intended, p.dropped} {
		for _, o := range l {
			if o.Type == s.Type && o.Index < s.Index {
				n++
			}
		}
	}
	return n
}
