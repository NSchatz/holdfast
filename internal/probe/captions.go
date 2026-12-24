package probe

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Captions is what one read of a video stream found of the closed captions inside it. CEA-608 and
// CEA-708 captions are not a stream of their own: the pictures carry them, a few pairs of bytes
// each, in SEI messages (H.264, HEVC), in user data (MPEG-2) or in metadata units (AV1).
type Captions struct {
	// Messages is how many caption messages the stream carries, and Pairs how many byte pairs
	// (the three-byte cc_data_pkt of CEA-708) they hold between them.
	Messages, Pairs int
	// LeadPairs is how many of those pairs are in the first captionLead messages: what a decoder
	// may not hand on, because it cannot show the pictures an open GOP leads in with.
	LeadPairs int
	// Largest is the most pairs one message holds.
	Largest int
}

// captionLead is how many messages at the start of a stream LeadPairs covers. It is the window
// the timing check decodes for the same question, which packets at a stream's start a decoder
// shows (docs/design/swap.md#timing-parity).
const captionLead = 48

// captionUnits names, per codec_name, the bitstream units closed captions travel in, as ffmpeg's
// filter_units takes them: SEI, prefix SEI, user data, metadata OBUs. A codec with no entry has
// none this build can read captions from.
var captionUnits = map[string]string{"h264": "6", "hevc": "39", "mpeg2video": "178", "av1": "5"}

// CanCarryCaptions reports whether closed captions can be read from a video stream in codec.
func CanCarryCaptions(codec string) bool { return captionUnits[codec] != "" }

// Captions counts the closed captions inside f's film: its first video stream that is not an
// attached picture, in codec. It reads the whole file and decodes nothing, so captions that begin
// an hour in are counted as surely as captions on the first picture. ffprobe has no such answer:
// it says closed_captions only for the frames it was made to decode.
//
// An error means the count is not known, never that there are none.
func (p *Prober) Captions(ctx context.Context, f, codec string) (Captions, error) {
	units := captionUnits[codec]
	if units == "" {
		return Captions{}, fmt.Errorf("no closed captions can be read from %q video", codec)
	}
	cmd := exec.CommandContext(ctx, p.FFmpeg, "-hide_banner", "-nostdin", "-v", "error", "-i", f,
		"-map", "0:V:0", "-c", "copy", "-bsf:v", "filter_units=pass_types="+units, "-f", "data", "-")
	var messages bytes.Buffer
	cmd.Stderr, cmd.WaitDelay = &messages, listingWaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Captions{}, err
	}
	if err := cmd.Start(); err != nil {
		return Captions{}, err
	}
	defer context.AfterFunc(ctx, func() { _ = stdout.Close() })()
	c, readErr := countCaptions(stdout, codec)
	if err := errors.Join(ctx.Err(), cmd.Wait(), readErr); err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(messages.String()), "\n")
		return Captions{}, fmt.Errorf("read the closed captions of %q: %w: %s", f, err, line)
	}
	return c, nil
}

// captionWindow is what countCaptions looks at in one go: twice the room any one caption message
// needs.
const captionWindow = 1 << 10

// a53SEI and userData begin a caption message: in a registered SEI message or metadata unit, the
// ATSC's T.35 codes and the identifier of A/53 caption data; in MPEG-2, any user data at all.
var (
	a53SEI   = []byte("\xb5\x00\x31GA94\x03")
	userData = []byte("\x00\x00\x01\xb2")
)

// countCaptions reads the units Captions keeps, to their end.
func countCaptions(r io.Reader, codec string) (Captions, error) {
	begin, pairs := a53SEI, seiCaptionPairs
	switch codec {
	case "av1":
		pairs = a53CaptionPairs
	case "mpeg2video":
		begin, pairs = userData, new(userDataFormat).captionPairs
	}
	// sizeBytes is what an SEI message's size takes ahead of what it begins with.
	const sizeBytes = 2
	var c Captions
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		b, err := br.Peek(captionWindow)
		if err != nil && err != io.EOF {
			return c, err
		}
		at := bytes.Index(b, begin)
		switch {
		case at < 0 && err == io.EOF:
			return c, nil
		case at < 0: // one may begin in the last bytes looked at
			_, _ = br.Discard(len(b) - len(begin) - sizeBytes)
			continue
		case at > sizeBytes && len(b)-at < captionWindow/2 && err == nil: // look at the whole of it
			_, _ = br.Discard(at - sizeBytes)
			continue
		}
		if n := pairs(b[:at], b[at+len(begin):]); n > 0 {
			c.Messages, c.Pairs, c.Largest = c.Messages+1, c.Pairs+n, max(c.Largest, n)
			if c.Messages <= captionLead {
				c.LeadPairs += n
			}
		}
		_, _ = br.Discard(at + len(begin))
	}
}

// a53CaptionPairs is how many pairs the A/53 caption data in rest holds, from its flags on, and 0
// where a decoder reads none: not flagged for processing, or holding none.
func a53CaptionPairs(_, rest []byte) int {
	if len(rest) == 0 || rest[0]&0x40 == 0 {
		return 0
	}
	return int(rest[0] & 0x1f)
}

// seiCaptionPairs is a53CaptionPairs for an SEI message, whose size is the last byte of before: a
// message too short for the pairs it counts is one a decoder throws away.
func seiCaptionPairs(before, rest []byte) int {
	n := a53CaptionPairs(before, rest)
	if len(before) == 0 {
		return 0
	}
	size := int(before[len(before)-1])
	if len(before) > 1 && before[len(before)-2] == 0xff {
		size += 0xff
	}
	if size < 3*n+11 { // the T.35 codes, the identifier, the type, the flags, a reserved byte and the marker
		return 0
	}
	return n
}

// userDataFormat is the caption format an MPEG-2 stream uses. A decoder settles on the first one
// it meets and passes over the others, which repeat the same captions for other receivers.
type userDataFormat string

// captionPairs is how many pairs one unit of user data holds, in the forms ffmpeg's decoder reads:
// A/53 (broadcast), the line 21 blocks of a DVD, SCTE 20 (cable) and Dish Network's, whose one or
// two pairs count as one.
func (f *userDataFormat) captionPairs(_, unit []byte) int {
	if len(unit) < 6 {
		return 0
	}
	format, n := userDataFormat(""), 0
	switch {
	case bytes.HasPrefix(unit, a53SEI[3:]):
		format, n = "a53", a53CaptionPairs(nil, unit[5:])
	case bytes.HasPrefix(unit, []byte("CC\x01\xf8")):
		format = "dvd"
		for b := unit[5:]; len(b) >= 6 && b[0]&0xfe == 0xfe; b = b[6:] {
			n += 2
		}
	case unit[0] == 0x03 && unit[1]&0x7f == 0x01:
		format, n = "scte20", int(unit[2]>>3)
	case unit[0] == 0x05 && unit[1] == 0x02 && len(unit) > 14:
		kind := unit[7]
		if kind == 0x05 {
			kind = unit[14]
		}
		if kind == 0x02 || kind == 0x04 {
			format, n = "dish", 1
		}
	}
	if n == 0 || (*f != "" && *f != format) {
		return 0
	}
	*f = format
	return n
}
