package probe

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os/exec"
	"strconv"
	"strings"
)

// Packets is what ONE listing of every stream of a file says: its first moving-picture video
// stream packet by packet, as VideoTimestamps lists it, and every other stream as a Track.
type Packets struct {
	// Video and VideoErr are what VideoTimestampsShared answers for the same file.
	Video    Timestamps
	VideoErr error
	// Tracks holds every stream that is not the video above and has a packet, by its index in
	// the file. A stream that is not in it has none. TracksErr is why there is no answer; it
	// wraps ErrTimestampsUnanswered where ffprobe did not produce the listing.
	Tracks    map[int]Track
	TracksErr error
	// Ran is how the run ended, as VideoTimestampsShared reports it to a second reader.
	Ran error
}

// Track is what is kept of one stream of a listing, whatever its length: two streams whose
// tracks are Same hold the same packets in the same order.
type Track struct {
	// Packets and Bytes are how many packets the stream has and how many bytes they hold. An
	// empty mov_text sample is no packet: it is how an MP4 spells the gap after a cue, and every
	// muxer adds and merges those as it needs them.
	Packets, Bytes int64
	// Sum is a digest over every packet's size and content hash, in file order.
	Sum [sha256.Size]byte
	// End is the latest time a packet is presented at, in seconds, where Timed says the stream
	// carries one.
	End   float64
	Timed bool
}

// Same reports whether the two streams are the same packets in the same order.
func (t Track) Same(o Track) bool {
	return t.Packets == o.Packets && t.Bytes == o.Bytes && t.Sum == o.Sum
}

// PacketsShared lists every packet of every stream of a file in the ONE ffprobe that
// VideoTimestampsShared runs, so what a copied track holds is known without another read of the
// file. It demuxes and hashes each packet and decodes nothing.
//
// input is the file as ffprobe is given it, and streams are its streams as Streams lists them:
// ffprobe prints them only after the packets, and the first video stream's packets have to be
// told from the others' as they pass. A listing that ends by naming another first video stream
// is of another file, and unanswered.
//
// listing and messages are the second reader's, as in VideoTimestampsShared. It is handed the
// first video stream's lines alone, byte for byte as a listing of that stream alone prints them;
// the lines of other sections, which every reader of that listing skips, are left out.
func (p *Prober) PacketsShared(ctx context.Context, input string, streams []Stream, listing, messages io.Writer) Packets {
	r := newTrackReader(streams)
	var out Packets
	out.Video, out.Ran, out.VideoErr = p.list(ctx, input, r, listing, messages)
	if out.Ran != nil {
		out.TracksErr = fmt.Errorf("%w: %v", ErrTimestampsUnanswered, out.Ran)
		return out
	}
	if err := r.sameVideo(); err != nil {
		// What was handed on as the video's packets is another stream's.
		err = fmt.Errorf("%w: %v", ErrTimestampsUnanswered, err)
		return Packets{VideoErr: err, TracksErr: err, Ran: err}
	}
	out.Tracks, out.TracksErr = r.tracks()
	return out
}

// everyStream is the listing PacketsShared reads: VideoTimestamps' fields and, for each packet,
// the stream it belongs to, its size and a hash of its content. `-o pipe:1` prints the same text
// through a buffer; ffprobe's own standard output is flushed after every packet.
var everyStream = []string{"-show_data_hash", "murmur3", "-show_entries",
	"packet=stream_index,pts,dts,flags,size,data_hash:stream=index,codec_type,time_base:stream_disposition=attached_pic",
	"-o", "pipe:1"}

// maxListingLine is the longest line of a listing a reader takes: bufio.Scanner's own limit,
// which the first video stream's reader keeps.
const maxListingLine = bufio.MaxScanTokenSize

// trackReader stands between an all-stream listing and the readers of the first video stream:
// it folds every other stream's packets into a Track as they pass, and hands on the video
// stream's lines without the fields only it reads. It keeps nothing of a packet.
type trackReader struct {
	in    *bufio.Reader
	video int          // the first video stream's index, -1 where the file has none
	texts map[int]bool // the mov_text streams

	out  []byte // what was handed on and is not read yet
	buf  []byte // out's storage
	long bool   // inside a line longer than maxListingLine
	fail error  // a read of in that failed, reported once out is read

	folds []*trackFold // by stream index
	err   error        // the first line that did not read
	named int          // the first video stream the listing itself names, -1 for none yet
}

// trackFold is one stream's Track as it is read.
type trackFold struct {
	text           bool // a mov_text stream, whose empty samples are not packets
	packets, bytes int64
	sum            hash.Hash
	last           int64 // the latest timestamp, in ticks
	timed          bool
	num, den       int64
}

func newTrackReader(streams []Stream) *trackReader {
	r := &trackReader{video: -1, named: -1, texts: map[int]bool{}}
	for _, s := range streams {
		if r.video < 0 && s.Type == TypeVideo && !s.AttachedPicture {
			r.video = s.Index
		}
		if s.Codec == movText {
			r.texts[s.Index] = true
		}
	}
	return r
}

// movText is the codec of an MP4's or a MOV's timed text.
const movText = "mov_text"

// over reads in through r.
func (r *trackReader) over(in io.Reader) io.Reader {
	r.in = bufio.NewReaderSize(in, maxListingLine)
	return r
}

// Read hands on the first video stream's lines.
func (r *trackReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.fail != nil {
			err := r.fail
			r.fail = nil
			return 0, err
		}
		r.out = r.buf[:0]
		line, err := r.in.ReadSlice('\n')
		switch {
		case r.long || errors.Is(err, bufio.ErrBufferFull):
			// No reader takes a line this long. It is handed on as it is, so the video's own
			// reader refuses it in its own words.
			r.refuse(fmt.Errorf("the listing carries a line longer than %d bytes", maxListingLine))
			r.out = append(r.out, line...)
			r.long = errors.Is(err, bufio.ErrBufferFull)
		case len(line) > 0:
			r.line(line)
		}
		r.buf = r.out
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			r.fail = err
		}
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// refuse keeps the first reason the listing's tracks cannot be read.
func (r *trackReader) refuse(err error) {
	if r.err == nil {
		r.err = err
	}
}

var (
	packetLine      = []byte("packet|")
	streamLine      = []byte("stream|")
	programLine     = []byte("program|")
	streamGroupLine = []byte("stream_group|")
	notAvailable    = []byte("N/A")
	bar             = []byte("|")
	lineEnd         = []byte("\n")
)

// line reads one line, its line end included where it has one.
func (r *trackReader) line(line []byte) {
	text := bytes.TrimSpace(line)
	switch {
	case len(text) == 0, bytes.HasPrefix(text, programLine), bytes.HasPrefix(text, streamGroupLine):
	case bytes.HasPrefix(text, packetLine):
		r.packet(line, text)
	case bytes.HasPrefix(text, streamLine):
		r.stream(line, text)
	default:
		r.refuse(fmt.Errorf("the listing carries a line this reader does not know: %q", text))
		r.out = append(r.out, line...)
	}
}

// eachField calls f with every field of a line after its section name.
func eachField(text []byte, f func(key, value []byte)) {
	_, rest, _ := bytes.Cut(text, bar)
	for more := true; more; {
		var field []byte
		field, rest, more = bytes.Cut(rest, bar)
		if i := bytes.IndexByte(field, '='); i > 0 {
			f(field[:i], field[i+1:])
		}
	}
}

// packet folds one packet line, or hands it on where it is the first video stream's.
func (r *trackReader) packet(line, text []byte) {
	var index, size, pts, dts, sum []byte
	eachField(text, func(key, value []byte) {
		switch string(key) {
		case "stream_index":
			index = value
		case "size":
			size = value
		case "pts":
			pts = value
		case "dts":
			dts = value
		case "data_hash":
			sum = value
		}
	})
	i, ok := parseTicks(index)
	if !ok || i < 0 || i >= maxStreams {
		r.refuse(fmt.Errorf("a packet line names no stream: %q", text))
		r.out = append(r.out, line...)
		return
	}
	if int(i) == r.video {
		r.handOn(line, "stream_index=", "size=", "data_hash=")
		return
	}
	n, ok := parseTicks(size)
	if !ok || n < 0 || len(sum) == 0 {
		r.refuse(fmt.Errorf("a packet line carries no size or no content hash: %q", text))
		return
	}
	f := r.fold(int(i))
	if f.text && (n == 0 || (n == 2 && string(sum) == emptyText)) {
		return
	}
	at := pts
	if len(at) == 0 || bytes.Equal(at, notAvailable) {
		at = dts
	}
	if tick, ok := parseTicks(at); ok && (!f.timed || tick > f.last) {
		f.last, f.timed = tick, true
	}
	f.packets++
	f.bytes += n
	// Both fields as they were printed, each ended by what no field holds.
	for _, b := range [...][]byte{size, bar, sum, bar} {
		_, _ = f.sum.Write(b) // a hash.Hash never fails
	}
}

// emptyText is the hash ffprobe prints for a mov_text sample that is a text of no characters:
// its length, two zero bytes, and nothing after it.
const emptyText = "murmur3:f598ff88f856873f23056c040318880b"

// maxStreams bounds a stream index read from a listing: libavformat opens no file with more.
const maxStreams = 1 << 16

// stream reads one stream line, and hands it on where it is the first video stream's.
func (r *trackReader) stream(line, text []byte) {
	var index, kind, base, picture []byte
	eachField(text, func(key, value []byte) {
		switch string(key) {
		case "index":
			index = value
		case "codec_type":
			kind = value
		case "time_base":
			base = value
		case "disposition:attached_pic":
			picture = value
		}
	})
	i, ok := parseTicks(index)
	if !ok || i < 0 || i >= maxStreams {
		r.refuse(fmt.Errorf("a stream line names no stream: %q", text))
		r.out = append(r.out, line...)
		return
	}
	if r.named < 0 && string(kind) == TypeVideo && string(picture) == "0" {
		r.named = int(i)
	}
	if int(i) == r.video {
		r.handOn(line, "index=", "codec_type=", "disposition:attached_pic=")
		return
	}
	num, den, _ := bytes.Cut(base, []byte("/"))
	f := r.fold(int(i))
	f.num, _ = parseTicks(num)
	f.den, _ = parseTicks(den)
}

// handOn hands line on without the fields that begin as the prefixes given, as a listing that
// never asked for them prints it.
func (r *trackReader) handOn(line []byte, without ...string) {
	body := bytes.TrimSuffix(line, lineEnd)
	start := len(r.out)
	for rest, more := body, true; more; {
		var field []byte
		field, rest, more = bytes.Cut(rest, bar)
		if beginsAs(field, without) {
			continue
		}
		if len(r.out) > start {
			r.out = append(r.out, '|')
		}
		r.out = append(r.out, field...)
	}
	r.out = append(r.out, line[len(body):]...)
}

func beginsAs(field []byte, prefixes []string) bool {
	for _, p := range prefixes {
		if len(field) >= len(p) && string(field[:len(p)]) == p {
			return true
		}
	}
	return false
}

// fold is stream i's.
func (r *trackReader) fold(i int) *trackFold {
	for len(r.folds) <= i {
		r.folds = append(r.folds, nil)
	}
	if r.folds[i] == nil {
		r.folds[i] = &trackFold{text: r.texts[i], sum: sha256.New()}
	}
	return r.folds[i]
}

// sameVideo is nil where the listing, read to its end, names as its first video stream the one
// whose packets were handed on.
func (r *trackReader) sameVideo() error {
	if r.err == nil && r.named != r.video {
		return fmt.Errorf("the listing's first video stream is stream %d, and the file's was stream %d", r.named, r.video)
	}
	return nil
}

// tracks is what the listing held, once all of it was read.
func (r *trackReader) tracks() (map[int]Track, error) {
	if r.err != nil {
		return nil, r.err
	}
	out := map[int]Track{}
	for i, f := range r.folds {
		if f == nil || f.packets == 0 {
			continue
		}
		t := Track{Packets: f.packets, Bytes: f.bytes}
		f.sum.Sum(t.Sum[:0])
		if f.timed && f.num > 0 && f.den > 0 {
			t.End, t.Timed = float64(f.last)*float64(f.num)/float64(f.den), true
		}
		out[i] = t
	}
	return out, nil
}

// parseTicks reads a decimal integer of at most 18 digits without making garbage of it.
func parseTicks(b []byte) (int64, bool) {
	digits := bytes.TrimPrefix(b, []byte("-"))
	if len(digits) == 0 || len(digits) > 18 {
		return 0, false
	}
	var n int64
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if len(digits) < len(b) {
		n = -n
	}
	return n, true
}

// ContentHashes hashes what each of the streams of f at the indexes given holds, whatever packets
// it is cut into, in ONE ffmpeg run over the file: an audio stream's decoded samples, and any
// other stream's payload as one run of bytes. The hashes are in the order of the indexes, and ""
// is a stream that holds nothing.
//
// It answers the one question a packet listing cannot: whether two streams whose packets differ
// say the same thing, because a muxer took a header off every packet (ADTS) or cut the same
// bytes at other places (PGS). Samples are taken as 64-bit floats, which hold every format a
// decoder gives exactly, and by one thread. They are everything the packets decode to, whatever
// part of them the container says to skip, since that is written down differently per container.
//
// The decode is lenient, as a player's is: an error the decoder conceals is no failure of the
// run, because a damaged source has the same error in both files and a stream that starts in the
// middle of a frame has it in one. Where the damage is not the same, the samples are not either.
func (p *Prober) ContentHashes(ctx context.Context, f string, indexes []int) ([]string, error) {
	args := []string{"-hide_banner", "-nostdin", "-v", "error", "-threads", "1", "-flags2", "+skip_manual", "-i", f}
	for _, i := range indexes {
		args = append(args, "-map", "0:"+strconv.Itoa(i))
	}
	args = append(args, "-c", "copy", "-copyinkf", "-c:a", "pcm_f64le", "-f", "streamhash", "-hash", "murmur3", "-")
	out, err := exec.CommandContext(ctx, p.FFmpeg, args...).Output()
	if ctx.Err() != nil || err != nil {
		return nil, fmt.Errorf("ffmpeg did not read the streams whole: %w", errors.Join(ctx.Err(), err))
	}
	hashes, ok := streamHashes(string(out))
	if !ok || len(hashes) != len(indexes) {
		return nil, fmt.Errorf("ffmpeg hashed %d streams of the %d asked for", len(hashes), len(indexes))
	}
	for i, h := range hashes {
		if h == hashOfNothing {
			hashes[i] = ""
		}
	}
	return hashes, nil
}

// hashOfNothing is the murmur3 the streamhash muxer prints for a stream that wrote no byte.
const hashOfNothing = "f172e5acc891f8bf6981a829b5a83a3d"

// lostReads watches what ffprobe prints as errors for a demuxer's word that it could not read the
// file, and hands all of it on to to, where there is one. ffprobe ends a listing at such a read
// and still exits 0, so nothing else tells a listing a failing disk cut short from a whole one.
//
// Only the Matroska demuxer says it, as "Read error". No other message is taken for it: a healthy
// file has a parser complain, and a file that was cut short is read to where it ends, which that
// demuxer calls "File ended prematurely" (and may add its "Read error" to) and the MP4 demuxer
// "partial file", for a failed read as well.
type lostReads struct {
	to          io.Writer
	line        []byte // the line begun, as far as maxErrorLine
	bare, ended bool
	at          bool
}

const maxErrorLine = 512

func (l *lostReads) Write(p []byte) (int, error) {
	for rest, more := p, true; more; {
		var part []byte
		part, rest, more = bytes.Cut(rest, lineEnd)
		l.line = append(l.line, part[:min(len(part), maxErrorLine-len(l.line))]...)
		if more {
			l.read()
		}
	}
	if l.to != nil {
		return l.to.Write(p)
	}
	return len(p), nil
}

// read reads the line begun, and begins another.
func (l *lostReads) read() {
	line := string(bytes.TrimSpace(l.line))
	l.line = l.line[:0]
	l.at = l.at || strings.Contains(line, "Read error at pos.")
	l.bare = l.bare || strings.HasSuffix(line, "] Read error")
	l.ended = l.ended || strings.Contains(line, "File ended prematurely")
}

// err is the lost read, nil where none was reported. It is asked once the process has ended.
func (l *lostReads) err() error {
	l.read()
	if l.at || (l.bare && !l.ended) {
		return errors.New("a read of the file failed, and the listing stops there")
	}
	return nil
}
