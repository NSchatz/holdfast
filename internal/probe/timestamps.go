package probe

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Timestamps is the packet listing of a file's first moving-picture video stream (`V:0`: the
// first video stream that is not an attached picture, the one the playability gate lists too, so
// a cover picture stored first is never the stream timed): every packet in file order with its
// timestamps and flags, in ticks of the stream's own time base. It is read by demuxing alone,
// never by decoding, and it is what the file stores: what a decoder shows of it is the timing
// gate's question (timing.Check).
type Timestamps struct {
	// TimeBaseNum and TimeBaseDen are the stream's time base: one tick is
	// TimeBaseNum/TimeBaseDen seconds. Both are positive.
	TimeBaseNum, TimeBaseDen int64
	// Packets are the stream's packets in the order the file stores them.
	Packets []Packet
}

// Packet is one packet of the listing.
type Packet struct {
	// PTS and DTS are its presentation and decode timestamps, where HasPTS and HasDTS say the
	// file carries them (ffprobe prints N/A for one it does not). AVI and ASF store no
	// presentation timestamp, a raw elementary stream stores neither, and a Matroska block
	// timed before zero is read back with none.
	PTS, DTS       int64
	HasPTS, HasDTS bool
	// Key is the keyframe flag, and Discard the flag a demuxer sets on a packet the decoder
	// decodes and never shows (an MP4 edit list starting after the keyframe a cut began at).
	Key, Discard bool
}

// ErrTimestampsUnanswered is what VideoTimestamps wraps when ffprobe produced no listing at
// all: it could not be started, was killed or cancelled, exited non-zero, or its output could
// not be read. It is evidence about the run, not about the file. Every other error
// VideoTimestamps returns is ffprobe's own answer about the file, read and found unusable.
var ErrTimestampsUnanswered = errors.New("ffprobe did not answer")

// VideoTimestamps lists every packet of f's first moving-picture video stream with its
// presentation and decode timestamps and its flags, and the stream's time base, in ONE ffprobe
// that demuxes the file and decodes nothing. The listing is read as it streams, so a film's
// hundreds of thousands of packets are never buffered as text.
//
// It refuses rather than guesses: a listing with no packet, no time base, a line this reader
// does not know or a value that does not read is an error, never a partial answer. A packet
// that carries no timestamp is not an error: N/A is what the file stores, and the gate decides
// what it means.
func (p *Prober) VideoTimestamps(ctx context.Context, f string) (Timestamps, error) {
	ts, _, err := p.list(ctx, f, nil, nil, nil)
	return ts, err
}

// VideoTimestampsShared is VideoTimestamps for a caller with a second reader of the same
// listing, so one ffprobe over the file answers both. listing is handed everything ffprobe
// prints, as it streams and whatever this reader makes of it: a line this reader refuses does
// not end what listing is handed. messages is handed what ffprobe prints as errors.
//
// ran is how the run ended, for the second reader to classify in its own terms: nil only where
// ffprobe exited 0 and its whole listing was read and handed on. Any other value means listing
// was handed part of a listing at most, and says so whatever that part looks like. Neither
// writer may return an error.
//
// ffprobe opens the file by its file: URL, so an error it prints names the file as the
// playability gate's own listing names it (playability.Checker.ReadStream).
func (p *Prober) VideoTimestampsShared(ctx context.Context, f string, listing, messages io.Writer) (ts Timestamps, ran, err error) {
	return p.list(ctx, "file:"+f, nil, listing, messages)
}

// listingWaitDelay bounds how long a killed ffprobe's error pipe may stay open
// (exec.Cmd.WaitDelay), so a child it left behind cannot hold a cancelled listing. The listing's
// own pipe is not covered by it - os/exec closes that one early only while it is copying another -
// so list closes it itself when ctx ends.
const listingWaitDelay = 2 * time.Second

// firstVideoStream is the listing VideoTimestamps reads.
var firstVideoStream = []string{"-select_streams", "V:0", "-show_entries", "packet=pts,dts,flags:stream=time_base"}

// list runs the one packet listing: of the first video stream alone, or of every stream where
// tracks is there to read the others. listing and messages may be nil.
func (p *Prober) list(ctx context.Context, input string, tracks *trackReader, listing, messages io.Writer) (_ Timestamps, ran, err error) {
	unanswered := func(err error) (Timestamps, error, error) {
		return Timestamps{}, err, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
	}
	listed := firstVideoStream
	if tracks != nil {
		listed = everyStream
	}
	args := append(append([]string{"-v", "error"}, listed...), "-of", "compact=p=1:nk=0", "--", input)
	cmd := exec.CommandContext(ctx, p.FFprobe, args...)
	lost := &lostReads{to: messages}
	cmd.Stderr, cmd.WaitDelay = lost, listingWaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return unanswered(err)
	}
	if err := cmd.Start(); err != nil {
		return unanswered(err)
	}
	defer context.AfterFunc(ctx, func() { _ = stdout.Close() })()
	var pipe io.Reader = stdout
	if p.listingPipe != nil {
		pipe = p.listingPipe(stdout)
	}
	if tracks != nil {
		pipe = tracks.over(pipe)
	}
	ts, readErr, parseErr := readListing(pipe, listing)
	waitErr := cmd.Wait()
	if ctx.Err() != nil || waitErr != nil {
		// The second reader's own classification asks ctx itself; waitErr alone is how ffprobe
		// ended, and a cancelled run that still exited 0 is not a complete one.
		if ran = waitErr; ran == nil {
			ran = ctx.Err()
		}
		return Timestamps{}, ran, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, errors.Join(ctx.Err(), waitErr))
	}
	if err := lost.err(); err != nil {
		return unanswered(err)
	}
	return ts, readErr, parseErr
}

// readListing reads the whole of r as VideoTimestamps' listing, handing all of it on to listing
// where there is one. readErr is the first error reading r, nil where r was read to its end.
func readListing(r io.Reader, listing io.Writer) (_ Timestamps, readErr, parseErr error) {
	read := &readErrors{r: r}
	var out io.Reader = read
	if listing != nil {
		out = io.TeeReader(read, listing)
	}
	ts, parseErr := parseTimestamps(out)
	// Drained to its end, so a refusal part-way through never leaves ffprobe blocked on a full
	// pipe, and a second reader is handed all of it.
	_, _ = io.Copy(io.Discard, out)
	return ts, read.first, parseErr
}

// readErrors keeps the first error a read of r returned that is not its end: a listing read
// past one may be missing what that read lost, however r ends afterwards.
type readErrors struct {
	r     io.Reader
	first error
}

func (e *readErrors) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF && e.first == nil {
		e.first = err
	}
	return n, err
}

// parseTimestamps reads VideoTimestamps' listing: one `packet|pts=<n>|dts=<n>|flags=<f>` line
// per packet (either timestamp may be N/A; the flags are K for a keyframe and D for a packet to
// discard, `_` where unset) and one `stream|time_base=<num>/<den>` line. A transport stream also
// lists its programs' streams (`program|stream|...`) and an MP4 or MOV whose video is linked to a
// timecode track its stream group's (`stream_group|stream|...`), which are skipped; a line may
// carry trailing empty subsections, which are ignored.
func parseTimestamps(r io.Reader) (Timestamps, error) {
	var (
		ts     Timestamps
		tbSeen bool
	)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		fields := strings.Split(line, "|")
		switch {
		case line == "" || fields[0] == "program" || fields[0] == "stream_group":
			continue
		case fields[0] == "packet":
			pkt, err := packetFields(fields)
			if err != nil {
				return Timestamps{}, err
			}
			ts.Packets = append(ts.Packets, pkt)
		case fields[0] == "stream":
			if tbSeen {
				return Timestamps{}, fmt.Errorf("the listing names more than one video stream")
			}
			num, den, err := timeBaseField(fields)
			if err != nil {
				return Timestamps{}, err
			}
			ts.TimeBaseNum, ts.TimeBaseDen, tbSeen = num, den, true
		default:
			return Timestamps{}, fmt.Errorf("the listing carries a line this reader does not know: %q", line)
		}
	}
	if err := sc.Err(); err != nil {
		return Timestamps{}, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
	}
	if !tbSeen {
		return Timestamps{}, fmt.Errorf("the listing names no video stream time base")
	}
	if len(ts.Packets) == 0 {
		return Timestamps{}, fmt.Errorf("the video stream carries no packets")
	}
	return ts, nil
}

// packetFields reads one packet line.
func packetFields(fields []string) (Packet, error) {
	var (
		pkt Packet
		err error
	)
	if pkt.PTS, pkt.HasPTS, err = tickField(fields, "pts"); err != nil {
		return Packet{}, err
	}
	if pkt.DTS, pkt.HasDTS, err = tickField(fields, "dts"); err != nil {
		return Packet{}, err
	}
	flags, ok := field(fields, "flags")
	if !ok {
		return Packet{}, fmt.Errorf("a packet line carries no flags: %q", strings.Join(fields, "|"))
	}
	pkt.Key, pkt.Discard = strings.Contains(flags, "K"), strings.Contains(flags, "D")
	return pkt, nil
}

// field is the value of the `<key>=<value>` field of a line, and whether it carries one.
func field(fields []string, key string) (string, bool) {
	for _, f := range fields[1:] {
		if val, found := strings.CutPrefix(f, key+"="); found {
			return val, true
		}
	}
	return "", false
}

// tickField reads the `<key>=<value>` timestamp field of a packet or frame line: ok is false
// for ffprobe's N/A, and a field that is missing or not an integer is an error.
func tickField(fields []string, key string) (v int64, ok bool, err error) {
	val, found := field(fields, key)
	if !found {
		return 0, false, fmt.Errorf("a %s line carries no %s: %q", fields[0], key, strings.Join(fields, "|"))
	}
	if val == "N/A" {
		return 0, false, nil
	}
	n, perr := strconv.ParseInt(val, 10, 64)
	if perr != nil {
		return 0, false, fmt.Errorf("a %s's %s is not a timestamp: %q", fields[0], key, val)
	}
	return n, true, nil
}

// timeBaseField reads the `time_base=<num>/<den>` field of a stream line; both parts must be
// positive integers.
func timeBaseField(fields []string) (num, den int64, err error) {
	val, found := field(fields, "time_base")
	if !found {
		return 0, 0, fmt.Errorf("the stream line carries no time base: %q", strings.Join(fields, "|"))
	}
	n, d, cut := strings.Cut(val, "/")
	num, errN := strconv.ParseInt(n, 10, 64)
	den, errD := strconv.ParseInt(d, 10, 64)
	if !cut || errN != nil || errD != nil || num <= 0 || den <= 0 {
		return 0, 0, fmt.Errorf("the video stream's time base is not a ratio of positive integers: %q", val)
	}
	return num, den, nil
}

// Start is what a decoder shows of the first packets of a file's first moving-picture video
// stream, decoded from the file's start: the frames it outputs from them, in the order it shows
// them, each with the timestamp it gives the frame.
type Start struct {
	// Packets is how many of the stream's packets the decode read, from its first (fewer where
	// the stream has fewer).
	Packets int
	// Frames are the frames the decoder showed of them, in the order it showed them.
	Frames []Frame
}

// Frame is one decoded frame's timestamp, in the stream's time base: the decoder's best-effort
// timestamp, the one ffmpeg times an encoded frame by. HasTS is false where it gives none (a
// leading picture Matroska reads back with no timestamp).
type Frame struct {
	TS    int64
	HasTS bool
}

// VideoStart decodes the first packets of f's first moving-picture video stream, and nothing
// past them, in ONE ffprobe (`-read_intervals %+#<packets>` counts the selected stream's packets
// and flushes the decoder at the end), and lists the frames the decoder shows of them. It is the
// one answer a packet listing cannot give: which of a stream's first packets a decoder starting
// at them actually shows. Errors are classified as VideoTimestamps' are.
func (p *Prober) VideoStart(ctx context.Context, f string, packets int) (Start, error) {
	out, err := exec.CommandContext(ctx, p.FFprobe, "-v", "error", "-select_streams", "V:0",
		"-read_intervals", "%+#"+strconv.Itoa(packets), "-show_entries", "frame=best_effort_timestamp",
		"-of", "compact=p=1:nk=0", "--", f).Output()
	if ctx.Err() != nil || err != nil {
		return Start{}, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, errors.Join(ctx.Err(), err))
	}
	frames, err := parseFrames(strings.NewReader(string(out)))
	if err != nil {
		return Start{}, err
	}
	return Start{Packets: packets, Frames: frames}, nil
}

// parseFrames reads VideoStart's listing: one `frame|best_effort_timestamp=<n>` line per frame
// shown (N/A where the decoder gives none), each possibly with trailing empty subsections.
func parseFrames(r io.Reader) ([]Frame, error) {
	var frames []Frame
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		fields := strings.Split(line, "|")
		switch {
		case line == "":
			continue
		case fields[0] == "frame":
			ts, ok, err := tickField(fields, "best_effort_timestamp")
			if err != nil {
				return nil, err
			}
			frames = append(frames, Frame{TS: ts, HasTS: ok})
		default:
			return nil, fmt.Errorf("the frame listing carries a line this reader does not know: %q", line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
	}
	return frames, nil
}
