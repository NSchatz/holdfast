// Package config loads and validates the holdfast configuration.
//
// Load is layered (TRANSCODE-2, koanf): built-in defaults ← the YAML file ← the
// environment (HOLDFAST_*). Loading defaults as their own layer means an explicit
// zero in the file/env OVERRIDES a default while an absent key keeps it — resolving
// the zero-vs-absent ambiguity a plain struct-zero default has. Unknown YAML keys
// are rejected (a typo is a loud error, never a silent default). Validate() is the
// fail-safe backstop: a delete-capable tool must never start pointed at "/", a
// home directory, or a symlink that resolves to either.
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	koanfenv "github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/NSchatz/holdfast/internal/cpuquota"
	"github.com/NSchatz/holdfast/internal/crop"
	"github.com/NSchatz/holdfast/internal/deinterlace"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/playability"
	"github.com/NSchatz/holdfast/internal/schedule"
	"github.com/NSchatz/holdfast/internal/secret"
)

// envPrefix is the prefix for environment overrides: HOLDFAST_CRF=20 sets crf.
const envPrefix = "HOLDFAST_"

// defaultServerAddr is the `serve` bind address default — LOCALHOST, so the control
// surface is never network-exposed by accident. Shared by defaultLayer() and
// EffectiveServerAddr() so the two can't drift.
const defaultServerAddr = "127.0.0.1:8080"

// knownKeys are the top-level keys accepted in the YAML file. Any other key is a
// typo and is rejected — fail-safe: never a silent default.
var knownKeys = map[string]bool{
	"library_roots": true, "log_level": true, "dry_run": true,
	"video_exts": true, "encoder": true, "crf": true, "preset": true,
	"pixel_format": true, "container_ext": true, "min_bitrate_kbps": true,
	"min_savings_percent": true, "duration_tolerance_sec": true,
	"max_failures": true, "skip_hardlinked": true, "state_dir": true,
	preserveMtimeKey:  true,
	"allow_non_local": true, "history_retention_rows": true, "undo_window_hours": true,
	"vmaf_enable": true, "min_vmaf": true, "vmaf_min_pool": true,
	"vmaf_min_chroma": true,
	"vmaf_subsample":  true, "vmaf_model": true, "workers": true,
	"server_addr": true, "server_auth_token": true, "server_read_token": true,
	"scan_interval_sec": true,
	"metrics_enable":    true, "notify_url": true, "run_window": true,
	"max_load": true, "tautulli_url": true, "tautulli_api_key": true, tautulliPauseKey: true,
	"bitrate_kbps": true, "encode_profiles": true,
	"scratch_dir": true, "scratch_min_free_gb": true, jobMinFreeKey: true,
	queueOrderKey:          true,
	healthSweepIntervalKey: true, healthSweepWorkersKey: true,
	playbackSourceKey: true, playbackPollKey: true, playbackFractionKey: true,
	undoRetainPlayedKey: true, undoRetainCeilingKey: true, undoRetainFloorKey: true,
	radarrURLKey: true, radarrAPIKeyKey: true, radarrPathMapKey: true,
	sonarrURLKey: true, sonarrAPIKeyKey: true, sonarrPathMapKey: true,
	plexURLKey: true, plexTokenKey: true, plexPathMapKey: true,
	jellyfinURLKey: true, jellyfinAPIKeyKey: true, jellyfinPathMapKey: true,
	webhookTokenKey: true,
	nodeTokenKey:    true, nodeLeaseTTLKey: true, nodeMaxLeasesKey: true, nodeMaxLeasesPerNodeKey: true,
	nodeMaxTransfersKey: true, nodeGateSlotsKey: true,
	workerServerKey: true, workerNameKey: true, workerSlotsKey: true, workerPathMapKey: true, workerWorkDirKey: true,
	workerModeKey: true, workerInsecureHTTPKey: true, workerTLSCAKey: true,
	serverTLSCertKey: true, serverTLSKeyKey: true,
	excludePathsKey: true, includePathsKey: true,
	audioLanguagesKey: true, subtitleLanguagesKey: true, defaultAudioLanguageKey: true,
	keepCommentaryKey: true, remuxOnlyKey: true, subtitleSidecarsKey: true, cropKey: true, dolbyVisionP7Key: true,
	audioReencodeKey: true, audioCodecKey: true, audioMonoKbpsKey: true, audioStereoKbpsKey: true,
	audio51KbpsKey: true, audio71KbpsKey: true, keepOriginalAudioKey: true, audioDownmixKey: true,
	audioLoudnessKey: true,
	deinterlaceKey:   true,
	maxHeightKey:     true,
	downscaleAckKey:  true,
	hwFallbackKey:    true,
	hwDecodeKey:      true,
	keepBitDepthKey:  true,
	x265CPUsKey:      true,
	x265OpenGOPKey:   true,
	qualityKey:       true,
	// The playability gate's two keys (docs/design/swap.md#playability).
	playabilityColdStartsKey: true, playabilitySegmentsKey: true,
	// The divisor `workers: auto` sizes the pool by. It describes the PROCESS, so a
	// library_roots entry naming it is refused as a daemon-level key, exactly as one
	// naming workers is.
	coresPerWorkerKey: true,
}

// profileKeys are the keys accepted inside one `encode_profiles` entry. The
// unknown-key refusal has to bite INSIDE a profile as well as at the top level:
// `encodr: svtav1` nested in a profile is the same typo with the same consequence
// (a silent fall back to the top-level encoder), and a check that only looked at
// the top-level key would never see it.
var profileKeys = map[string]bool{
	"name": true, "match": true,
	"encoder": true, "crf": true, "preset": true,
	"pixel_format": true, "container_ext": true, "bitrate_kbps": true,
	priorityKey: true,
}

// defaultLayer is the built-in default configuration, loaded as koanf's base layer.
// It is the single source of truth for defaults.
func defaultLayer() map[string]any {
	d := map[string]interface{}{
		"log_level":              "info",
		"dry_run":                false,
		"video_exts":             []string{"mkv", "mp4", "avi", "mov", "m4v", "ts", "m2ts", "wmv", "flv"},
		"encoder":                "cpu",
		"crf":                    22,
		"preset":                 "slow",
		"pixel_format":           "auto",
		"container_ext":          "source",
		"bitrate_kbps":           0,
		"scratch_dir":            "",
		"scratch_min_free_gb":    50,
		jobMinFreeKey:            DefaultJobMinFreeGB,
		"min_bitrate_kbps":       2500,
		"min_savings_percent":    0,
		"duration_tolerance_sec": 1.0,
		"max_failures":           3,
		"skip_hardlinked":        true,
		preserveMtimeKey:         true,
		"state_dir":              "state",
		"history_retention_rows": 0,
		"undo_window_hours":      0,
		"vmaf_enable":            true,
		"min_vmaf":               95.0,
		"vmaf_min_pool":          60.0,
		"vmaf_min_chroma":        30.0,
		"vmaf_subsample":         1,
		"vmaf_model":             "auto",
		"workers":                1,
		// The enumeration's own hand-out order, which is what this tool has always done, so
		// a configuration that says nothing offers its files in exactly the sequence it
		// always did. It is a real value in this layer rather than an empty string, because
		// only a defaults layer that FILLS the key lets Load tell an absent key from one an
		// operator wrote with no value (see queueorder.go).
		queueOrderKey:       QueueOrderPath,
		"server_addr":       defaultServerAddr,
		"server_auth_token": "",
		"server_read_token": "",
		"scan_interval_sec": 0,
		"metrics_enable":    true,
		"notify_url":        "",
		"run_window":        "",
		"max_load":          0.0,
		"tautulli_url":      "",
		"tautulli_api_key":  "",
		// The streaming pause is ON wherever Tautulli is configured, as it always was: an
		// existing configuration pauses exactly as it did before this key existed.
		tautulliPauseKey: true,
		// The health sweep is OFF unless an interval is written (I5): an existing
		// configuration schedules no decode it did not schedule before.
		healthSweepIntervalKey: 0,
		healthSweepWorkersKey:  1,
		// Playback evidence is OFF unless a source is written (I5): an existing configuration
		// asks Tautulli for nothing it did not ask before.
		playbackSourceKey:   "",
		playbackPollKey:     DefaultPlaybackPollMinutes,
		playbackFractionKey: DefaultPlaybackPlayedFraction,
		// Retention past the undo window is OFF unless undo_retain_until_played is written: an
		// existing configuration releases each original when its window closes, as it always did.
		undoRetainPlayedKey:  0,
		undoRetainCeilingKey: DefaultUndoRetainCeilingHours,
		undoRetainFloorKey:   0,
		// The media-server clients are OFF until a target's address and credential are both
		// written (I5): an existing configuration sends no request it did not send before.
		radarrURLKey: "", radarrAPIKeyKey: "",
		sonarrURLKey: "", sonarrAPIKeyKey: "",
		plexURLKey: "", plexTokenKey: "",
		jellyfinURLKey: "", jellyfinAPIKeyKey: "",
		// The webhook intake is OFF until its credential is written: with no webhook_token
		// both intake endpoints answer 403 and queue nothing.
		webhookTokenKey: "",
		// Worker nodes are OFF until node_token is written (I5): with it unset no lease is
		// granted and /api/node/v1 answers 403. The five figures are ASSUMED defaults
		// (docs/design/nodes.md); they are read only once a node credential exists.
		nodeTokenKey:            "",
		nodeLeaseTTLKey:         DefaultNodeLeaseTTLSec,
		nodeMaxLeasesKey:        DefaultNodeMaxLeases,
		nodeMaxLeasesPerNodeKey: DefaultNodeMaxLeasesPerNode,
		nodeMaxTransfersKey:     DefaultNodeMaxTransfers,
		nodeGateSlotsKey:        DefaultNodeGateSlots,
		// What a `holdfast worker` reads. None of them is read by `run` or `serve`.
		workerServerKey: "", workerNameKey: "", workerSlotsKey: DefaultWorkerSlots, workerWorkDirKey: "",
		// mapped is what a worker did before the key existed, so an existing worker
		// configuration behaves exactly as it did. The other two are off.
		workerModeKey: WorkerModeMapped, workerInsecureHTTPKey: false, workerTLSCAKey: "",
		// Built-in TLS is OFF until both keys are written: `serve` then listens exactly
		// as it always has.
		serverTLSCertKey: "", serverTLSKeyKey: "",
		// Stream selection, every value reproducing what this tool did before the keys
		// existed: carry every audio and subtitle stream, keep commentary, re-encode the
		// video. A knob in profileKnobs is seeded from the top-level value of the same
		// key, so each of the four needs an entry here or a root would inherit a zero
		// rather than the shipped default.
		audioLanguagesKey:    []string{},
		subtitleLanguagesKey: []string{},
		keepCommentaryKey:    true,
		remuxOnlyKey:         false,
		// No language is made the default one: every kept track keeps the source's flag.
		defaultAudioLanguageKey: "",
		// Deinterlacing is OFF, which is what this tool has always done: an interlaced
		// source is skipped rather than converted. A knob in profileKnobs is seeded from the
		// top-level value of the same key, so it needs an entry here or a root would inherit
		// an empty string rather than the shipped default - the two mean the same thing to
		// deinterlace.Lookup, and only one of them prints as an answer in `validate`.
		deinterlaceKey: deinterlace.Off,
		// No output height ceiling and no acknowledgement of one, which is what this tool
		// has always done: a replacement carries the source's own resolution. Both are knobs
		// in profileKnobs and are seeded from the top-level value of the same key, so each
		// needs an entry here or a root would inherit the Go zero rather than the shipped
		// default - and MaxHeightDefault reads this map rather than restating the number,
		// which is what lets the shipped documentation be graded against it.
		maxHeightKey:    0,
		downscaleAckKey: false,
		// A hardware encoder that is missing or fails is not replaced by another encoder:
		// the file is left as it is (docs/design/hardware.md#fallback). A knob in
		// profileKnobs is seeded from the top-level value of the same key.
		hwFallbackKey: HWFallbackSkip,
		// A source is decoded in software, as every job always was: hardware decode is off
		// until configured (docs/design/hardware.md#decode).
		hwDecodeKey: HWDecodeSoftware,
		// pixel_format: auto floors an 8-bit source at 10 bits, as it always has: keeping the
		// source's depth is off until configured (docs/design/encode-plan.md#bit-depth).
		keepBitDepthKey: false,
		// No sidecar is written until configured (docs/design/subtitles.md#sidecars).
		subtitleSidecarsKey: SubtitleSidecarsOff,
		// Nothing is cropped until configured (docs/design/crop.md#crop).
		cropKey: crop.Off,
		// A Dolby Vision profile 7 source is skipped until conversion is configured
		// (docs/design/dynamic-hdr.md#profile-7).
		dolbyVisionP7Key: DolbyVisionP7Skip,
		// No configured libx265 parallelism: the run derives it from the CPU quota of its
		// own cgroup, or passes none where there is no quota to read.
		x265CPUsKey: 0,
		// libx265 is told nothing about GOPs and keeps its own default, open GOP: the key is
		// unset until configured (docs/design/encode-plan.md#gop). It is a knob in profileKnobs,
		// so it has an entry here, and the entry is the absence of a value.
		x265OpenGOPKey: nil,
		// The playability gate runs on every encode, as chapter parity and output fidelity do:
		// its cold starts at the shipped sample size and its segment check on
		// (docs/design/swap.md#playability). Both are knobs in profileKnobs, seeded from here.
		playabilityColdStartsKey: playability.DefaultColdStarts,
		playabilitySegmentsKey:   true,
		// The CPUs of quota one worker is sized for under `workers: auto`. It is read only
		// when workers is auto, so the default moves no configuration that does not ask.
		coresPerWorkerKey: DefaultCoresPerWorker,
	}
	// Every audio key off: each carried audio track is copied, as it always was
	// (docs/design/audio.md). Each is a knob in profileKnobs, seeded from the top-level value.
	for k, v := range audioDefaults() {
		d[k] = v
	}
	return d
}

// Config is the declarative, YAML-authored configuration for the transcoder. Field
// tags are `yaml` (koanf unmarshals with Tag "yaml"). Load returns a fully-defaulted
// Config via koanf's defaults layer (defaultLayer) — the single source of defaults.
type Config struct {
	// LibraryRoots are the directory trees the tool scans and re-encodes files
	// under, AS CONFIGURED. It is the ONLY place the tool ever mutates the
	// filesystem, so it is validated strictly (see Validate).
	//
	// An entry in the file may be a plain path or a mapping carrying that path plus a
	// profile (see profile.go); either way this list carries the paths and Roots
	// carries what each of them resolved to.
	LibraryRoots []string `yaml:"library_roots"`

	// Roots are the library roots with their RESOLVED per-root profiles, in the order
	// they were configured. Load always populates it, one entry per LibraryRoots
	// entry, and it is what Validate, Warnings and the engine read to learn what
	// decides a file under a given root.
	//
	// It is not a config key and is never decoded from one: a profile lives INSIDE a
	// library_roots entry, so there is nothing at the top level for this field to be
	// read from. A Config assembled by hand rather than by Load leaves it nil, and
	// RootProfiles then derives one root per LibraryRoots entry carrying the top-level
	// values - which is exactly the single-policy behaviour this generalizes.
	Roots []Root `yaml:"-"`

	// ExcludePaths and IncludePaths are the path filters: which paths under a library
	// root this tool may touch. Both are optional and both default to empty, so a
	// configuration that names neither offers exactly the files it always did.
	//
	// They are matched as doublestar globs against the WHOLE of a file's path - never a
	// substring, so `movies/tv` does not reach `movies/tv-archive` - and a pattern that
	// names a directory covers everything under it. A pattern that does not begin with
	// `/` is weighed against the path relative to the root that contains the file; one
	// that does begin with `/` is weighed against the absolute path.
	//
	// ExcludePaths WINS over IncludePaths. A file matched by both is excluded, because
	// the fail-safe direction for a tool that deletes sources is to touch fewer files.
	// An empty or absent IncludePaths leaves every file under the root eligible.
	//
	// Both may also be written inside a `library_roots` entry, where the entry's value
	// REPLACES the top-level one for that root, empty list included. A filter decides
	// whether a file is offered at all and never how one is encoded, so it is not a
	// profile knob: editing one moves no root's profile digest and re-opens no terminal
	// row. See filters.go.
	ExcludePaths []string `yaml:"exclude_paths"`
	IncludePaths []string `yaml:"include_paths"`

	// The stream-selection keys: which of a source's streams a replacement may carry.
	// Every one of them defaults to what this tool did before they existed, so a
	// configuration that names none of them carries exactly the streams it always did
	// and builds exactly the encode command it always built.
	//
	// AudioLanguages and SubtitleLanguages are ISO-639-2 codes, compared
	// case-insensitively against a stream's own `language` tag. EMPTY - the default, and
	// what an absent key resolves to - carries every stream of that type. A stream with
	// NO language tag, an empty one, or the undefined code `und` is KEPT whatever the
	// list says: an untagged track is more often the main audio than not, and dropping
	// the only audio track is a data loss this tool cannot accept. If applying the audio
	// list would leave the output with no audio at all, the list is not applied to audio
	// and the fact is recorded on that file's row.
	//
	// KeepCommentary drops only streams the CONTAINER itself marks as commentary, and
	// never infers commentary from a title or a filename. A nil pointer means the default
	// (TRUE); use CommentaryKept() to read it.
	//
	// RemuxOnly stream-copies the video as well, so nothing is re-encoded. The output is
	// held to every structural gate an encode is held to, and the perceptual gate is
	// skipped only after every carried video stream is established to be identical to the
	// stream it came from. A nil pointer means the default (FALSE); use
	// RemuxOnlyEnabled() to read it.
	//
	// All four may also be written inside a `library_roots` entry, where the entry's value
	// REPLACES the inherited one for that root. They ARE profile knobs - they decide what
	// is done to a file - so the profile digest covers them. See selection.go.
	AudioLanguages    []string `yaml:"audio_languages"`
	SubtitleLanguages []string `yaml:"subtitle_languages"`
	KeepCommentary    *bool    `yaml:"keep_commentary"`
	RemuxOnly         *bool    `yaml:"remux_only"`

	// DefaultAudioLanguage is an ISO-639-2 code, in the form AudioLanguages accepts. Where
	// it is set and a kept audio track in that language is neither commentary nor
	// transformed, the first such track is made the default audio track and every other kept
	// audio track loses the flag. Where no kept track qualifies, or the key is unset (the
	// default), the default audio track is what it would have been without it. It may be
	// written inside a `library_roots` entry, where it replaces the inherited value, and it
	// is a profile knob, digested only where set. See selection.go.
	DefaultAudioLanguage string `yaml:"default_audio_language"`

	// Deinterlace names the filter an INTERLACED source is deinterlaced with, and `off`
	// (the default) means interlaced sources keep being skipped exactly as they always were.
	//
	// It is the one knob in this file that changes what the replacement IS. Every other one
	// moves a threshold, a codec or a stream selection; this one removes information the
	// source carried, so a replacement made under it is no longer the same content as the
	// source and Notices() says so out loud before the first file goes.
	//
	// Accepted values are `off`, `yadif`, `bwdif`, and either filter with an explicit mode
	// (`yadif=send_frame`). Only frame-rate-preserving modes run: a mode that emits one
	// frame per FIELD is refused at start and refused again before the encode, because it
	// changes the frame count that packet-count parity and duration parity are graded on.
	// See internal/deinterlace, which is the one place a value resolves to a filter.
	Deinterlace string `yaml:"deinterlace"`

	// MaxHeight is the OUTPUT height ceiling and DownscaleAck is the affirmation that
	// stands beside it. Both default to "no ceiling, not acknowledged", which is what this
	// tool did before either key existed: a replacement carries the source's own resolution.
	//
	// MaxHeight is the second knob in this file that changes what the replacement IS, and it
	// is the blunter of the two: a source taller than it is SCALED DOWN to it in the source's
	// own aspect ratio, so the pixels above that height are gone from the replacement and the
	// swap deletes the original. Notices() says so out loud before the first file goes.
	//
	// It may also be written inside a `library_roots` entry and inside one of that entry's
	// `rules`, which is what lets a 4K band be capped while an SD band is left alone. A
	// height this build cannot target - not a whole number, not positive, or ODD, which
	// 4:2:0 chroma subsampling has no representation for - is refused at start by name.
	//
	// DownscaleAck is NOT a second spelling of MaxHeight. With `undo_window_hours: 0` (the
	// default) a swap is FINAL, and a file that would be downscaled under that combination is
	// SKIPPED unless this key affirms it. See ceiling.go, which is the one place either value
	// resolves.
	MaxHeight    int   `yaml:"max_height"`
	DownscaleAck *bool `yaml:"downscale_acknowledged"`

	// LogLevel controls verbosity: debug|info|warn|error (default info).
	LogLevel string `yaml:"log_level"`

	// DryRun, when true, makes the tool report intended actions without changing
	// any file.
	DryRun bool `yaml:"dry_run"`

	// --- engine knobs (TRANSCODE-1) ---

	// VideoExts is the set of file extensions scanned. Load normalizes each entry to
	// a lowercase, dot-free token (so ".MKV", "MKV", and "mkv" are equivalent and a
	// natural leading dot is not silently un-matchable); the scan compares
	// case-insensitively against a file's dot-stripped extension.
	VideoExts []string `yaml:"video_exts"`
	// Encoder selects the encode path — one of the internal/encoder registry keys:
	// "cpu" (libx265/hevc, the archival default), "svtav1" (libsvtav1/av1, CPU),
	// "x264" (libx264/h264, CPU), or the hardware encoders "nvenc" (hevc_nvenc),
	// "av1_nvenc" (av1_nvenc), "qsv" (hevc_qsv), "vaapi" (hevc_vaapi), "amf" (hevc_amf),
	// "h264_nvenc", "h264_qsv", "h264_vaapi", "h264_amf", "av1_qsv", "av1_vaapi" and
	// "av1_amf" (each its own ffmpeg codec name) - all opt-in,
	// gated behind a runtime capability check (never assumed to work; see
	// internal/encoder.Available and cmd/holdfast's cmdRun). The raw ffmpeg -c:v
	// codec name (e.g. "libsvtav1") is also accepted as an alias.
	//
	// "auto" chooses per job among the hardware HEVC encoders the start-time probe found
	// usable (nvenc, qsv, vaapi, amf, in that order), for the job's own pixel format; where
	// none carries it, hw_fallback decides (docs/design/hardware.md#auto).
	Encoder string `yaml:"encoder"`
	// HWFallback is what a job does where its hardware encoder is missing or fails:
	// "skip" (the default) leaves the file as it is and encodes it with nothing else;
	// "software" encodes it with the software encoder of the same codec (cpu for the HEVC
	// encoders, svtav1 for av1_nvenc). A library root may override it. See
	// docs/design/hardware.md#fallback.
	HWFallback string `yaml:"hw_fallback"`
	// HWDecode is how a job's source is decoded: "software" (the default) by ffmpeg's
	// software decoders, as always; "hardware" on the vendor hardware of the job's hardware
	// encoder, with the frames downloaded to system memory before any filter or encoder
	// reads them. A job encoded in software decodes in software. A library root may override
	// it. See docs/design/hardware.md#decode.
	HWDecode string `yaml:"hw_decode"`
	// KeepBitDepth is whether `pixel_format: auto` keeps each source's own bit depth (an
	// 8-bit source encoded 8-bit, HEVC Main under libx265) rather than flooring it at 10 (HEVC
	// Main 10), which is the default. It never lowers a depth, so a 10-bit HDR source stays
	// 10-bit. It is refused beside a forced pixel_format. A library root may override it. See
	// docs/design/encode-plan.md#bit-depth.
	KeepBitDepth *bool `yaml:"keep_bit_depth"`
	// The audio keys, each off until configured and each overridable per library root: see
	// Profile and docs/design/audio.md.
	AudioReencode     string `yaml:"audio_reencode"`
	AudioCodec        string `yaml:"audio_codec"`
	AudioMonoKbps     int    `yaml:"audio_mono_kbps"`
	AudioStereoKbps   int    `yaml:"audio_stereo_kbps"`
	Audio51Kbps       int    `yaml:"audio_51_kbps"`
	Audio71Kbps       int    `yaml:"audio_71_kbps"`
	KeepOriginalAudio *bool  `yaml:"keep_original_audio"`
	AudioDownmix      string `yaml:"audio_downmix"`
	AudioLoudness     string `yaml:"audio_loudness"`
	// SubtitleSidecars is whether a job also copies its carried text subtitle streams to
	// sidecar files beside the replacement: "off" (the default) or "text". A library root may
	// override it. See docs/design/subtitles.md#sidecars.
	SubtitleSidecars string `yaml:"subtitle_sidecars"`
	// Crop is whether a job detects its source's black bars and cuts them away: "off" (the
	// default) or "auto". A library root may override it. See docs/design/crop.md#crop.
	Crop string `yaml:"crop"`
	// DolbyVisionP7 is what a job does to a Dolby Vision profile 7 source: "skip" (the
	// default) or "convert" to profile 8.1 before the encode. A library root may override it.
	// See docs/design/dynamic-hdr.md#profile-7.
	DolbyVisionP7 string `yaml:"dolby_vision_p7"`
	// X265OpenGOP is whether libx265 codes open GOPs (open-gop=1) or closed ones
	// (open-gop=0). nil - absent, the default - passes nothing, and libx265 keeps its own
	// default, which is open. Closed GOPs are what a media server's segmenter and a player
	// that starts decoding at a keyframe other than the first need: at an open GOP's CRA
	// keyframe the leading (RASL) pictures reference the GOP before it and must be dropped.
	// It is a libx265 parameter and no other encoder reads it; a root none of whose files
	// libx265 can encode refuses it at start. A library root may override it. See
	// docs/design/encode-plan.md#gop.
	X265OpenGOP *bool `yaml:"x265_open_gop"`
	// PlayabilityColdStarts is how many keyframes spread across an output are each decoded
	// from a cold start by the playability gate, which also decodes up to four times as many
	// keyframes followed by leading pictures; 0 turns cold starts off. nil is the default,
	// playability.DefaultColdStarts. PlayabilitySegments is whether the gate cuts the output
	// into HLS-style segments and decodes each on its own; nil is the default, true. A library
	// root may override either. See docs/design/swap.md#playability.
	PlayabilityColdStarts *int  `yaml:"playability_cold_starts"`
	PlayabilitySegments   *bool `yaml:"playability_segments"`
	// CRF is the software encoders' quality knob (lower = bigger/better): libx265's
	// and libsvtav1's constant rate factor, 0-51. Each hardware encoder's quality is
	// set on its own scale by Quality below, and a hardware encoder with no entry there
	// takes this value unchanged, as its -cq/-global_quality/-qp/-qp_i/-qp_p (see
	// internal/engine.videoArgs), which is what it always did.
	CRF int `yaml:"crf"`
	// Quality sets a hardware encoder's quality target on that encoder's OWN scale,
	// keyed by registry key (internal/encoder.QualityScale holds each scale, its
	// option and its sources):
	//
	//	nvenc      -cq, 1-51 (0 is NVENC's "automatic", not a target)
	//	av1_nvenc  -cq, 1-63
	//	qsv        -global_quality (ICQ), 1-51
	//	vaapi      -qp (constant QP), 1-52 (0 is VAAPI's "unset")
	//	amf        -qp_i and -qp_p under -rc cqp, 0-51
	//
	// cpu and svtav1 are set by crf and are refused here, as is any other key, and a
	// value outside its encoder's scale is refused by Validate naming the scale. An
	// ABSENT key inherits the job's effective crf unchanged, which keeps every
	// configuration written before this key byte-identical on the command line; that
	// crf must then lie on the encoder's scale, or the job is refused when its encode
	// plan is derived (crf 0 is off NVENC's and VAAPI's scales). Top-level only: a
	// library root or an encode profile cannot carry it. The environment sets one
	// entry as HOLDFAST_QUALITY_<KEY> (HOLDFAST_QUALITY_AV1_NVENC=30).
	Quality map[string]int `yaml:"quality"`
	// Preset is the encoder's speed/quality preset: a libx265 preset word for
	// "cpu" ("slow" etc.), or mapped to SVT-AV1's numeric 0-13 scale for "svtav1"
	// (see internal/engine.svtav1Preset). Ignored by the hardware encoders.
	Preset string `yaml:"preset"`
	// PixelFormat is the output pixel format. "auto" (default) derives it per
	// source - preserve chroma subsampling, floor bit-depth at 10, or keep the source's
	// depth under KeepBitDepth (see internal/hdr.DeriveOutputPixFmt); an exotic/unrecognized source pix_fmt is SKIPPED,
	// never silently subsampled. Any other value forces that pix_fmt for every
	// source (back-compat with TRANSCODE-1's fixed yuv420p10le behaviour).
	PixelFormat string `yaml:"pixel_format"`
	// ContainerExt is the output container extension. "source"/"auto" (default,
	// sentinels) match the SOURCE file's own extension (in-place transcode, e.g.
	// mp4 -> mp4) so a container whose stream types don't round-trip through a
	// different container (e.g. MP4 mov_text subtitles into MKV) isn't forced to
	// change. Any other value forces that extension for every source (TRANSCODE-1
	// behaviour) — the collision guard still applies whenever the effective
	// extension differs from the source's own.
	ContainerExt string `yaml:"container_ext"`
	// BitrateKbps selects TARGET-BITRATE rate control at this many kbps instead of
	// the quality target. 0 - the DEFAULT, and what an absent key resolves to -
	// keeps CRF/CQ/QP quality-target encoding, which is this tool's archival
	// posture and what every existing config gets unchanged.
	//
	// A positive value replaces the quality knob for the affected jobs: no -crf,
	// -cq, -global_quality or -qp is passed at all, because a rate control and a
	// quality target are two different instructions and passing both leaves which
	// one wins to the encoder. It is announced at startup as a NOTICE (see
	// Notices) rather than a warning: nothing about the no-loss gate changes, and
	// a rejected encode still leaves the source untouched.
	//
	// It is a whole number of kbps. A fraction, a word, a boolean, a list or the
	// key with no value is a startup REFUSAL naming the key and the offending
	// value (see requireWholeKbps), never a silently truncated bitrate; a negative
	// value is refused by Validate.
	BitrateKbps int `yaml:"bitrate_kbps"`
	// EncodeProfiles is an ORDERED list of named profiles, each with a match
	// over the source and overrides for the transcode settings above. The FIRST
	// profile whose match selects a source supplies that job's settings, overlaid
	// on the top-level ones; a later matching profile has no effect on that job,
	// and a setting the matching profile does not override keeps its top-level
	// value. A source no profile matches is transcoded under the top-level
	// settings - never skipped and never failed. Absent (the default) resolves
	// every job to exactly the top-level settings.
	//
	// A profile selects what the ENCODER PRODUCES and nothing else. There is
	// deliberately no per-profile VMAF threshold, undo window, retention or any
	// other safety-gate knob: a profile must never be able to move a gate that
	// decides whether a source is destroyed.
	EncodeProfiles []EncodeProfile `yaml:"encode_profiles"`
	// ScratchDir is the directory the encoder's working file is written to. Empty
	// - the DEFAULT, and what an absent key resolves to - writes it beside the
	// source, which is this tool's original behaviour.
	//
	// It never changes the SWAP. Whatever this is set to, the file the finalizing
	// rename reads is a temp in the SOURCE's own directory: an accepted encode is
	// copied back into that directory, proved to be the bytes the gates accepted,
	// made durable, and only then handed to the existing atomic same-directory
	// rename. Nothing is ever renamed or moved out of here onto a source.
	//
	// It is classified and reported at startup, and a missing, unwritable,
	// short-on-space or library-root-overlapping scratch directory REFUSES the run
	// before anything is encoded (see internal/startup). Storage that is not local
	// does not refuse here and needs no allow_non_local entry: nothing
	// irreversible happens in this directory.
	ScratchDir string `yaml:"scratch_dir"`
	// ScratchMinFreeGB is the free-space floor, in GiB (2^30 bytes), the scratch
	// directory's filesystem must clear at STARTUP. Default 50 - roughly one 4K
	// source and its encode - so the commonest way this feature fails (a cache
	// device with nothing left on it) is a refusal naming the path and the figures
	// rather than a library's worth of encodes dying at the write step. 0 disables
	// the floor.
	//
	// It is a floor and NOT a prediction: startup has no per-file size to check
	// against, so the per-job pre-encode check (which refuses a job whose source is
	// larger than the free space right then) is what backs it, and a filesystem
	// that fills from outside holdfast after a run begins produces an ordinary
	// encode failure, which already leaves the source untouched.
	ScratchMinFreeGB int `yaml:"scratch_min_free_gb"`
	// JobMinFreeGB is the free space, in GiB (2^30 bytes), every job leaves on the
	// filesystem its working file is written to: the scratch filesystem when scratch_dir
	// is set, the source's own otherwise. The per-job pre-check admits a job only where
	// the free space it reads covers the source's size AND this margin, so no job is
	// started on the strength of the last few bytes of a filesystem other programs (a
	// download client, a media server's database, the ledger itself) still need.
	// Default DefaultJobMinFreeGB; 0 admits a source exactly the size of the free space.
	//
	// It is a margin, not a reservation: each job still holds only its source's size in
	// the account the in-flight jobs share, and the margin is left once per filesystem,
	// not once per job. A job it refuses is SKIPPED under the mutable `no-room` guard and
	// offered again on the next scan, so a filesystem that has been cleared lets it
	// through with nothing to requeue.
	JobMinFreeGB int `yaml:"job_min_free_gb"`
	// MinBitrateKbps skips sources below this (re-encoding them only bloats). 0
	// disables the skip (but see the zero-vs-absent note above for YAML).
	MinBitrateKbps int `yaml:"min_bitrate_kbps"`
	// MinSavingsPercent requires output <= input*(1-this/100); 0 = strictly smaller.
	MinSavingsPercent int `yaml:"min_savings_percent"`
	// DurationToleranceSec is the max |out-in| duration drift accepted.
	DurationToleranceSec float64 `yaml:"duration_tolerance_sec"`
	// MaxFailures retries a failing file this many times before parking it.
	MaxFailures int `yaml:"max_failures"`
	// SkipHardlinked skips files with >1 hard link (an active seed/dup). A nil
	// pointer means the default (true); use HardlinkSkip() to read it.
	SkipHardlinked *bool `yaml:"skip_hardlinked"`

	// PreserveMtime carries the SOURCE's modification time onto the replacement the
	// swap publishes. A nil pointer means the default (TRUE); use
	// PreserveMtimeEnabled() to read it.
	//
	// It defaults ON because every neighbouring tool - cp -p, rsync -a, mv - preserves the
	// modification time across a replacement, so RESETTING it is the side effect (see
	// engine/metadata.go for what that costs a media server). The argument for OFF, that a
	// preserved mtime lies about when the bytes were written, is why the key exists.
	//
	// Preserving it is SAFE despite probe.Fingerprint being size:mtime. A swap always
	// changes the SIZE (the verify gate refuses an output that is not strictly smaller), so
	// the post-swap fingerprint still moves and a resume still reads the replacement as a
	// new file. With this key on the size is the whole of that guarantee, which is why the
	// engine asserts it rather than assuming it.
	PreserveMtime *bool `yaml:"preserve_mtime"`
	// preserveMtimeDefaulted records that Load filled preserve_mtime from the DEFAULT
	// layer: neither the file nor HOLDFAST_PRESERVE_MTIME wrote it. The resolved value
	// cannot say so - the default layer leaves the pointer non-nil - and Notices() owes
	// the operator which of the two it was.
	preserveMtimeDefaulted bool

	// StateDir holds the job store (jobs.db) + heartbeat (relative paths are
	// resolved by callers).
	StateDir string `yaml:"state_dir"`

	// HistoryRetentionRows bounds the ledger: the maximum number of terminal rows
	// (done/skipped/failed) the job store retains. 0 - the DEFAULT, and what an absent
	// key resolves to - disables retention entirely and keeps every row.
	//
	// It ships DISABLED and must stay that way. A prune is the one IRREVERSIBLE act in this
	// package's blast radius: it deletes audit history and no re-run recreates it, since a
	// later scan re-derives only the file's CURRENT state.
	//
	// The prune it enables cannot lower the published lifetime reclaimed total (a pruned
	// row's contribution is carried forward durably first) and cannot cause a file to be
	// encoded again: a terminal row is what holds that file out of the encoder, so a row is
	// only ever removed when the scan LISTED the directory its file should be in and the
	// file was not there. The ledger can therefore sit above this bound permanently. A
	// negative value, or one that is not a whole number of rows, is a startup REFUSAL.
	HistoryRetentionRows int `yaml:"history_retention_rows"`

	// UndoWindowHours is how many hours a swapped-out original is kept retrievable
	// (UNDO-6). 0 - the DEFAULT - disables the window, which is the configuration in
	// which a swap is final the microsecond it happens; `validate` and startup both
	// say so out loud.
	//
	// While the window is open the original is held by a SECOND HARD LINK to the same data,
	// so retention costs no space at the moment it is taken - but the space the swap
	// reclaimed is NOT returned until the window closes and the link is released. That is
	// the real cost of the setting, and why the reclaimed figure and the held figure are
	// reported separately.
	//
	// A source whose original cannot be retained is SKIPPED rather than swapped: the
	// window's promise is that a swap can be walked back.
	UndoWindowHours int `yaml:"undo_window_hours"`

	// UndoRetainUntilPlayed, when above 0, keeps a retained original past its undo window until
	// the playback evidence records a session on the swapped file past this fraction of it
	// (docs/undo.md#retain-until-played). 0 (default) = off: the original is released when the
	// window closes. Requires undo_window_hours and playback_source.
	UndoRetainUntilPlayed float64 `yaml:"undo_retain_until_played"`
	// UndoRetainCeilingHours is how long after the swap such an original is held at most,
	// played or not (default DefaultUndoRetainCeilingHours). It is at least undo_window_hours.
	UndoRetainCeilingHours int `yaml:"undo_retain_ceiling_hours"`
	// UndoRetainMinFreeGB is the free space, in GiB, below which the originals held past their
	// window on a filesystem are released oldest first until it is back above it. 0 (default) =
	// no floor. Originals still inside their window are never released by it.
	UndoRetainMinFreeGB int `yaml:"undo_retain_min_free_gb"`

	// AllowNonLocal opts specific paths in to running on storage holdfast could not
	// positively identify as local (FILESYSTEM-1). The no-loss contract is stated for a
	// local filesystem (see internal/startup), and a run whose library roots, state
	// directory or any filesystem mounted beneath a root is NOT local is refused unless the
	// operator has said so here.
	//
	// It is per PATH and never a global switch, so opting the state directory in does not
	// quietly opt a NAS mount inside the library in too. Each entry must name a configured
	// library root, the state directory, or a path spelled beneath a configured library root
	// AS CONFIGURED; anything else is a refusal, never a silently ignored line. It never
	// permits a path holdfast cannot INSPECT.
	AllowNonLocal []string `yaml:"allow_non_local"`

	// --- VMAF perceptual-quality gate (TRANSCODE-4) ---

	// VmafEnable turns on the perceptual VMAF accept/reject gate (default true). When
	// enabled and libvmaf is unavailable, an encode is REJECTED (never accept an
	// unmeasured output).
	VmafEnable *bool `yaml:"vmaf_enable"`
	// MinVmaf is the pooled harmonic-mean VMAF below which an encode is rejected
	// (0-100; default 95). It is an AVERAGE, and an average hides local damage:
	// Netflix documents that mean pooling "has the risk of hiding poor quality
	// frames", and the harmonic mean is only a weak correction. Measured against
	// this default, ~1% of frames can collapse to VMAF ~35 and the pooled mean
	// still clears 95 — in a 2-hour film that is over a minute of destroyed video
	// passing the gate. MinVmaf is therefore NOT sufficient on its own; the
	// worst-frame floor below is what bounds local damage. Do not disable it.
	MinVmaf float64 `yaml:"min_vmaf"`
	// VmafMinPool is the worst-frame floor: an encode is rejected when its worst
	// (sub)sampled frame VMAF (libvmaf's `min` pool) falls below it. Default 60.
	//
	// This is the gate that catches a locally-broken encode: a short destroyed segment
	// inside an otherwise-clean file, which every structural check passes and which the
	// pooled mean averages away.
	//
	// It is the raw minimum, deliberately, and NOT a low-percentile statistic. A percentile
	// tolerates a FRACTION of frames, but a segment small enough to sneak past the mean gate
	// is by construction a small fraction, so a percentile floor tolerates exactly the
	// damage the mean already does, and its blind spot GROWS with runtime. That is measured,
	// not argued: vmaf.TestPoolingStatistic_OnlyRawMinSeesSubOnePercentDamage destroys 1 of
	// 240 frames and shows the harmonic mean (~99) and the 1st percentile (~98) both blind
	// while the raw min reads ~43, and it reds if the reasoning stops holding.
	//
	// 0 disables the floor, restoring the mean-only gate and its blind spot; `validate`
	// warns when you do. The floor only ever REJECTS, so it can cost a wasted encode and
	// never an original.
	VmafMinPool float64 `yaml:"vmaf_min_pool"`
	// VmafMinChroma is the CHROMA floor, in dB: an encode is rejected when the worst
	// (sub)sampled frame's PSNR over the chroma planes - the worse of Cb and Cr -
	// falls below it. Default 30.
	//
	// It exists because the VMAF model above is LUMA-ONLY, and so is every structural gate:
	// an output whose colour planes have been flattened or desaturated decodes perfectly and
	// scores as well on VMAF as a faithful encode. Before this floor existed the source was
	// then deleted. Measured on real libvmaf, a 15% desaturation leaves the pooled harmonic
	// mean at ~99 and the worst frame at ~97, clear of BOTH luma floors, while chroma PSNR
	// falls to ~26 dB from the ~40 dB a faithful encode records.
	//
	// The default of 30 dB sits in that measured gap, and the metric and the raw-min pooling
	// are chosen for the reasons vmaf.Result gives. Rejecting a good encode costs a wasted
	// encode and keeps the source; accepting a bad one deletes an original.
	//
	// 0 disables the floor, leaving chroma damage UNGUARDED; `validate` warns when you do.
	// Range 0-100 (dB); libvmaf caps PSNR well below 100 in practice.
	VmafMinChroma float64 `yaml:"vmaf_min_chroma"`
	// VmafSubsample is the frame-sampling interval for VMAF (>=1; 1 = every frame;
	// higher is cheaper but less precise). VMAF is a second full decode, so large
	// libraries may raise this.
	//
	// It WEAKENS THE WORST-FRAME FLOOR: only sampled frames are measured, so a
	// damaged frame that is never sampled is never seen, and VmafMinPool degrades
	// from a guarantee into a sample. `validate` warns when this is > 1.
	VmafSubsample int `yaml:"vmaf_subsample"`
	// VmafModel selects the libvmaf model: "auto" (default) picks vmaf_4k for output
	// height > 1440 else the HD model; any other value is passed through as the model
	// version/spec.
	VmafModel string `yaml:"vmaf_model"`

	// --- worker pool (TRANSCODE-5) ---

	// Workers is how many files this process encodes itself at once, across every route
	// that feeds the engine (the scan, targeted submissions and the watch).
	// 0 (absent/default) means 1 - the original sequential behaviour. Raising it is an
	// explicit opt-in. Use EffectiveWorkers() to read the resolved value.
	//
	// The file and HOLDFAST_WORKERS may also say `auto`, which is not a number and so is
	// not decoded into this field: Load sets WorkersAuto instead and leaves this 0.
	Workers int `yaml:"workers"`
	// WorkersAuto is `workers: auto`: the pool is sized from the CPU quota this process
	// runs under, max(1, floor(Q / cores_per_worker)) capped at 1024 (see workers.go). It
	// is resolved once by Load; WorkerPlan() is the account of the resolution.
	WorkersAuto bool `yaml:"-"`
	// CoresPerWorker is the CPUs of quota one worker is sized for when workers is `auto`
	// (default 16, range 1-1024, whole numbers only). It has no effect otherwise, and
	// Notices() says so when it is written beside a numeric workers. Like workers it
	// describes the process, so a library_roots entry naming it is refused. A Config
	// assembled by hand that carries 0 uses the default.
	CoresPerWorker int `yaml:"cores_per_worker"`
	// coresPerWorkerSet records that the file or the environment WROTE cores_per_worker,
	// which the resolved value cannot say once the defaults layer has filled it.
	coresPerWorkerSet bool
	// autoPlan is `workers: auto` as Load resolved it, once; the zero value everywhere else.
	autoPlan WorkerPlan

	// X265CPUs is the whole-CPU budget ONE libx265 encode is sized for: its worker-pool
	// size, and the frame-thread count derived from it (internal/encoder.X265ParallelismFor).
	// 0 (absent/default) derives the budget from the CPU bandwidth limit of the process's
	// own cgroup at start, and passes nothing where there is no limit, leaving libx265's own
	// defaults in force. A positive value wins over the cgroup reading.
	//
	// It describes the PROCESS, not a library: it is refused inside a library_roots entry
	// and is not a profile knob, so changing it moves no root's profile digest and re-opens
	// no terminal row. It is per encode and never divided by Workers. Range 0-1024, whole
	// numbers only; anything else refuses to load.
	X265CPUs int `yaml:"x265_cpus"`

	// QueueOrder is the order a scan offers its candidate files to those workers in:
	// path (the default), largest, smallest, newest or oldest. It decides SEQUENCE and
	// never membership. Read the resolved value through EffectiveQueueOrder(), which
	// answers `path` for a Config that carries none; see queueorder.go.
	QueueOrder string `yaml:"queue_order"`

	// --- server / API (TRANSCODE-7, `holdfast serve`) ---

	// ServerAddr is the host:port the `serve` HTTP API binds to. Default
	// "127.0.0.1:8080" — LOCALHOST by design (fail-safe: the control surface is not
	// exposed to the network unless the operator opts in, then fronts it with a
	// reverse proxy). An empty value is treated as the default by `serve` (never a
	// bare ":8080" all-interfaces bind by accident).
	ServerAddr string `yaml:"server_addr"`
	// ServerAuthToken is a SECRET REFERENCE (secrets K1), not a token: it names where
	// the bearer token required on the MUTATING endpoints (rescan/pause/resume) lives,
	// and the value is resolved at the point of use and never stored here. Empty
	// (default) DISABLES those endpoints entirely - remote control is off until a
	// reference is configured (fail-safe). Read endpoints never require it.
	//
	// A literal token here, or in HOLDFAST_SERVER_AUTH_TOKEN, is a startup REFUSAL. See
	// SecretRefs and internal/secret for the accepted forms and why there is no env: one.
	ServerAuthToken string `yaml:"server_auth_token"`
	// ServerReadToken is a SECRET REFERENCE (secrets K1), not a token: it names where the
	// bearer token required on the READ endpoints under /api lives, and the value is
	// resolved at the point of use and never stored here. Empty (default) leaves the read
	// API OPEN, which is every existing install's behaviour and is why the default cannot
	// change: a key that gated on upgrade would lock out every client that never sent a
	// credential.
	//
	// It is a SECOND, INDEPENDENT key rather than a widening of ServerAuthToken because
	// reading every media path in a library and starting a scan are different
	// permissions, and an operator who wants a read-only client behind their proxy
	// must not have to hand out the control token to get one. The control token is
	// accepted on the read endpoints too: one Authorization header cannot carry two
	// values, so the more privileged holder would otherwise be locked out of the less
	// privileged surface. The reverse never holds - a read token buys no mutation.
	//
	// It does NOT gate the ROOT PATH or /metrics. The root serves the web UI's page
	// to a request that asks for HTML and a plain-text page otherwise, with the AGPL section
	// 13 source offer either way; the page's static files under /assets/ are open too, and it holds no library datum for a credential to protect.
	// /metrics is governed by metrics_enable alone and its exposition names no file. Both
	// are stated by ReadSurfaceNotices when `serve` starts rather than left for an operator
	// to discover.
	//
	// A literal token here, or in HOLDFAST_SERVER_READ_TOKEN, is a startup REFUSAL, for
	// the same reason the control token's is: a credential in holdfast's environment is
	// inherited by every ffmpeg child it starts. See SecretRefs and internal/secret.
	ServerReadToken string `yaml:"server_read_token"`
	// ScanIntervalSec, when > 0, makes `serve` re-scan the library every N seconds
	// (in addition to an initial scan on startup and manual rescans via the API).
	// 0 (default) = no periodic scan: `serve` scans once on startup and thereafter
	// only when the API is asked to.
	ScanIntervalSec int `yaml:"scan_interval_sec"`

	// --- observability + host-fair scheduling (TRANSCODE-8, `serve` only) ---

	// MetricsEnable exposes Prometheus metrics at /metrics (default true). Metrics
	// are read-only instrumentation — best-effort, never affecting file handling.
	MetricsEnable bool `yaml:"metrics_enable"`
	// NotifyURL is a SECRET REFERENCE (secrets K1) naming where the shoutrrr service URL
	// lives - a shoutrrr URL carries its credential in its userinfo, host, path or query,
	// so the whole URL is the secret. Empty (default) disables notifications. A literal
	// URL here, or in HOLDFAST_NOTIFY_URL, is a startup REFUSAL.
	NotifyURL string `yaml:"notify_url"`
	// RunWindow is a daily host-fair window "HH:MM-HH:MM" (local time) during which
	// new work may start; empty (default) = always. Outside it, `serve` stops feeding
	// NEW files (an in-flight encode always finishes) — scheduling only DELAYS work.
	RunWindow string `yaml:"run_window"`
	// MaxLoad is a per-core 1-minute load-average cap; while the host is above it,
	// `serve` stops feeding new files. 0 (default) disables the check.
	MaxLoad float64 `yaml:"max_load"`
	// TautulliURL + TautulliAPIKey enable an optional Plex-aware pause: while Tautulli
	// reports an active stream, `serve` stops feeding new files. Both must be set to
	// enable it (default off). A Tautulli outage fails OPEN (never halts transcoding).
	//
	// TautulliURL is NOT a secret and stays a plain address. TautulliAPIKey is a SECRET
	// REFERENCE (secrets K1): a literal key here, or in HOLDFAST_TAUTULLI_API_KEY, is a
	// startup REFUSAL.
	TautulliURL    string `yaml:"tautulli_url"`
	TautulliAPIKey string `yaml:"tautulli_api_key"`
	// TautulliPause says whether a configured Tautulli pauses new work while anything streams.
	// nil and true (the default) do, as they always have; false keeps the Tautulli client for
	// playback evidence alone, so `playback_source: tautulli` does not also pause reclamation
	// every evening someone watches. See TautulliPauseEnabled.
	TautulliPause *bool `yaml:"tautulli_pause"`

	// --- the library health sweep (`serve` only; docs/design/health-sweep.md) ---

	// HealthSweepIntervalHours, when > 0, makes `serve` fully decode every source the
	// enumeration offers every N hours, measured from the end of the previous sweep, and
	// report what it found. 0 (default) = no sweep. It never changes a file.
	HealthSweepIntervalHours int `yaml:"health_sweep_interval_hours"`
	// HealthSweepWorkers is how many sweep decodes run at once (default 1).
	HealthSweepWorkers int `yaml:"health_sweep_workers"`

	// --- playback evidence (`serve` only; docs/design/playback-evidence.md) ---

	// PlaybackSource, when "tautulli", makes `serve` read Tautulli's session history every
	// PlaybackPollMinutes and tie each session played on a swapped file to that file, so a
	// replacement that stalls for real viewers is reported. "" (default) = off. It reports
	// only: nothing is restored, re-encoded or released on the strength of it.
	PlaybackSource string `yaml:"playback_source"`
	// PlaybackPollMinutes is the time between two polls (default 15).
	PlaybackPollMinutes int `yaml:"playback_poll_minutes"`
	// PlaybackPlayedFraction is the fraction of a file a session must reach to count as
	// played through (default 0.9).
	PlaybackPlayedFraction float64 `yaml:"playback_played_fraction"`

	// --- the media-server clients (docs/design/media-clients.md, docs/post-swap-hook.md) ---

	// RadarrURL + RadarrAPIKey, SonarrURL + SonarrAPIKey and PlexURL + PlexToken each enable
	// one target, and only when BOTH are set (default off). After a swap an enabled Radarr or
	// Sonarr is asked to rescan the one movie or series that owns the file's directory, and an
	// enabled Plex is asked for a partial scan of that directory; an enabled Plex is also asked
	// which files are being played, and a file being played is not replaced until it stops.
	//
	// Each address is NOT a secret and stays plain. Each credential is a SECRET REFERENCE
	// (secrets K1): a literal here, or in its HOLDFAST_* variable, is a startup REFUSAL.
	//
	// Each path map translates holdfast's view of the library to that target's (see PathMap).
	// It is written in the file only: a path map has no environment form.
	RadarrURL     string  `yaml:"radarr_url"`
	RadarrAPIKey  string  `yaml:"radarr_api_key"`
	RadarrPathMap PathMap `yaml:"radarr_path_map"`
	SonarrURL     string  `yaml:"sonarr_url"`
	SonarrAPIKey  string  `yaml:"sonarr_api_key"`
	SonarrPathMap PathMap `yaml:"sonarr_path_map"`
	PlexURL       string  `yaml:"plex_url"`
	PlexToken     string  `yaml:"plex_token"`
	PlexPathMap   PathMap `yaml:"plex_path_map"`

	// JellyfinURL + JellyfinAPIKey enable the Jellyfin target, only when
	// BOTH are set (default off), on the same terms as Plex: after a swap Jellyfin is told the
	// file's directory changed, and a file Jellyfin is playing is not replaced until it stops.
	// With Plex and Jellyfin both enabled a file either of them is playing is held.
	JellyfinURL     string  `yaml:"jellyfin_url"`
	JellyfinAPIKey  string  `yaml:"jellyfin_api_key"`
	JellyfinPathMap PathMap `yaml:"jellyfin_path_map"`

	// WebhookToken is a SECRET REFERENCE (secrets K1) to the one credential the Sonarr and
	// Radarr webhook intake accepts (docs/design/media-clients.md#webhook-intake). Empty
	// (default) leaves both intake endpoints answering 403. It authorises those two endpoints
	// and nothing else, and no other credential is accepted on them. A literal here, or in
	// HOLDFAST_WEBHOOK_TOKEN, is a startup REFUSAL.
	WebhookToken string `yaml:"webhook_token"`

	// --- worker nodes (docs/design/nodes.md) ---

	// NodeToken is a SECRET REFERENCE (secrets K1) to the one credential the lease
	// endpoints under /api/node/v1 accept, and the credential a `holdfast worker` presents.
	// Empty (default) leaves nodes OFF: no lease is granted and the endpoints answer 403. It
	// can lease a job and upload its output and nothing else, and no other credential is
	// accepted there. A literal here, or in HOLDFAST_NODE_TOKEN, is a startup REFUSAL.
	NodeToken string `yaml:"node_token"`
	// NodeLeaseTTLSec is how long a lease lives without a heartbeat (default 60, ASSUMED);
	// a node heartbeats every quarter of it.
	NodeLeaseTTLSec int `yaml:"node_lease_ttl_sec"`
	// NodeMaxLeases caps the live leases across every node (default 4, ASSUMED), and
	// NodeMaxLeasesPerNode those one node holds (default 1, ASSUMED).
	NodeMaxLeases        int `yaml:"node_max_leases"`
	NodeMaxLeasesPerNode int `yaml:"node_max_leases_per_node"`
	// NodeMaxTransfers caps the uploads in flight across every node (default 2, ASSUMED).
	NodeMaxTransfers int `yaml:"node_max_transfers"`
	// NodeGateSlots is how many node outputs the server gates at once (default 1, ASSUMED).
	NodeGateSlots int `yaml:"node_gate_slots"`

	// WorkerServer is the address of the server a `holdfast worker` leases from, and
	// WorkerName the name it gives. WorkerSlots is how many encodes it runs at once
	// (default 1). WorkerPathMap translates the server's view of the library to this
	// worker's mounts (see PathMap; written in the file only), and WorkerWorkDir is where
	// the worker writes an encode before it uploads it.
	WorkerServer  string  `yaml:"worker_server"`
	WorkerName    string  `yaml:"worker_name"`
	WorkerSlots   int     `yaml:"worker_slots"`
	WorkerPathMap PathMap `yaml:"worker_path_map"`
	WorkerWorkDir string  `yaml:"worker_work_dir"`
	// WorkerMode is how the worker reaches a leased source: `mapped` (the default), through
	// its own mount of the library and WorkerPathMap, or `http`, downloaded from the server
	// on the lease (docs/design/nodes.md#http-mode). An http worker has no mount, no path
	// map and no library root of its own.
	WorkerMode string `yaml:"worker_mode"`
	// WorkerInsecureHTTP lets the worker speak plain http:// to a server that is not
	// loopback. The node credential, and in http mode the media, then cross the network in
	// cleartext, which the worker says at warn level at every start
	// (docs/design/nodes.md#transport). With https or a loopback server it does nothing.
	WorkerInsecureHTTP bool `yaml:"worker_insecure_http"`
	// WorkerTLSCA is a plain path to a PEM bundle of certificates the worker trusts IN
	// ADDITION to the system roots, for a server whose certificate is private. It is a
	// path to public certificates and not a credential. There is no key that switches
	// certificate verification off.
	WorkerTLSCA string `yaml:"worker_tls_ca"`

	// ServerTLSCert is a plain path to the PEM certificate chain `serve` presents, and
	// ServerTLSKey a SECRET REFERENCE (secrets K1) to its PEM private key. Both or neither:
	// with both set `serve` listens with TLS, with neither it listens exactly as before
	// (docs/design/nodes.md#transport). A literal key here, or in HOLDFAST_SERVER_TLS_KEY,
	// is a startup REFUSAL.
	ServerTLSCert string `yaml:"server_tls_cert"`
	ServerTLSKey  string `yaml:"server_tls_key"`
}

// SecretBearingKeys is the closed list of configuration keys whose value is a credential,
// in the order SecretRefs reports them. Every one of them carries a REFERENCE (secrets
// K1); `tautulli_url` and `server_addr` are addresses, not credentials, and are not here.
//
// `server_read_token` is on this list for the same reason the control token is, and not
// as a formality: it is a bearer credential, so a literal one written into the file or
// into HOLDFAST_SERVER_READ_TOKEN would be readable from every ffmpeg child's
// /proc/<pid>/environ. Membership here is what makes that a startup refusal, and it is
// what the AC-7 suite in cmd/holdfast enumerates, so a key added here is graded by the
// literal-refusal cases without being named in them.
//
// The four media-server credentials (`radarr_api_key`, `sonarr_api_key`, `plex_token`,
// `jellyfin_api_key`) are here on the same terms: each is sent in a request header and never
// in a URL, and a literal one would be inherited by every ffmpeg child.
//
// `webhook_token` is the credential a Sonarr or Radarr Webhook connection presents to the
// intake endpoints. It is a bearer credential like the two server tokens, and is here for the
// reason they are.
//
// `node_token` is the credential a worker node presents to the lease endpoints, and the one
// a `holdfast worker` reads to present it. It is a bearer credential too, and a worker runs
// ffmpeg children of its own.
//
// `server_tls_key` is the private key of the certificate `serve` presents. It is not a
// bearer token, and it is here on the same terms: whoever reads it can stand in for the
// server, and a literal PEM block in the file or in HOLDFAST_SERVER_TLS_KEY would be
// readable from every ffmpeg child. `server_tls_cert` is a path to public certificates and
// is not here.
var SecretBearingKeys = []string{"server_auth_token", "server_read_token", "notify_url", "tautulli_api_key",
	radarrAPIKeyKey, sonarrAPIKeyKey, plexTokenKey, jellyfinAPIKeyKey, webhookTokenKey, nodeTokenKey, serverTLSKeyKey}

// SecretRefs parses every secret-bearing key into a reference, and is the ONE place
// that reading happens: Validate calls it so every subcommand refuses a literal at start,
// and the start-time resolution in cmd/holdfast calls it so neither can be looking at a
// different set of keys than the other.
//
// It returns the first refusal, which for a pasted credential is a *secret.ErrLiteral
// naming the key and how to convert it, with no part of the value in the message.
func (c *Config) SecretRefs() ([]secret.Ref, error) {
	raw := []string{c.ServerAuthToken, c.ServerReadToken, c.NotifyURL, c.TautulliAPIKey,
		c.RadarrAPIKey, c.SonarrAPIKey, c.PlexToken, c.JellyfinAPIKey, c.WebhookToken, c.NodeToken, c.ServerTLSKey}
	refs := make([]secret.Ref, 0, len(SecretBearingKeys))
	for i, key := range SecretBearingKeys {
		r, err := secret.ParseRef(key, raw[i])
		if err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, nil
}

// SecretRef is one key's reference. It panics on an unknown key rather than returning a
// zero one, because every caller is naming a constant from SecretBearingKeys.
func (c *Config) SecretRef(key string) secret.Ref {
	refs, err := c.SecretRefs()
	if err != nil {
		return secret.Ref{}
	}
	for _, r := range refs {
		if r.Key() == key {
			return r
		}
	}
	panic("config: no secret-bearing key named " + key)
}

// EffectiveServerAddr returns the bind address `serve` should use, defaulting an
// empty ServerAddr to the localhost default rather than a bare ":8080" (which would
// listen on every interface). This keeps "unset" and "explicitly empty" both safe.
func (c *Config) EffectiveServerAddr() string {
	if strings.TrimSpace(c.ServerAddr) == "" {
		return defaultServerAddr
	}
	return c.ServerAddr
}

// isLoopbackBind reports whether a resolved host:port binds ONLY the loopback interface,
// which is the whole of what protects an ungated read API on the shipped defaults.
//
// It answers about the HOST half, because that is what decides reachability: "127.0.0.1",
// any other 127.0.0.0/8 literal, "::1" and the name "localhost" are loopback, and an
// EMPTY host is not - `:8080` binds every interface, which is the one spelling that reads
// like a local default and is not one.
//
// Everything it cannot resolve to a loopback address is reported as NOT loopback,
// including a malformed address and a hostname other than localhost. That direction is
// deliberate: the answer feeds a notice about an exposed library, and being told about an
// exposure that turned out to be local costs a line of startup output, while the silence
// on the other side costs every media path in the library. A hostname is not resolved
// here either - `validate` must not depend on a resolver, and a name that resolves to a
// loopback address today is a DNS change away from not doing so.
func isLoopbackBind(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// EffectiveWorkers returns the number of workers to run, defaulting 0 (absent) or
// a negative value to 1 - matching the pre-TRANSCODE-5 sequential behaviour. Under
// `workers: auto` it is the count WorkerPlan resolved from the CPU quota.
func (c *Config) EffectiveWorkers() int {
	if c.WorkersAuto {
		return c.WorkerPlan().Workers
	}
	return c.numericWorkers()
}

// RetentionEnabled reports whether a bounded ledger is configured. It is false for the
// shipped default (0) and for an absent key, which is what makes "keep every row" the
// behaviour an operator gets without asking for anything.
func (c *Config) RetentionEnabled() bool { return c.HistoryRetentionRows > 0 }

// UndoEnabled reports whether the undo window is open at all. It is the single
// reading of "is 0 the disabled sentinel", so the engine, the CLI and the warning
// cannot disagree about what the default means.
func (c *Config) UndoEnabled() bool { return c.UndoWindowHours > 0 }

// UndoWindow is how long a retained original is kept. Zero when the window is
// disabled, which no caller should reach - UndoEnabled gates them all.
func (c *Config) UndoWindow() time.Duration {
	if !c.UndoEnabled() {
		return 0
	}
	return time.Duration(c.UndoWindowHours) * time.Hour
}

// VmafGate reports whether the VMAF gate is enabled, defaulting to true when unset.
func (c *Config) VmafGate() bool { return vmafGate(c.VmafEnable) }

// HardlinkSkip reports whether hard-linked sources are skipped, defaulting to true
// when unset (nil). Skipping them is the safe default — replacing a hard-linked
// seed via rename would break the link and reclaim nothing.
func (c *Config) HardlinkSkip() bool { return hardlinkSkip(c.SkipHardlinked) }

// preserveMtimeKey is the one place the modification-time key is spelled. knownKeys,
// defaultLayer and the struct tag all read it from here, so a rename cannot leave one of
// them behind.
const preserveMtimeKey = "preserve_mtime"

// deinterlaceKey is the one place the deinterlace key is spelled: knownKeys, defaultLayer,
// profileKnobs and the decision-input token all read it from here.
const deinterlaceKey = "deinterlace"

// DeinterlaceFilter is the filter this configuration's TOP LEVEL would deinterlace with,
// and ok reports whether the value resolves at all. It is the top-level reading; a file is
// decided by its own root's profile (see Profile.DeinterlaceFilter), which is what the
// engine asks.
func (c *Config) DeinterlaceFilter() (deinterlace.Filter, bool) {
	return deinterlace.Lookup(c.Deinterlace)
}

// PreserveMtimeEnabled reports whether the swap carries the source's modification time
// onto the replacement, defaulting to TRUE when unset (nil). It is the single reading of
// that default, so the engine, the loader and the documentation cannot disagree about what
// an absent key means - and a Config built in Go rather than loaded from a file reads as
// the SHIPPED default rather than as the struct zero.
func (c *Config) PreserveMtimeEnabled() bool { return c.PreserveMtime == nil || *c.PreserveMtime }

// PreserveMtimeExplicit reports whether the configuration file or HOLDFAST_PRESERVE_MTIME
// wrote preserve_mtime, as against the shipped default supplying it. A Config built in Go
// reads as explicit exactly when the field was set.
func (c *Config) PreserveMtimeExplicit() bool {
	return c.PreserveMtime != nil && !c.preserveMtimeDefaulted
}

// preserveMtimeNotice is the ONE statement of the effective preserve_mtime choice, made for
// every configuration: the key has no silent setting, because each value hides a swap from
// something - a preserved time from a tool that reads only the time, a fresh one from
// nothing but at the cost of a media server's ordering. It is a NOTICE on this file's own
// rule: no gate is weakened under either value. The default was kept at true by the
// owner's decision; docs/docker.md#swap-metadata states both settings in full.
func (c *Config) preserveMtimeNotice() string {
	source := "the default: neither the configuration file nor " + envPrefix + "PRESERVE_MTIME sets it"
	if c.PreserveMtimeExplicit() {
		source = "set explicitly, by the configuration file or " + envPrefix + "PRESERVE_MTIME; the default is true"
	}
	if c.PreserveMtimeEnabled() {
		return preserveMtimeKey + " is true (" + source + ") - a swapped file KEEPS ITS SOURCE'S MODIFICATION TIME, " +
			"so a tool that detects change by modification time alone WILL NOT SEE A SWAP, although every byte of " +
			"the file is different. A tool that compares size as well sees every swap, because a swap always " +
			"makes the file strictly smaller. Set " + preserveMtimeKey + ": false to publish each replacement " +
			"with a fresh modification time instead; docs/docker.md#swap-metadata states what each setting costs."
	}
	return preserveMtimeKey + " is false (" + source + ") - a swapped file gets a FRESH MODIFICATION TIME, " +
		"so a media server's \"Recently Added\" and its date-based sorts MOVE WITH EVERY SWAP, and a first pass " +
		"over a library reads as the whole library arriving at once. Once a file's undo window has closed " +
		"nothing puts the source's time back. Set " + preserveMtimeKey + ": true to carry the source's time " +
		"onto each replacement instead; docs/docker.md#swap-metadata states what each setting costs."
}

// ContainerMatchesSource reports whether ContainerExt is the "match the source"
// sentinel ("source"/"auto"/"") rather than a forced extension.
func (c *Config) ContainerMatchesSource() bool { return containerMatchesSource(c.ContainerExt) }

// PixelFormatAuto reports whether PixelFormat is the "derive per source" sentinel
// ("auto"/"") rather than a forced pixel format.
func (c *Config) PixelFormatAuto() bool { return pixelFormatAuto(c.PixelFormat) }

// The four sentinel readings, as free functions, because a top-level value and a
// resolved per-root profile must read them identically or the same YAML would mean two
// things depending on which spelling of an entry it was written under.

func vmafGate(p *bool) bool { return p == nil || *p }

func hardlinkSkip(p *bool) bool { return p == nil || *p }

func containerMatchesSource(ext string) bool {
	switch ext {
	case "source", "auto", "":
		return true
	default:
		return false
	}
}

func pixelFormatAuto(format string) bool {
	switch format {
	case "auto", "":
		return true
	default:
		return false
	}
}

// TopLevelProfile is the profile a root with no overrides of its own resolves to: the
// top-level value of every overridable knob. It is the middle of the three layers, and
// the whole of what a flat library_roots list has ever meant.
//
// TestProfileKnobSetIsClosedAndSingleSourced proves, field by field, that this copies
// every knob in profileKnobs from the identically-tagged Config field - so a knob added
// to Profile and forgotten here is a red test rather than a root that silently inherits
// a zero.
func (c *Config) TopLevelProfile() Profile {
	return Profile{
		Encoder:              c.Encoder,
		CRF:                  c.CRF,
		Preset:               c.Preset,
		PixelFormat:          c.PixelFormat,
		ContainerExt:         c.ContainerExt,
		MinBitrateKbps:       c.MinBitrateKbps,
		MinSavingsPercent:    c.MinSavingsPercent,
		SkipHardlinked:       c.SkipHardlinked,
		VmafEnable:           c.VmafEnable,
		MinVmaf:              c.MinVmaf,
		VmafMinPool:          c.VmafMinPool,
		VmafMinChroma:        c.VmafMinChroma,
		VmafSubsample:        c.VmafSubsample,
		VmafModel:            c.VmafModel,
		AudioLanguages:       c.AudioLanguages,
		SubtitleLanguages:    c.SubtitleLanguages,
		KeepCommentary:       c.KeepCommentary,
		RemuxOnly:            c.RemuxOnly,
		DefaultAudioLanguage: c.DefaultAudioLanguage,
		Deinterlace:          c.Deinterlace,
		MaxHeight:            c.MaxHeight,
		DownscaleAck:         c.DownscaleAck,
		HWFallback:           c.HWFallback,
		HWDecode:             c.HWDecode,
		KeepBitDepth:         c.KeepBitDepth,
		AudioReencode:        c.AudioReencode,
		AudioCodec:           c.AudioCodec,
		AudioMonoKbps:        c.AudioMonoKbps,
		AudioStereoKbps:      c.AudioStereoKbps,
		Audio51Kbps:          c.Audio51Kbps,
		Audio71Kbps:          c.Audio71Kbps,
		KeepOriginalAudio:    c.KeepOriginalAudio,
		AudioDownmix:         c.AudioDownmix,
		AudioLoudness:        c.AudioLoudness,
		SubtitleSidecars:     c.SubtitleSidecars,
		Crop:                 c.Crop,
		DolbyVisionP7:        c.DolbyVisionP7,
		X265OpenGOP:          c.X265OpenGOP,

		PlayabilityColdStarts: c.PlayabilityColdStarts,
		PlayabilitySegments:   c.PlayabilitySegments,
	}
}

// RootProfiles is the resolved roots this configuration decides files with, and it is
// the ONE reading of that - Validate, Warnings, the startup preflights and the engine
// all go through it, so none of them can be looking at a different set of profiles than
// the others.
//
// Load populates Roots, so this returns exactly what the inheritance produced. A Config
// assembled by hand (the engine's own tests, and any caller that builds a struct rather
// than reading a file) carries none, and one root per LibraryRoots entry is derived from
// the top-level values instead: the same profile for every root, which is precisely the
// behaviour of every configuration written before profiles existed.
func (c *Config) RootProfiles() []Root {
	if len(c.Roots) > 0 {
		return c.Roots
	}
	top := c.TopLevelProfile()
	filters := c.TopLevelFilters()
	roots := make([]Root, 0, len(c.LibraryRoots))
	for _, r := range c.LibraryRoots {
		roots = append(roots, Root{Path: r, Clean: filepath.Clean(r), Profile: top, Filters: filters})
	}
	return roots
}

// RootFor returns the root p lies under, and whether there is one. Nested roots are
// refused at validate time, so at most one root can ever contain a path and the answer
// needs no precedence rule for a reader to check.
func (c *Config) RootFor(p string) (Root, bool) {
	for _, r := range c.RootProfiles() {
		if r.Contains(p) {
			return r, true
		}
	}
	return Root{}, false
}

// ErrNoConfig is returned by Load when the path is empty.
var ErrNoConfig = errors.New("no config path provided")

// Load builds the effective config from three layers, later overriding earlier:
// built-in defaults ← the YAML file at path ← the environment (HOLDFAST_*). It
// does NOT validate — callers run Validate() explicitly so `validate` and `run`
// share one code path. Unknown top-level keys in the file are rejected (a typo is a
// loud error, never a silent default). A returned Config is fully defaulted.
func Load(path string) (*Config, error) {
	if path == "" {
		return nil, ErrNoConfig
	}

	k := koanf.New(".")
	// 1. defaults layer.
	if err := k.Load(confmap.Provider(defaultLayer(), "."), nil); err != nil {
		return nil, fmt.Errorf("load defaults: %w", err)
	}

	// 2. the YAML file — loaded into its own instance first so we can reject unknown
	// keys before merging (koanf itself does not error on unknown keys).
	kf := koanf.New(".")
	if err := kf.Load(file.Provider(path), yaml.Parser()); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	// explicitTop is the set of top-level keys the file or the environment actually
	// carried. The resolved value alone cannot say whether a knob was CHOSEN at the top
	// level or is simply the built-in default - they are the same value - and `validate`
	// has to print which layer supplied each of a root's knobs.
	explicitTop := make(map[string]bool, len(knownKeys))
	for _, key := range kf.Keys() {
		top := topLevelKey(key)
		if top == rulesKey {
			return nil, misplacedRulesError(path)
		}
		if top == priorityKey {
			return nil, misplacedPriorityError(path)
		}
		// The watch keys are per library root and have no top-level counterpart, so one
		// written here is the same misplacement `rules` is and is refused in the same
		// shape: a build that ignored it would start and watch nothing while the file
		// plainly says a watch is on.
		if isWatchKey(top) {
			return nil, misplacedWatchError(top, path)
		}
		if !knownKeys[top] {
			return nil, fmt.Errorf("unknown config key %q in %s (typo?)", top, path)
		}
		explicitTop[top] = true
	}
	// The unknown-key refusal, one level down. kf.Keys() flattens a list of maps to
	// `encode_profiles.0.encodr`, and the loop above deliberately only looks at
	// the token before the first dot - so a typo INSIDE a profile passed the check
	// that exists to catch typos. The raw list is walked here instead, before
	// anything is merged or decoded.
	if err := checkProfileKeys(kf.Get("encode_profiles"), path); err != nil {
		return nil, err
	}
	if err := k.Merge(kf); err != nil {
		return nil, fmt.Errorf("merge config %q: %w", path, err)
	}

	// 3. environment overrides (HOLDFAST_CRF=20 -> crf). Values arrive as strings;
	// WeaklyTypedInput (below) coerces them to the field types. Loaded into its own
	// instance first, for the same reason the file is: what it CARRIED has to be
	// readable, not merely what it left behind.
	ke := koanf.New(".")
	err := ke.Load(koanfenv.Provider(envPrefix, ".", envKey), nil)
	if err != nil {
		return nil, fmt.Errorf("load env overrides: %w", err)
	}
	for _, key := range ke.Keys() {
		top := topLevelKey(key)
		// The environment is a TOP-LEVEL layer, so HOLDFAST_RULES is the same misplacement
		// the file's own top level is and is refused in the same words. A rule list has no
		// environment spelling at all: it is a list of mappings that lives inside ONE
		// library_roots entry, and a value silently ignored here would be an operator
		// believing a band is in force that nothing reads.
		if top == rulesKey {
			return nil, misplacedRulesError(envPrefix + "RULES")
		}
		// HOLDFAST_PRIORITY is the same misplacement: a priority selects files, and the
		// environment is a top-level layer with nothing to select.
		if top == priorityKey {
			return nil, misplacedPriorityError(envPrefix + "PRIORITY")
		}
		// The environment is a TOP-LEVEL layer, so HOLDFAST_WATCH is the same
		// misplacement the file's own top level is. A watch is per root, and a value
		// silently ignored here would be an operator believing a library is watched.
		if isWatchKey(top) {
			return nil, misplacedWatchError(top, envPrefix+strings.ToUpper(top))
		}
		// A path map is a list of pairs and has no environment spelling; one written there
		// would otherwise be decoded as nothing, and a rescan would name the wrong directory.
		for _, key := range pathMapKeys {
			if top == key {
				return nil, misplacedPathMapError(key)
			}
		}
		explicitTop[top] = true
	}
	if err := k.Merge(ke); err != nil {
		return nil, fmt.Errorf("merge env overrides: %w", err)
	}

	// history_retention_rows is a COUNT OF ROWS, and the decoder below is deliberately
	// weakly typed - it would turn `3.7` into 3 and `"12"` into 12 without a word. A
	// retention that silently rounds is a retention the operator did not write, on the
	// one knob whose effect is an irreversible delete of audit history, so the raw value
	// is checked BEFORE the decoder can coerce it. Same discipline as the unknown-key
	// rejection above: loud, never a silent default. (A NEGATIVE whole number decodes
	// faithfully and is refused by Validate, with the rest of the range checks.)
	if err := requireWholeRows(k.Get(retentionKey), retentionKey, path); err != nil {
		return nil, err
	}

	// queue_order is checked against the value the FILE or the ENVIRONMENT carried, because
	// this is the only layer at which a WRITTEN EMPTY value is still distinguishable from an
	// absent key - the defaults layer above has already filled the second with `path`, and
	// the struct below renders both as "". A key written with no value is a typo rather than
	// a request for the default, and on the knob that decides which half of a library is
	// processed first the fail-safe rule says refuse rather than guess. Every other invalid
	// spelling is refused again by Validate, which is the door a Config assembled by hand
	// comes through.
	if explicitTop[queueOrderKey] {
		// The layer that CARRIED it, not the merge: koanf leaves a key written with no value
		// at all showing the defaults layer's own value, so reading the merge back would
		// accept the one spelling this check exists for.
		raw := k.Get(queueOrderKey)
		if kf.Exists(queueOrderKey) {
			raw = kf.Get(queueOrderKey)
		}
		if ke.Exists(queueOrderKey) {
			raw = ke.Get(queueOrderKey)
		}
		if v := renderQueueOrder(raw); !ValidQueueOrder(v) {
			return nil, queueOrderRefusal(v)
		}
	}

	// workers and cores_per_worker, checked against the value the file or the environment
	// CARRIED, for queue_order's reason: a key written with no value still shows the
	// defaults layer's value in the merge. The decoder below would truncate `2.5` to 2 and
	// read `true` as 1, and it cannot decode `auto` at all, so the raw value decides here
	// and `auto` leaves the merge as 0, recorded in WorkersAuto instead.
	workersAuto := false
	if explicitTop[workersKey] {
		auto, err := workersValue(carriedValue(workersKey, k, kf, ke), path)
		if err != nil {
			return nil, err
		}
		if auto {
			workersAuto = true
			if err := k.Set(workersKey, 0); err != nil {
				return nil, fmt.Errorf("resolving %s: %s in %q: %w", workersKey, WorkersAuto, path, err)
			}
		}
	}
	if explicitTop[coresPerWorkerKey] {
		if err := coresPerWorkerValue(carriedValue(coresPerWorkerKey, k, kf, ke), path); err != nil {
			return nil, err
		}
	}

	// preserve_mtime is a BOOLEAN, and the weakly typed decoder below would read `3` as
	// true without a word - on the knob
	// that decides what a media server and a backup see of every swap. Checked against the
	// value the file or the environment CARRIED, for queue_order's reason.
	//
	// A key written with NO value (a YAML null) is the exception and is not a value at all:
	// it has always loaded as the default, an existing configuration must keep deciding what
	// it decided, and so it reads as unset - the default, and stated as the default.
	preserveMtimeWritten := false
	if explicitTop[preserveMtimeKey] {
		if raw := carriedValue(preserveMtimeKey, k, kf, ke); raw != nil {
			if err := requireBool(raw, preserveMtimeKey, path); err != nil {
				return nil, err
			}
			preserveMtimeWritten = true
		}
	}

	// x265_open_gop is a BOOLEAN, checked against the value the file or the environment
	// CARRIED for preserve_mtime's reason: the weakly typed decoder would read 3 as true. A key
	// written with no value is the absent key, unset, as preserve_mtime's is.
	if explicitTop[x265OpenGOPKey] {
		if raw := carriedValue(x265OpenGOPKey, k, kf, ke); raw != nil {
			if err := checkX265OpenGOPValue("the top level of "+path+" (or "+envPrefix+
				strings.ToUpper(x265OpenGOPKey)+")", raw); err != nil {
				return nil, err
			}
		}
	}

	// The playability keys are a boolean and a whole number, checked against the value the
	// file or the environment CARRIED for preserve_mtime's reason. A key written with no value
	// is the absent key, the default.
	for _, key := range []string{playabilityColdStartsKey, playabilitySegmentsKey} {
		if !explicitTop[key] {
			continue
		}
		if raw := carriedValue(key, k, kf, ke); raw != nil {
			if err := checkPlayabilityValue("the top level of "+path+" (or "+envPrefix+strings.ToUpper(key)+")",
				key, raw); err != nil {
				return nil, err
			}
		}
	}

	// max_height is a WHOLE NUMBER OF PIXELS this build must be able to target, and the
	// decoders below would read 1080.5 as 1080, "1080" as 1080 and `true` as 1 without a
	// word - three resolutions the operator did not write, on the knob that decides how many
	// pixels their replacements keep. Same discipline as the retention and bitrate checks;
	// ahead of resolveRoots, which seeds every root from this value and would otherwise
	// refuse it in mapstructure's words rather than in ones naming the key and the fix.
	//
	// It is checked against the value the FILE or the ENVIRONMENT carried, because that is
	// the only layer at which a written 0 is still distinguishable from the shipped default -
	// and a written 0 is a typo rather than an instruction, since a ceiling of zero pixels is
	// not a picture. An entry's own value and a rule's go through the same function at their
	// own parse sites. See ceiling.go.
	if explicitTop[maxHeightKey] {
		if _, err := ceilingValue("the top level of "+path, k.Get(maxHeightKey)); err != nil {
			return nil, err
		}
	}

	// The per-root profiles, resolved once, here. library_roots is the one key whose
	// value is heterogeneous - a list of paths, or of mappings carrying a path plus a
	// profile, or of both - so it is parsed and resolved BEFORE the struct decode, and
	// the key is then replaced by the plain list of paths the rest of this build has
	// always read. Nothing downstream of here has to know an entry could have been a
	// mapping.
	entries, err := parseRootEntries(k.Get("library_roots"), path)
	if err != nil {
		return nil, err
	}
	// remux_only and encoder in ONE layer is two instructions about the same job, and it
	// is refused HERE because this is the last point at which the layers are still
	// distinguishable: after resolveRoots every profile carries an encoder, inherited or
	// not, and the conflict would be indistinguishable from the ordinary case.
	if err := checkRemuxEncoderConflict(k.Get(remuxOnlyKey), explicitTop, entries, path); err != nil {
		return nil, err
	}
	roots, err := resolveRoots(k, entries, explicitTop, path)
	if err != nil {
		return nil, err
	}
	k.Delete("library_roots")
	if len(roots) > 0 {
		paths := make([]string, 0, len(roots))
		for _, r := range roots {
			paths = append(paths, r.Path)
		}
		if err := k.Set("library_roots", paths); err != nil {
			return nil, fmt.Errorf("collecting the library roots of %q: %w", path, err)
		}
	}

	// bitrate_kbps is a WHOLE NUMBER OF KBPS and scratch_min_free_gb a whole number
	// of gibibytes, and the decoder below would turn `8000.5` into 8000, `"8000"`
	// into 8000 and `true` into 1 without a word - three bitrates the operator did
	// not write, on the knob that decides what the encoder aims at. Same discipline
	// as the retention check above and the unknown-key rejection: loud, never a
	// silent default. (A NEGATIVE whole number decodes faithfully and is refused by
	// Validate, with the rest of the range checks.)
	if err := requireWholeKbps(k.Get(bitrateKey), bitrateKey, "kbps", path); err != nil {
		return nil, err
	}
	if err := requireWholeKbps(k.Get(scratchFloorKey), scratchFloorKey, "gibibytes", path); err != nil {
		return nil, err
	}
	if err := requireWholeKbps(k.Get(jobMinFreeKey), jobMinFreeKey, "gibibytes", path); err != nil {
		return nil, err
	}
	// x265_cpus is a whole number of CPUs for the same reason: 2.5 would decode as 2, a
	// budget nobody wrote on the knob that sizes every encode. Its range is checked after
	// the decode, below.
	if err := requireWholeKbps(k.Get(x265CPUsKey), x265CPUsKey, "CPUs", path); err != nil {
		return nil, err
	}
	// The retention's ceiling and floor are whole hours and whole gibibytes for the same reason.
	if err := requireWholeKbps(k.Get(undoRetainCeilingKey), undoRetainCeilingKey, "hours", path); err != nil {
		return nil, err
	}
	if err := requireWholeKbps(k.Get(undoRetainFloorKey), undoRetainFloorKey, "gibibytes", path); err != nil {
		return nil, err
	}
	// Each quality.<key> is a whole number on its encoder's scale, for the same reason:
	// the decoder would read 20.5 as 20, a quality nobody wrote.
	if err := requireWholeQuality(k.Get(qualityKey), path); err != nil {
		return nil, err
	}
	for i, raw := range profileMaps(kf.Get("encode_profiles")) {
		if v, ok := raw["bitrate_kbps"]; ok {
			key := fmt.Sprintf("encode_profiles[%d].bitrate_kbps", i)
			if err := requireWholeKbps(v, key, "kbps", path); err != nil {
				return nil, err
			}
		}
		// A profile's priority is read RAW, for the same reason: the decoder would read 2.5
		// as 2 and `true` as 1, priorities nobody wrote.
		if v, ok := raw[priorityKey]; ok {
			if _, err := priorityValue(fmt.Sprintf("encode_profiles[%d] in %s", i, path), v); err != nil {
				return nil, err
			}
		}
	}

	// The path maps, read as the file CARRIED them and before the weakly typed decoder
	// below could drop a misspelled side: an entry is exactly a from and a to.
	pathMaps := make(map[string]PathMap, len(pathMapKeys))
	for _, key := range pathMapKeys {
		m, err := parsePathMap(k.Get(key), key, path)
		if err != nil {
			return nil, err
		}
		pathMaps[key] = m
	}

	var c Config
	if err := k.UnmarshalWithConf("", &c, koanf.UnmarshalConf{
		Tag: "yaml",
		DecoderConfig: &mapstructure.DecoderConfig{
			WeaklyTypedInput: true,
			Result:           &c,
		},
	}); err != nil {
		return nil, fmt.Errorf("decode config %q: %w", path, err)
	}

	// video_exts is user-authored and the scan compares it against dot-free,
	// lowercase, filepath.Ext-derived tokens. Normalize it here so the natural
	// forms — ".MKV", "Mp4", " mkv " — all match. Without this a leading dot is
	// SILENTLY un-matchable: ".mkv" in the YAML would make the scan find nothing and
	// report no error, the worst kind of config-edge failure for a stranger pointing
	// the tool at their library. Case was already normalized at match time; the dot
	// and surrounding whitespace were not.
	c.VideoExts = normalizeExts(c.VideoExts)
	c.Roots = roots
	c.RadarrPathMap, c.SonarrPathMap, c.PlexPathMap = pathMaps[radarrPathMapKey], pathMaps[sonarrPathMapKey], pathMaps[plexPathMapKey]
	c.JellyfinPathMap = pathMaps[jellyfinPathMapKey]
	c.WorkerPathMap = pathMaps[workerPathMapKey]

	if err := checkX265CPUs(c.X265CPUs); err != nil {
		return nil, fmt.Errorf("%w, in %s", err, path)
	}

	// `workers: auto`, resolved ONCE, here, so every reader of this Config - and every copy
	// the engine takes of it - sizes from one reading of the quota. The cgroup mount is the
	// one every other cgroup reading of this process takes (cpuquota.RootEnv).
	c.WorkersAuto = workersAuto
	c.coresPerWorkerSet = explicitTop[coresPerWorkerKey]
	c.preserveMtimeDefaulted = !preserveMtimeWritten
	if c.WorkersAuto {
		c.autoPlan = resolveAutoWorkers(c.EffectiveCoresPerWorker(), os.Getenv(cpuquota.RootEnv), numCPU())
	}

	return &c, nil
}

// carriedValue is the RAW value of a top-level key as the layer that WROTE it carried it:
// the environment over the file, and the merge only where neither wrote it.
func carriedValue(key string, k, kf, ke *koanf.Koanf) any {
	raw := k.Get(key)
	if kf.Exists(key) {
		raw = kf.Get(key)
	}
	if ke.Exists(key) {
		raw = ke.Get(key)
	}
	return raw
}

// topLevelKey reduces a koanf key to the top-level config key it belongs to: a
// list/nested key like "library_roots.0" is still the "library_roots" key.
func topLevelKey(key string) string {
	if i := strings.IndexByte(key, '.'); i >= 0 {
		return key[:i]
	}
	return key
}

// retentionKey is the one place the ledger-retention key is spelled. knownKeys,
// defaultLayer and the whole-number refusal all read it from here, so a rename cannot
// leave one of the three behind.
const retentionKey = "history_retention_rows"

// bitrateKey and scratchFloorKey are the same discipline for the two whole-number
// keys this phase adds.
const (
	bitrateKey      = "bitrate_kbps"
	scratchFloorKey = "scratch_min_free_gb"
)

// jobMinFreeKey is the one place the per-job free-space margin is spelled: knownKeys,
// defaultLayer, the whole-number refusal and Validate all read it from here.
const jobMinFreeKey = "job_min_free_gb"

// DefaultJobMinFreeGB is job_min_free_gb's shipped value: one GiB left free on the
// filesystem every job writes to. It is small beside any source worth re-encoding, so it
// refuses nothing a filesystem with real room would admit, and it is enough to keep a job
// from being the write that takes a filesystem to zero.
const DefaultJobMinFreeGB = 1

// JobMinFreeBytes is job_min_free_gb in bytes: the margin the per-job free-space check
// adds to a source's size. A negative value never reaches here (Validate refuses it), and
// is read as 0 rather than wrapped should one ever be constructed in code; one too large
// to express in bytes is read as every byte there is, which refuses every job rather than
// wrapping to a margin nobody wrote.
func (c *Config) JobMinFreeBytes() uint64 {
	if c.JobMinFreeGB <= 0 {
		return 0
	}
	if uint64(c.JobMinFreeGB) > math.MaxUint64>>30 {
		return math.MaxUint64
	}
	return uint64(c.JobMinFreeGB) << 30
}

// qualityKey is the top-level key whose entries set each hardware encoder's quality on
// its own scale (Config.Quality); qualityEnvPrefix is how the environment spells one entry
// once envPrefix is stripped and the name lower-cased: HOLDFAST_QUALITY_NVENC ->
// quality_nvenc -> quality.nvenc.
const (
	qualityKey       = encoder.QualityMapKey
	qualityEnvPrefix = qualityKey + "_"
)

// x265CPUsKey is the one place the libx265 parallelism key is spelled: knownKeys,
// defaultLayer and its refusals all read it from here.
const x265CPUsKey = "x265_cpus"

// maxX265CPUs is the largest whole-CPU budget x265_cpus accepts, the same ceiling workers
// has: a figure past it is a typo on any host this build runs on, not a budget.
const maxX265CPUs = 1024

// checkX265CPUs refuses an x265_cpus value outside 0..maxX265CPUs, naming the key. Load
// runs it before the first unit of work, and Validate runs it again for a Config assembled
// by hand.
func checkX265CPUs(n int) error {
	if n < 0 || n > maxX265CPUs {
		return fmt.Errorf("%s %d out of range (0-%d; 0 derives it from the cgroup CPU quota)",
			x265CPUsKey, n, maxX265CPUs)
	}
	return nil
}

// profileMaps returns the raw `encode_profiles` entries as they were AUTHORED,
// before the weakly-typed decoder has seen them. Anything that is not a list of
// maps yields nothing here and is reported by the decoder instead, which is the
// right division: this function exists to look at the values inside a well-shaped
// list, not to re-implement the decoder's own type errors.
func profileMaps(raw any) []map[string]any {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil
		}
		out = append(out, m)
	}
	return out
}

// checkProfileKeys refuses a key inside a profile that the schema does not define.
// It is the unknown-key rejection at the one level the top-level loop cannot see,
// and it fails the same way: naming the profile, the key and the file.
func checkProfileKeys(raw any, path string) error {
	for i, m := range profileMaps(raw) {
		for key := range m {
			if !profileKeys[key] {
				return fmt.Errorf("unknown config key %q in encode_profiles[%d] in %s (typo?): "+
					"a profile accepts name, match, encoder, crf, preset, pixel_format, container_ext, bitrate_kbps, priority",
					key, i, path)
			}
		}
	}
	return nil
}

// requireWholeKbps refuses a value for a whole-number key that is not one, naming
// the key, the unit and the offending value. It runs against the RAW layered value
// for the reason requireWholeRows does: the decoder is WeaklyTypedInput and would
// truncate, coerce or invent a number rather than report one.
func requireWholeKbps(raw any, key, unit, path string) error {
	if isWholeNumber(raw) {
		return nil
	}
	return fmt.Errorf("%s must be a whole number of %s: %#v in %s is not one", key, unit, raw, path)
}

// requireWholeRows refuses a value for a row-count key that is not a whole number of
// rows, naming the key and the offending value. It runs against the RAW layered value
// (defaults <- file <- env) rather than the decoded struct field, because the decoder is
// WeaklyTypedInput: it would truncate 3.7 to 3, read "12" as 12 and read `true` as 1,
// each of which is a configuration the operator did not write.
//
// An env override arrives as a string and a YAML integer as an int, so both spellings of
// a genuine whole number are accepted; anything else - a fraction, a word, a boolean, a
// list, or a key present with no value at all - is a refusal.
func requireWholeRows(raw any, key, path string) error {
	if isWholeNumber(raw) {
		return nil
	}
	return fmt.Errorf("%s must be a whole number of rows (0 disables retention and keeps every terminal row): "+
		"%#v in %s is not one", key, raw, path)
}

// requireBool refuses a RAW layered value that is not a boolean, naming the key. A YAML
// boolean arrives as a bool and an environment override as a string, so both spellings of
// a genuine boolean are accepted; a number, a word or a list is refused rather than coerced.
func requireBool(raw any, key, path string) error {
	switch v := raw.(type) {
	case bool:
		return nil
	case string:
		if _, err := strconv.ParseBool(v); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%s must be true or false: %#v in %s (or in %s%s) is neither",
		key, raw, path, envPrefix, strings.ToUpper(key))
}

// isWholeNumber reports whether a RAW layered value is a genuine whole number. An
// env override arrives as a string and a YAML integer as an int, so both spellings
// of a genuine whole number are accepted; anything else - a fraction, a word, a
// boolean, a list, or a key present with no value at all - is not one.
func isWholeNumber(raw any) bool {
	switch v := raw.(type) {
	case int, int32, int64, uint, uint32, uint64:
		return true
	case float32:
		return float64(v) == math.Trunc(float64(v)) && !math.IsInf(float64(v), 0)
	case float64:
		return v == math.Trunc(v) && !math.IsInf(v, 0) && !math.IsNaN(v)
	case string:
		_, err := strconv.Atoi(strings.TrimSpace(v))
		return err == nil
	}
	return false
}

// normalizeExts lowercases each video extension and strips a leading dot and any
// surrounding whitespace, so ".MKV", "MKV", and "mkv" are one token. An entry that
// normalizes to empty (a stray "" or a bare ".") is dropped rather than kept as a
// token that can never match a real file's extension. It never errors — an
// unusable entry is simply removed.
func normalizeExts(exts []string) []string {
	if exts == nil {
		return nil
	}
	out := make([]string, 0, len(exts))
	for _, e := range exts {
		e = strings.ToLower(strings.TrimSpace(e))
		e = strings.TrimSpace(strings.TrimPrefix(e, "."))
		if e == "" {
			continue
		}
		out = append(out, e)
	}
	return out
}

// Validate refuses a configuration that could cause harm or is under-specified.
// The rules are conservative on purpose: the tool is delete-capable, so an
// ambiguous or dangerous root is a hard error, never a guessed default.
func (c *Config) Validate() error {
	if err := c.validateRoots(); err != nil {
		return err
	}
	return c.validateRest()
}

// ValidateWorker is Validate for `holdfast worker`. A worker in mapped mode names its own
// mount of the library as a library root and is validated exactly as every other command's
// configuration is. A worker in http mode reads no library: it has no root to name, so the
// root rules are not applied - and a library root or a path map written beside
// `worker_mode: http` is refused by name rather than read as something it cannot mean.
func (c *Config) ValidateWorker() error {
	if c.EffectiveWorkerMode() != WorkerModeHTTP {
		return c.Validate()
	}
	if len(c.LibraryRoots) > 0 {
		return fmt.Errorf("%s is %s and library_roots is set: a worker in http mode downloads each "+
			"source from its server and reads no library, so it names no library root. Remove library_roots "+
			"from the worker's configuration, or set %s: %s to read the library through a mount",
			workerModeKey, WorkerModeHTTP, workerModeKey, WorkerModeMapped)
	}
	return c.validateRest()
}

// validateRoots is the library-root half of Validate.
func (c *Config) validateRoots() error {
	if len(c.LibraryRoots) == 0 {
		return errors.New("library_roots is empty: refusing to run with nothing to scan")
	}

	// A delete-capable tool must be able to check that no root is the home dir; if
	// HOME can't be determined we refuse rather than silently skip the check.
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return errors.New("cannot determine the home directory (set $HOME) — refusing to validate library roots safely")
	}
	cleanHome := filepath.Clean(home)

	// isDangerous reports whether a cleaned absolute path is one we must never
	// operate on (the filesystem root or the home directory).
	dangerous := func(p string) string {
		switch p {
		case "/":
			return "the filesystem root"
		case cleanHome:
			return "the home directory"
		}
		return ""
	}

	// cleaned and resolved carry each root's two spellings, in configuration order, for
	// the nesting refusal below. They are collected in this loop rather than recomputed
	// there so a root is cleaned and symlink-resolved exactly once.
	cleaned := make([]string, len(c.LibraryRoots))
	resolved := make([]string, len(c.LibraryRoots))
	seen := make(map[string]struct{}, len(c.LibraryRoots))
	for i, root := range c.LibraryRoots {
		if root == "" {
			return fmt.Errorf("library_roots[%d] is empty", i)
		}
		if !filepath.IsAbs(root) {
			return fmt.Errorf("library_roots[%d] %q must be an absolute path", i, root)
		}
		clean := filepath.Clean(root)
		cleaned[i] = clean
		if what := dangerous(clean); what != "" {
			return fmt.Errorf("library_roots[%d] resolves to %s (%q): refusing", i, what, clean)
		}
		// Symlink resolution: filepath.Clean is purely lexical, so a symlinked root
		// pointing at "/" or $HOME would pass the check above. If the path EXISTS,
		// re-check its real target. A not-yet-existent root (EvalSymlinks errors)
		// keeps only the lexical guard — validating before the mount exists is fine.
		if r, rerr := filepath.EvalSymlinks(clean); rerr == nil {
			rc := filepath.Clean(r)
			resolved[i] = rc
			if what := dangerous(rc); what != "" {
				return fmt.Errorf("library_roots[%d] %q resolves via symlink to %s (%q): refusing", i, clean, what, rc)
			}
		}
		if _, dup := seen[clean]; dup {
			return fmt.Errorf("library_roots[%d] %q is a duplicate", i, clean)
		}
		seen[clean] = struct{}{}
	}

	// NESTED ROOTS ARE REFUSED, not resolved.
	//
	// Every knob that decides a file is now per root, so a file under two roots would
	// have two answers to "what CRF, what bitrate floor, what VMAF floor" - and the
	// wrong answer here ends in the deletion of an original that no re-run undoes. A
	// longest-prefix rule would settle it, and nobody reviewing a configuration could
	// see which root won. Refusing makes the resolution unambiguous BY CONSTRUCTION.
	//
	// Both spellings are compared. Lexically, on path boundaries, so /a/b nests under
	// /a and /ab does not; and again on the symlink-resolved paths where both targets
	// exist, because a root that is a link INTO another root is the same overlap wearing
	// a different name. It runs alongside the duplicate, absolute-path, dangerous-path
	// and symlink checks above, never instead of them.
	for i := range c.LibraryRoots {
		for j := range c.LibraryRoots {
			if i == j {
				continue
			}
			if underRoot(cleaned[i], cleaned[j]) {
				return nestedRootsError(i, cleaned[i], j, cleaned[j], "")
			}
			if resolved[i] != "" && resolved[j] != "" && underRoot(resolved[i], resolved[j]) {
				return nestedRootsError(i, cleaned[i], j, cleaned[j],
					fmt.Sprintf(" (%q resolves to %q and %q resolves to %q)",
						cleaned[i], resolved[i], cleaned[j], resolved[j]))
			}
		}
	}

	return nil
}

// validateRest is every rule of Validate that is not about a library root.
func (c *Config) validateRest() error {
	switch c.LogLevel {
	case "", "debug", "info", "warn", "error":
		// ok
	default:
		return fmt.Errorf("log_level %q is not one of debug|info|warn|error", c.LogLevel)
	}

	// Engine knobs (validated against their effective values). The overridable ones are
	// checked HERE against the top level and AGAIN below against every root's resolved
	// profile - both, deliberately. A top-level value every root happens to override is
	// still a value the operator wrote and still a refusal; and a value only one root
	// carries is refused naming that root.
	if err := c.TopLevelProfile().validate(); err != nil {
		return err
	}
	// The knobs that are NOT per-root, checked once, here. A library root's profile may
	// not carry any of these - the target bitrate or the encode profiles - so there is no
	// per-root pass for them to be checked in. A root's own scratch_dir is not a profile
	// knob, and validateScratch checks every one.
	//
	// A negative bitrate has no reading: it is neither "use the quality target" (0)
	// nor a rate. Refused BY NAME rather than clamped, on a knob whose whole job is
	// to say what the encoder aims at.
	if c.BitrateKbps < 0 {
		return fmt.Errorf("bitrate_kbps %d must be >= 0 (0 keeps the crf/quality target; a positive value is a target bitrate in kbps)", c.BitrateKbps)
	}
	if err := c.validateProfiles(); err != nil {
		return err
	}
	if err := c.validateQuality(); err != nil {
		return err
	}
	if err := c.validateScratch(); err != nil {
		return err
	}
	if c.MaxFailures < 0 {
		return fmt.Errorf("max_failures %d must be >= 0", c.MaxFailures)
	}
	// A negative retention has no reading: it is neither "keep everything" (0) nor a
	// bound. Refuse it here, before the store is opened, rather than guessing which the
	// operator meant on the one knob that deletes audit history.
	if c.HistoryRetentionRows < 0 {
		return fmt.Errorf("%s %d must be >= 0 (0 disables retention and keeps every terminal row; "+
			"a positive value is the maximum number of terminal rows the ledger retains)",
			retentionKey, c.HistoryRetentionRows)
	}
	if c.DurationToleranceSec < 0 {
		return fmt.Errorf("duration_tolerance_sec %g must be >= 0", c.DurationToleranceSec)
	}
	// The undo window (UNDO-6). A negative retention is not a shorter window, it is a
	// window that has already closed for every original it would hold - so it would
	// retain a link and release it on the same pass, paying the cost of the feature
	// and delivering none of it. Refused BY NAME rather than clamped to 0, which would
	// silently turn a typo into "swaps are final".
	if c.UndoWindowHours < 0 {
		return fmt.Errorf("undo_window_hours %d must be >= 0 (0 disables the undo window; a swap is then final)", c.UndoWindowHours)
	}
	if c.Workers < 0 || c.Workers > 1024 {
		return fmt.Errorf("workers %d out of range (0-1024; 0 means the default of 1)", c.Workers)
	}
	// 0 is a Config assembled by hand that carries none, which uses the default; Load
	// refuses a WRITTEN 0 before it gets here.
	if c.CoresPerWorker < 0 || c.CoresPerWorker > maxCoresPerWorker {
		return fmt.Errorf("%s %d out of range (1-%d; the default is %d)", coresPerWorkerKey,
			c.CoresPerWorker, maxCoresPerWorker, DefaultCoresPerWorker)
	}
	if err := checkX265CPUs(c.X265CPUs); err != nil {
		return err
	}
	// The order those workers are fed in. A written value outside the accepted set refuses
	// at START and names both halves (cli L7): the alternative is a daemon that resolves an
	// unreadable order to something and spends the next four hours processing a library in
	// a sequence the operator did not ask for. An EMPTY value is refused by Load, which is
	// the one layer that can tell it from an absent key.
	if c.QueueOrder != "" && !ValidQueueOrder(c.QueueOrder) {
		return queueOrderRefusal(c.QueueOrder)
	}

	// Server knobs (TRANSCODE-7). A non-empty bind address must be a valid
	// host:port; an empty one is fine (EffectiveServerAddr defaults it to localhost).
	if strings.TrimSpace(c.ServerAddr) != "" {
		if _, _, err := net.SplitHostPort(c.ServerAddr); err != nil {
			return fmt.Errorf("server_addr %q is not a valid host:port: %w", c.ServerAddr, err)
		}
	}
	if c.ScanIntervalSec < 0 {
		return fmt.Errorf("scan_interval_sec %d must be >= 0 (0 = scan once on startup + on demand)", c.ScanIntervalSec)
	}
	if err := c.validateHealthSweep(); err != nil {
		return err
	}

	// A server_read_token that is non-empty but all whitespace is refused BY NAME, ahead
	// of the reference check below, because that check would not see it: ParseRef trims
	// before it decides, so "   " reads as an absent key and leaves the read API OPEN
	// while the operator's file plainly says they gated it. That is the fail-safe rule
	// exactly - ambiguous input refuses rather than resolving to the less safe of two
	// meanings - and it is the one shape of this key an operator cannot detect from the
	// outside, because an open read API answers a credential-less request the same way a
	// correctly configured one answers a credentialled one.
	if c.ServerReadToken != "" && strings.TrimSpace(c.ServerReadToken) == "" {
		return errors.New("server_read_token is set but holds only whitespace: refusing. " +
			"A reference is trimmed before it is read, so this value would leave the read API " +
			"OPEN while the configuration says it is gated. Write a reference " +
			"(server_read_token: file:/run/secrets/holdfast-read-token) or remove the key")
	}

	// Every secret-bearing key must carry a REFERENCE, never a credential (secrets K1).
	// Checked HERE so that every subcommand which loads a config refuses a pasted token
	// at start, before it can be read out of the file by anything else - and checked by
	// SHAPE only, because proving a reference RESOLVES means touching a secret store and
	// that belongs to the run, not to `validate`.
	if _, err := c.SecretRefs(); err != nil {
		return err
	}
	// The media-server targets, after the literal refusal above so a pasted credential is
	// reported as one: a half-configured target, an address that is not an absolute http or
	// https URL, or a path-map side that is not absolute refuses here, naming the key.
	if err := c.validateMediaTargets(); err != nil {
		return err
	}
	if err := c.validateWebhookToken(); err != nil {
		return err
	}
	if err := c.validatePlayback(); err != nil {
		return err
	}
	if err := c.validateUndoRetain(); err != nil {
		return err
	}
	if err := c.validateNodes(); err != nil {
		return err
	}
	if err := c.validateTransport(); err != nil {
		return err
	}

	// Host-fair scheduling knobs (TRANSCODE-8).
	if _, err := schedule.ParseWindow(c.RunWindow); err != nil {
		return err
	}
	if c.MaxLoad < 0 {
		return fmt.Errorf("max_load %g must be >= 0 (0 disables the CPU-load cap)", c.MaxLoad)
	}

	// The path filters, at both levels. A pattern that is not valid in the decided
	// language is refused HERE, at start and by name, rather than met for the first time
	// half way through a scan: a filter is the operator's statement about which files
	// this tool may touch, and one the matcher cannot read is not that statement. A
	// pattern that is valid but can match nothing is a REPORT and not a refusal - a
	// filter legitimately guards a directory that does not exist yet (see
	// UnreachablePatterns).
	if err := c.validateFilters(); err != nil {
		return err
	}

	// Every per-value refusal above, re-run against what each root ACTUALLY resolved to,
	// naming the root. Without this a profile could carry a crf of 99, an unknown
	// encoder or a chroma floor of 140 and start, because the top-level values it
	// overrode were all fine - and the value a file is decided by is this one, not the
	// one at the top of the file.
	for _, r := range c.RootProfiles() {
		if err := r.Profile.validate(); err != nil {
			return fmt.Errorf("library root %s: %w", r.Clean, err)
		}
		// x265_open_gop on a root libx265 never encodes is a setting nothing reads.
		if err := c.validateX265OpenGOP(r); err != nil {
			return err
		}
		// The watch's own per-value refusal, run here as well as at parse time so a
		// Config assembled in Go rather than read from a file is held to it too. A
		// negative settle period is not a shorter wait, it is a watch that offers a file
		// the moment it sees one - which on a file still being written is the probe the
		// delay exists to prevent.
		if r.Watch.Enabled && r.Watch.SettleSec < 0 {
			return fmt.Errorf("library root %s: %s %d must be >= 0 (the settle period is how long a file's "+
				"size must hold still before the watch offers it)", r.Clean, watchSettleKey, r.Watch.SettleSec)
		}
	}
	// And once more per RULE, against the profile each rule would actually produce. A rule
	// carries a subset of the same keys, so a crf of 99 inside one is the same
	// misconfiguration as a crf of 99 beside it and is refused in the same words - with the
	// root and the rule's index in front of them, because that is where the operator has to
	// go to fix it.
	if err := c.validateRules(); err != nil {
		return err
	}
	// Every queue priority, root, rule and encode profile alike, held to one range.
	return c.validatePriorities()
}

// misplacedRulesError is the refusal for `rules` written where no rule lives. where names
// the file or the environment variable that carried it.
//
// It is a refusal and not a warning because the alternative is silence: `rules` is not a
// top-level key, so a build that merely ignored it would start, scan, and decide every file
// by the thresholds the operator believed they had just overridden.
func misplacedRulesError(where string) error {
	return fmt.Errorf("%q is a TOP-LEVEL key in %s: rules are written INSIDE a library_roots "+
		"entry, beside its %q, because a rule is a per-library band and there is nothing at the "+
		"top level for one to inherit from. Write it as:\n"+
		"  library_roots:\n"+
		"    - path: /media/tv\n"+
		"      %s:\n"+
		"        - %s: {%s: 576}\n"+
		"          min_bitrate_kbps: 800",
		rulesKey, where, rootPathKey, rulesKey, whenKey, maxSourceHeightKey)
}

// errVmafGateNeverRejects is the refusal for an explicitly-enabled VMAF gate with every
// floor at 0. Shared between the top-level check and the per-profile one so a root that
// zeroes all three is refused in the same words as a file that does.
var errVmafGateNeverRejects = errors.New("vmaf_enable is true but min_vmaf, vmaf_min_pool and vmaf_min_chroma are all 0 - the VMAF gate would never reject; set min_vmaf (e.g. 95) or disable the gate")

// nestedRootsError is the refusal for two roots where one contains the other. It names
// BOTH, with their indexes, because the fix is to remove or move one of them and an
// operator cannot do that from a message that names only the inner.
func nestedRootsError(i int, outer string, j int, inner, via string) error {
	return fmt.Errorf("library_roots[%d] %q is nested inside library_roots[%d] %q%s: refusing. "+
		"Each root carries its own profile - its own encoder, crf, bitrate floor and VMAF floors - so a "+
		"file under both has two answers to what may be done to it, and the wrong answer deletes an "+
		"original. Configure one root covering the tree, or two that do not overlap",
		j, inner, i, outer, via)
}

// validateScratch applies the rules the CONFIGURATION can decide about the scratch
// directory. Everything that needs the filesystem - does it exist, is it a
// directory, can this process write in it, is there room, does it overlap a library
// root - is the startup check's, taken once over the whole set of paths this run
// would act on (internal/startup), so there is exactly one authority for each
// question rather than two that can disagree.
func (c *Config) validateScratch() error {
	if c.ScratchMinFreeGB < 0 {
		return fmt.Errorf("scratch_min_free_gb %d must be >= 0 (0 disables the free-space floor)", c.ScratchMinFreeGB)
	}
	if c.JobMinFreeGB < 0 {
		return fmt.Errorf("%s %d must be >= 0 (0 admits a source exactly the size of the free space)",
			jobMinFreeKey, c.JobMinFreeGB)
	}
	if dir := strings.TrimSpace(c.ScratchDir); dir != "" && !filepath.IsAbs(dir) {
		return fmt.Errorf("scratch_dir %q must be an absolute path", c.ScratchDir)
	}
	// Every working location a root's files are written to, the top-level one and each
	// one a library_roots entry names, is held to the same rule.
	for _, dir := range c.ScratchDirs() {
		if err := validateScratchDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// validateScratchDir is validateScratch's path rule for one working location.
func validateScratchDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("scratch_dir %q must be an absolute path", dir)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return errors.New("cannot determine the home directory (set $HOME) - refusing to validate scratch_dir safely")
	}
	clean := filepath.Clean(dir)
	// holdfast SWEEPS this directory on every start, so the same rule the library
	// roots get applies: never point a sweeping, delete-capable tool at "/" or at a
	// home directory, lexically or through a symlink.
	for _, p := range []string{clean, resolvedOrSelf(clean)} {
		switch p {
		case "/":
			return fmt.Errorf("scratch_dir resolves to the filesystem root (%q): refusing", p)
		case filepath.Clean(home):
			return fmt.Errorf("scratch_dir resolves to the home directory (%q): refusing", p)
		}
	}
	return nil
}

// resolvedOrSelf resolves symbolic links where it can and falls back to the path
// itself where it cannot (a directory that does not exist yet is the startup
// check's refusal to report, not this one's).
func resolvedOrSelf(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return p
}

// Notices reports things this configuration MEANS that an operator must be told at
// startup, whether or not they chose them. They are not Warnings: a warning says a
// safety gate has been weakened from what this tool ships, and a shipped default can
// never be that. Both are announced, and they are separate lists so that neither has
// to lie about what it is - a default that produced a warning would train an operator
// to skip warnings, and a real weakened gate is what they would skip next.
//
// The undo window is the case this exists for (UNDO-6). It is OFF by default, and off
// means the swap - the only irreversible act this tool performs - cannot be walked
// back. That is not a weakened gate, it is the tool's behaviour, and it is precisely
// the behaviour somebody deleting originals should hear stated before the first one
// goes.
//
// Every statement here is true in every mode, which is the rule for joining the list: the
// two statements about the read surface are true only of a process that serves, so they
// live in ReadSurfaceNotices and each command asks for them in the scope it can answer for.
//
// `validate` prints these as `note:`; `run` and `serve` log them at startup. They are
// logged at WARN rather than INFO, not because a notice is a warning, but because
// `log_level: warn` is a legal setting and a startup statement nobody can hear at a
// level they may legitimately choose has not been made. The list stays separate from
// Warnings regardless, which is where the distinction actually lives.
func (c *Config) Notices() []string {
	var n []string
	if !c.UndoEnabled() {
		n = append(n, "undo_window_hours is 0 - THE UNDO WINDOW IS DISABLED, so a swap is FINAL: "+
			"the rename that replaces a source destroys it, nothing retains the original, and a bad "+
			"encode that cleared every gate cannot be walked back. This is the default. Set "+
			"undo_window_hours (e.g. 24) to keep each replaced original retrievable with "+
			"`holdfast restore <path>` for that long: it costs no extra space at the moment it is "+
			"taken (a second hard link to the same data), but the space a swap reclaimed is not "+
			"returned to the filesystem until the window closes.")
	}
	if notice := c.undoRetainNotice(); notice != "" {
		n = append(n, notice)
	}
	// What a swap does to the file's modification time, stated for EVERY configuration and
	// exactly once: see preserveMtimeNotice.
	n = append(n, c.preserveMtimeNotice())
	// A target bitrate is not a weakened gate - every no-loss check still runs and a
	// rejected encode still leaves the source untouched - but it does mean the
	// quality knob an operator can still see in their config file is not what the
	// encoder is being told to aim at, which is exactly the kind of thing a config
	// file lets you believe for months.
	if c.bitrateInEffect() {
		n = append(n, "bitrate_kbps is set - the CRF/QUALITY TARGET IS NOT IN USE for the affected jobs: "+
			"those encodes run under a target-bitrate rate control at the configured kbps, and no crf, cq, "+
			"global_quality or qp value is passed to the encoder at all. Every no-loss gate is unchanged, and an "+
			"encode that misses one is still rejected with the source untouched. Set bitrate_kbps to 0 (the default) "+
			"to go back to the quality target.")
	}
	// The read surface is NOT stated here: what is true of it depends on whether this
	// process is the one that serves, which a configuration cannot know about itself. See
	// ReadSurfaceNotices, which `serve` and `validate` each ask in their own scope and no
	// other command asks at all.
	// The deinterlace, stated once per root that asks for one and NAMING that root: one
	// process may run over a film library that is left alone and a broadcast library that is
	// deinterlaced, and an unattributed notice would leave an operator unable to tell which.
	//
	// It is a NOTICE and not a warning, on this file's own rule: no gate is weakened, every
	// floor still applies at its configured strictness and a rejected encode still leaves
	// the source untouched. What it says is what nothing else here can say - that a
	// replacement made under this key is not the same content as the source it replaces -
	// and that is precisely the thing somebody deleting originals should hear stated before
	// the first one goes.
	n = append(n, c.deinterlaceNotices()...)
	// The output height ceiling, stated once per root that sets one and NAMING that root,
	// for the reason the deinterlace notice above is: one process may run over a 4K library
	// that is capped and a film library that is left alone.
	//
	// It is a NOTICE and not a warning, on this file's own rule: no gate is weakened, every
	// floor still applies at its configured strictness, the perceptual gate scores the output
	// back at the source's own resolution rather than against a reference degraded to meet
	// it, and a rejected encode still leaves the source untouched. What it says is what
	// nothing else here can say - that a replacement made under this key is a smaller picture
	// than the source it replaces - and that is precisely the thing somebody deleting
	// originals should hear stated before the first one goes.
	n = append(n, c.downscaleNotices()...)
	// The crop, stated once per root that asks for one and NAMING that root, for the reason
	// the deinterlace notice above is. A NOTICE on this file's own rule: no gate is weakened,
	// and the crop adds one (docs/design/crop.md#crop-gate).
	n = append(n, c.cropNotices()...)
	// cores_per_worker beside a numeric workers is a key nothing reads, and an operator who
	// wrote it believes the pool follows the quota. It is a NOTICE on this file's own rule:
	// no gate is weakened, the pool runs exactly the number workers names.
	n = append(n, c.coresPerWorkerNotice()...)
	if dirs := c.ScratchDirs(); len(dirs) > 0 {
		n = append(n, "scratch_dir is set - the encoder writes its working file to "+strings.Join(dirs, ", ")+
			" and the accepted result is COPIED BACK into a temp beside the source before the swap. The swap itself is "+
			"unchanged: it is still an atomic rename within the source's own directory. The scratch device therefore pays "+
			"a full write-plus-read cycle per transcode, at video-file sizes.")
	}
	return n
}

// ReadSurfaceScope is who is asking ReadSurfaceNotices: the process that will open the
// listener, or one that only read the configuration. The two can be told different things
// by the same file, because the token is usually supplied through the environment of the
// container that serves and a `validate` run anywhere else cannot see that environment.
//
// The ZERO VALUE is the serving scope, deliberately. It is the one whose statement is
// unhedged, so a caller that forgets to choose says the loud thing rather than the soft
// one: the failure this type must never have is an operator whose library really is served
// without a credential being told that it "may be" gated somewhere else.
type ReadSurfaceScope int

const (
	// ReadSurfaceServing is `serve`: this process binds the address and has resolved
	// every layer the token can arrive through, so what it says about the surface is a
	// fact about the surface.
	ReadSurfaceServing ReadSurfaceScope = iota
	// ReadSurfaceValidating is `validate`: it sees the file and ITS OWN HOLDFAST_* layer
	// and nothing of the process that will serve, so an unset token is "not set in this
	// config" and never "unset where it matters".
	ReadSurfaceValidating
)

// readSurfaceRoot is what both read-surface statements say about the root path, in one
// place so the two cannot drift: what is served there depends on the build, and neither
// rendering carries anything a credential would protect.
const readSurfaceRoot = "the root serves the web UI's page to a request that asks for HTML and a " +
	"plain-text page to every other request and where the build carries no UI, with the " +
	"Corresponding Source offer either way, and the page's static files are under /assets/ for any " +
	"client; all of it carries NO LIBRARY DATUM"

// ReadSurfaceNotices states the read surface on whichever side of it this configuration
// lands, to a command that has one to state. They are notices and neither is a warning: the
// shipped default is an open read API on a loopback bind, and a default can never be a
// weakened gate.
//
// They are kept OUT of Notices because Notices is what every command says, and these are
// true only where a listener exists. A oneshot `run` binds nothing, so "every media path is
// served without a credential" said there is false whatever the file holds - and a statement
// that cries wolf on every `run --limit 1` is how the real one gets skipped. So `run`, and
// every other command that does not serve, does not call this at all; server_addr is still
// VALIDATED for all of them, by Validate, which this does not touch.
//
// The bind is read through EffectiveServerAddr, never through ServerAddr, because the two
// disagree on exactly the value an operator is most likely to have: an ABSENT server_addr
// binds the loopback default, while an explicit `:8080` binds every interface. Judging the
// raw field would announce a library-wide exposure to somebody who configured nothing, and
// stay silent for the one who wrote the bare port.
//
// Neither statement carries the token's reference or its value: the key is named and that
// is all.
func (c *Config) ReadSurfaceNotices(scope ReadSurfaceScope) []string {
	addr := c.EffectiveServerAddr()
	switch {
	case strings.TrimSpace(c.ServerReadToken) != "":
		// A token this process can see is set wherever this configuration is the one in
		// force, so the statement is the same in both scopes.
		return []string{"server_read_token is set - the read endpoints under /api require a bearer " +
			"token, BUT THE ROOT PATH AT / IS STILL SERVED WITHOUT A CREDENTIAL, and so is /metrics: " +
			"this key gates /api reads and nothing else. Of those two, " + readSurfaceRoot + " - the " +
			"media paths live behind /api/queue, /api/history and /api/events, which this key now " +
			"gates. In front of the read API your reverse proxy's own authentication is now defence " +
			"in depth rather than the only barrier."}
	case isLoopbackBind(addr):
		return nil
	case scope == ReadSurfaceValidating:
		// The hedged form. It asserts what `validate` can observe (the key is empty after
		// the file and this command's own environment) and states the exposure as the
		// CONSEQUENCE of the same being true where `serve` runs, never as a fact.
		return []string{"server_read_token is NOT SET IN THIS CONFIG - neither in the file nor in " +
			"this command's own environment - and server_addr is " + addr + ", which is NOT a loopback " +
			"address. It may be supplied by HOLDFAST_SERVER_READ_TOKEN in the environment of the process " +
			"that runs `serve`, which `validate` cannot see. If it is unset there as well, EVERY MEDIA " +
			"PATH IN YOUR LIBRARY WILL BE SERVED WITHOUT A CREDENTIAL on that address: /api/queue and " +
			"/api/history return the full path of every file holdfast has seen, the /api/events stream " +
			"pushes both on every change, and nothing in the daemon checks a credential for any of them. " +
			"`serve` states at startup which of the two it is. Point server_read_token at a secret " +
			"(file:/run/secrets/... or cmd:...) to require a bearer token on those reads. It does not " +
			"gate the root path or /metrics: " + readSurfaceRoot + "."}
	default:
		return []string{"server_addr is " + addr + ", which is NOT a loopback address, and " +
			"server_read_token is empty: EVERY MEDIA PATH IN YOUR LIBRARY IS SERVED WITHOUT A " +
			"CREDENTIAL on that address. /api/queue and /api/history return the full path of every " +
			"file holdfast has seen, the /api/events stream pushes both on every change, and nothing " +
			"in this daemon checks a credential for any of them - the loopback bind was the whole of " +
			"what protected them, and this address is not it. Point server_read_token at a secret " +
			"(file:/run/secrets/... or cmd:...) to require a bearer token on those reads. It does not " +
			"gate the root path or /metrics: " + readSurfaceRoot + "."}
	}
}

// deinterlaceNotices is what Notices says about a configuration that deinterlaces: one
// statement per root that asks for one, naming the root and the filter, and nothing at all
// for the shipped default.
//
// It is read off the RESOLVED profiles, the same reading Warnings takes and for the same
// reason: the value that decides a file is its own root's, and a notice derived from the
// top level would announce a deinterlace to an operator whose roots all override it away,
// or stay silent for the one who wrote it inside a single entry.
func (c *Config) deinterlaceNotices() []string {
	roots := c.RootProfiles()
	if len(roots) == 0 {
		return deinterlaceNotice(c.TopLevelProfile(), "")
	}
	var n []string
	for _, r := range roots {
		n = append(n, deinterlaceNotice(r.Profile, r.Clean)...)
	}
	return n
}

// deinterlaceNotice is the statement one resolved profile earns. root names the tree it is
// about; "" names none, which is what a configuration with no roots at all gets.
func deinterlaceNotice(p Profile, root string) []string {
	f, ok := p.DeinterlaceFilter()
	if !ok || !f.Enabled() {
		return nil
	}
	where := ""
	if root != "" {
		where = "library root " + root + ": "
	}
	return []string{where + deinterlaceKey + " is " + f.Value + " - THE REPLACEMENT IS NO LONGER THE SAME " +
		"CONTENT AS THE SOURCE. Every interlaced file under this root is deinterlaced with `" + f.Spec +
		"` before it is encoded, which removes the interlacing the source carried: the original fields " +
		"cannot be recovered from the replacement, and the swap deletes the original. The frame rate is " +
		"preserved and every gate still applies at full strength - the perceptual gate scores the encode " +
		"against a reference put through the SAME filter, so it measures this encode rather than the " +
		"difference the filter made - but a file decided under this key is a converted file, not a " +
		"re-encoded copy of what you had. Set " + deinterlaceKey + ": " + deinterlace.Off +
		" (the default) to skip interlaced sources instead."}
}

// Warnings reports configurations that are VALID but weaken a safety gate — the
// things a delete-capable tool must say out loud rather than absorb silently. They
// are not errors: each is a legitimate choice, and refusing to start would be
// wrong. Staying quiet about them would also be wrong, because the config still
// LOOKS like it has a worst-frame floor when it no longer meaningfully does.
//
// `validate` prints these, and `run`/`serve` log them at startup.
//
// A WARNING IS ALWAYS A WEAKENED GATE. Something that is merely worth stating about a
// configuration - including a shipped default worth stating - belongs in Notices,
// because a default configuration that warns is how an operator learns to skip
// warnings, and the next one will be a real gate they have turned off.
// A warning is emitted ONCE PER AFFECTED ROOT and NAMES that root, because the gates are
// now per root: one process may run over a film library with every floor in place and a
// grainy-anime library with the worst-frame floor turned off, and an unattributed
// "vmaf_min_pool is 0" would leave an operator unable to tell which of their libraries
// had lost it. A root whose resolved profile did not weaken a gate contributes no
// warning about it.
func (c *Config) Warnings() []string {
	roots := c.RootProfiles()
	if len(roots) == 0 {
		// No roots to attribute a weakened gate to (a Config assembled by hand; Validate
		// refuses to RUN one). The top-level profile is still what would decide files, so
		// it is still reported - just with nothing to name.
		return c.TopLevelProfile().warnings("")
	}
	var w []string
	for _, r := range roots {
		w = append(w, r.Profile.warnings(r.Clean)...)
	}
	return w
}

// envKey maps one HOLDFAST_* variable to the configuration key it overrides: the prefix
// stripped and the name lower-cased (HOLDFAST_CRF -> crf). A variable name carries no "."
// to nest with, so a quality entry is spelled with an underscore after the map's name and
// mapped to the nested key here: HOLDFAST_QUALITY_NVENC -> quality.nvenc, and
// HOLDFAST_QUALITY_AV1_NVENC -> quality.av1_nvenc (only the first underscore nests, since
// a registry key may carry one of its own).
func envKey(s string) string {
	k := strings.ToLower(strings.TrimPrefix(s, envPrefix))
	if rest, ok := strings.CutPrefix(k, qualityEnvPrefix); ok && rest != "" {
		return qualityKey + "." + rest
	}
	return k
}

// requireWholeQuality refuses a quality entry whose value is not a whole number, naming
// the entry and the value, and a `quality` key that is not a mapping at all.
func requireWholeQuality(raw any, path string) error {
	if raw == nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s must be a mapping of registry encoder key to that encoder's quality (e.g. %s: {nvenc: 24}): %#v in %s is not one",
			qualityKey, qualityKey, raw, path)
	}
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !isWholeNumber(m[key]) {
			return fmt.Errorf("%s.%s must be a whole number on that encoder's scale: %#v in %s is not one",
				qualityKey, key, m[key], path)
		}
	}
	return nil
}

// validateQuality refuses every quality entry that names no encoder with a scale of its
// own, or whose value is outside that encoder's scale, in key order so the first refusal
// is the same on every run.
func (c *Config) validateQuality() error {
	keys := make([]string, 0, len(c.Quality))
	for key := range c.Quality {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := encoder.ValidateQualityKey(key, c.Quality[key]); err != nil {
			return err
		}
	}
	return nil
}
