// Package trackcopy is the second half of the stream-parity gate: an output replaces its source
// only when every audio and subtitle track the job copied is the source's own
// (docs/design/swap.md#copied-tracks).
//
// No other gate reads a copied track. The stream-parity check counts the streams of each type
// and language, the length gate measures the container and the video, the decode check and the
// perceptual gate look at the picture, and the audio gates hold a track the job encoded to its
// plan. A track that stops half way, lost its packets or carries another one's passes every one
// of them.
package trackcopy

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/NSchatz/holdfast/internal/probe"
)

// Track is one side of a Pair: the stream as ffprobe describes it, and its packets.
type Track struct {
	Stream  probe.Stream
	Packets probe.Track
}

// Pair is one copied track and the source track it is the copy of.
type Pair struct {
	// Position is the source track's place among the source's tracks of its type, from 1: the
	// number a player's menu gives it.
	Position       int
	Source, Output Track
}

// NeedsContent is what Check returns, instead of a verdict, where the packets of a pair differ
// and the two tracks may still say the same: Source and Output are the streams' indexes in the
// two files, pair by pair. The caller hashes what they hold (probe.Prober.ContentHashes) and asks
// again.
type NeedsContent struct {
	Source, Output []int
}

func (n *NeedsContent) Error() string {
	return fmt.Sprintf("the content of %d copied tracks has to be read to compare them", len(n.Source))
}

// Content is the answer to a NeedsContent, in its order; "" is a track that holds nothing.
type Content struct {
	Source, Output []string
}

// Check is the gate: nil when every pair is proven to be one track, an error naming the first
// that is not, or a *NeedsContent where only the content of some can tell (content is that
// answer, nil until it is asked for). A pair is proven when
//
//   - the output's track reads back in the source's codec. A container that has no name for a
//     codec keeps every packet and leaves a track nothing can open.
//   - and its packets are the source's: as many, of the same bytes, in the same order. That is
//     what a stream copy is, whatever container it is written into.
//   - or, where they are not, what they hold is the same. A muxer may rewrite the packets of a
//     faithful copy: it takes the ADTS header off every AAC packet (or writes one), it drops the
//     half frame an AC-3 recording begins with, and it cuts the segments of a PGS picture into
//     other packets. An audio track is then proven by its decoded samples, and a PGS track by its
//     payload as one run of bytes.
//
// Everything else is refused, and so is what cannot be told: a track that was not proven is one
// the source may be the last copy of.
func Check(pairs []Pair, content *Content) error {
	need := &NeedsContent{}
	for _, p := range pairs {
		if !sameCodec(p.Source.Stream.Codec, p.Output.Stream.Codec) {
			return fmt.Errorf("%s: its codec is %s, and in the replacement it reads back as %s", p.name(),
				codecName(p.Source.Stream.Codec), codecName(p.Output.Stream.Codec))
		}
		if p.Source.Packets.Same(p.Output.Packets) {
			continue
		}
		if !p.comparableByContent() {
			return p.differs("")
		}
		if content != nil && !content.same(len(need.Source)) {
			return p.differs(", and what they hold is not the same either")
		}
		need.Source = append(need.Source, p.Source.Stream.Index)
		need.Output = append(need.Output, p.Output.Stream.Index)
	}
	if content == nil && len(need.Source) > 0 {
		return need
	}
	return nil
}

// same reports whether the i-th pair of tracks asked for holds the same, and holds something: two
// tracks nothing could be read of are not proven to be one.
func (c *Content) same(i int) bool {
	return i < len(c.Source) && i < len(c.Output) && c.Source[i] != "" && c.Source[i] == c.Output[i]
}

// sameCodec reports whether out, as ffprobe reads it back, is the codec src is. Two names are one
// codec where a container has a single name for both: an MP4 names every MPEG audio layer alike
// and only the packets say which, and Matroska's plain-text subtitles read as either name. A
// source whose own codec ffprobe has no name for has none to keep.
func sameCodec(src, out string) bool {
	return src == "" || src == out || (family[src] != "" && family[src] == family[out])
}

var family = map[string]string{
	"mp1": "mpeg audio", "mp2": "mpeg audio", "mp3": "mpeg audio",
	"subrip": "plain text", "text": "plain text",
}

func codecName(c string) string {
	if c == "" {
		return "one ffprobe has no name for"
	}
	return c
}

// comparableByContent reports whether a pair whose packets differ can still be proven by what
// they hold. It takes a track that has packets on both sides, and one of the two kinds whose
// packets a muxer is known to rewrite.
//
// Audio is not proven by its samples where its profile is one of the object formats: a decoder
// leaves the Dolby Atmos or DTS:X data of a track out, so equal samples say nothing about it. No
// other subtitle codec than PGS is taken by its payload, whose segments carry their own lengths:
// where a line of text ends is said by the packet alone.
func (p Pair) comparableByContent() bool {
	s, o := p.Source, p.Output
	if s.Packets.Packets == 0 || o.Packets.Packets == 0 {
		return false
	}
	switch s.Stream.Type {
	case probe.TypeAudio:
		return !strings.Contains(s.Stream.Profile, "Atmos") && !strings.Contains(s.Stream.Profile, "DTS:X")
	case probe.TypeSubtitle:
		return s.Stream.Codec == "hdmv_pgs_subtitle" && s.Packets.Bytes == o.Packets.Bytes
	}
	return false
}

// differs is the refusal of a pair whose packets are not the same; more is what else was found.
func (p Pair) differs(more string) error {
	s, o := p.Source.Packets, p.Output.Packets
	if s.Packets == o.Packets {
		return fmt.Errorf("%s: the source and the replacement have %s each, and they are not the same%s",
			p.name(), held(s, " packets"), more)
	}
	return fmt.Errorf("%s: the source has %s, the replacement %s%s", p.name(), held(s, " packets"), held(o, ""), more)
}

// held says how much a track holds, noun after the number.
func held(t probe.Track, noun string) string {
	s := strconv.FormatInt(t.Packets, 10) + noun
	if t.Timed {
		s += fmt.Sprintf(" up to %.1f s", t.End)
	}
	return s
}

// maxTitle bounds the title a refusal carries: it is the file's own text, and the refusal reaches
// the ledger and every surface that shows it.
const maxTitle = 60

// name is the source track as a person finds it in a player: its type and place, and in
// parentheses its language, its channels and its title, each where it has one.
func (p Pair) name() string {
	s := p.Source.Stream
	var about []string
	if s.Language != "" {
		about = append(about, s.Language)
	}
	if s.Type == probe.TypeAudio {
		switch layout := strings.TrimSuffix(s.ChannelLayout, "(side)"); {
		case layout != "":
			about = append(about, layout)
		case s.Channels > 0:
			about = append(about, strconv.Itoa(s.Channels)+" channels")
		}
	}
	if s.Title != "" {
		title := []rune(s.Title)
		about = append(about, strconv.Quote(string(title[:min(len(title), maxTitle)])))
	}
	name := s.Type + " track " + strconv.Itoa(p.Position)
	if len(about) > 0 {
		name += " (" + strings.Join(about, ", ") + ")"
	}
	return name
}
