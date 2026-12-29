// Package probe wraps ffprobe/ffmpeg inspection of media files. Every function
// mirrors a helper in the original bash transcoder (media/transcoder/transcode.sh)
// and preserves its exact fail-safe semantics - most importantly, an UNKNOWN value
// (bitrate, duration) is never coerced to zero, because a wrong zero would make a
// perfectly good encode fail a safety gate.
package probe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Prober runs ffprobe/ffmpeg against files. FFprobe/FFmpeg are the binary names or
// paths (default "ffprobe"/"ffmpeg"). A single probe is bounded by the caller's ctx.
type Prober struct {
	FFprobe string
	FFmpeg  string

	// listingPipe, when non-nil, stands between a packet listing's ffprobe and its readers. A
	// test uses it to lose a read that a real pipe cannot be made to lose; it is nil everywhere
	// else.
	listingPipe func(io.Reader) io.Reader
}

// New returns a Prober using the given binaries, defaulting to PATH lookups.
func New(ffmpeg, ffprobe string) *Prober {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	return &Prober{FFprobe: ffprobe, FFmpeg: ffmpeg}
}

// firstLineAnswered runs the command and returns BOTH the trimmed first line of stdout
// (stderr discarded) and whether the command ANSWERED the question at all.
//
// firstLine cannot tell those apart - every failure is "" - and for most callers that
// is right: an unknown bitrate and an unreadable file both mean "do not act on this".
// For a caller deciding whether a FILE MAY BE DELETED the difference is the whole
// question. "I read this path and it is not what you asked about" is evidence about the
// file; "I could not run" is evidence about this host, and a hold that treated the
// second as the first would delete a good file whenever the tool was missing.
//
// answered is true only when the process reached a verdict of its own: it exited 0 (the
// value returned is its answer, and "" is a legitimate answer meaning "no such field"),
// or it exited NON-ZERO having read the path, which is how ffprobe says a file is not
// media it can decode. It is false when the binary could not be started at all, when
// the process was killed by a signal rather than exiting, and when the caller's context
// was cancelled - cancellation kills the subprocess mid-question and would otherwise be
// indistinguishable from a refusal.
func firstLineAnswered(ctx context.Context, name string, args ...string) (string, bool) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if ctx.Err() != nil {
		return "", false
	}
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || !ee.ProcessState.Exited() {
			return "", false
		}
		return "", true
	}
	s := string(out)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s), true
}

// firstLine runs the command and returns the trimmed first line of stdout (stderr
// discarded). A non-zero exit yields "" - callers treat empty as "unknown".
func firstLine(ctx context.Context, name string, args ...string) string {
	s, _ := firstLineAnswered(ctx, name, args...)
	return s
}

var intRe = regexp.MustCompile(`^[0-9]+$`)
var floatRe = regexp.MustCompile(`^[0-9]+([.][0-9]+)?$`)

// VideoCodec returns the codec_name of the first video stream, or "" if there is
// no readable video stream. It cannot distinguish that from "ffprobe never ran"; a
// caller for whom the difference decides whether a file may be DELETED must ask
// VideoCodecAnswered instead.
func (p *Prober) VideoCodec(ctx context.Context, f string) string {
	codec, _ := p.VideoCodecAnswered(ctx, f)
	return codec
}

// VideoCodecAnswered returns the codec_name of the first video stream AND reports
// whether ffprobe answered the question at all (see firstLineAnswered). codec is "" in
// two very different situations that VideoCodec conflates: answered=true means ffprobe
// read the path and found no video stream it recognises, while answered=false means
// ffprobe never got to look - a missing or unexecutable binary, or a cancelled context.
func (p *Prober) VideoCodecAnswered(ctx context.Context, f string) (codec string, answered bool) {
	return firstLineAnswered(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", "--", f)
}

// Usable reports whether the configured ffprobe answers anything at all, by asking it
// for its own version - a question every build answers and that no file can influence.
//
// It exists so a caller may confirm that a NEGATIVE answer about a file came from a
// working ffprobe before acting on it irreversibly. A binary that is missing or
// unexecutable is already caught by VideoCodecAnswered, but one that RUNS and exits
// non-zero for everything (a half-installed build, a missing shared library) looks
// exactly like ffprobe reading a file and refusing it - and only one of those is
// evidence about the file.
func (p *Prober) Usable(ctx context.Context) bool {
	v, answered := firstLineAnswered(ctx, p.FFprobe, "-version")
	return answered && v != ""
}

// BitrateKbps returns the source video bitrate in kbps, preferring the video
// stream's bit_rate and falling back to the container bit_rate. It returns 0 when
// neither is known - an UNKNOWN bitrate must NOT trigger the low-bitrate skip, so
// callers only skip on a known-and-low value (br > 0 && br < min).
func (p *Prober) BitrateKbps(ctx context.Context, f string) int {
	br := firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=bit_rate", "-of", "default=nw=1:nk=1", "--", f)
	// resolveBitrate applies the container fallback + kbps conversion, shared with the
	// VideoProps snapshot (TRANSCODE-PERF) so the two can never disagree.
	return p.resolveBitrate(ctx, f, br)
}

// DurationSec returns the container duration (falling back to the video stream's)
// in seconds. ok is false when neither is a real number - ffprobe reports the
// literal "N/A" for some containers (e.g. MPEG-TS), and that must never be coerced
// to 0 (which would fail duration parity on a good encode); callers use the
// packet-count fallback when ok is false.
func (p *Prober) DurationSec(ctx context.Context, f string) (sec float64, ok bool) {
	d := firstLine(ctx, p.FFprobe, "-v", "error",
		"-show_entries", "format=duration", "-of", "default=nw=1:nk=1", "--", f)
	if !floatRe.MatchString(d) {
		d = firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=duration", "-of", "default=nw=1:nk=1", "--", f)
	}
	if !floatRe.MatchString(d) {
		return 0, false
	}
	v, err := strconv.ParseFloat(d, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// PacketCount returns the number of video packets (~= frames), or ok=false if it
// cannot be counted. Transcoding preserves frame count, so a truncated encode has
// far fewer packets - this is the length check when no duration is available. It
// decodes the whole file, so it is only called on that path.
func (p *Prober) PacketCount(ctx context.Context, f string) (n int, ok bool) {
	s := firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-count_packets", "-show_entries", "stream=nb_read_packets",
		"-of", "default=nw=1:nk=1", "--", f)
	if !intRe.MatchString(s) {
		return 0, false
	}
	v, _ := strconv.Atoi(s)
	return v, true
}

// DecodeOK fully decodes EVERY video stream the file carries to null and reports
// whether they all decode cleanly to the end. `-xerror` exits on the first ERROR;
// `-err_detect +explode` promotes concealable decode errors (a corrupt frame the HEVC
// decoder would otherwise silently conceal) to fatal - without it ffmpeg conceals
// interior corruption and exits 0. It is not a complete corruption detector
// (random-noise corruption can still decode "clean"); the parity + size + VMAF (later)
// gates are the complementary layers.
//
// `-map 0:v` is every video stream, not `0:v:0`. An output can carry more than one -
// a second angle, an attached cover picture - and a check that decoded only the first
// would report a clean file while a later stream was unreadable, which is precisely the
// silent loss this gate stands in front of. A file with no video stream at all fails the
// map and is reported as not decoding, exactly as the single-stream form did.
func (p *Prober) DecodeOK(ctx context.Context, f string) bool {
	cmd := exec.CommandContext(ctx, p.FFmpeg, "-hide_banner", "-nostdin", "-v", "error",
		"-xerror", "-err_detect", "+explode", "-i", f, "-map", "0:v", "-f", "null", "-")
	return cmd.Run() == nil
}

// VideoStream is one of a file's video streams as the source-shape guard needs to see
// it: where it sits in the container, and whether it is an ATTACHED PICTURE (cover art
// carried as a one-frame video stream) rather than a moving picture.
type VideoStream struct {
	// Index is the stream's absolute index in the container.
	Index int
	// AttachedPicture is the stream's attached_pic disposition.
	AttachedPicture bool
}

// VideoStreamEntries is the single -show_entries argument VideoStreams issues, spelled once and
// exported for StreamEntries' reason: a test that breaks this probe names it.
const VideoStreamEntries = "program=nb_streams:stream_group=type:" +
	"stream=index,codec_type,codec_tag_string,nb_frames,avg_frame_rate:stream_disposition=attached_pic:stream_tags=timecode,reel_name"

// shapeStream is one stream as VideoStreams' probe answers it. Under a programme or a stream
// group ffprobe prints it without its disposition.
type shapeStream struct {
	Index       *int   `json:"index"`
	CodecType   string `json:"codec_type"`
	CodecTag    string `json:"codec_tag_string"`
	NbFrames    string `json:"nb_frames"`
	FrameRate   string `json:"avg_frame_rate"`
	Disposition struct {
		AttachedPic *int `json:"attached_pic"`
	} `json:"disposition"`
	Tags map[string]string `json:"tags"`
}

// videoShape is VideoStreams' whole answer.
type videoShape struct {
	Programs []struct {
		Streams []shapeStream `json:"streams"`
	} `json:"programs"`
	StreamGroups []struct {
		Type    string        `json:"type"`
		Streams []shapeStream `json:"streams"`
	} `json:"stream_groups"`
	Streams []shapeStream `json:"streams"`
}

// VideoStreams returns the file's video streams in container order AND reports whether
// ffprobe ESTABLISHED that answer at all.
//
// The two results are separate for the same reason VideoCodecAnswered splits its own:
// a caller deciding whether a file may be re-encoded and then DELETED has to tell "this
// file carries one video stream" from "I could not find out what this file carries", and
// a slice that is empty or short in both cases collapses them. established is false
// whenever ffprobe could not be run, was cancelled, exited non-zero, or answered something
// this parser cannot read - every one of which leaves the shape of the file unknown, and
// an unknown shape must fail safe rather than default to the common one.
//
// The streams are those of ffprobe's own list, which names each stream of the file once. A
// transport stream's programmes and an MP4 or MOV's stream groups name the same streams a
// second time, so a video stream listed there is a shape of its own. The one that is
// established is a video linked to its timecode track (timecodeGroups). A video stream in a
// programme is not: what else such a file holds, and what a replacement would lose of it, no
// gate looks at.
//
// The position in the returned slice is the VIDEO-RELATIVE index (the N of `v:N`), which
// is what an ffmpeg per-stream option is addressed by; Index is the absolute container
// index, which is what an operator reading a probe sees.
func (p *Prober) VideoStreams(ctx context.Context, f string) (streams []VideoStream, established bool) {
	out, err := exec.CommandContext(ctx, p.FFprobe, "-v", "error",
		"-show_entries", VideoStreamEntries, "-of", "json", "--", f).Output()
	if err != nil || ctx.Err() != nil {
		return nil, false
	}
	return parseVideoShape(out)
}

// parseVideoShape reads VideoStreams' answer.
func parseVideoShape(out []byte) (streams []VideoStream, established bool) {
	var shape videoShape
	if json.Unmarshal(out, &shape) != nil {
		return nil, false
	}
	return shape.videoStreams()
}

// videoStreams reads the shape, and is VideoStreams' contract.
func (v *videoShape) videoStreams() (streams []VideoStream, established bool) {
	seen := map[int]bool{}
	for _, s := range v.Streams {
		if s.Index == nil || *s.Index < 0 || seen[*s.Index] {
			return nil, false
		}
		seen[*s.Index] = true
		if s.CodecType != TypeVideo {
			continue
		}
		pic := s.Disposition.AttachedPic
		if pic == nil || (*pic != 0 && *pic != 1) {
			return nil, false
		}
		streams = append(streams, VideoStream{Index: *s.Index, AttachedPicture: *pic == 1})
	}
	for _, p := range v.Programs {
		if holdsVideo(p.Streams) {
			return nil, false
		}
	}
	if !v.timecodeGroups(streams) {
		return nil, false
	}
	return streams, true
}

func holdsVideo(streams []shapeStream) bool {
	return slices.ContainsFunc(streams, func(s shapeStream) bool { return s.CodecType == TypeVideo })
}

// timecodeGroups reports whether every stream group that holds video is only an MP4 or MOV's
// link between its one moving picture and that picture's timecode track, and the file loses
// nothing by it. A data stream is never carried, so the timecode has to be one ffmpeg writes
// again from the video's own `timecode` tag and frame rate: a single timecode, equal to that
// tag, counting as many frames a second as the video has, under no reel name. Any other data stream in such a file (a camera's telemetry) would be lost, and a
// group of any other kind (an enhancement layer's) is not a shape this pipeline knows.
func (v *videoShape) timecodeGroups(streams []VideoStream) bool {
	grouped := false
	for _, g := range v.StreamGroups {
		if !holdsVideo(g.Streams) {
			continue
		}
		if g.Type != "Track Reference" || !slices.ContainsFunc(g.Streams, isTimecodeTrack) {
			return false
		}
		grouped = true
	}
	if !grouped {
		return true
	}
	if len(streams) == 0 || streams[0].AttachedPicture {
		return false
	}
	timecode, count := "", 0
	for _, s := range v.Streams {
		if *s.Index == streams[0].Index {
			timecode, count = s.Tags["timecode"], frameCount(s.FrameRate)
		}
	}
	if timecode == "" || count == 0 {
		return false
	}
	for _, s := range v.Streams {
		if s.CodecType != TypeData {
			continue
		}
		if !isTimecodeTrack(s) || s.NbFrames != "1" || frameCount(s.FrameRate) != count ||
			s.Tags["timecode"] != timecode || s.Tags["reel_name"] != "" {
			return false
		}
	}
	return true
}

// frameCount is how many frames a timecode counts in a second at an ffprobe rate, 0 where the
// rate says none. It is a whole number: 30 at 30000/1001, and 24 at the 16000/667 ffprobe
// states for a 24 fps track whose frame is not a whole number of ticks.
func frameCount(rate string) int {
	num, den, _ := strings.Cut(rate, "/")
	n, errN := strconv.ParseFloat(num, 64)
	d, errD := strconv.ParseFloat(den, 64)
	if errN != nil || errD != nil || !(n > 0) || !(d > 0) {
		return 0
	}
	return int(math.Round(n / d))
}

func isTimecodeTrack(s shapeStream) bool {
	return s.CodecType == TypeData && s.CodecTag == timecodeTag
}

// timecodeTag is the codec tag of an MP4 or MOV timecode track.
const timecodeTag = "tmcd"

// StreamCount counts streams of the given ffprobe type specifier: "v"=video,
// "a"=audio, "s"=subtitle, "t"=attachment ("d"=data is intentionally excluded - the
// encode drops data streams). Returns 0 (never negative) when there are none or the file
// is unreadable, so a caller's numeric compare is always well-formed.
//
// "v" is in that list because the parity gate passes it on every encode: the track this
// tool exists to re-encode is counted like the ones it carries. An output short a video
// stream is rejected exactly as one short an audio stream is.
func (p *Prober) StreamCount(ctx context.Context, f, typ string) int {
	out, err := exec.CommandContext(ctx, p.FFprobe, "-v", "error",
		"-select_streams", typ, "-show_entries", "stream=index",
		"-of", "csv=p=0", "--", f).Output()
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// FileSize returns the byte size of f, or 0 if it cannot be stat'd.
func FileSize(f string) int64 {
	fi, err := os.Stat(f)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// Fingerprint returns a cheap "size:mtime" content key. A re-downloaded/edited file
// changes size or mtime, so its key changes and it is reconsidered. Returns
// "0:0" if the file cannot be stat'd.
//
// The stat FOLLOWS a symbolic link, which is load-bearing rather than incidental: a
// symlinked source is keyed on the attributes of the file it points at, and every terminal
// row already stored for one is keyed that way. Reading such a path with Lstat instead
// would key it on the link (its target's path length, and the link's own timestamp), no
// stored row would match any more, and every file that was already done would be offered
// back to a pipeline that deletes sources.
func Fingerprint(f string) string {
	fi, err := os.Stat(f)
	if err != nil {
		return "0:0"
	}
	return AttributesOf(fi).String()
}

// AttributesOf derives the attribute record from a stat ALREADY TAKEN.
//
// It is THE derivation: Fingerprint and StatAttributes both read through it, and so does a
// caller that already holds the FileInfo and must not pay for a second stat to get the
// same two numbers. One derivation is the point - the text it renders is the key a
// terminal row is held out of the pipeline by, so a second spelling of it beside this one
// is a row that silently stops matching.
//
// It takes what the CALLER's stat returned and asks the filesystem nothing, so whether the
// link was followed was decided by that caller, where it is visible.
func AttributesOf(fi os.FileInfo) Attributes {
	return Attributes{SizeBytes: fi.Size(), MTimeUnix: fi.ModTime().Unix()}
}

// Attributes is a file's RENAME-INVARIANT attribute record: the byte count and the
// modification time in whole Unix seconds, and deliberately nothing else.
//
// Rename-invariance is the whole point and it constrains the field list rather than
// decorating it. These attributes describe the CONTENT AT A PATH, so that a record
// taken of a file at one path still matches when the file is observed at another - which
// is exactly what a re-stat after a failed rename has to do to tell "the replacement is
// now at the source path" from "the source is still there". Anything a rename changes is
// therefore excluded by construction: the name and the path, the inode and link
// identity, and ctime (which rename updates). mtime is not touched by rename, and neither
// is the size.
//
// The two fields are also, precisely, what the source-mutation guard compares - so the
// guard's granularity record (its attributes and its time resolution) describes this
// type and cannot drift from it.
type Attributes struct {
	SizeBytes int64
	// MTimeUnix is WHOLE Unix seconds. The truncation is not laziness, it is the
	// platform's own resolution here, and it is the local residual window: a rewrite
	// that keeps the byte count and lands inside the same mtime second is invisible.
	MTimeUnix int64
}

// MTimeResolution is the resolution of the timestamp Attributes actually compares, as
// a MEASURED duration. It is recorded per job beside the guard's compared attributes
// (it is a fact about this build, not a label), and it is the local residual window:
// a same-size rewrite inside one of these is undetectable.
const MTimeResolution = "1s"

// AttributeNames names the attributes Attributes compares, in a stable order, for the
// guard's per-job granularity record. It is a closed vocabulary: a reader keys off it.
const AttributeNames = "size,mtime"

// String is the "size:mtime" spelling Fingerprint has always used, so an attribute
// record and a job key are the same text and a reader never has to know two formats.
func (a Attributes) String() string {
	return strconv.FormatInt(a.SizeBytes, 10) + ":" + strconv.FormatInt(a.MTimeUnix, 10)
}

// StatAttributes reads f's rename-invariant attribute record. Unlike Fingerprint it
// returns the ERROR rather than a "0:0" sentinel, because after a failed swap the
// difference between "the file is not there" and "the file is there and is zero bytes
// at the epoch" decides whether an outcome is reportable at all - a sentinel there
// would be a fabricated observation.
func StatAttributes(f string) (Attributes, error) {
	fi, err := os.Stat(f)
	if err != nil {
		return Attributes{}, err
	}
	return AttributesOf(fi), nil
}

// IsSymlink reports whether f is itself a symbolic link (Lstat, so it does NOT
// follow the link). The engine's other stat-based guards (Fingerprint, NLink) use
// os.Stat, which resolves a symlink to its target - so a symlinked source file has
// nlink == 1 and slips the hardlink guard. Replacing such a file via rename would
// swap the LINK for a regular file, silently orphaning the real target it pointed
// at and changing what the library entry means. A stat error is reported as "not a
// symlink" so an unreadable entry falls through to the normal path (where the next
// probe fails safe) rather than being force-skipped here on an ambiguous stat.
func IsSymlink(f string) bool {
	fi, err := os.Lstat(f)
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeSymlink != 0
}

// NLink returns the hard-link count of f, or 1 if it cannot be determined (so a
// stat failure never trips the hardlink guard). A count > 1 means the file is an
// active seed / dup: replacing it via rename would break the link and reclaim
// nothing, so the engine skips it.
func NLink(f string) uint64 {
	fi, err := os.Stat(f)
	if err != nil {
		return 1
	}
	return NLinkOf(fi)
}

// NLinkOf reads the hard-link count out of a stat ALREADY TAKEN, for a caller holding one
// that must not pay for a second. It is where the fail-safe default lives for both forms:
// a stat record this build cannot read the count out of answers 1, so an unreadable count
// NEVER trips the hardlink guard. That direction is deliberate and it is not symmetric - a
// wrongly tripped guard parks a file an operator then has to find, and a wrongly cleared
// one breaks a live seed by swapping the file out from under it.
func NLinkOf(fi os.FileInfo) uint64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 1
	}
	return uint64(st.Nlink)
}

// ---- colour / HDR + source-property probes (TRANSCODE-3) -------------------

// ColorField returns one colour tag from the video stream: color_primaries,
// color_transfer, color_space, or color_range. Prints "" for an absent/unknown tag
// ("unknown", "reserved", "N/A", or empty) - NEVER guessed, so a wrong colourspace
// is never stamped onto the output. Port of bash probe_color_field.
func (p *Prober) ColorField(ctx context.Context, f, field string) string {
	v := firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream="+field, "-of", "default=nw=1:nk=1", "--", f)
	// normColorValue is shared with the VideoProps snapshot (TRANSCODE-PERF) so a
	// single-field probe and a batched one normalise identically.
	return normColorValue(v)
}

// CodecTagString returns the video stream's codec_tag_string (e.g. "dvh1", "hev1")
// used by the DV classifier.
func (p *Prober) CodecTagString(ctx context.Context, f string) string {
	return firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_tag_string", "-of", "default=nw=1:nk=1", "--", f)
}

// PixFmt returns the video stream's pix_fmt (e.g. "yuv420p", "yuv420p10le").
func (p *Prober) PixFmt(ctx context.Context, f string) string {
	return firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=pix_fmt", "-of", "default=nw=1:nk=1", "--", f)
}

// FieldOrder returns the video stream's field_order (e.g. "progressive", "tt",
// "bb", "tb", "bt"), or "" if unknown. Used to skip interlaced sources (this tool
// never deinterlaces).
func (p *Prober) FieldOrder(ctx context.Context, f string) string {
	v := firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=field_order", "-of", "default=nw=1:nk=1", "--", f)
	// normFieldOrder is shared with the VideoProps snapshot (TRANSCODE-PERF).
	return normFieldOrder(v)
}

// frameSideDataFlat returns the flat FIRST-FRAME side-data of the video stream -
// mastering-display, content-light and HDR10+ dynamic metadata surface here. First
// frame only: HDR side data repeats per-frame. Port of bash hdr_sidedata_flat.
func (p *Prober) frameSideDataFlat(ctx context.Context, f string) string {
	out, _ := p.frameSideData(ctx, f)
	return out
}

// frameSideData is frameSideDataFlat with whether ffprobe answered: ok=false when it did not
// run to completion, and then out is whatever it printed before it stopped.
func (p *Prober) frameSideData(ctx context.Context, f string) (out string, ok bool) {
	b, err := exec.CommandContext(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-read_intervals", "%+#1", "-show_frames",
		"-show_entries", "frame=side_data_list", "-of", "flat=s=.", "--", f).Output()
	return string(b), err == nil
}

// streamSideDataFlat returns the flat STREAM-level side-data of the video stream.
// The Dolby Vision "DOVI configuration record" is stream-level (an ISOBMFF
// dvcC/dvvC box), NOT frame-level, so DV detection must look here too. Port of
// bash hdr_stream_sidedata_flat.
func (p *Prober) streamSideDataFlat(ctx context.Context, f string) string {
	out, _ := p.streamSideData(ctx, f)
	return out
}

// streamSideData is streamSideDataFlat with whether ffprobe answered (see frameSideData).
func (p *Prober) streamSideData(ctx context.Context, f string) (out string, ok bool) {
	b, err := exec.CommandContext(ctx, p.FFprobe, "-v", "error",
		"-show_entries", "stream_side_data_list", "-of", "flat=s=.", "--", f).Output()
	return string(b), err == nil
}

// SideDataFlat returns the frame-level side data (first frame only) concatenated
// with the stream-level side data, matching how the bash hdr_class feeds its
// classifier: both sources of HDR/DV signal, wherever ffprobe surfaces them.
func (p *Prober) SideDataFlat(ctx context.Context, f string) string {
	return p.frameSideDataFlat(ctx, f) + "\n" + p.streamSideDataFlat(ctx, f)
}

// FrameSideDataFlat exposes the first-frame-only side data (mastering-display /
// content-light live here) - used by the HDR10-incomplete guard, which the bash
// version feeds only frame-level data (hdr_sidedata_flat), not the stream-level
// concatenation used for classification.
func (p *Prober) FrameSideDataFlat(ctx context.Context, f string) string {
	return p.frameSideDataFlat(ctx, f)
}

// Height returns the coded height of the first video stream in pixels, or 0 if
// unknown. Used to auto-select the VMAF model (UHD vs HD).
func (p *Prober) Height(ctx context.Context, f string) int {
	s := firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=height", "-of", "default=nw=1:nk=1", "--", f)
	if !intRe.MatchString(s) {
		return 0
	}
	n, _ := strconv.Atoi(s)
	return n
}

// Dimensions returns the coded width and height of the first video stream in pixels, and
// whether the probe established BOTH of them. It is what the OUTPUT side of a job is
// measured with: the source's own dimensions ride the snapshot every guard reads
// (VideoProps.Dimensions), and this is the one extra probe a job that produced a file pays
// to say what came out.
//
// established is false whenever either dimension is missing or is not positive, and the
// two values are then 0. A caller records "not recorded" for such a file rather than a
// zero, which would be a measurement nobody took in the column whose job is to be
// evidence.
func (p *Prober) Dimensions(ctx context.Context, f string) (width, height int, established bool) {
	out := firstLine(ctx, p.FFprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0:s=x", "--", f)
	return parseDimensions(out)
}

// parseDimensions reads the csv `WxH` line Dimensions asks ffprobe for. ffprobe prints one
// more field per section the stream entry carries, and a stream carrying side data (the DOVI
// configuration record of every Dolby Vision stream) ends the line with an EMPTY trailing
// field: `320x240x` (observed on the pinned 5d4d3bdc61, 2026-10-01). Empty trailing fields are
// that section and nothing else, so they are ignored; anything else after the height - a
// third number, text - is not a size this reader knows, and is not established.
func parseDimensions(out string) (width, height int, established bool) {
	fields := strings.Split(strings.TrimSpace(out), "x")
	if len(fields) < 2 {
		return 0, 0, false
	}
	for _, extra := range fields[2:] {
		if extra != "" {
			return 0, 0, false
		}
	}
	wi, wok := positiveInt(fields[0])
	hi, hok := positiveInt(fields[1])
	if !wok || !hok {
		return 0, 0, false
	}
	return wi, hi, true
}
