// Package encoder is the TRANSCODE-6 codec matrix: a registry describing every
// selectable encoder (the software libx265, SVT-AV1 and libx264, and the hardware encoders
// NVENC/QSV/VAAPI/AMF for HEVC, AV1 and H.264). Nothing here assumes an encoder works or runs
// one: the runtime capability check is internal/encoder/hwprobe, apart so that what only reads
// the registry (internal/config and all that imports it) does not depend on internal/probe.
package encoder

import "sort"

// Spec describes one selectable encoder.
type Spec struct {
	// Key is the config `encoder:` value (e.g. "cpu", "svtav1", "nvenc").
	Key string
	// FFmpegCodec is the ffmpeg -c:v value (e.g. "libx265", "hevc_nvenc").
	FFmpegCodec string
	// TargetCodec is what ffprobe reports codec_name as for the OUTPUT: "hevc", "av1" or
	// "h264". Drives the engine's skip-already-target guard, the codec-family guard
	// (Family) and verifyAgainst's codec check.
	TargetCodec string
	// Hardware reports whether this encoder needs a GPU/device. Hardware encoders
	// are gated behind hwprobe.Available at run time - never assumed to work.
	Hardware bool
	// API is the hardware interface the encoder runs through - APINVENC, APIQSV, APIVAAPI or
	// APIAMF - and "" for a software encoder. The command line is built per API (the device
	// it opens, the upload, the quality option's spelling) and then per codec, so an H.264
	// or AV1 encoder of one vendor shares its HEVC sibling's device and rate-control shape.
	API string
	// PixelFormats is the encoder's "Supported pixel formats:" line from the pinned
	// ffmpeg, verbatim and space-separated (see formats.go for the source and the test
	// that re-reads it from the binary). It is what InputFormat chooses from.
	PixelFormats string
	// UploadFormats is, for an encoder that accepts only hardware surfaces (VAAPI), the
	// software formats this build uploads to it through `format=<fmt>,hwupload`; "" for
	// every encoder that takes software frames directly (see formats.go).
	UploadFormats string
	// Quality is the scale this encoder's quality-targeted rate control is set on: the
	// option, its range and the configuration key that sets it (see quality.go).
	Quality QualityScale
	// A53CC says ffmpeg's -a53cc option makes this encoder write the closed captions of the
	// frames it is handed, measured on the pinned build. libx265 writes none without it; libx264
	// writes them unless it is told not to, and is told to where they matter
	// (docs/design/encode-plan.md#closed-captions).
	A53CC bool
}

// registry is the source of truth for every selectable encoder, keyed by its
// config value. Keyed also by the raw ffmpeg codec name as a convenience alias
// (see init) so `encoder: libsvtav1` works the same as `encoder: svtav1`.
var registry = map[string]Spec{
	"cpu": {Key: "cpu", FFmpegCodec: "libx265", TargetCodec: "hevc", Hardware: false,
		PixelFormats: pixFmtsLibx265, Quality: scaleCRF, A53CC: true},
	"svtav1": {Key: "svtav1", FFmpegCodec: "libsvtav1", TargetCodec: "av1", Hardware: false,
		PixelFormats: pixFmtsLibsvtav1, Quality: scaleCRF},
	"nvenc": {Key: "nvenc", FFmpegCodec: "hevc_nvenc", TargetCodec: "hevc", Hardware: true, API: APINVENC,
		PixelFormats: pixFmtsNVENC, Quality: scaleNVENC},
	"av1_nvenc": {Key: "av1_nvenc", FFmpegCodec: "av1_nvenc", TargetCodec: "av1", Hardware: true, API: APINVENC,
		PixelFormats: pixFmtsNVENC, Quality: scaleAV1NVENC},
	"qsv": {Key: "qsv", FFmpegCodec: "hevc_qsv", TargetCodec: "hevc", Hardware: true, API: APIQSV,
		PixelFormats: pixFmtsQSV, Quality: scaleQSV},
	"vaapi": {Key: "vaapi", FFmpegCodec: "hevc_vaapi", TargetCodec: "hevc", Hardware: true, API: APIVAAPI,
		PixelFormats: pixFmtsVAAPI, UploadFormats: uploadFormatsVAAPI, Quality: scaleVAAPI},
	"amf": {Key: "amf", FFmpegCodec: "hevc_amf", TargetCodec: "hevc", Hardware: true, API: APIAMF,
		PixelFormats: pixFmtsAMF, Quality: scaleAMF},

	// The T27 encoders (decided by the owner (T27)): H.264 in software and on every vendor,
	// and AV1 on Intel and AMD. Each key is its ffmpeg codec name but libx264's, which is
	// spelled like svtav1 (the codec name stays an alias of it).
	"x264": {Key: "x264", FFmpegCodec: "libx264", TargetCodec: "h264", Hardware: false,
		PixelFormats: pixFmtsLibx264, Quality: scaleCRF, A53CC: true},
	"h264_nvenc": {Key: "h264_nvenc", FFmpegCodec: "h264_nvenc", TargetCodec: "h264", Hardware: true, API: APINVENC,
		PixelFormats: pixFmtsNVENC, Quality: scaleH264NVENC},
	"h264_qsv": {Key: "h264_qsv", FFmpegCodec: "h264_qsv", TargetCodec: "h264", Hardware: true, API: APIQSV,
		PixelFormats: pixFmtsH264QSV, Quality: scaleH264QSV},
	"h264_vaapi": {Key: "h264_vaapi", FFmpegCodec: "h264_vaapi", TargetCodec: "h264", Hardware: true, API: APIVAAPI,
		PixelFormats: pixFmtsVAAPI, UploadFormats: uploadFormatsH264VAAPI, Quality: scaleH264VAAPI},
	"h264_amf": {Key: "h264_amf", FFmpegCodec: "h264_amf", TargetCodec: "h264", Hardware: true, API: APIAMF,
		PixelFormats: pixFmtsAMF, Quality: scaleH264AMF},
	"av1_qsv": {Key: "av1_qsv", FFmpegCodec: "av1_qsv", TargetCodec: "av1", Hardware: true, API: APIQSV,
		PixelFormats: pixFmtsAV1QSV, Quality: scaleAV1QSV},
	"av1_vaapi": {Key: "av1_vaapi", FFmpegCodec: "av1_vaapi", TargetCodec: "av1", Hardware: true, API: APIVAAPI,
		PixelFormats: pixFmtsVAAPI, UploadFormats: uploadFormatsVAAPI, Quality: scaleAV1VAAPI},
	"av1_amf": {Key: "av1_amf", FFmpegCodec: "av1_amf", TargetCodec: "av1", Hardware: true, API: APIAMF,
		PixelFormats: pixFmtsAMF, Quality: scaleAV1AMF},
}

// The hardware interfaces an encoder runs through (Spec.API).
const (
	APINVENC = "nvenc"
	APIQSV   = "qsv"
	APIVAAPI = "vaapi"
	APIAMF   = "amf"
)

// aliases maps the raw ffmpeg -c:v codec name to its registry key, so
// `encoder: libsvtav1` (or `encoder: hevc_nvenc`, etc.) is accepted the same as
// the short key.
var aliases map[string]string

func init() {
	aliases = make(map[string]string, len(registry))
	for key, spec := range registry {
		aliases[spec.FFmpegCodec] = key
	}
}

// Lookup resolves a config `encoder:` value (a registry key or a raw ffmpeg codec
// name alias) to its Spec. ok is false for an unknown key.
func Lookup(key string) (Spec, bool) {
	if spec, ok := registry[key]; ok {
		return spec, true
	}
	if canon, ok := aliases[key]; ok {
		return registry[canon], true
	}
	return Spec{}, false
}

// TargetCodecs returns every value ffprobe reports as codec_name for an output that
// SOME encoder in this registry could have produced, deduplicated and sorted.
//
// It answers "could this build have written this file", which is a different question
// from Lookup(cfg.Encoder).TargetCodec's "is this file at the codec currently
// configured". A file already on disk was written by whichever encoder was configured
// when it was written, and `encoder:` is an ordinary config key an operator may change
// between runs - so anything deciding the FATE of a file holdfast wrote has to ask the
// first question, never the second.
func TargetCodecs() []string {
	seen := make(map[string]bool, len(registry))
	out := make([]string, 0, len(registry))
	for _, spec := range registry {
		if !seen[spec.TargetCodec] {
			seen[spec.TargetCodec] = true
			out = append(out, spec.TargetCodec)
		}
	}
	sort.Strings(out)
	return out
}

// Auto is the `encoder:` value that chooses, per job, among the hardware HEVC encoders this
// host's start-time probe found usable (AutoOrder), and otherwise does what hw_fallback says.
// It is not a registry key: Lookup does not resolve it, and a job always runs a concrete
// encoder (docs/design/hardware.md#auto).
const Auto = "auto"

// AutoOrder is the order `auto` tries the hardware encoders in. Every one targets HEVC, as
// the software encoder `auto` falls back to does, so a file's target codec does not depend on
// which one a host has: the already-at-target skip and the output-codec check read the same
// answer for every job. NVENC first and AMF last, VAAPI before AMF because AMD's own advice
// on Linux is VA-API through Mesa (P3), QSV before VAAPI because on Intel it is the vendor's
// own runtime: ASSUMED as a preference order, not measured, until the hardware reports
// (brief T43) compare them.
var AutoOrder = []string{"nvenc", "qsv", "vaapi", "amf"}

// AutoTargetCodec is what every encoder `auto` can choose produces.
const AutoTargetCodec = "hevc"

// Valid reports whether key is an `encoder:` value this build accepts: a registry key, an
// ffmpeg codec alias of one, or Auto.
func Valid(key string) bool {
	if key == Auto {
		return true
	}
	_, ok := Lookup(key)
	return ok
}

// TargetCodecOf is what an output under the `encoder:` value key is in: its registry
// encoder's target codec, or AutoTargetCodec for Auto. ok is false for an unknown key.
func TargetCodecOf(key string) (string, bool) {
	if key == Auto {
		return AutoTargetCodec, true
	}
	spec, ok := Lookup(key)
	return spec.TargetCodec, ok
}

// SoftwareFallback is the software encoder of spec's codec: cpu (libx265) for the HEVC
// encoders, svtav1 for AV1 and x264 (libx264) for H.264. A software spec is its own.
func SoftwareFallback(spec Spec) Spec {
	if !spec.Hardware {
		return spec
	}
	switch spec.TargetCodec {
	case "av1":
		return registry["svtav1"]
	case "h264":
		return registry["x264"]
	}
	return registry["cpu"]
}

// KnownWithAuto is Known plus Auto, for a refusal that lists every accepted value.
func KnownWithAuto() []string { return append(Known(), Auto) }

// Known returns every registered encoder key, sorted for stable error messages.
func Known() []string {
	keys := make([]string, 0, len(registry))
	for k := range registry {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// THE CODEC FAMILIES: the order this build ranks the codecs it writes in, from the least to
// the most efficient - H.264, then HEVC, then AV1. A source already in a family ranked above
// a job's target is not re-encoded into it (brief §10.3, decided by the owner (T27)): an
// H.264 target leaves HEVC and AV1 sources alone, and an HEVC target leaves AV1 sources
// alone. The order is the conventional one the brief presupposes, ASSUMED rather than
// measured here. A codec this build does not write (MPEG-2, VC-1, MPEG-4 Part 2, VP9 and the
// rest) has no rank, so this rule never skips it: it is decided exactly as it was before the
// families existed. "h265" is ffprobe's legacy alias for hevc.
var familyRank = map[string]int{"h264": 1, "hevc": 2, "h265": 2, "av1": 3}

// BetterFamily reports whether a source in codec is already in a family ranked above target,
// so re-encoding it into target would trade a more efficient codec for a less efficient one.
// A codec with no rank, or a target with none, is never better.
func BetterFamily(codec, target string) bool {
	s, t := familyRank[codec], familyRank[target]
	return s > 0 && t > 0 && s > t
}
