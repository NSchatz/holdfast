package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/v2"

	"github.com/NSchatz/holdfast/internal/deinterlace"
	"github.com/NSchatz/holdfast/internal/encoder"
)

// Per-library profiles: one resolved set of engine knobs per library root.
//
// A `library_roots` entry is EITHER a plain string (the whole list was that until this
// existed, and still may be) or a mapping carrying `path` plus any subset of the closed
// knob set below. The string form means "this root, all defaults", so every configuration
// written against the flat list resolves to exactly what it always did.
//
// Resolution is THREE layers, innermost last: built-in default <- top-level (the YAML
// file, then HOLDFAST_*) <- the entry's own profile. It keeps the same zero-vs-absent
// discipline koanf's defaults layer gives at the top level: a key PRESENT in a profile
// overrides whatever its value, so `crf: 0` means 0, and an ABSENT key inherits.
//
// There is deliberately no new top-level key and no environment spelling that addresses
// one root: the profile lives inside the entry, so `knownKeys` needs no new member and
// `HOLDFAST_CRF` keeps exactly the power over the file's top level that it had.

// Layer names which of the three layers supplied a resolved knob value. It is recorded
// per knob per root because `holdfast validate` must print the configuration the
// inheritance PRODUCED rather than the file as written, and a value with no layer beside
// it leaves an operator unable to tell an inherited default from a choice they made.
type Layer string

// The three layers, in the order they override one another. Each is spelled to read as
// the tail of "... came from <layer>", because that is the only sentence it is ever put
// in and a token an operator has to translate is a token they will misread.
const (
	LayerDefault  Layer = "the built-in default"
	LayerTopLevel Layer = "the top-level configuration"
	LayerProfile  Layer = "this root's own profile"
)

// profileKnobs is THE enumeration of the knobs a library_roots entry may override, and
// it is the only one. isProfileKnob (half of the acceptance check that refuses anything
// else inside an entry) and resolveRoots (which seeds each root's profile from the
// top-level value of every knob named here) both read it, so the set an entry is allowed
// to carry and the set the resolver actually resolves cannot drift apart - and a knob
// added to one without the other would be a knob an operator may write that nothing
// reads.
//
// It is CLOSED. Everything else is either a typo or a key that describes the PROCESS
// rather than a library, and both are startup refusals: silently ignoring `workers: 4`
// inside an entry is how an operator comes to believe a root has a worker count it
// does not.
//
// `exclude_paths` and `include_paths` are deliberately absent FROM THIS SET while being
// keys an entry may carry (see filterKeys). They are resolved by the same three layers
// and replaced whole by an entry that names them, but they are not knobs: a knob decides
// what happens to a file, and a filter decides whether a file is looked at at all. The
// digest below is taken over this set alone, which is what keeps a filter edit from
// moving the digest every terminal row records and detaching each row from the profile
// that decided it. A root's filters live in Root.Filters.
//
// The four STREAM-SELECTION keys at the end are knobs and are digested, which is the
// opposite ruling from the one the filters above got: a filter decides whether a file is
// offered, and these decide which of its streams survive, which is what happens TO a
// file. Appending them moves every existing root's digest exactly once, because the
// digest input gains four knob names - a bounded, accepted consequence, and one that
// re-opens no terminal row, since what re-opens a row is the inputs it recorded and
// never a digest (see store.DecisionInputs).
var profileKnobs = []string{
	"encoder", "crf", "preset", "pixel_format", "container_ext",
	"min_bitrate_kbps", "min_savings_percent", "skip_hardlinked",
	"vmaf_enable", "min_vmaf", "vmaf_min_pool", "vmaf_min_chroma",
	"vmaf_subsample", "vmaf_model",
	audioLanguagesKey, subtitleLanguagesKey, keepCommentaryKey, remuxOnlyKey,
	// The language whose first kept audio track is made the default one, on the deinterlace
	// knob's terms: it contributes to the digest only where it is set, so a root that does
	// not set it digests as it did before the key existed.
	defaultAudioLanguageKey,
	// The deinterlace knob is LAST, and its digest contribution is conditional (see
	// Digest): a root that does not ask for a deinterlace digests to exactly what this
	// build computed for it before the knob existed, which is what keeps a terminal row
	// written yesterday attached to the profile that decided it. A root that DOES ask for
	// one is deciding its files differently and must digest differently.
	deinterlaceKey,
	// The two RESOLUTION-CEILING knobs, appended on exactly the deinterlace knob's terms
	// and for exactly its reason: each contributes to the digest only where its resolved
	// value is something other than the shipped default, so a root that sets no ceiling
	// digests to what this build computed for it before either key existed. A root that
	// sets one is deciding its files differently in the strongest sense this configuration
	// has - its replacements are a smaller picture than their sources - and must not share
	// a digest with one that does not.
	maxHeightKey,
	downscaleAckKey,
	// The audio keys (docs/design/audio.md), on the deinterlace knob's terms: each contributes
	// only where it is not its shipped default, so a root that sets none of them digests as
	// it did before they existed. They sit ahead of the two hardware knobs, which is where
	// their conditional rule makes the position immaterial to every existing digest.
	audioReencodeKey, audioCodecKey, audioMonoKbpsKey, audioStereoKbpsKey, audio51KbpsKey,
	audio71KbpsKey, keepOriginalAudioKey, audioDownmixKey, audioLoudnessKey,
	// Whether text subtitles are also copied to sidecars, on the deinterlace knob's terms:
	// it contributes to the digest only where it is not the shipped `off`.
	subtitleSidecarsKey,
	// Whether black bars are detected and cut away, on the deinterlace knob's terms: it
	// contributes to the digest only where it is not the shipped `off`.
	cropKey,
	// What a job does to a Dolby Vision profile 7 source, on the same terms: it contributes
	// only where it is not the shipped `skip`.
	dolbyVisionP7Key,
	// The playability gate's two keys, on the deinterlace knob's terms: each contributes only
	// where it is not its shipped default (16 cold starts, segments on), so a root that sets
	// neither digests as it did before they existed. They sit ahead of the hardware knobs, where
	// their conditional rule makes the position immaterial to every existing digest.
	playabilityColdStartsKey, playabilitySegmentsKey,
	// What a job does where its hardware encoder is missing or fails, appended on the
	// deinterlace knob's terms: it contributes to the digest only where it is not the
	// shipped `skip`, so a root that sets nothing digests as it did before the key existed.
	hwFallbackKey,
	// How a job's source is decoded, on the same terms: it contributes only where it is not
	// the shipped `software`.
	hwDecodeKey,
	// Whether libx265 is told to code open or closed GOPs, on the same terms: it contributes
	// only where it is set at all. Absent is the shipped state, in which libx265 is told
	// nothing and keeps its own default, so a root that does not set it digests as it did
	// before the key existed; either written value changes the command line and digests apart.
	x265OpenGOPKey,
	// Whether `pixel_format: auto` keeps the source's bit depth rather than flooring it at
	// 10, on the same terms: it contributes only where it is not the shipped `false`, so a
	// root that sets nothing digests as it did before the key existed.
	keepBitDepthKey,
}

// ProfileKnobs returns the closed set of knobs a library_roots entry may override, in
// the order a resolved profile is printed and digested. It returns a copy: the set is
// closed, and a caller must not be able to open it.
func ProfileKnobs() []string { return append([]string(nil), profileKnobs...) }

// isProfileKnob reports whether key names a knob an entry may override.
func isProfileKnob(key string) bool {
	for _, k := range profileKnobs {
		if k == key {
			return true
		}
	}
	return false
}

// entryKeyList renders everything a library_roots entry may carry beside its path, for
// the refusals that tell an operator what is accepted. It is derived from the four sets
// rather than restated, so a key added to any of them reaches the message it is refused
// by. `rules` is last because it is the one that is neither a knob nor a filter: a list of
// per-band overrides, which is why it has no top-level counterpart to inherit from. The
// watch keys sit beside it for the same reason - they are written here and nowhere else.
func entryKeyList() string {
	keys := append(append([]string(nil), profileKnobs...), filterKeys...)
	keys = append(keys, watchKeys...)
	return strings.Join(append(keys, rulesKey, priorityKey, scratchDirKey), ", ")
}

// rootPathKey is the one key inside an entry that is not a knob: which tree the profile
// is about. Spelled once so the acceptance check, the parser and the refusal messages
// cannot disagree about it.
const rootPathKey = "path"

// Profile is one library root's RESOLVED engine knobs - the values that decide what
// happens to a file under that root. Every field is a knob in profileKnobs and carries
// the same `yaml` tag as the top-level key it inherits from, which is what lets the
// resolver decode a profile out of the same map shape koanf hands the top level.
//
// The two pointer fields keep the meaning they have on Config: nil is the built-in
// default rather than a false the operator never wrote. After Load they are never nil
// (the defaults layer supplies both), so the accessors exist for a Profile assembled by
// hand.
type Profile struct {
	Encoder           string  `yaml:"encoder"`
	CRF               int     `yaml:"crf"`
	Preset            string  `yaml:"preset"`
	PixelFormat       string  `yaml:"pixel_format"`
	ContainerExt      string  `yaml:"container_ext"`
	MinBitrateKbps    int     `yaml:"min_bitrate_kbps"`
	MinSavingsPercent int     `yaml:"min_savings_percent"`
	SkipHardlinked    *bool   `yaml:"skip_hardlinked"`
	VmafEnable        *bool   `yaml:"vmaf_enable"`
	MinVmaf           float64 `yaml:"min_vmaf"`
	VmafMinPool       float64 `yaml:"vmaf_min_pool"`
	VmafMinChroma     float64 `yaml:"vmaf_min_chroma"`
	VmafSubsample     int     `yaml:"vmaf_subsample"`
	VmafModel         string  `yaml:"vmaf_model"`

	// The stream-selection knobs. The two lists are EMPTY by default, which means carry
	// every stream of that type; the two pointers keep the same nil-is-the-default
	// meaning the pointers above keep, so a Profile assembled by hand reads as the
	// SHIPPED default rather than as the struct zero. See selection.go.
	AudioLanguages    []string `yaml:"audio_languages"`
	SubtitleLanguages []string `yaml:"subtitle_languages"`
	KeepCommentary    *bool    `yaml:"keep_commentary"`
	RemuxOnly         *bool    `yaml:"remux_only"`
	// DefaultAudioLanguage is the language whose first kept audio track is made the default
	// one, as written; "" (the default) chooses no language. See selection.go.
	DefaultAudioLanguage string `yaml:"default_audio_language"`

	// Deinterlace is the filter an interlaced source under this root is deinterlaced with,
	// `off` (the default) leaving it skipped. "" is the same statement as `off`, which is
	// what a Profile assembled in Go carries. See Config.Deinterlace for the whole of what
	// the key means.
	Deinterlace string `yaml:"deinterlace"`

	// MaxHeight is the OUTPUT height ceiling: a source taller than it is scaled down to it
	// before it is encoded, one at or below it is left alone. 0 - the default, and what a
	// Profile assembled in Go carries - is no ceiling at all, which is what this tool did
	// before the key existed.
	//
	// DownscaleAck is the operator's separate affirmation that a replacement with fewer
	// pixels than its source is acceptable. It keeps the nil-is-the-default meaning the
	// pointers above keep, and its default is FALSE. See ceiling.go for why it is a second
	// key rather than a second reading of the first.
	MaxHeight    int   `yaml:"max_height"`
	DownscaleAck *bool `yaml:"downscale_acknowledged"`

	// The audio keys (see audio.go and docs/design/audio.md). "" and 0 and nil are each key's
	// default, which is what a Profile assembled in Go carries: every audio track copied.
	AudioReencode     string `yaml:"audio_reencode"`
	AudioCodec        string `yaml:"audio_codec"`
	AudioMonoKbps     int    `yaml:"audio_mono_kbps"`
	AudioStereoKbps   int    `yaml:"audio_stereo_kbps"`
	Audio51Kbps       int    `yaml:"audio_51_kbps"`
	Audio71Kbps       int    `yaml:"audio_71_kbps"`
	KeepOriginalAudio *bool  `yaml:"keep_original_audio"`
	AudioDownmix      string `yaml:"audio_downmix"`
	AudioLoudness     string `yaml:"audio_loudness"`
	// SubtitleSidecars is whether a job under this root writes text subtitle sidecars:
	// SubtitleSidecarsOff or SubtitleSidecarsText. "" is the default, off. See
	// Config.SubtitleSidecars.
	SubtitleSidecars string `yaml:"subtitle_sidecars"`

	// Crop is whether a job under this root detects its source's black bars and cuts them
	// away: CropOff or CropAuto. "" is the default, off. See Config.Crop.
	Crop string `yaml:"crop"`
	// DolbyVisionP7 is what a job under this root does to a Dolby Vision profile 7 source:
	// DolbyVisionP7Skip or DolbyVisionP7Convert. "" is the default, skip. See
	// Config.DolbyVisionP7.
	DolbyVisionP7 string `yaml:"dolby_vision_p7"`

	// PlayabilityColdStarts and PlayabilitySegments are the playability gate's two keys under
	// this root. nil is each one's default (DefaultPlayabilityColdStarts, and true), which is
	// what a Profile assembled in Go carries: the gate runs. See Config.PlayabilityColdStarts
	// and playability.go.
	PlayabilityColdStarts *int  `yaml:"playability_cold_starts"`
	PlayabilitySegments   *bool `yaml:"playability_segments"`

	// HWFallback is what a job under this root does where its hardware encoder is missing
	// or fails: HWFallbackSkip or HWFallbackSoftware. "" is the default, skip, which is
	// what a Profile assembled in Go carries. See Config.HWFallback.
	HWFallback string `yaml:"hw_fallback"`

	// HWDecode is how a job under this root decodes its source: HWDecodeSoftware or
	// HWDecodeHardware. "" is the default, software. See Config.HWDecode.
	HWDecode string `yaml:"hw_decode"`

	// X265OpenGOP is whether libx265 codes open GOPs under this root: nil (the default) passes
	// nothing and leaves libx265's own default in force, true passes open-gop=1 and false
	// open-gop=0. It is a libx265 parameter and no other encoder reads it. See
	// Config.X265OpenGOP.
	X265OpenGOP *bool `yaml:"x265_open_gop"`

	// KeepBitDepth is whether `pixel_format: auto` keeps a source's own bit depth under this
	// root rather than flooring it at 10. nil is the default, false, which is what a Profile
	// assembled in Go carries. See Config.KeepBitDepth and bitdepth.go.
	KeepBitDepth *bool `yaml:"keep_bit_depth"`

	// Rules are this root's ordered, first-match resolution bands (see rules.go). They are
	// NOT a knob and carry no `yaml` tag of their own: they are resolved out of the entry
	// before the knob map is decoded, and a rule supplies a subset of the knobs above for
	// the files its band admits.
	//
	// They live on the PROFILE rather than beside it because they DECIDE what happens to a
	// file - which is the same test that put the stream-selection knobs in profileKnobs and
	// kept the path filters out - and because the digest has to see them: two roots that
	// differ only in their rules decide their files differently and must not carry one
	// identifier. A root with none digests exactly as it did before rules existed.
	Rules Rules `yaml:"-"`
}

// VmafGate reports whether the VMAF gate is enabled for this root, defaulting to true
// when unset.
func (p Profile) VmafGate() bool { return vmafGate(p.VmafEnable) }

// HardlinkSkip reports whether hard-linked sources are skipped under this root,
// defaulting to true when unset.
func (p Profile) HardlinkSkip() bool { return hardlinkSkip(p.SkipHardlinked) }

// ContainerMatchesSource reports whether this root's ContainerExt is the "match the
// source" sentinel rather than a forced extension.
func (p Profile) ContainerMatchesSource() bool { return containerMatchesSource(p.ContainerExt) }

// PixelFormatAuto reports whether this root's PixelFormat is the "derive per source"
// sentinel rather than a forced pixel format.
func (p Profile) PixelFormatAuto() bool { return pixelFormatAuto(p.PixelFormat) }

// DeinterlaceFilter is the filter an interlaced source under this root is deinterlaced
// with, and ok reports whether the configured value resolves at all. It is THE reading of
// this knob: the guard that decides whether an interlaced source is skipped, the encoder
// that applies the filter and the perceptual gate that builds its reference from it all go
// through here, so no two of them can resolve one value differently.
func (p Profile) DeinterlaceFilter() (deinterlace.Filter, bool) {
	return deinterlace.Lookup(p.Deinterlace)
}

// DeinterlaceEnabled reports whether this root asks for a deinterlace at all. A value that
// does not resolve is NOT enabled here - Validate refuses it at start, and a reader past
// that point must not treat an unresolvable value as an instruction to transform a file.
func (p Profile) DeinterlaceEnabled() bool {
	f, ok := p.DeinterlaceFilter()
	return ok && f.Enabled()
}

// values renders the resolved knobs in profileKnobs order, as the canonical text the
// digest is taken over and as the values `validate` prints. Both readings come from
// here so the digest and the printed configuration can never describe different
// profiles.
//
// The two tri-state pointers are rendered RESOLVED (through the accessors above), never
// as "nil" or "set": two profiles that behave identically must digest identically, and
// an absent skip_hardlinked and an explicit `true` behave identically.
//
// A float is formatted with 'g' and -1 precision, which is the shortest text that
// round-trips back to the same float64 - so 95 and 95.0 are one value here, as they are
// to the gate.
//
// A LIST is rendered through renderLanguages - canonical, so two lists that decide every
// file identically render to one text - and an empty one renders as the `none` token
// rather than as nothing at all, for the reasons selection.go gives. The two new booleans
// are rendered RESOLVED, exactly as the two above them are.
func (p Profile) values() []string {
	f := func(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
	vals := []string{
		p.Encoder,
		strconv.Itoa(p.CRF),
		p.Preset,
		p.PixelFormat,
		p.ContainerExt,
		strconv.Itoa(p.MinBitrateKbps),
		strconv.Itoa(p.MinSavingsPercent),
		strconv.FormatBool(p.HardlinkSkip()),
		strconv.FormatBool(p.VmafGate()),
		f(p.MinVmaf),
		f(p.VmafMinPool),
		f(p.VmafMinChroma),
		strconv.Itoa(p.VmafSubsample),
		p.VmafModel,
		renderLanguages(p.AudioLanguages),
		renderLanguages(p.SubtitleLanguages),
		strconv.FormatBool(p.CommentaryKept()),
		strconv.FormatBool(p.RemuxOnlyEnabled()),
		renderDefaultAudioLanguage(p.DefaultAudioLanguage),
		renderDeinterlace(p.Deinterlace),
		renderMaxHeight(p.MaxHeight),
		strconv.FormatBool(p.DownscaleAcknowledged()),
	}
	vals = append(vals, p.audioValues()...)
	vals = append(vals, p.SubtitleSidecarsMode(), p.CropMode(), p.DolbyVisionP7Mode())
	vals = append(vals, p.playabilityValues()...)
	return append(vals, p.HWFallbackMode(), p.HWDecodeMode(), p.OpenGOPMode(), strconv.FormatBool(p.BitDepthKept()))
}

// renderDeinterlace is the deinterlace knob as `validate` prints it and as the digest reads
// it: the RESOLVED value, so the empty string a Profile assembled in Go carries and the
// `off` a configuration file writes are one value here, exactly as the tri-state pointers
// above are rendered resolved. Two profiles that deinterlace nothing must render alike.
func renderDeinterlace(v string) string {
	if strings.TrimSpace(v) == "" {
		return deinterlace.Off
	}
	return v
}

// digestLength is how many hex characters of the SHA-256 a profile digest carries. It is
// a LEDGER field, printed beside a path on every terminal row and repeated in every
// exported line, so the full 64 characters would cost far more than they buy: 16 hex
// characters is 64 bits, and the set being distinguished is the handful of profiles one
// operator wrote in one YAML file.
const digestLength = 16

// Digest is a stable identifier for this profile's RESOLVED overridable values.
//
// It is on the ledger row beside the deciding root because the root path alone stops
// being interpretable the moment the profile is edited: a terminal row would go on
// naming /mnt/tv while /mnt/tv now means something else, and the record of what decided
// that file would be gone. Two rows decided under identical resolved values carry the
// same digest whatever the file said, and a row decided under any different value
// carries a different one.
//
// The knob NAME is hashed beside its value, and the values are separated rather than
// concatenated, so no two different profiles can produce one text: without that,
// preset "slow" + model "auto" and preset "slowauto" + model "" would be the same bytes.
//
// The DEINTERLACE knob is hashed on exactly the same terms and for exactly the same
// reason: only where its resolved value is something other than `off`. A root that
// deinterlaces nothing behaves identically to one written before the knob existed, so it
// digests identically, and a terminal row written yesterday stays attached to the profile
// that decided it. A root that asks for ANYTHING else is deciding its files differently -
// its replacements are not the same content as their sources - and must not share a digest
// with one that does not. The test is the rendered VALUE and not "does this build accept
// it", so a value nobody can resolve still digests apart from the default rather than
// collapsing into it.
//
// The RULES are hashed after the knobs and ONLY when there are any, which is what keeps a
// root with no rules - every root every configuration written before this item has - at
// exactly the digest this build computed for it before. Two roots differing only in their
// rules differ here, because a rule changes which threshold a file is compared against and
// a row attributed to a profile that no longer decides it that way is a row nobody can
// interpret. An EMPTY rules list is the same state as an absent one (parseRules collapses
// the two), so writing `rules: []` moves no digest either.
func (p Profile) Digest() string {
	var b strings.Builder
	vals := p.values()
	for i, knob := range profileKnobs {
		if digestSilent(profileKnobs[i], vals[i]) {
			continue
		}
		b.WriteString(knob)
		b.WriteByte('=')
		b.WriteString(vals[i])
		b.WriteByte('\n')
	}
	if len(p.Rules) > 0 {
		b.WriteString(rulesKey)
		b.WriteByte('=')
		b.WriteString(p.Rules.Canonical())
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:digestLength]
}

// digestSilent reports whether this knob at this RENDERED value contributes nothing to the
// digest, because the value is the one every configuration written before the knob existed
// resolves to. It is the whole of the conditional rule Digest describes, in one place, so a
// knob added on those terms cannot be half-added.
//
// The test is the rendered VALUE and not "does this build accept it", so a value nobody can
// resolve still digests apart from the default rather than collapsing into it.
func digestSilent(knob, value string) bool {
	if silent, ok := audioDigestSilent(knob, value); ok {
		return silent
	}
	if silent, ok := playabilityDigestSilent(knob, value); ok {
		return silent
	}
	switch knob {
	case defaultAudioLanguageKey:
		return value == noLanguages
	case deinterlaceKey:
		return value == deinterlace.Off
	case maxHeightKey:
		return value == noCeiling
	case downscaleAckKey:
		return value == "false"
	case hwFallbackKey:
		return value == HWFallbackSkip
	case hwDecodeKey:
		return value == HWDecodeSoftware
	case keepBitDepthKey:
		return value == "false"
	case subtitleSidecarsKey:
		return value == SubtitleSidecarsOff
	case cropKey:
		return value == CropOff
	case dolbyVisionP7Key:
		return value == DolbyVisionP7Skip
	case x265OpenGOPKey:
		return value == X265OpenGOPUnset
	}
	return false
}

// validate runs every per-value refusal that belongs to a knob a profile may carry. It
// is the SAME function the top level is checked with, which is what makes "a profile
// value the top level would refuse is refused" true by construction rather than by two
// copies of the same arithmetic agreeing.
//
// The messages name the key and the offending value and nothing else; the caller adds
// the root when it is checking a root's profile, so the top level's refusal reads
// exactly as it always has.
func (p Profile) validate() error {
	if p.Encoder != "" && !encoder.Valid(p.Encoder) {
		return fmt.Errorf("encoder %q is not supported (known: %v)", p.Encoder, encoder.KnownWithAuto())
	}
	if err := validateHWFallback(p.HWFallback); err != nil {
		return err
	}
	if err := validateHWDecode(p.HWDecode); err != nil {
		return err
	}
	if err := p.validateKeepBitDepth(); err != nil {
		return err
	}
	if err := p.validatePlayability(); err != nil {
		return err
	}
	if err := p.validateAudio(); err != nil {
		return err
	}
	if err := validateSubtitleSidecars(p.SubtitleSidecars); err != nil {
		return err
	}
	if err := validateCrop(p.Crop); err != nil {
		return err
	}
	if err := validateDolbyVisionP7(p.DolbyVisionP7); err != nil {
		return err
	}
	if p.CRF < 0 || p.CRF > 51 {
		return fmt.Errorf("crf %d out of range (0-51)", p.CRF)
	}
	if p.MinSavingsPercent < 0 || p.MinSavingsPercent >= 100 {
		return fmt.Errorf("min_savings_percent %d out of range (0-99)", p.MinSavingsPercent)
	}
	if strings.ContainsAny(p.ContainerExt, "./\\") {
		return fmt.Errorf("container_ext %q must be a bare extension (no dot or slash)", p.ContainerExt)
	}
	if p.MinVmaf < 0 || p.MinVmaf > 100 {
		return fmt.Errorf("min_vmaf %g out of range (0-100)", p.MinVmaf)
	}
	if p.VmafMinPool < 0 || p.VmafMinPool > 100 {
		return fmt.Errorf("vmaf_min_pool %g out of range (0-100)", p.VmafMinPool)
	}
	// The chroma floor bounds a PSNR in dB. 0 is the "disabled" sentinel (warned about,
	// not refused); a negative floor could never reject and would be a silent no-op, and
	// a value above 100 dB could never be cleared and would reject every encode there is.
	// Both are configuration the operator did not mean, so both are refused BY NAME
	// rather than clamped into something plausible.
	if p.VmafMinChroma < 0 || p.VmafMinChroma > 100 {
		return fmt.Errorf("vmaf_min_chroma %g out of range (0-100 dB; 0 disables the chroma floor)", p.VmafMinChroma)
	}
	if p.VmafSubsample < 0 {
		// 0 means "use the default" (Load's koanf layer sets 1; the VMAF scorer also
		// floors <1 to 1) - consistent with the other zero-defaulted knobs. Only a
		// negative interval is invalid.
		return fmt.Errorf("vmaf_subsample %d must be >= 0", p.VmafSubsample)
	}
	// Fail-safe: an explicitly-enabled VMAF gate with no effective threshold (every
	// floor 0) is enabled-but-never-rejecting - a silent no-op on a delete-capable tool.
	// Refuse it. (Checked only when vmaf_enable is EXPLICIT: a nil pointer is the
	// default-on state, and Load always resolves it to true with min_vmaf=95, so a real
	// config never trips this by omission.) The chroma floor counts here: a gate that
	// rejects on chroma alone is a strange configuration but it is not a no-op, and
	// refusing it would be refusing a gate that does gate.
	if p.VmafEnable != nil && *p.VmafEnable && p.MinVmaf == 0 && p.VmafMinPool == 0 && p.VmafMinChroma == 0 {
		return errVmafGateNeverRejects
	}
	if err := p.validateDeinterlace(); err != nil {
		return err
	}
	// The output height ceiling, held to the same bar wherever it was written: a value this
	// build cannot target is refused at START, by name, rather than met halfway through a
	// library. See ceiling.go for why an odd height is refused rather than rounded.
	if err := p.validateCeiling(); err != nil {
		return err
	}
	// The stream-selection keys, refused by the same function and therefore in the same
	// words whether they were written at the top level or inside one root's entry.
	return p.validateSelection()
}

// validateDeinterlace refuses a `deinterlace` value this build will not run, at START and
// by name, so a configuration that asks for something impossible never reaches a file.
//
// The two refusals are deliberately different. A value that does not RESOLVE is a typo or a
// filter this build does not ship, and the message lists what it accepts. A value that
// resolves to a FIELD-DOUBLING mode is understood exactly and still refused: it emits one
// frame per field, which changes the output's frame count, and packet-count parity and
// duration parity are graded on that count. Weakening either to admit such an output would
// be weakening a gate that decides whether a source is destroyed, so the value is refused
// instead - permanently, and not as a limitation of this build.
//
// The engine refuses the same configuration AGAIN before it encodes (see
// Engine.deinterlaceFor). Both, deliberately: this one is the operator-facing refusal at
// start, and that one covers a Profile assembled in Go that never came through here.
func (p Profile) validateDeinterlace() error {
	f, ok := deinterlace.Lookup(p.Deinterlace)
	if !ok {
		return fmt.Errorf("%s %q is not a value this build accepts (known: %v; the modes are %v)",
			deinterlaceKey, p.Deinterlace, deinterlace.Known(), deinterlace.Modes())
	}
	if f.EmitsOneFramePerField() {
		return fmt.Errorf("%s %q emits one frame per FIELD, which doubles the output's frame rate: "+
			"refusing. Packet-count parity and duration parity are graded against the source's own "+
			"frame count, and holdfast will not weaken a gate that decides whether a source is "+
			"deleted in order to admit an output it was never written for. Use a frame-rate-preserving "+
			"mode (%s or %s)", deinterlaceKey, p.Deinterlace, "send_frame", "send_frame_nospatial")
	}
	return nil
}

// warnings reports the configurations of THIS profile that are valid but weaken a
// safety gate. root is the cleaned root the profile decides, named in every warning so
// an operator running one process over three libraries can tell WHICH of them lost its
// floor; "" names none, which is what a configuration with no roots at all gets.
//
// See Config.Warnings for why a warning is always a weakened gate and never a default.
func (p Profile) warnings(root string) []string {
	where := ""
	if root != "" {
		where = "library root " + root + ": "
	}
	// The gate off entirely is the operator's call - but it is also the WEAKEST
	// configuration this tool has, strictly weaker than "gate on, floor off" (which
	// warns below). Staying silent about the dangerous one while nagging about the safer
	// one would be exactly backwards.
	if !p.VmafGate() {
		return []string{where + "vmaf_enable is false - there is NO perceptual gate. The structural checks " +
			"(codec, duration/packet parity, size, stream counts, decode-integrity) all pass on an " +
			"encode that decodes perfectly and looks terrible, and the source is then deleted. This is " +
			"the weakest setting available; prefer lowering min_vmaf/vmaf_min_pool over disabling the gate."}
	}
	var w []string
	if p.VmafMinPool <= 0 {
		w = append(w, where+"vmaf_min_pool is 0 - the worst-frame floor is DISABLED, leaving the pooled "+
			"harmonic mean as the only VMAF gate. A mean hides local damage: ~1% of frames can collapse "+
			"to VMAF ~35 while the mean still clears min_vmaf, and the source is then deleted. "+
			"If honest encodes are being rejected, LOWER the floor (e.g. 45) rather than setting it to 0 - "+
			"a lower floor still bounds local damage; 0 bounds nothing.")
	}
	if p.VmafMinChroma <= 0 {
		w = append(w, where+"vmaf_min_chroma is 0 - the chroma floor is DISABLED, so CHROMA DAMAGE IS "+
			"UNGUARDED. The VMAF model is luma-only and every structural check passes an output whose "+
			"colour planes have been flattened, shifted or desaturated: it decodes perfectly, carries "+
			"the right duration, packets and streams, and scores ~99 on VMAF. The source is then deleted. "+
			"If honest encodes are being rejected, LOWER the floor (e.g. 25) rather than setting it to 0 - "+
			"a lower floor still bounds chroma damage; 0 bounds nothing.")
	}
	if p.VmafSubsample > 1 {
		w = append(w, fmt.Sprintf("%svmaf_subsample is %d - VMAF measures only every %dth frame, so the "+
			"vmaf_min_pool and vmaf_min_chroma worst-frame floors are a SAMPLE, not a guarantee: a "+
			"damaged frame that is never sampled is never seen. Use vmaf_subsample: 1 on content you "+
			"cannot re-acquire.",
			where, p.VmafSubsample, p.VmafSubsample))
	}
	return w
}

// Root is ONE library root together with the profile that decides every file under it.
//
// Path is the root AS CONFIGURED, because that is the spelling every other surface is
// keyed on - the startup check's declarations, the scan's walk, the allow_non_local
// entries an operator writes. Clean is filepath.Clean of it, which is what the nesting
// refusal compares and what a terminal row records: a ledger that recorded the raw
// spelling would attribute two rows to two roots that are the same tree.
type Root struct {
	Path    string
	Clean   string
	Profile Profile

	// Filters are the path filters in force for this root: which paths beneath it this
	// run may offer to the pipeline. They are resolved by the same three layers as the
	// profile and are deliberately NOT part of it - see profileKnobs and filters.go.
	Filters PathFilters

	// Watch is this root's RESOLVED watch state: whether an event-driven discovery
	// accelerator runs over it, and the settle period it offers files after. It is
	// written inside the entry and inherits from nothing, so it has no layer to record -
	// see watch.go. The zero value is what every entry that stays silent resolves to.
	Watch Watch

	// Priority is the queue priority this root's entry names (priority.go), nil where it
	// names none. Like the filters and the watch it is NOT part of the profile: it decides
	// only the order the root's files are offered in, so it is in no digest and no
	// decision input, and editing it re-opens no row.
	Priority *int

	// ScratchDir is the working location this root's entry names (scratch.go), nil where
	// it names none and the top-level scratch_dir applies. Like the priority it is NOT
	// part of the profile: it decides where the encode is written, never what is
	// encoded, so it is in no digest and editing it re-opens no row.
	ScratchDir *string

	// Layers says which of the three layers supplied each knob's resolved value, keyed
	// by the knob's config key. It is what `holdfast validate` prints beside each value,
	// so the printed configuration states not only what the inheritance produced but
	// where each piece of it came from.
	Layers map[string]Layer
}

// Contains reports whether p is this root or a path beneath it.
func (r Root) Contains(p string) bool { return underRoot(r.Clean, filepath.Clean(p)) }

// LayerOf reports which layer supplied knob's resolved value, defaulting to the
// top-level layer for a Root that carries no record of them (one derived from a Config
// assembled by hand rather than loaded from a file).
func (r Root) LayerOf(knob string) Layer {
	if l, ok := r.Layers[knob]; ok {
		return l
	}
	return LayerTopLevel
}

// EffectiveKnob is one resolved knob of a root's profile: the config key, the value the
// three layers produced, and which layer supplied it.
type EffectiveKnob struct {
	Knob  string
	Value string
	Layer Layer
}

// Effective is this root's profile as the inheritance PRODUCED it, in profileKnobs
// order, each value beside the layer it came from.
//
// It is what `holdfast validate` prints, and it reads the same values() the digest is
// taken over - so the configuration an operator is shown and the profile a row is
// attributed to can never describe different things.
func (r Root) Effective() []EffectiveKnob {
	vals := r.Profile.values()
	out := make([]EffectiveKnob, 0, len(profileKnobs))
	for i, knob := range profileKnobs {
		out = append(out, EffectiveKnob{Knob: knob, Value: vals[i], Layer: r.LayerOf(knob)})
	}
	return out
}

// underRoot reports whether child is root, or lies beneath it, comparing on PATH
// BOUNDARIES: /a/b is under /a and /ab is not. Both arguments must already be cleaned.
func underRoot(root, child string) bool {
	if child == root {
		return true
	}
	sep := string(filepath.Separator)
	if root == sep {
		return strings.HasPrefix(child, sep)
	}
	return strings.HasPrefix(child, root+sep)
}

// rootEntry is one library_roots entry as WRITTEN: the tree it names, and whatever
// subset of the overridable knobs it carried. override is nil for the string form and
// for a mapping that carried nothing but `path`, which is why those two resolve
// identically rather than merely similarly.
type rootEntry struct {
	path     string
	override map[string]any

	// rules is the entry's resolved rule list, in written order, and nil for an entry
	// carrying none. It is parsed out of the entry rather than left in override because it
	// is not a knob: nothing at the top level supplies one, so it inherits from nothing and
	// the knob resolver never sees it.
	rules Rules

	// watch is the entry's resolved watch state, parsed out of the entry for the same
	// reason rules is: it inherits from nothing, so the knob resolver never sees it.
	watch Watch

	// priority is the entry's queue priority, nil where it names none. Parsed out of the
	// entry for rules' reason: it inherits from nothing.
	priority *int

	// scratchDir is the entry's working location, nil where it names none. Parsed out
	// of the entry for priority's reason: it is in no profile.
	scratchDir *string
}

// parseRootEntries turns the raw library_roots value into entries, refusing anything
// that is neither a tree nor a tree with a profile.
//
// Every refusal names the entry's INDEX, because that is the only thing an operator can
// use to find a malformed entry: an entry with no usable `path` has no other name, and
// one whose path is a number cannot be quoted back as a path. Where a path IS readable
// it is named too.
//
// A raw value that is not a list at all is treated as a single entry, which is what
// HOLDFAST_LIBRARY_ROOTS=/mnt/media has always meant.
func parseRootEntries(raw any, file string) ([]rootEntry, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		if ss, isStrings := raw.([]string); isStrings {
			items = make([]any, 0, len(ss))
			for _, s := range ss {
				items = append(items, s)
			}
		} else {
			items = []any{raw}
		}
	}
	entries := make([]rootEntry, 0, len(items))
	for i, item := range items {
		e, err := parseRootEntry(i, item, file)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// parseRootEntry parses ONE entry. See parseRootEntries for the refusal discipline.
func parseRootEntry(i int, item any, file string) (rootEntry, error) {
	switch v := item.(type) {
	case string:
		return checkedEntry(i, v, nil, file)
	case map[string]any:
		return parseRootMapping(i, v, file)
	case map[any]any:
		// Defensive: this build's YAML parser produces string-keyed maps, but a
		// non-string key must be a refusal naming the key rather than a panic or a
		// silently dropped knob.
		m := make(map[string]any, len(v))
		for key, val := range v {
			s, ok := key.(string)
			if !ok {
				return rootEntry{}, fmt.Errorf("library_roots[%d] in %s has a non-string key %#v: "+
					"an entry is either a path or a mapping of %s plus profile knobs", i, file, key, rootPathKey)
			}
			m[s] = val
		}
		return parseRootMapping(i, m, file)
	default:
		return rootEntry{}, fmt.Errorf("library_roots[%d] in %s is %#v: an entry must be either a path "+
			"(a string) or a mapping carrying %q plus any of the profile knobs (%s)",
			i, file, item, rootPathKey, entryKeyList())
	}
}

// parseRootMapping parses the mapping spelling of an entry: `path` plus any subset of
// the closed knob set. Everything else is a refusal, and the refusal for a DAEMON-level
// key says so in as many words - `workers` inside an entry is not a typo, it is a
// misunderstanding about what a profile is, and telling the operator it might be a typo
// would send them looking for a spelling mistake that is not there.
func parseRootMapping(i int, m map[string]any, file string) (rootEntry, error) {
	where := fmt.Sprintf("library_roots[%d] in %s", i, file)
	rawPath, ok := m[rootPathKey]
	if !ok {
		return rootEntry{}, fmt.Errorf("%s is a mapping with no %q: an entry that carries profile knobs "+
			"must say which tree they are about", where, rootPathKey)
	}
	p, ok := rawPath.(string)
	if !ok {
		return rootEntry{}, fmt.Errorf("%s has a non-string %q (%#v): a root is a path", where, rootPathKey, rawPath)
	}
	// Past here the entry HAS a usable path, so every refusal names it as well as the
	// index: an operator scanning a long library_roots list finds the root far faster by
	// its own name than by counting entries.
	if strings.TrimSpace(p) != "" {
		where += " (" + p + ")"
	}

	override := make(map[string]any, len(m)-1)
	var rules Rules
	// The watch keys are collected as WRITTEN and resolved together below: whether a
	// settle period is a value nothing reads depends on the opt-in beside it, and a map
	// iteration reaches the two keys in either order.
	watchRaw := map[string]any{}
	var priority *int
	var scratchDir *string
	for key, val := range m {
		if key == rootPathKey {
			continue
		}
		// `priority` orders this root's files and decides nothing about them, so it is read
		// here, as written, and never reaches the knob map the digest is taken over.
		if key == priorityKey {
			v, err := priorityValue(where, val)
			if err != nil {
				return rootEntry{}, err
			}
			priority = &v
			continue
		}
		// `scratch_dir` moves where this root's encodes are written and decides nothing
		// about them, so it is read here, like the priority, and never reaches the knob map.
		if key == scratchDirKey {
			v, err := scratchDirValue(where, val)
			if err != nil {
				return rootEntry{}, err
			}
			scratchDir = &v
			continue
		}
		// `rules` is neither a knob nor a filter: it is a LIST of per-band overrides, so it
		// is parsed here, in full, rather than carried into the knob map the three layers
		// resolve. Every refusal it produces names this entry and the rule's own index.
		if key == rulesKey {
			r, err := parseRules(where, val)
			if err != nil {
				return rootEntry{}, err
			}
			rules = r
			continue
		}
		if isWatchKey(key) {
			if val == nil {
				return rootEntry{}, fmt.Errorf("%s sets %q with no value: the watch is either on for this "+
					"root (%s: true) or absent, which is off", where, key, watchKey)
			}
			watchRaw[key] = val
			continue
		}
		if !isProfileKnob(key) && !isFilterKey(key) {
			if knownKeys[key] {
				return rootEntry{}, fmt.Errorf("%s sets %q, which is a DAEMON-level key: it describes the "+
					"process, not a library, so it may only be set at the top level. A library_roots entry "+
					"accepts %q plus: %s", where, key, rootPathKey, entryKeyList())
			}
			return rootEntry{}, fmt.Errorf("%s has unknown key %q (typo?): a library_roots entry accepts "+
				"%q plus: %s", where, key, rootPathKey, entryKeyList())
		}
		if val == nil {
			// Neither an override nor an inherit. A profile key is "present overrides,
			// absent inherits", and a key written with no value at all is neither - so
			// it is refused rather than guessed at, on a tool whose knobs decide whether
			// an original is deleted.
			return rootEntry{}, fmt.Errorf("%s sets %q with no value: a profile knob either carries a value "+
				"(which overrides the top level, even when it is zero) or is absent (which inherits it)",
				where, key)
		}
		// The ceiling goes through its own reading here, where the value the operator WROTE
		// is still in hand: past resolveRoots a written 0 and an absent key are one state,
		// and 0 is the no-ceiling sentinel there. Same discipline as the top level's own
		// check and a rule's, in the same words. See ceiling.go.
		if key == maxHeightKey {
			if _, err := ceilingValue(where, val); err != nil {
				return rootEntry{}, err
			}
		}
		// x265_open_gop is a boolean, read as WRITTEN for the top level's reason.
		if key == x265OpenGOPKey {
			if err := checkX265OpenGOPValue(where, val); err != nil {
				return rootEntry{}, err
			}
		}
		// So are the playability keys, a boolean and a whole number.
		if err := checkPlayabilityValue(where, key, val); err != nil {
			return rootEntry{}, err
		}
		if err := checkWritten(where, key, val); err != nil {
			return rootEntry{}, err
		}
		override[key] = val
	}
	if len(override) == 0 {
		override = nil
	}
	w, err := parseWatch(where, watchRaw)
	if err != nil {
		return rootEntry{}, err
	}
	e, err := checkedEntry(i, p, override, file)
	if err != nil {
		return rootEntry{}, err
	}
	e.rules = rules
	e.watch = w
	e.priority = priority
	e.scratchDir = scratchDir
	return e, nil
}

// checkedEntry applies the two checks that hold for BOTH spellings of an entry, so a
// mapping carrying only `path` really is the bare string form of the same path and not
// merely something like it.
func checkedEntry(i int, p string, override map[string]any, file string) (rootEntry, error) {
	if strings.TrimSpace(p) == "" && override == nil {
		// A bare empty entry keeps the refusal it has always had, in Validate, which
		// names it the same way for a Config assembled by hand.
		return rootEntry{path: p}, nil
	}
	if strings.TrimSpace(p) == "" {
		return rootEntry{}, fmt.Errorf("library_roots[%d] in %s has an empty %q: a profile has to say which "+
			"tree it is about", i, file, rootPathKey)
	}
	if !filepath.IsAbs(p) {
		return rootEntry{}, fmt.Errorf("library_roots[%d] in %s is %q, which is not an absolute path: this "+
			"tool only ever mutates the filesystem under a library root, so a root is never resolved "+
			"against a working directory", i, file, p)
	}
	return rootEntry{path: p, override: override}, nil
}

// resolveRoots produces one resolved profile per entry: the top-level value of every
// knob, overridden by whatever that entry carried, decoded through the same weakly-typed
// decoder the top level uses so an environment string and a YAML integer land the same
// way in both.
//
// explicitTop is the set of top-level keys the FILE or the ENVIRONMENT actually carried,
// which is the only way to tell a value that was chosen at the top level from one that
// is simply the built-in default - the resolved value is identical either way.
func resolveRoots(k *koanf.Koanf, entries []rootEntry, explicitTop map[string]bool, file string) ([]Root, error) {
	roots := make([]Root, 0, len(entries))
	for _, e := range entries {
		m := make(map[string]any, len(profileKnobs))
		layers := make(map[string]Layer, len(profileKnobs))
		for _, knob := range profileKnobs {
			m[knob] = k.Get(knob)
			if explicitTop[knob] {
				layers[knob] = LayerTopLevel
			} else {
				layers[knob] = LayerDefault
			}
		}
		for knob, v := range e.override {
			if isFilterKey(knob) {
				continue
			}
			m[knob] = v
			layers[knob] = LayerProfile
		}
		var p Profile
		if err := decodeProfile(m, &p); err != nil {
			return nil, fmt.Errorf("resolving the profile of library root %q in %s: %w", e.path, file, err)
		}
		// The entry's rules ride onto the resolved profile in WRITTEN ORDER, after the
		// knobs, because they override the values the three layers just produced rather
		// than joining them: a rule has no top-level counterpart and no layer of its own.
		p.Rules = e.rules
		roots = append(roots, Root{
			Path:       e.path,
			Clean:      filepath.Clean(e.path),
			Profile:    p,
			Filters:    resolveFilters(k, e, explicitTop),
			Watch:      e.watch,
			Priority:   e.priority,
			ScratchDir: e.scratchDir,
			Layers:     layers,
		})
	}
	return roots, nil
}

// resolveFilters produces one root's path filters under the same three layers the knobs
// above resolve by, with one difference that is the whole of AC-7: a list is REPLACED
// rather than merged. An entry that names a filter key takes that value for that root,
// empty list included, and one that does not name it inherits the top level, whose own
// default is empty.
//
// Merging would be the wrong reading of an operator's file on a delete-capable tool:
// there would be no way to write "this root, despite the global rule, is scanned whole",
// and a root would silently carry protections the entry beside it does not mention.
func resolveFilters(k *koanf.Koanf, e rootEntry, explicitTop map[string]bool) PathFilters {
	var f PathFilters
	for _, key := range filterKeys {
		patterns := stringList(k.Get(key))
		layer := LayerDefault
		if explicitTop[key] {
			layer = LayerTopLevel
		}
		// PRESENT overrides, whatever its value; ABSENT inherits. The same discipline
		// the knobs keep, and the reason `exclude_paths: []` inside an entry means
		// "nothing is excluded here" rather than "say nothing about it".
		if v, ok := e.override[key]; ok {
			patterns = stringList(v)
			layer = LayerProfile
		}
		f.set(key, patterns, layer)
	}
	return f
}

// decodeProfile turns a resolved knob map into a Profile. WeaklyTypedInput matches the
// top-level decoder exactly: an environment override arrives as a string and a YAML
// integer as an int, and a profile must read both the way the top level does.
func decodeProfile(m map[string]any, p *Profile) error {
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		WeaklyTypedInput: true,
		Result:           p,
		TagName:          "yaml",
	})
	if err != nil {
		return err
	}
	return dec.Decode(m)
}
