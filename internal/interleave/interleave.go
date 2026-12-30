// Package interleave measures how far out of step a file stores its streams: the gate that
// keeps an output whose sound, picture or subtitles for one moment lie far apart in the file
// from replacing a source (docs/design/swap.md#interleave).
package interleave

import (
	"fmt"
	"slices"
)

// Limit is the most seconds a packet may be stored behind a later one. A muxer that waits for
// every stream stores them well under a second apart; a player reads the file in order and
// stalls, or jumps, once what it needs next is further away than it buffers. The margin
// between the two is for a source whose frames are seconds long, not for a muxer that drifts.
const Limit = 5.0

// Packet is one packet of a video, audio or subtitle stream: its time in seconds (the decode
// time, or the presentation time where the file stores no other) and its byte position.
type Packet struct {
	Stream int
	Time   float64
	Pos    int64
	HasPos bool
}

// Lag is the worst packet of a file: At is its time and Stream its stream, After the latest
// time stored ahead of it, on stream Ahead.
type Lag struct {
	Stream, Ahead int
	At, After     float64
}

// Seconds is how far behind the packet is stored.
func (l Lag) Seconds() float64 { return l.After - l.At }

// Worst is the packet stored furthest behind a later one, in the order the FILE stores them.
// A demuxer may hand packets over in another order (ffmpeg's MP4 reader puts badly interleaved
// ones right again), so they are ordered by position wherever every packet has one. A stream
// that ends early or pauses is no lag: only a packet stored after a later one is.
func Worst(packets []Packet) Lag {
	inFile := packets
	if !slices.ContainsFunc(packets, func(p Packet) bool { return !p.HasPos }) {
		inFile = slices.Clone(packets)
		slices.SortStableFunc(inFile, func(a, b Packet) int {
			switch {
			case a.Pos < b.Pos:
				return -1
			case a.Pos > b.Pos:
				return 1
			}
			return 0
		})
	}
	var worst Lag
	for i, latest := 0, 0; i < len(inFile); i++ {
		p, l := inFile[i], inFile[latest]
		if p.Time >= l.Time {
			latest = i
			continue
		}
		if l.Time-p.Time > worst.Seconds() {
			worst = Lag{Stream: p.Stream, Ahead: l.Stream, At: p.Time, After: l.Time}
		}
	}
	return worst
}

// Check is the gate: nil where nothing is stored more than Limit behind.
func Check(packets []Packet) error {
	w := Worst(packets)
	if w.Seconds() <= Limit {
		return nil
	}
	return fmt.Errorf("interleave check failed: stream %d at %.3fs is stored after stream %d at %.3fs, %.3fs out of step "+
		"(limit %gs): a player reading the file in order stalls or jumps there", w.Stream, w.At, w.Ahead, w.After, w.Seconds(), Limit)
}
