package probe

import (
	"context"
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
)

// Stream is ONE stream of a container as a stream SELECTION needs to see it: where it
// sits, what kind it is, what language the source tagged it with, the two dispositions
// that decide whether it is artwork or a commentary track and the one that says whether it
// is the default track - plus what an encode needs to carry an attached picture into a
// Matroska output as an attachment.
//
// It is what an intended stream map is derived from, so every field here is a FACT THE
// SOURCE CARRIES and never an interpretation of one. In particular Commentary is the
// container's own `comment` disposition: a title, a stream name or a filename is not a
// commentary flag, and nothing selects on one. The filename, mimetype and title tags are
// read only so a picture can be written back out with the description it came in with.
type Stream struct {
	// Index is the stream's absolute index in the container, which is what an ffmpeg
	// `-map 0:<index>` addresses and what an operator reading a probe sees.
	Index int
	// Type is ffprobe's codec_type verbatim: "video", "audio", "subtitle",
	// "attachment", "data".
	Type string
	// Language is the `language` stream tag FOLDED for comparison: trimmed and
	// lowercased. It is what a language list is matched against and what the intended-map
	// gate counts, because a match is case-insensitive and a container writes the code in
	// whatever case its muxer chose. "" is an ABSENT tag, which is not the same fact as
	// the undefined code "und" even though a selection treats them the same way.
	Language string
	// SourceLanguageTag is the same tag AS THE SOURCE SPELLED IT, trimmed and otherwise
	// untouched. It is what a record of a dropped stream reports, because that record is
	// the only surviving evidence of bytes the replacement does not have, and evidence
	// says what the source said rather than what this build folded it to. Nothing
	// compares it: every comparison reads Language.
	SourceLanguageTag string
	// Commentary is the container's own `comment` disposition.
	Commentary bool
	// AttachedPicture is the container's own `attached_pic` disposition: cover art
	// carried as a one-frame video stream.
	AttachedPicture bool
	// Default is the container's own `default` disposition: the track a player picks for
	// its type when nobody chooses one. A selection does not decide on it; it is read so a
	// selection that drops the default track can hand the flag on to a kept one
	// (engine.StreamPlan.DefaultDispositionArgs) rather than leave the type with none.
	Default bool
	// Codec is ffprobe's codec_name verbatim ("mjpeg", "png", ...).
	Codec string
	// Filename, MimeType and Title are the `filename`, `mimetype` and `title` stream tags,
	// trimmed, "" where absent. A Matroska demuxer sets them on every attachment, an
	// attached picture included; an MP4 cover carries none of them.
	Filename string
	MimeType string
	Title    string
	// Timecode is the `timecode` stream tag, trimmed (Matroska spells it TIMECODE). TimecodeTrack says the stream is an MP4 or
	// MOV timecode track, a data stream that holds nothing else.
	Timecode      string
	TimecodeTrack bool

	// The audio facts an audio re-encode is planned from (docs/design/audio.md#reencode):
	// ffprobe's profile, channels, channel_layout and sample_rate, verbatim. Profile is how a
	// DTS-HD Master Audio track is told from a lossy DTS core ("DTS-HD MA"), Channels and
	// ChannelLayout which codec and layout can carry it, SampleRate the rate the plan keeps.
	// Each is "" or 0 where ffprobe printed nothing for the stream - a video stream, or an
	// audio stream whose layout ffprobe could not name - and nothing is guessed in its place:
	// an audio track missing any of them is copied, never re-encoded.
	Profile       string
	Channels      int
	ChannelLayout string
	SampleRate    int
}

// The codec_type values this build names. They are ffprobe's own spelling and are
// treated as a wire format: a selection, a ledger record and the documentation all use
// these tokens.
const (
	TypeVideo      = "video"
	TypeAudio      = "audio"
	TypeSubtitle   = "subtitle"
	TypeAttachment = "attachment"
	TypeData       = "data"
)

// StreamEntries is the single -show_entries argument the stream-list probe issues. It is
// spelled once and exported so nothing has to restate it: a caller that needed to name the
// probe (a test driving the unenumerable path, say) names THIS rather than a copy that
// would go on matching after the probe itself moved.
const StreamEntries = "stream=index,codec_type,codec_name,codec_tag_string,profile,channels,channel_layout,sample_rate:" +
	"stream_disposition=default,attached_pic,comment:stream_tags=language,filename,mimetype,title,timecode"

// probeStreams is the JSON shape ffprobe answers with. It is JSON and not the csv the
// scalar probes use for one reason: a csv row omits an entry the stream does not carry,
// so a file whose second audio track has no language tag prints a SHORTER row and every
// column after it shifts. A shifted column is a language read off the wrong stream, on
// the probe an intended stream map is derived from.
type probeStreams struct {
	Streams []struct {
		Index         int    `json:"index"`
		CodecType     string `json:"codec_type"`
		CodecName     string `json:"codec_name"`
		CodecTag      string `json:"codec_tag_string"`
		Profile       string `json:"profile"`
		Channels      int    `json:"channels"`
		ChannelLayout string `json:"channel_layout"`
		// sample_rate is a JSON string in ffprobe's answer ("48000").
		SampleRate  string `json:"sample_rate"`
		Disposition struct {
			Default     int `json:"default"`
			AttachedPic int `json:"attached_pic"`
			Comment     int `json:"comment"`
		} `json:"disposition"`
		Tags map[string]string `json:"tags"`
	} `json:"streams"`
}

// Streams returns every stream the file carries, in container order, AND reports whether
// ffprobe ESTABLISHED that answer at all.
//
// The two results are separate for the same reason VideoStreams splits its own: a caller
// deciding which streams a replacement must carry before the source is DELETED has to
// tell "this file carries these streams" from "I could not find out what this file
// carries", and a slice that is empty or short in both cases collapses them. established
// is false whenever ffprobe could not be run, was cancelled, exited non-zero, or answered
// something this parser cannot read - every one of which leaves the shape of the file
// unknown, and an unknown shape must fail safe rather than default to the common one.
//
// It is ONE ffprobe call and it is never taken eagerly: a file that skips at one of the
// cheap source guards must not pay for it (see VideoProps.AllStreams, which is where the
// engine reaches it and which memoises it).
func (p *Prober) Streams(ctx context.Context, f string) (streams []Stream, established bool) {
	out, err := exec.CommandContext(ctx, p.FFprobe, "-v", "error",
		"-show_entries", StreamEntries, "-of", "json", "--", f).Output()
	if err != nil || ctx.Err() != nil {
		return nil, false
	}
	var parsed probeStreams
	if jerr := json.Unmarshal(out, &parsed); jerr != nil {
		return nil, false
	}
	for _, s := range parsed.Streams {
		if strings.TrimSpace(s.CodecType) == "" {
			// A stream whose KIND ffprobe did not name cannot be selected on and cannot
			// be checked for, so the whole answer is unknown rather than partly known.
			return nil, false
		}
		tag := strings.TrimSpace(s.Tags["language"])
		streams = append(streams, Stream{
			Index:             s.Index,
			Type:              s.CodecType,
			Language:          strings.ToLower(tag),
			SourceLanguageTag: tag,
			Commentary:        s.Disposition.Comment == 1,
			AttachedPicture:   s.Disposition.AttachedPic == 1,
			Default:           s.Disposition.Default == 1,
			Codec:             strings.TrimSpace(s.CodecName),
			Filename:          strings.TrimSpace(s.Tags["filename"]),
			MimeType:          strings.TrimSpace(s.Tags["mimetype"]),
			Title:             strings.TrimSpace(s.Tags["title"]),
			Timecode:          timecodeOf(s.Tags),
			TimecodeTrack:     s.CodecType == TypeData && s.CodecTag == timecodeTag,
			Profile:           strings.TrimSpace(s.Profile),
			Channels:          s.Channels,
			ChannelLayout:     strings.TrimSpace(s.ChannelLayout),
			SampleRate:        sampleRateOf(s.SampleRate),
		})
	}
	return streams, true
}

// timecodeOf is a stream's `timecode` tag, however its container spells the name.
func timecodeOf(tags map[string]string) string {
	for name, v := range tags {
		if strings.EqualFold(name, "timecode") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// sampleRateOf reads ffprobe's sample_rate, and 0 where it is absent or not a positive
// whole number: an unreadable rate is not a rate, and a track without one is copied.
func sampleRateOf(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// VideoStreamHashes returns a hash of the BITSTREAM of each of the file's video streams,
// in container order, and whether ffprobe's sibling ffmpeg established them.
//
// It exists for one question: did a stream-copy actually copy? A remux declines the
// perceptual gate, so the property VMAF proved has to be established another way, and
// "every video stream this output carries is byte-identical to the stream it came from"
// is strictly stronger than a perceptual score. The hash is taken over the packets the
// streamhash muxer writes with `-c copy`, so it is the stream's own bytes and not the
// container's framing - two containers of the same copied stream hash the same.
//
// established is false whenever ffmpeg could not be run, was cancelled, exited non-zero,
// or printed a line this parser cannot read. A caller must treat that as "not
// established" and REJECT, never as "identical": a remux whose identity could not be
// checked is a remux with no gate in front of it at all.
func (p *Prober) VideoStreamHashes(ctx context.Context, f string) (hashes []string, established bool) {
	out, err := exec.CommandContext(ctx, p.FFmpeg, "-hide_banner", "-nostdin", "-v", "error",
		"-i", f, "-map", "0:v", "-c", "copy", "-f", "streamhash", "-hash", "md5", "-").Output()
	if err != nil || ctx.Err() != nil {
		return nil, false
	}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// `<stream index>,<type>,<hash name>=<hash>` - the streamhash muxer's own format.
		fields := strings.SplitN(line, ",", 3)
		if len(fields) != 3 {
			return nil, false
		}
		_, digest, ok := strings.Cut(fields[2], "=")
		if !ok || strings.TrimSpace(digest) == "" {
			return nil, false
		}
		hashes = append(hashes, strings.TrimSpace(digest))
	}
	if len(hashes) == 0 {
		// A file with no video stream at all, or a muxer that printed nothing. Either way
		// nothing was established about the video this output carries.
		return nil, false
	}
	return hashes, true
}
