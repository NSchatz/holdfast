package probe

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// packetTools are the pinned ffmpeg and a run of it that has to succeed.
func packetTools(t *testing.T) (ffmpeg string, run func(args ...string)) {
	t.Helper()
	ffmpeg, err := exec.LookPath(envOrDefault("HOLDFAST_FFMPEG", "ffmpeg"))
	if err != nil {
		t.Fatalf("the pinned ffmpeg is required: %v", err)
	}
	return ffmpeg, func(args ...string) {
		t.Helper()
		if out, err := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("make fixture: %v\n%s", err, out)
		}
	}
}

// TestPacketsShared_TheVideoReadersAreHandedWhatTheyReadAlone: over every container a job writes,
// and the shapes that change what ffprobe prints (a cover picture stored first, an edit list, a
// timecode track, fragments, a transport stream's programs), the text handed on is byte for byte
// the listing of the first video stream alone, but for the lines of sections its readers skip.
func TestPacketsShared_TheVideoReadersAreHandedWhatTheyReadAlone(t *testing.T) {
	_, run := packetTools(t)
	p, dir, ctx := realProber(), t.TempDir(), context.Background()
	at := func(name string) string { return filepath.Join(dir, name) }
	source := func(name, video, audio string, more ...string) string {
		run(append(append([]string{"-f", "lavfi", "-i", "testsrc2=duration=2:size=64x48:rate=10", "-f", "lavfi", "-i", "sine=duration=2",
			"-f", "lavfi", "-i", "sine=frequency=880:duration=2", "-map", "0", "-map", "1", "-map", "2", "-c:v", video, "-g", "10",
			"-c:a", audio}, more...), "--", at(name))...)
		return at(name)
	}
	base := source("base.mkv", "libx264", "aac", "-bf", "2", "-metadata:s:v", "timecode=01:00:00:00")
	files := []string{base, source("a.mpg", "mpeg2video", "mp2"), source("a.vob", "mpeg2video", "ac3"), source("a.wmv", "wmv2", "wmav2"),
		source("a.avi", "mpeg4", "ac3"), source("a.webm", "libvpx", "libopus")}
	copied := func(name string, more ...string) string {
		run(append(append([]string{"-i", base, "-map", "0", "-c", "copy"}, more...), "--", at(name))...)
		return at(name)
	}
	for _, name := range []string{"timecode.mp4", "a.mov", "a.m4v", "a.ts", "a.m2ts"} {
		files = append(files, copied(name))
	}
	files = append(files, copied("a.flv", "-map", "-0:a:1"), copied("fragments.mp4", "-movflags", "frag_keyframe+empty_moov"))
	run("-ss", "0.5", "-i", at("a.mov"), "-map", "0", "-c", "copy", "--", at("cut.mp4"))
	run("-f", "lavfi", "-i", "testsrc2=size=64x48:rate=1", "-frames:v", "1", "--", at("cover.png"))
	run("-i", at("cover.png"), "-i", base, "-map", "0", "-map", "1", "-c", "copy", "-disposition:v:0", "attached_pic", "--", at("covered.mp4"))
	files = append(files, at("cut.mp4"), at("covered.mp4"))

	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			streams, ok := p.Streams(ctx, f)
			if !ok {
				t.Fatal("the streams could not be listed")
			}
			whole, err := exec.Command(p.FFprobe, append(append([]string{"-v", "error"}, firstVideoStream...),
				"-of", "compact=p=1:nk=0", "--", f)...).Output()
			if err != nil {
				t.Fatal(err)
			}
			var alone strings.Builder
			for _, l := range strings.SplitAfter(string(whole), "\n") {
				if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "program|") && !strings.HasPrefix(l, "stream_group|") {
					alone.WriteString(l)
				}
			}
			var handed strings.Builder
			got := p.PacketsShared(ctx, f, streams, &handed, nil)
			if handed.String() != alone.String() {
				t.Errorf("handed on\n%.600s\nwant\n%.600s", handed.String(), alone.String())
			}
			want, wantErr := p.VideoTimestamps(ctx, f)
			if wantErr != nil || got.VideoErr != nil || got.Ran != nil || !reflect.DeepEqual(got.Video, want) {
				t.Errorf("the video reads as %d packets (%v, ran %v), want %d (%v)", len(got.Video.Packets), got.VideoErr,
					got.Ran, len(want.Packets), wantErr)
			}
			requireTracksOf(t, p, f, streams, got)
		})
	}
}

// requireTracksOf holds the tracks of a listing to the same file's packets as ffprobe prints them
// one by one in JSON: every stream but the first video stream, each with its packets, its bytes,
// its last time and the digest over both fields of every packet.
func requireTracksOf(t *testing.T, p *Prober, f string, streams []Stream, got Packets) {
	t.Helper()
	raw, err := exec.Command(p.FFprobe, "-v", "error", "-show_packets", "-show_data_hash", "murmur3", "-of", "json", "--", f).Output()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Packets []struct {
			Stream int    `json:"stream_index"`
			PTS    string `json:"pts_time"`
			DTS    string `json:"dts_time"`
			Size   string `json:"size"`
			Hash   string `json:"data_hash"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	video, others := -1, 0
	for _, s := range streams {
		if video < 0 && s.Type == TypeVideo && !s.AttachedPicture {
			video = s.Index
		}
	}
	for _, s := range streams {
		var want Track
		var text strings.Builder
		for _, k := range doc.Packets {
			if k.Stream != s.Index {
				continue
			}
			var size, end float64
			fmt.Sscan(k.Size, &size)
			at := k.PTS
			if at == "" {
				at = k.DTS
			}
			if _, err := fmt.Sscan(at, &end); err == nil && (!want.Timed || end > want.End) {
				want.End, want.Timed = end, true
			}
			want.Packets++
			want.Bytes += int64(size)
			fmt.Fprintf(&text, "%s|%s|", k.Size, k.Hash)
		}
		track, listed := got.Tracks[s.Index]
		if s.Index == video || want.Packets == 0 {
			if listed {
				t.Errorf("stream %d is listed as a track: %+v", s.Index, track)
			}
			continue
		}
		others++
		want.Sum = sha256.Sum256([]byte(text.String()))
		if got.TracksErr != nil || !track.Same(want) || track.Timed != want.Timed || math.Abs(track.End-want.End) > 1e-5 {
			t.Errorf("stream %d (%s) = %+v (%v), want %+v", s.Index, s.Type, track, got.TracksErr, want)
		}
	}
	if others == 0 {
		t.Error("fixture drifted: the file has no stream beside its video")
	}
}

// readTracks reads text as the listing of a file with those streams, and what is handed on of it.
func readTracks(text io.Reader, streams ...Stream) (map[int]Track, string, *trackReader, error) {
	r := newTrackReader(streams)
	handed, err := io.ReadAll(r.over(text))
	if err != nil {
		return nil, string(handed), r, err
	}
	tracks, err := r.tracks()
	return tracks, string(handed), r, err
}

var (
	picture = Stream{Index: 0, Type: TypeVideo, Codec: "h264"}
	sound   = Stream{Index: 1, Type: TypeAudio, Codec: "ac3"}
	cues    = Stream{Index: 2, Type: TypeSubtitle, Codec: movText}
)

// ends are the stream lines ffprobe ends a listing of picture, sound and cues with.
const ends = "stream|index=0|codec_type=video|time_base=1/1000|disposition:attached_pic=0\n" +
	"stream|index=1|codec_type=audio|time_base=1/48000|disposition:attached_pic=0|\n" +
	"stream|index=2|codec_type=subtitle|time_base=1/1000|disposition:attached_pic=0\n"

func TestTrackReader_FoldsEveryOtherStream(t *testing.T) {
	const text = "packet|stream_index=1|pts=0|dts=0|size=10|flags=K__|data_hash=murmur3:aa\n" +
		"packet|stream_index=0|pts=40|dts=N/A|size=5|flags=K__|data_hash=murmur3:bb|\n\n" +
		"packet|stream_index=1|pts=96000|dts=0|size=20|flags=K__|data_hash=murmur3:cc|\n" +
		"packet|stream_index=1|pts=N/A|dts=48000|size=30|flags=K__|data_hash=murmur3:dd\n" +
		"packet|stream_index=2|pts=N/A|dts=N/A|size=4|flags=K__|data_hash=murmur3:ee\n" +
		"program|stream|index=0|codec_type=video|time_base=1/9stream|index=1|codec_type=audio|time_base=1/9\n" +
		"stream_group|stream|index=0|codec_type=video|time_base=1/9\n\n" + ends
	tracks, handed, _, err := readTracks(strings.NewReader(text), picture, sound, cues)
	want := map[int]Track{
		1: {Packets: 3, Bytes: 60, Sum: sha256.Sum256([]byte("10|murmur3:aa|20|murmur3:cc|30|murmur3:dd|")), End: 2, Timed: true},
		2: {Packets: 1, Bytes: 4, Sum: sha256.Sum256([]byte("4|murmur3:ee|"))},
	}
	if err != nil || !reflect.DeepEqual(tracks, want) {
		t.Errorf("tracks = %+v, %v; want %+v", tracks, err, want)
	}
	if want := "packet|pts=40|dts=N/A|flags=K__|\nstream|time_base=1/1000\n"; handed != want {
		t.Errorf("handed on %q, want %q", handed, want)
	}
}

// TestTrackReader_AnotherPacketIsAnotherTrack: a packet lost, added, changed, moved or cut at
// another place makes another track, and nothing else does.
func TestTrackReader_AnotherPacketIsAnotherTrack(t *testing.T) {
	list := func(packets ...string) Track {
		var b strings.Builder
		for i, p := range packets {
			size, hash, _ := strings.Cut(p, "/")
			fmt.Fprintf(&b, "packet|stream_index=1|pts=%d|dts=%d|size=%s|flags=K__|data_hash=murmur3:%s\n", i, i, size, hash)
		}
		tracks, _, _, err := readTracks(strings.NewReader(b.String()+ends), picture, sound, cues)
		if err != nil {
			t.Fatal(err)
		}
		return tracks[1]
	}
	of := list("10/aa", "20/bb", "30/cc")
	if !of.Same(list("10/aa", "20/bb", "30/cc")) || !(Track{}).Same(list()) {
		t.Error("the same packets are not the same track")
	}
	later := of
	later.End++
	if !of.Same(later) {
		t.Error("the same packets at other times are not the same track")
	}
	for name, packets := range map[string][]string{
		"one lost":          {"10/aa", "20/bb"},
		"one added":         {"10/aa", "20/bb", "30/cc", "30/cc"},
		"one changed":       {"10/aa", "20/bd", "30/cc"},
		"two exchanged":     {"10/aa", "30/cc", "20/bb"},
		"sizes exchanged":   {"20/aa", "10/bb", "30/cc"},
		"none":              {},
		"cut at another":    {"10/aa", "20/bb", "3/0cc"},
		"one of no content": {"10/aa", "20/bb", "30/cc", "0/00"},
	} {
		if of.Same(list(packets...)) {
			t.Errorf("%s: read as the same track", name)
		}
	}
	for name, change := range map[string]func(*Track){
		"packets": func(k *Track) { k.Packets++ }, "bytes": func(k *Track) { k.Bytes++ }, "sum": func(k *Track) { k.Sum[31]++ },
	} {
		if other := of; true {
			change(&other)
			if of.Same(other) || other.Same(of) {
				t.Errorf("tracks of other %s are the same", name)
			}
		}
	}
}

// TestTrackReader_AnEmptyTextIsNoPacket: the empty samples a mov_text track fills its gaps with
// are left out, a text of two other bytes is not, and neither is an empty packet of any other
// codec.
func TestTrackReader_AnEmptyTextIsNoPacket(t *testing.T) {
	sample := func(stream int, size, hash string) string {
		return fmt.Sprintf("packet|stream_index=%d|pts=7|dts=7|size=%s|flags=K__|data_hash=%s\n", stream, size, hash)
	}
	const gapAtTheEnd = "packet|stream_index=2|pts=9000|dts=9000|size=2|flags=K__|data_hash=" + emptyText + "\n"
	text := gapAtTheEnd + sample(2, "9", "murmur3:aa") + sample(2, "2", emptyText) + sample(2, "0", "murmur3:00") + sample(2, "2", "murmur3:bb") +
		sample(1, "2", emptyText) + sample(1, "0", "murmur3:00")
	tracks, _, _, err := readTracks(strings.NewReader(text+ends), picture, sound, cues)
	if err != nil || tracks[2].Packets != 2 || tracks[2].Bytes != 11 || tracks[2].Sum != sha256.Sum256([]byte("9|murmur3:aa|2|murmur3:bb|")) {
		t.Errorf("the cues are %+v, %v; want the two that say something", tracks[2], err)
	}
	if !tracks[2].Timed || tracks[2].End != 0.007 {
		t.Errorf("the cues end at %v (timed %v), want the time of the last that says something", tracks[2].End, tracks[2].Timed)
	}
	if tracks[1].Packets != 2 || tracks[1].Bytes != 2 {
		t.Errorf("the audio is %+v, want both of its packets", tracks[1])
	}
	only, _, _, err := readTracks(strings.NewReader(sample(2, "2", emptyText)+ends), picture, sound, cues)
	if _, listed := only[2]; err != nil || listed {
		t.Errorf("a track of nothing but gaps = %+v, %v; want no track", only, err)
	}
}

// TestTrackReader_RefusesWhatItCannotRead: the tracks of a listing with a line that does not read
// are refused, as ffprobe's own answer, and the video's reader is handed what is not another
// stream's, to refuse in its own words.
func TestTrackReader_RefusesWhatItCannotRead(t *testing.T) {
	const good = "packet|stream_index=1|pts=0|dts=0|size=10|flags=K__|data_hash=murmur3:aa\n"
	long := "packet|stream_index=1|pts=0|dts=0|size=10|flags=K__|data_hash=" + strings.Repeat("a", maxListingLine) + "\n"
	for _, tc := range []struct {
		name, line, want string
		handed           bool
	}{
		{"a line of another section", "frame|pts=0\n", "a line this reader does not know", true},
		{"a packet of no stream", "packet|pts=0|dts=0|flags=K__\n", "a packet line names no stream", true},
		{"a packet of a stream that is no number", "packet|stream_index=x|pts=0\n", "a packet line names no stream", true},
		{"a packet of a stream below the first", "packet|stream_index=-1|pts=0\n", "a packet line names no stream", true},
		{"a packet of a stream past the last", "packet|stream_index=65536|pts=0\n", "a packet line names no stream", true},
		{"a packet without its size", "packet|stream_index=1|pts=0|dts=0|flags=K__|data_hash=murmur3:aa\n", "no size or no content hash", false},
		{"a packet of a size below nothing", "packet|stream_index=1|size=-1|data_hash=murmur3:aa\n", "no size or no content hash", false},
		{"a packet without its hash", "packet|stream_index=1|pts=0|dts=0|size=10|flags=K__\n", "no size or no content hash", false},
		{"a packet with an empty hash", "packet|stream_index=1|size=10|data_hash=\n", "no size or no content hash", false},
		{"a stream of no index", "stream|codec_type=audio|time_base=1/1000\n", "a stream line names no stream", true},
		{"a line longer than a reader takes", long, "a line longer than", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks, handed, r, err := readTracks(strings.NewReader(good+tc.line+good+ends), picture, sound, cues)
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, ErrTimestampsUnanswered) || tracks != nil {
				t.Errorf("tracks = %+v, %v; want an answer refused with %q", tracks, err, tc.want)
			}
			if strings.Contains(handed, tc.line) != tc.handed || !strings.HasSuffix(handed, "stream|time_base=1/1000\n") {
				t.Errorf("handed on %.200q, the line itself %v", handed, tc.handed)
			}
			if r.sameVideo() != nil {
				t.Error("a line that does not read was reported as another file's listing")
			}
		})
	}
}

// TestTrackReader_ALastLineWithoutItsEnd is read as any other, and handed on without one.
func TestTrackReader_ALastLineWithoutItsEnd(t *testing.T) {
	text := ends + "packet|stream_index=1|size=10|data_hash=murmur3:aa\npacket|stream_index=0|pts=1|dts=1|size=5|flags=K__|data_hash=murmur3:bb"
	tracks, handed, _, err := readTracks(strings.NewReader(text), picture, sound, cues)
	if err != nil || tracks[1].Packets != 1 || !strings.HasSuffix(handed, "\npacket|pts=1|dts=1|flags=K__") {
		t.Errorf("tracks %+v, %v, handed on %q", tracks, err, handed)
	}
}

// TestTrackReader_ALostReadIsReported: a read that failed reaches the reader behind, once, after
// what was read before it, and does not end the listing by itself.
func TestTrackReader_ALostReadIsReported(t *testing.T) {
	r := newTrackReader([]Stream{picture, sound})
	in := r.over(io.MultiReader(strings.NewReader("packet|stream_index=0|pts=1|dts=1|size=5|flags=K__|data_hash=murmur3:bb\n"), &failingOnce{reads: 1},
		strings.NewReader(ends)))
	first, err := io.ReadAll(in)
	if !errors.Is(err, os.ErrDeadlineExceeded) || string(first) != "packet|pts=1|dts=1|flags=K__\n" {
		t.Errorf("before the lost read: %q, %v", first, err)
	}
	if rest, err := io.ReadAll(in); err != nil || string(rest) != "stream|time_base=1/1000\n" {
		t.Errorf("after the lost read: %q, %v", rest, err)
	}
}

func TestParseTicks(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "7": 7, "-7": -7, "999999999999999999": 999999999999999999} {
		if got, ok := parseTicks([]byte(in)); !ok || got != want {
			t.Errorf("parseTicks(%q) = %d, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "-", "N/A", "1.5", "1 ", "--1", "1/", "0:", "1000000000000000000"} {
		if got, ok := parseTicks([]byte(in)); ok {
			t.Errorf("parseTicks(%q) = %d, want none", in, got)
		}
	}
}

// fakeListing is an ffprobe that prints a listing and messages and exits as told.
func fakeListing(t *testing.T, listing, messages, exit string) *Prober {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"listing": listing, "messages": messages} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fake := filepath.Join(dir, "ffprobe")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ncat '"+dir+"/listing'\ncat '"+dir+"/messages' >&2\nexit "+exit+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return New("", fake)
}

// TestPacketsShared_AListingThatIsNotWholeIsUnanswered: by every reader of it, whatever it had
// listed. A run that failed, a file ffprobe says it could not read on, and a listing whose first
// video stream is not the file's are evidence about the run; a message beside a whole listing is
// not.
func TestPacketsShared_AListingThatIsNotWholeIsUnanswered(t *testing.T) {
	const packets = "packet|stream_index=0|pts=0|dts=0|size=5|flags=K__|data_hash=murmur3:bb\n" +
		"packet|stream_index=1|pts=0|dts=0|size=10|flags=K__|data_hash=murmur3:aa\n"
	cover := "stream|index=0|codec_type=video|time_base=1/9|disposition:attached_pic=1\n" +
		"stream|index=1|codec_type=audio|time_base=1/9|disposition:attached_pic=0\n" +
		"stream|index=2|codec_type=video|time_base=1/9|disposition:attached_pic=0\n"
	for _, tc := range []struct {
		name, listing, messages, exit string
		answered                      bool
	}{
		{"whole", packets + ends, "", "0", true},
		{"a parser that complains", packets + ends, "[mp3float @ 0x55d0] Header missing\n", "0", true},
		{"a file that was cut short", packets + ends, "[matroska,webm @ 0x55d0] File ended prematurely at pos. 9 (0x9)\n" +
			"[matroska,webm @ 0x55d0] Read error\n", "0", true},
		{"a failed exit", packets + ends, "broken\n", "1", false},
		{"a read that failed", packets + ends, "[mp3float @ 0x55d0] Header missing\n" + strings.Repeat("x", 3*maxErrorLine) +
			"\n[matroska,webm @ 0x55d0] Read error at pos. 4096 (0x1000)\n", "0", false},
		{"a read that failed inside a block", packets + ends, "[matroska,webm @ 0x55d0] Read error", "0", false},
		{"another first video stream", packets + cover, "", "0", false},
		{"no video stream", packets + strings.Replace(ends, "video", "data", 1), "", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handed, messages strings.Builder
			got := fakeListing(t, tc.listing, tc.messages, tc.exit).PacketsShared(context.Background(), "/a.mkv",
				[]Stream{picture, sound, cues}, &handed, &messages)
			if tc.answered {
				if got.Ran != nil || got.VideoErr != nil || got.TracksErr != nil || len(got.Video.Packets) != 1 || got.Tracks[1].Packets != 1 {
					t.Errorf("a whole listing = %+v", got)
				}
			} else if got.Ran == nil || !errors.Is(got.VideoErr, ErrTimestampsUnanswered) || !errors.Is(got.TracksErr, ErrTimestampsUnanswered) ||
				len(got.Video.Packets) != 0 || got.Tracks != nil {
				t.Errorf("a listing that is not whole = %+v", got)
			}
			if messages.String() != tc.messages {
				t.Errorf("the messages handed on are %q, want %q", messages.String(), tc.messages)
			}
		})
	}
	// The listing of the video alone is held to the same.
	broken := fakeListing(t, "packet|pts=0|dts=0|flags=K__\nstream|time_base=1/1000\n", "[matroska,webm @ 0x55d0] Read error at pos. 4096 (0x1000)\n", "0")
	if _, err := broken.VideoTimestamps(context.Background(), "/a.mkv"); !errors.Is(err, ErrTimestampsUnanswered) {
		t.Errorf("the video's listing after a read that failed: %v, want unanswered", err)
	}
}

// TestContentHashes_ReadsWhatTheTracksHold runs the pinned ffmpeg: an AAC track is the same
// samples with and without its ADTS headers, and another sound, a shorter one and silence are
// not; a PGS or a text track is its payload whatever its packets; a track without a packet holds
// nothing. The hashes come in the order asked for. A stream the file does not have and a
// cancelled run are errors.
func TestContentHashes_ReadsWhatTheTracksHold(t *testing.T) {
	_, run := packetTools(t)
	p, dir, ctx := realProber(), t.TempDir(), context.Background()
	at := func(name string) string { return filepath.Join(dir, name) }
	srt := at("a.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:00,500\nOne\n\n2\n00:00:01,000 --> 00:00:01,500\nTwo\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("-f", "lavfi", "-i", "sine=duration=2", "-f", "lavfi", "-i", "sine=frequency=880:duration=2", "-i", srt,
		"-map", "0", "-map", "1", "-map", "0", "-map", "2", "-c:a", "aac", "-c:s", "srt", "-bsf:a:2", "noise=drop=1", "--", at("a.mkv"))
	run("-i", at("a.mkv"), "-map", "0:0", "-map", "0:1", "-c", "copy", "--", at("a.ts"))
	run("-i", at("a.mkv"), "-map", "0:0", "-c", "copy", "-bsf:a", "noise=drop=gte(n\\,40)", "--", at("short.mkv"))
	hashes := func(f string, indexes ...int) []string {
		t.Helper()
		got, err := p.ContentHashes(ctx, f, indexes)
		if err != nil || len(got) != len(indexes) {
			t.Fatalf("ContentHashes(%s, %v) = %v, %v", filepath.Base(f), indexes, got, err)
		}
		return got
	}
	whole := hashes(at("a.mkv"), 0, 1, 2, 3)
	if whole[0] == whole[1] || whole[0] == "" || whole[1] == "" || whole[3] == "" {
		t.Errorf("four tracks = %q, want three that say something, and two sounds told apart", whole)
	}
	if whole[2] != "" {
		t.Errorf("a track without a packet = %q, want nothing", whole[2])
	}
	if got := hashes(at("a.mkv"), 3, 1); got[0] != whole[3] || got[1] != whole[1] {
		t.Errorf("asked in another order: %q, want %q and %q", got, whole[3], whole[1])
	}
	if got := hashes(at("a.ts"), 0, 1); got[0] != whole[0] || got[1] != whole[1] {
		t.Errorf("the copy with ADTS headers = %q, want %q", got, whole[:2])
	}
	if got := hashes(at("short.mkv"), 0); got[0] == whole[0] || got[0] == "" {
		t.Errorf("the track that stops early = %q, want another hash than %q", got[0], whole[0])
	}
	if got, err := p.ContentHashes(ctx, at("a.mkv"), []int{9}); err == nil {
		t.Errorf("a stream the file does not have = %q, want an error", got)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := p.ContentHashes(cancelled, at("a.mkv"), []int{0}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled run = %q, %v", got, err)
	}
	quiet := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(quiet, []byte("#!/bin/sh\necho 0,a,murmur3=aa\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := New(quiet, "").ContentHashes(ctx, "/a.mkv", []int{0, 1}); err == nil {
		t.Errorf("one hash for two streams = %q, want an error", got)
	}
}

// TestPacketsShared_AnMP4sGapsAreNoCues pins the hash of an empty text to the pinned ffprobe: an
// MP4 whose two cues have a gap before, between and after them lists two packets.
func TestPacketsShared_AnMP4sGapsAreNoCues(t *testing.T) {
	_, run := packetTools(t)
	p, dir, ctx := realProber(), t.TempDir(), context.Background()
	srt, f := filepath.Join(dir, "a.srt"), filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:00,900\nOne\n\n2\n00:00:01,000 --> 00:00:01,500\nTwo\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("-f", "lavfi", "-i", "testsrc2=duration=3:size=64x48:rate=5", "-i", srt, "-c:v", "libx264", "-preset", "ultrafast", "-c:s", movText, "--", f)
	raw, err := exec.Command(p.FFprobe, "-v", "error", "-select_streams", "s", "-show_entries", "packet=size", "-of", "csv=p=0", "--", f).Output()
	if err != nil {
		t.Fatal(err)
	}
	samples := len(strings.Fields(string(raw)))
	streams, _ := p.Streams(ctx, f)
	got := p.PacketsShared(ctx, f, streams, nil, nil)
	if samples <= 2 || got.TracksErr != nil || got.Tracks[1].Packets != 2 || got.Tracks[1].Bytes != 2*(2+3) {
		t.Errorf("%d samples in the file, read as %+v (%v); want more than two samples and two cues of five bytes", samples, got.Tracks[1], got.TracksErr)
	}
}
