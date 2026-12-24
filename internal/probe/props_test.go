package probe

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/NSchatz/holdfast/internal/hdr"
)

// TRANSCODE-PERF collapses the ~15 per-file ffprobe calls into one VideoProps
// snapshot. The load-bearing safety claim is that the snapshot is
// BEHAVIOUR-PRESERVING: every accessor must return exactly what the single-field
// Prober method it replaces would return, so the skip guards, the HDR/DV classifier
// and the encoder's colour derivation cannot see any difference.
//
// The engine's real-ffmpeg fixture suite (internal/engine, cases 1-22 + a-e + the
// HDR/VMAF cases) proves that end-to-end in CI, because ProcessFile now reads every
// guard off the snapshot - a divergence would red the HDR-classification, exotic-
// pixfmt, interlace or colour-propagation fixtures. THIS test pins the same claim
// deterministically and without a real ffprobe: it drives a canned ffprobe stub so
// that batched and single-field queries return the same underlying data (exactly as a
// real ffprobe would), then asserts the snapshot and the individual methods agree
// field-for-field. It reds if the batched parse, the shared normalisation, or the
// bitrate fallback ever drifts from the single-field path.

// The stub is the test binary re-executing itself: TestMain routes a child process
// carrying fakeFFprobeEnv into fakeFFprobeMain, so Prober (which just execs its
// FFprobe with args) can be pointed at os.Args[0] and get canned, scenario-keyed
// output with no real ffprobe on the box.
const fakeFFprobeEnv = "HOLDFAST_FAKE_FFPROBE"

// fakeExitSleep is the GORACE option every fake ffprobe child is started with. Under -race,
// a Go process sleeps atexit_sleep_ms (1000 by default) on its way out, and the fake is this
// test binary re-executed once per probe - several hundred times in this package, one after
// another - so the default cost the package six minutes of nothing but those sleeps, on
// every host alike. Only the CHILDREN read it: GORACE is read once, when a process starts,
// so this process has already read its own and keeps the default sleep. A child still runs
// under the race detector, and a race in it still fails its exit status.
const fakeExitSleep = "atexit_sleep_ms=0"

func TestMain(m *testing.M) {
	if os.Getenv(fakeFFprobeEnv) != "" {
		fakeFFprobeMain()
		return
	}
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" "+fakeExitSleep)); err != nil {
		fmt.Fprintf(os.Stderr, "set GORACE for the fake ffprobe: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// cannedStream is one scenario's worth of ffprobe answers. Every field is the RAW
// string a real ffprobe would print (before any normalisation), so "unknown"/"N/A"
// are represented verbatim and the test exercises the normalisation seam.
type cannedStream struct {
	codecName      string
	streamBitRate  string // stream-level bit_rate ("" = absent → format fallback)
	formatBitRate  string // container bit_rate (the fallback)
	bps, bpsEng    string // the BPS and BPS-eng stream tags ("" = the track has none)
	fieldOrder     string
	codecTag       string
	pixFmt         string
	colorPrimaries string
	colorTransfer  string
	colorSpace     string
	colorRange     string
	formatDuration string // container duration ("" = the container reports none)
	frameSideData  string // flat=s=. frame side data (verbatim)
	streamSideData string // flat=s=. stream side data (verbatim)
	// videoStreams is the VERBATIM `-of csv=p=0` text a real ffprobe prints for the
	// video-stream/attached-picture query, one `index,attached_pic` row per stream. It is
	// raw rather than structured on purpose: the thing under test is the PARSE, and a
	// fixture that handed the parser pre-parsed values would test nothing.
	videoStreams string
}

const masteringFlat = `frames.frame.0.side_data_list.side_data.0.side_data_type="Mastering display metadata"
frames.frame.0.side_data_list.side_data.0.red_x="34000/50000"
frames.frame.0.side_data_list.side_data.0.red_y="16000/50000"
frames.frame.0.side_data_list.side_data.0.green_x="13250/50000"
frames.frame.0.side_data_list.side_data.0.green_y="34500/50000"
frames.frame.0.side_data_list.side_data.0.blue_x="7500/50000"
frames.frame.0.side_data_list.side_data.0.blue_y="3000/50000"
frames.frame.0.side_data_list.side_data.0.white_point_x="15635/50000"
frames.frame.0.side_data_list.side_data.0.white_point_y="16450/50000"
frames.frame.0.side_data_list.side_data.0.min_luminance="50/10000"
frames.frame.0.side_data_list.side_data.0.max_luminance="10000000/10000"
frames.frame.0.side_data_list.side_data.1.side_data_type="Content light level metadata"
frames.frame.0.side_data_list.side_data.1.max_content="1000"
frames.frame.0.side_data_list.side_data.1.max_average="400"
`

// scenarios covers the field shapes the engine actually reads: a plain SDR file, an
// HDR10 file (PQ + mastering-display + content-light), a source with no stream
// bit_rate (exercising the container fallback), ffprobe non-values that must
// normalise to "", a Dolby-Vision stream-side-data block, and a container that reports
// no duration at all (ffprobe's literal "N/A" - MPEG-TS's shape).
var scenarios = map[string]cannedStream{
	"sdr.mkv": {
		codecName: "h264", streamBitRate: "8000000", fieldOrder: "progressive",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "6.000000",
		videoStreams:   "0,0\n",
	},
	// An MP4 carrying artwork: the cover is a SECOND video stream with the attached_pic
	// disposition, which is the shape that makes it dangerous to a blanket -c:v.
	"cover.mp4": {
		codecName: "h264", streamBitRate: "8000000", fieldOrder: "progressive",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "120.000000",
		videoStreams:   "0,0\n1,1\n",
	},
	// Two genuine moving-picture streams: a second angle or a bonus reel muxed in.
	"twovideo.mkv": {
		codecName: "h264", streamBitRate: "8000000", fieldOrder: "progressive",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "120.000000",
		videoStreams:   "0,0\n2,0\n",
	},
	// A row this parser cannot read. ffprobe exiting 0 with output nobody can interpret
	// is still an answer nobody has, and it must read as "could not establish" rather
	// than as "no additional stream".
	"garbled.mkv": {
		codecName: "h264", streamBitRate: "8000000", fieldOrder: "progressive",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "120.000000",
		videoStreams:   "0,0\nN/A,maybe\n",
	},
	// A Matroska HDR10 source whose mastering display and content light sit in the
	// container's Colour element: ffprobe prints the stream's (unrequested, so empty)
	// side-data section as a trailing field, measured with the pinned ffprobe on an FFV1
	// clip carrying both blocks.
	"sidedata.mkv": {
		codecName: "ffv1", streamBitRate: "", formatBitRate: "12000000", fieldOrder: "progressive",
		codecTag: "", pixFmt: "yuv420p10le",
		colorPrimaries: "bt2020", colorTransfer: "smpte2084", colorSpace: "bt2020nc", colorRange: "tv",
		formatDuration: "2.000000",
		videoStreams:   "0,0,\n",
	},
	// The same trailing section with something in it: a row nobody can interpret.
	"sidedatagarbled.mkv": {
		codecName: "ffv1", streamBitRate: "", formatBitRate: "12000000", fieldOrder: "progressive",
		codecTag: "", pixFmt: "yuv420p10le",
		colorPrimaries: "bt2020", colorTransfer: "smpte2084", colorSpace: "bt2020nc", colorRange: "tv",
		formatDuration: "2.000000",
		videoStreams:   "0,0,1\n",
	},
	"hdr10.mkv": {
		codecName: "hevc", streamBitRate: "20000000", fieldOrder: "progressive",
		codecTag: "hev1", pixFmt: "yuv420p10le",
		colorPrimaries: "bt2020", colorTransfer: "smpte2084", colorSpace: "bt2020nc", colorRange: "tv",
		formatDuration: "120.500000",
		frameSideData:  masteringFlat,
	},
	"nobr.mkv": {
		codecName: "h264", streamBitRate: "", formatBitRate: "6000000", fieldOrder: "progressive",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "42.000000",
	},
	// What mkvmerge writes: no stream rate, and the track's own in its statistics tags.
	"tagged.mkv": {
		codecName: "h264", formatBitRate: "4616104", bps: "1043000", bpsEng: "1043000",
		fieldOrder: "progressive", codecTag: "[0][0][0][0]", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "42.000000",
	},
	// A tag's text is the file's own and ffprobe prints it as it is, so one with newlines in
	// it prints lines that look like the stream's fields and the container's.
	"tagtext.mkv": {
		codecName: "h264", formatBitRate: "4616104",
		bps:        "1043000\ncodec_name=hevc\nfield_order=progressive\npix_fmt=yuv420p\nbit_rate=9\nduration=1",
		fieldOrder: "tt", codecTag: "[0][0][0][0]", pixFmt: "yuv422p10le",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "42.000000",
	},
	"unknowncolor.mkv": {
		codecName: "h264", streamBitRate: "8000000", fieldOrder: "unknown",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "unknown", colorTransfer: "reserved", colorSpace: "N/A", colorRange: "",
		formatDuration: "7.250000",
	},
	"dv.mkv": {
		codecName: "hevc", streamBitRate: "18000000", fieldOrder: "progressive",
		codecTag: "dvh1", pixFmt: "yuv420p10le",
		colorPrimaries: "bt2020", colorTransfer: "smpte2084", colorSpace: "bt2020nc", colorRange: "tv",
		formatDuration: "3600.000000",
		streamSideData: `streams.stream.0.side_data_list.side_data.0.side_data_type="DOVI configuration record"` + "\n",
	},
	"nodur.ts": {
		codecName: "h264", streamBitRate: "8000000", fieldOrder: "progressive",
		codecTag: "avc1", pixFmt: "yuv420p",
		colorPrimaries: "bt709", colorTransfer: "bt709", colorSpace: "bt709", colorRange: "tv",
		formatDuration: "N/A",
	},
}

// fakeFFprobeMain answers the exact ffprobe invocations Prober issues, keyed by the
// scenario file (the last argument). It returns the SAME underlying data whether a
// field is asked for alone or in the batch, which is precisely the invariant a real
// ffprobe has and the property the snapshot relies on.
func fakeFFprobeMain() {
	args := os.Args[1:]
	var entries, of, file string
	for i := 0; i < len(args); i++ {
		// A real ffprobe answers for its own version whatever else is on the command
		// line, and Prober.Usable asks exactly that to tell a working binary from one
		// that exits non-zero for everything.
		if args[i] == "-version" {
			fmt.Println("ffprobe version 0.0.0-fake")
			os.Exit(0)
		}
		switch args[i] {
		case "-show_entries":
			if i+1 < len(args) {
				entries = args[i+1]
			}
		case "-of":
			if i+1 < len(args) {
				of = args[i+1]
			}
		}
	}
	file = args[len(args)-1] // Prober always ends with "-- <file>"
	base := file
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	s, ok := scenarios[base]
	if !ok {
		os.Exit(1) // unknown "file" → real ffprobe would exit non-zero
	}

	val := func(field string) string {
		switch field {
		case "codec_name":
			return s.codecName
		case "bit_rate":
			return s.streamBitRate
		case "field_order":
			return s.fieldOrder
		case "codec_tag_string":
			return s.codecTag
		case "pix_fmt":
			return s.pixFmt
		case "color_primaries":
			return s.colorPrimaries
		case "color_transfer":
			return s.colorTransfer
		case "color_space":
			return s.colorSpace
		case "color_range":
			return s.colorRange
		}
		// Every other stream entry (notably stream=duration, Prober.DurationSec's
		// fallback) is absent from these fixtures' streams - matroska carries no
		// per-stream duration - so a real ffprobe would print nothing for it.
		return ""
	}
	formatVal := func(field string) string {
		switch field {
		case "bit_rate":
			return s.formatBitRate
		case "duration":
			return s.formatDuration
		}
		return ""
	}

	// -show_entries takes colon-separated SECTIONS (`stream=a,b:format=duration`), each
	// printing its own lines in order. Answering them section-by-section is what keeps
	// the batched snapshot and the single-field probes returning the same underlying
	// data, which is the whole invariant this fixture exists to hold.
	nk := strings.Contains(of, "nk=1")
	switch {
	case entries == "frame=side_data_list":
		fmt.Print(s.frameSideData)
	case entries == "stream_side_data_list":
		fmt.Print(s.streamSideData)
	case entries == "stream=index:stream_disposition=attached_pic":
		// The video-stream/attached-picture query. It is answered verbatim rather than
		// through the key=value machinery below because it is a per-STREAM listing (one
		// row per stream in csv form), not the single-stream field lookup everything else
		// here is, and printing it any other way would be a fixture the real ffprobe does
		// not match.
		fmt.Print(s.videoStreams)
	default:
		for _, section := range strings.Split(entries, ":") {
			name, fields, ok := strings.Cut(section, "=")
			if !ok {
				continue
			}
			for _, f := range strings.Split(fields, ",") {
				v := ""
				switch name {
				case "stream_tags":
					// A tag the track does not carry prints no line at all.
					if v = map[string]string{"BPS": s.bps, "BPS-eng": s.bpsEng}[f]; v == "" {
						continue
					}
					f = "TAG:" + f
				case "stream":
					v = val(f)
				case "format":
					v = formatVal(f)
				}
				if nk {
					fmt.Println(v) // single-field, no key (matches default=nw=1:nk=1)
				} else {
					fmt.Printf("%s=%s\n", f, v) // batched, key=value (default=nw=1)
				}
			}
		}
	}
	os.Exit(0)
}

func fakeProber() *Prober { return &Prober{FFprobe: os.Args[0], FFmpeg: os.Args[0]} }

func TestVideoProps_MatchesPerFieldProbes(t *testing.T) {
	os.Setenv(fakeFFprobeEnv, "1")
	defer os.Unsetenv(fakeFFprobeEnv)
	ctx := context.Background()
	p := fakeProber()

	for name := range scenarios {
		f := "/lib/" + name
		vp := p.VideoProps(ctx, f)

		if got, want := vp.Codec(), p.VideoCodec(ctx, f); got != want {
			t.Errorf("%s: Codec()=%q, VideoCodec()=%q", name, got, want)
		}
		if got, want := vp.BitrateKbps(), p.BitrateKbps(ctx, f); got != want {
			t.Errorf("%s: BitrateKbps()=%d, Prober.BitrateKbps()=%d", name, got, want)
		}
		if got, want := vp.FieldOrder(), p.FieldOrder(ctx, f); got != want {
			t.Errorf("%s: FieldOrder()=%q, Prober.FieldOrder()=%q", name, got, want)
		}
		if got, want := vp.CodecTag(), p.CodecTagString(ctx, f); got != want {
			t.Errorf("%s: CodecTag()=%q, CodecTagString()=%q", name, got, want)
		}
		if got, want := vp.PixFmt(), p.PixFmt(ctx, f); got != want {
			t.Errorf("%s: PixFmt()=%q, Prober.PixFmt()=%q", name, got, want)
		}
		for _, field := range []string{"color_primaries", "color_transfer", "color_space", "color_range"} {
			if got, want := vp.Color(field), p.ColorField(ctx, f, field); got != want {
				t.Errorf("%s: Color(%q)=%q, ColorField()=%q", name, field, got, want)
			}
		}
		if got, want := vp.SideData(), p.SideDataFlat(ctx, f); got != want {
			t.Errorf("%s: SideData()=%q, SideDataFlat()=%q", name, got, want)
		}
		if got, want := vp.FrameSideData(), p.FrameSideDataFlat(ctx, f); got != want {
			t.Errorf("%s: FrameSideData()=%q, FrameSideDataFlat()=%q", name, got, want)
		}
	}
}

// TestVideoProps_NormalisesNonValues pins the specific normalisation the guards depend
// on: ffprobe's "unknown"/"reserved"/"N/A" for colour and field_order must read as ""
// through the snapshot, exactly as through ColorField/FieldOrder - a guess here would
// stamp a wrong colourspace onto the output.
func TestVideoProps_NormalisesNonValues(t *testing.T) {
	os.Setenv(fakeFFprobeEnv, "1")
	defer os.Unsetenv(fakeFFprobeEnv)
	p := fakeProber()
	vp := p.VideoProps(context.Background(), "/lib/unknowncolor.mkv")

	for _, field := range []string{"color_primaries", "color_transfer", "color_space", "color_range"} {
		if got := vp.Color(field); got != "" {
			t.Errorf("Color(%q)=%q, want \"\" (ffprobe non-value must not be guessed)", field, got)
		}
	}
	if got := vp.FieldOrder(); got != "" {
		t.Errorf("FieldOrder()=%q, want \"\" for ffprobe \"unknown\"", got)
	}
}

// TestVideoProps_DurationComesFromTheSnapshotAndIsNeverGuessed pins the source length a
// live progress figure is measured against (S0030). Two properties matter and neither is
// negotiable: the duration must ride the snapshot probe that was already being taken (no
// second ffprobe per job), and a container that reports none must read as UNKNOWN - never
// as 0, which downstream would mean "a zero-length source", i.e. an instantly-finished
// encode. It deliberately does NOT apply Prober.DurationSec's stream-level fallback,
// because that fallback is a second subprocess on exactly the files that need it.
func TestVideoProps_DurationComesFromTheSnapshotAndIsNeverGuessed(t *testing.T) {
	t.Setenv(fakeFFprobeEnv, "1")
	p := fakeProber()
	ctx := context.Background()

	sec, ok := p.VideoProps(ctx, "/lib/sdr.mkv").DurationSec()
	if !ok || sec != 6 {
		t.Errorf("sdr.mkv DurationSec() = (%v, %v), want (6, true) from the container", sec, ok)
	}
	sec, ok = p.VideoProps(ctx, "/lib/hdr10.mkv").DurationSec()
	if !ok || sec != 120.5 {
		t.Errorf("hdr10.mkv DurationSec() = (%v, %v), want (120.5, true)", sec, ok)
	}
	// The container reports ffprobe's literal "N/A".
	sec, ok = p.VideoProps(ctx, "/lib/nodur.ts").DurationSec()
	if ok {
		t.Errorf("nodur.ts DurationSec() = (%v, true), want ok=false - an unknown duration must not be reported as known", sec)
	}
	if sec != 0 || ok {
		// The zero is the Go zero value that accompanies ok=false, and callers are
		// required to read ok, never the number. Stated here so the contract is explicit.
		t.Logf("nodur.ts returns (%v, %v) - callers must branch on ok", sec, ok)
	}
}

// TestVideoProps_BitrateContainerFallback pins that a source with no stream bit_rate
// falls back to the container bit_rate (in kbps), identically to Prober.BitrateKbps -
// the low-bitrate skip must fire off the same number whether read from the snapshot or
// a direct probe.
func TestVideoProps_BitrateContainerFallback(t *testing.T) {
	os.Setenv(fakeFFprobeEnv, "1")
	defer os.Unsetenv(fakeFFprobeEnv)
	p := fakeProber()
	vp := p.VideoProps(context.Background(), "/lib/nobr.mkv")
	if got := vp.BitrateKbps(); got != 6000 {
		t.Fatalf("BitrateKbps()=%d, want 6000 (6000000 container bit_rate / 1000)", got)
	}
}

// TestVideoProps_BitrateIsTheTracksOwnWhereItsTagSaysSo: a Matroska track states no rate, and
// the container's counts every sound track with it.
func TestVideoProps_BitrateIsTheTracksOwnWhereItsTagSaysSo(t *testing.T) {
	t.Setenv(fakeFFprobeEnv, "1")
	vp := fakeProber().VideoProps(context.Background(), "/lib/tagged.mkv")
	if tag := vp.BitrateTag(); tag != "BPS" {
		t.Errorf("BitrateTag() = %q, want BPS", tag)
	}
	if got := vp.BitrateKbps(); got != 1043 {
		t.Errorf("BitrateKbps() = %d, want 1043 (its tag, not the container's 4616)", got)
	}
}

// TestResolveBitrate_ReadsTheSmallerOfTheContainerAndTheTag: the tag is text that can outlive
// the video it was written for, so it only ever lowers a rate the container states, and it is
// named only where it did.
func TestResolveBitrate_ReadsTheSmallerOfTheContainerAndTheTag(t *testing.T) {
	t.Setenv(fakeFFprobeEnv, "1")
	const at6000, unstated = "/lib/nobr.mkv", "/lib/nodur.ts" // the container's own rate
	for _, tc := range []struct {
		name, file, own, bps, eng string
		want                      int
		tag                       string
	}{
		{name: "no tag", file: at6000, want: 6000},
		{name: "a smaller tag", file: at6000, bps: "1043999", want: 1043, tag: "BPS"},
		{name: "the tag with a language alone", file: at6000, eng: "1043000", want: 1043, tag: "BPS-eng"},
		{name: "both, alike", file: at6000, bps: "1043000", eng: "1043000", want: 1043, tag: "BPS"},
		{name: "both, the second smaller", file: at6000, bps: "2000000", eng: "1043000", want: 1043, tag: "BPS-eng"},
		{name: "a tag that is too high", file: at6000, bps: "9000000", want: 6000},
		{name: "a tag that says the same", file: at6000, bps: "6000000", want: 6000},
		{name: "a tag that is no number", file: at6000, bps: "about 1000000", want: 6000},
		{name: "a tag below one kbps", file: at6000, bps: "999", want: 6000},
		{name: "a stream with its own rate", file: at6000, own: "8000000", bps: "1043000", want: 8000},
		{name: "a container that states none", file: unstated, bps: "1043000", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, tag := fakeProber().resolveBitrate(context.Background(), tc.file,
				map[string]string{"bit_rate": tc.own, "TAG:BPS": tc.bps, "TAG:BPS-eng": tc.eng})
			if got != tc.want || tag != tc.tag {
				t.Errorf("resolveBitrate = %d kbps from tag %q, want %d from %q", got, tag, tc.want, tc.tag)
			}
		})
	}
}

// TestVideoProps_ATagCannotStateTheStreamsFields: the guards decide on these fields, so the
// text of a tag must never be read as one of them.
func TestVideoProps_ATagCannotStateTheStreamsFields(t *testing.T) {
	t.Setenv(fakeFFprobeEnv, "1")
	vp := fakeProber().VideoProps(context.Background(), "/lib/tagtext.mkv")
	sec, known := vp.DurationSec()
	if vp.Codec() != "h264" || vp.FieldOrder() != "tt" || vp.PixFmt() != "yuv422p10le" || sec != 42 || !known {
		t.Errorf("codec %q, field order %q, pixel format %q, duration %v: a tag's text replaced the probe's own answer",
			vp.Codec(), vp.FieldOrder(), vp.PixFmt(), sec)
	}
	if got := vp.BitrateKbps(); got != 1043 {
		t.Errorf("BitrateKbps() = %d, want 1043", got)
	}
}

// TestVideoStreams_ReportsTheShapeOrSaysItCouldNotEstablishIt pins the PARSE the
// source-shape guard reads, deterministically and without a real ffprobe: which video
// streams a file carries, which of them are attached pictures, and - the load-bearing
// half - the difference between "this file carries one video stream" and "I could not
// find out what this file carries".
//
// The distinction is the whole reason the second return value exists. The caller uses
// this to decide whether a file may be re-encoded and then DELETED, and a shape it could
// not establish must fail safe rather than fall through to the common answer. A slice
// that came back empty in both cases would collapse exactly that difference.
//
// The real-ffmpeg evidence for the same behaviour - a file really built with a cover
// picture, really encoded, really swapped - lives in the engine's fixture suite, where
// the builders and the pinned ffmpeg are. This is the parse, stated in cases a real file
// cannot be relied on to produce on demand.
func TestVideoStreams_ReportsTheShapeOrSaysItCouldNotEstablishIt(t *testing.T) {
	t.Setenv(fakeFFprobeEnv, "1")
	ctx := context.Background()
	p := fakeProber()

	cases := []struct {
		file            string
		want            []VideoStream
		wantEstablished bool
		why             string
	}{
		{
			file: "sdr.mkv", wantEstablished: true,
			want: []VideoStream{{Index: 0, AttachedPicture: false}},
			why:  "an ordinary file carries one moving-picture stream",
		},
		{
			file: "cover.mp4", wantEstablished: true,
			want: []VideoStream{{Index: 0, AttachedPicture: false}, {Index: 1, AttachedPicture: true}},
			why:  "embedded artwork is a second video stream carrying the attached_pic disposition",
		},
		{
			file: "twovideo.mkv", wantEstablished: true,
			want: []VideoStream{{Index: 0, AttachedPicture: false}, {Index: 2, AttachedPicture: false}},
			why: "two moving pictures, and the second sits at container index 2 - the absolute " +
				"index is not the video-relative one and must not be read as it",
		},
		{
			file: "sidedata.mkv", wantEstablished: true,
			want: []VideoStream{{Index: 0, AttachedPicture: false}},
			why: "a stream carrying stream-level side data (a Matroska HDR10 source) is printed " +
				"with an empty trailing section, and is still one moving-picture stream",
		},
		{
			file: "sidedatagarbled.mkv", wantEstablished: false, want: nil,
			why: "a trailing section that is not empty is a row nobody can interpret",
		},
		{
			file: "garbled.mkv", wantEstablished: false, want: nil,
			why: "a row nobody can interpret leaves the shape unknown, which is not the same as " +
				"a file with nothing beyond the first stream",
		},
		{
			file: "absent.mkv", wantEstablished: false, want: nil,
			why: "ffprobe exiting non-zero establishes nothing about what the file carries",
		},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			got, established := p.VideoStreams(ctx, "/lib/"+tc.file)
			if established != tc.wantEstablished {
				t.Fatalf("established = %v, want %v - %s", established, tc.wantEstablished, tc.why)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d stream(s) %v, want %d %v - %s", len(got), got, len(tc.want), tc.want, tc.why)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("stream v:%d = %+v, want %+v - %s", i, got[i], tc.want[i], tc.why)
				}
			}
		})
	}

	// The snapshot and the direct probe must agree, for the same reason every other
	// accessor is pinned this way: the guards read the snapshot, so a divergence here is a
	// guard reading a different file from the one the prober describes.
	for _, name := range []string{"sdr.mkv", "cover.mp4", "twovideo.mkv", "garbled.mkv", "sidedata.mkv", "sidedatagarbled.mkv"} {
		f := "/lib/" + name
		gotS, gotOK := p.VideoProps(ctx, f).VideoStreams()
		wantS, wantOK := p.VideoStreams(ctx, f)
		if gotOK != wantOK || len(gotS) != len(wantS) {
			t.Fatalf("%s: snapshot=(%v, %v), prober=(%v, %v)", name, gotS, gotOK, wantS, wantOK)
		}
		for i := range wantS {
			if gotS[i] != wantS[i] {
				t.Errorf("%s: snapshot stream v:%d = %+v, prober = %+v", name, i, gotS[i], wantS[i])
			}
		}
	}
}

// TestVideoProps_FeedsHDRClassifierAndColourArgsIdentically proves the two consumers
// that actually gate data-safety - the DV/HDR10+ classifier and the encoder's colour
// derivation - get identical results from the snapshot and from the prober-backed
// path. If these diverged, a DV source could slip the skip guard or an HDR encode
// could drop its colour signalling.
func TestVideoProps_FeedsHDRClassifierAndColourArgsIdentically(t *testing.T) {
	os.Setenv(fakeFFprobeEnv, "1")
	defer os.Unsetenv(fakeFFprobeEnv)
	ctx := context.Background()
	p := fakeProber()

	for name := range scenarios {
		f := "/lib/" + name
		vp := p.VideoProps(ctx, f)

		gotClass := hdr.ClassFrom(vp.CodecTag(), vp.SideData(), vp.Color("color_transfer"))
		wantClass := hdr.Classify(ctx, p, f)
		if gotClass != wantClass {
			t.Errorf("%s: class via props=%q, via prober=%q", name, gotClass, wantClass)
		}

		gotFlags, gotX := hdr.DeriveColorArgsFrom(
			vp.Color("color_primaries"), vp.Color("color_transfer"),
			vp.Color("color_space"), vp.Color("color_range"), vp.SideData())
		wantFlags, wantX := hdr.DeriveColorArgs(ctx, p, f)
		if strings.Join(gotFlags, " ") != strings.Join(wantFlags, " ") || gotX != wantX {
			t.Errorf("%s: color args via props=(%v, %q), via prober=(%v, %q)",
				name, gotFlags, gotX, wantFlags, wantX)
		}
	}
}
