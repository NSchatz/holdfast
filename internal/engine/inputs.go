package engine

import (
	"strconv"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/dynhdr"
	"github.com/NSchatz/holdfast/internal/encoder"
	"github.com/NSchatz/holdfast/internal/store"
)

// The decision-input keys, and they are a STORED WIRE FORMAT exactly as the skip tokens
// above them are: each is written onto a terminal row and read back by a later build to
// decide whether that row's verdict still re-derives. Add to them freely; renaming one
// changes what an existing row means, and a row whose key this build no longer offers is
// re-opened once (see store.DecisionInputs.StillMatches).
//
// Every one of them is spelled exactly as the YAML key it reads, with one exception
// called out below, so an operator meeting `min_bitrate_kbps=2500` on a row can go
// straight to the line in their config that produced it.
const (
	InputEncoder        = "encoder"
	InputCRF            = "crf"
	InputPreset         = "preset"
	InputPixelFormat    = "pixel_format"
	InputMinBitrateKbps = "min_bitrate_kbps"
	InputContainerExt   = "container_ext"

	// InputTargetCodec is the exception: it is not a configuration key but what
	// `encoder` RESOLVES to (cpu -> hevc, svtav1 -> av1). The already-at-target-codec
	// guard reads the resolved codec and nothing else, so the resolved codec is what it
	// records - which is why moving `encoder: nvenc` to `encoder: qsv` re-opens nothing
	// it skipped (both target hevc) while moving it to `svtav1` re-opens all of it.
	InputTargetCodec = "target_codec"

	// InputRules is the root's RULE LIST, rendered canonically, and exactly one decision
	// reads it: the band guard, which fires when a rule selects on a source height nobody
	// could read (SkipUndeterminedSourceHeight).
	//
	// Every other decision records the effective VALUE a rule supplied - the floor the
	// guard actually compared against - because that is the number it read and because
	// that number is what an edit to the rule moves. This one read no value at all: what
	// it read was the fact that the root bands its files. So the list itself is the input,
	// and removing the `when`-carrying rules is what re-derives the verdict.
	InputRules = "rules"

	// InputDeinterlace is the root's `deinterlace` value, read by the scan-type guards: the
	// interlace skip is what happens when it is off, and the cadence guard exists only
	// because it is on.
	//
	// It is OFFERED ONLY WHERE IT IS ENABLED, exactly as the rule list above is offered only
	// where a root carries rules, and for the same reason: a root that does not ask for a
	// deinterlace offers precisely the keys it offered before this knob existed, so no
	// terminal row this build writes for such a root records anything the build before it
	// did not. Turning the key ON is then a real change to what a guard read, and turning it
	// back OFF re-opens the rows decided under it.
	InputDeinterlace = "deinterlace"

	// InputMaxHeight is the EFFECTIVE output height ceiling for this file - the root's own,
	// or whatever the first matching rule supplied - read by the two decisions that need it:
	// the source-height guard, which fires when a ceiling is set and nobody could read how
	// tall the source is, and the final-swap guard, which refuses an unacknowledged
	// downscale into a swap nothing can walk back.
	//
	// It is OFFERED ONLY WHERE A CEILING IS IN FORCE, exactly as the deinterlace above is
	// offered only where it is enabled, and for the same reason: a root that sets no ceiling
	// offers precisely the keys it offered before this knob existed, so no terminal row this
	// build writes for such a root records anything the build before it did not. Setting the
	// key is then a real change to what a guard read, and removing it re-opens the rows
	// decided under it.
	InputMaxHeight = "max_height"

	// InputUndoWindow is the undo window's own configured length in hours, and exactly one
	// decision reads it: the final-swap guard, whose whole question is whether the swap it is
	// standing in front of can be walked back.
	//
	// It is a DAEMON-level key rather than a profile knob, which every other input here is,
	// and it is offered on the same terms as the two above - only where a ceiling is in force
	// - so no row written for a configuration that sets no ceiling carries it. Opening the
	// window re-opens the rows that guard held, which is one of its two remedies.
	InputUndoWindow = "undo_window_hours"

	// InputDolbyVisionP7 is the dolby_vision_p7 key, recorded by the one verdict that reads
	// it: a Dolby Vision profile 7 source skipped under its default, skip
	// (SkipDolbyVisionProfile7). Turning conversion on moves the value and offers the file
	// back. It is offered on every job, and recorded by no other verdict, so no row written
	// before the key existed changes on upgrade.
	InputDolbyVisionP7 = dynhdr.InputP7

	// InputKeepBitDepth is the keep_bit_depth key, recorded by the one verdict whose answer
	// it can move: the encoder half of the pixel-format guard (SkipExoticPixelFormat where the
	// job's encoder lists no format for the plan's chroma and depth). An 8-bit source planned
	// at 10 bits for an encoder that carries 8 bits only (h264_qsv, h264_vaapi) is skipped
	// there, and turning keep_bit_depth on plans it at 8 and offers it back. It is offered on
	// every job, on dolby_vision_p7's terms, and recorded by no other verdict, so no row
	// written before the key existed changes on upgrade.
	InputKeepBitDepth = "keep_bit_depth"
)

// EVERY VALUE HERE IS RESOLVED FOR ONE PATH, through the whole layering the decision that
// read it used: the default, the top level, the library root's profile, then the encode
// profile whose match selects the path. Record and compare go through DecisionInputsForJob
// so they are one resolution of one key for one path - a recorded value the comparison
// could not reach again would be a row re-opened on every scan for ever, which on a library
// is a re-encode of everything and every accepted encode deletes its source. docs/requeue.md
// states the rule for an operator.

// DecisionInputsForJob is every decision input ONE JOB offers: the one place the value of
// each key is read, so the value a guard RECORDS and the value a later scan COMPARES it
// against cannot come from two different readings of the same key.
//
// ts is that job's effective encode settings and supplies every key an encode profile can
// move, target_codec included (what ts.Encoder RESOLVES to, which is what the guard compares
// against). prof is the EFFECTIVE library profile for this file - the root's own values with
// the first matching resolution rule laid over them - and supplies the ones an encode profile
// cannot reach: min_bitrate_kbps is a gate deciding whether a source may be destroyed, and
// the guard that reads it reads that effective value (see Engine.ProcessFile).
//
// A rule's value therefore lands here under the ORDINARY key rather than beside it, which is
// what makes "editing the rule offers the file back, editing an unread key does not" true of
// the same comparison every other key goes through. The rule LIST is offered as well, for the
// one decision that reads the list rather than a value, and only where the root has rules -
// a root with none offers exactly the keys it offered before this item.
//
// cfg supplies the one input here that is NOT a profile knob: the undo window's length,
// which the final-swap guard weighs beside the ceiling. It is a daemon-level key, so it
// cannot come off prof, and a guard whose two conditions were recorded one-and-a-half would
// hold its files against an operator who fixed the half it did not record.
func DecisionInputsForJob(cfg config.Config, prof config.Profile, ts config.Transcode) store.DecisionInputs {
	read := map[string]string{
		InputTargetCodec:    targetCodecFor(ts.Encoder),
		InputEncoder:        ts.Encoder,
		InputCRF:            strconv.Itoa(ts.CRF),
		InputPreset:         ts.Preset,
		InputPixelFormat:    ts.PixelFormat,
		InputMinBitrateKbps: strconv.Itoa(prof.MinBitrateKbps),
		InputContainerExt:   ts.ContainerExt,
		InputDolbyVisionP7:  prof.DolbyVisionP7Mode(),
		InputKeepBitDepth:   strconv.FormatBool(prof.BitDepthKept()),
	}
	if len(prof.Rules) > 0 {
		read[InputRules] = prof.Rules.Canonical()
	}
	if prof.DeinterlaceEnabled() {
		read[InputDeinterlace] = prof.Deinterlace
	}
	// The ceiling and the window that decides whether its swap can be walked back, offered
	// TOGETHER and only where a ceiling is in force. Together, because the final-swap guard
	// weighed both and either edit is a remedy an operator may reasonably take; only where a
	// ceiling is in force, because a configuration that sets none must offer exactly the keys
	// it offered before this item, or every terminal row already in the field would be
	// re-opened once by a key it never read.
	if prof.DownscaleEnabled() {
		read[InputMaxHeight] = strconv.Itoa(prof.MaxHeight)
		read[InputUndoWindow] = strconv.Itoa(cfg.UndoWindowHours)
	}
	return store.InputsRead(read)
}

// DecisionInputsForProfile is one resolved library profile's decision inputs with NO encode
// profile laid over them: what every file under that root resolves to when no encode
// profile's match selects it, which is every file in a configuration that has none.
func DecisionInputsForProfile(cfg config.Config, prof config.Profile) store.DecisionInputs {
	return DecisionInputsForJob(cfg, prof, config.Transcode{
		Encoder:      prof.Encoder,
		CRF:          prof.CRF,
		Preset:       prof.Preset,
		PixelFormat:  prof.PixelFormat,
		ContainerExt: prof.ContainerExt,
	})
}

// DecisionInputsFor is the TOP-LEVEL profile's decision inputs: what a root that
// overrides nothing decides by, and what a configuration with no per-root profile and no
// encode profile decides every file by.
//
// It is a package function rather than a method because `holdfast validate` has to
// answer the same question with no engine, no ffmpeg and no store open for writing.
func DecisionInputsFor(cfg config.Config) store.DecisionInputs {
	return DecisionInputsForProfile(cfg, cfg.TopLevelProfile())
}

// DecisionInputsPerPath is how the ledger survey behind the startup report and `validate`
// asks the read-set question: once per row, about that row's own path. The feed's hold-out
// asks through it too (feedHoldOut), so what the survey counts as still matching is what the
// feed declines to spend a worker on. The read it replaces
// compared the whole ledger against one value with no path in hand, so no encode profile
// could move either side and a row decided under one was counted as still matching for ever.
//
// The resolution is memoized on (library root, source height where the root bands on it,
// encode profile NAME), which is the whole of what it depends on, so a 300,000-row ledger
// costs a handful of resolutions and one match per row. The name identifies the profile only
// because Config.validateProfiles refuses an empty or duplicated one; a Config that has never
// been through Validate (which the engine's own tests assemble freely) can therefore collapse
// two same-named profiles into one cached resolution. The closure is stateful and is called
// row by row from the one goroutine of the survey, or of the enumeration.
//
// # A root that bands its files
//
// A resolution rule whose band selects on the source height needs that height, and the scan
// reads it off the file. This read has no file - the source of a done row was deleted by the
// swap that wrote it - but it has the ROW, and the row stored the height the scan read
// (store.Outcome.SourceHeight, from the same probe snapshot the band was chosen from). So a
// banded root's row is resolved against the band its stored height selects, exactly as the
// scan resolved the file, and a row decided under a band's floor is compared with that
// band's floor rather than with the root's own.
//
// A banded root's row that stored NO height cannot be placed in a band, and this answers
// determined=false for it rather than guessing one: the survey counts it as an upper bound of
// its own and never as moved or as matching. Guessing the root's own profile, which is what
// this read did before, announced every row decided under a band's floor as about to be
// re-decided. The scan it describes reads each file's height and re-opens only the rows whose
// band moved, so the bound is honest in the one direction that matters: nothing a scan will
// re-open is left out of the figures (moved, not recorded, or no source height), and nothing
// the survey counts as moved is a row the scan would leave alone.
func DecisionInputsPerPath(cfg config.Config) store.InputsForPath {
	roots := cfg.RootProfiles()
	top := cfg.TopLevelProfile()
	cached := map[string]store.DecisionInputs{}
	return func(path string, sourceHeight *int) (store.DecisionInputs, bool, bool) {
		prof, rooted, key := top, false, ""
		for _, r := range roots {
			if r.Contains(path) {
				prof, rooted, key = r.Profile, true, r.Clean
				break
			}
		}
		if !prof.Rules.NeedsSourceHeight() {
			prof = prof.WithRules(0)
		} else {
			if sourceHeight == nil {
				return store.DecisionInputs{}, rooted, false
			}
			prof = prof.WithRules(*sourceHeight)
			key += "\x00" + strconv.Itoa(*sourceHeight)
		}
		ts := cfg.TranscodeIn(prof, path)
		key += "\x00" + ts.Profile
		if in, ok := cached[key]; ok {
			return in, rooted, true
		}
		in := DecisionInputsForJob(cfg, prof, ts)
		cached[key] = in
		return in, rooted, true
	}
}

// targetCodecFor is what ffprobe should report codec_name as for a SUCCESSFUL output
// under this profile - "hevc" for the cpu/nvenc/qsv/vaapi/amf encoders, "av1" for
// svtav1/av1_nvenc. It defaults to "hevc" for an unknown or empty key (Validate rejects
// an unknown encoder before the engine is ever built, so the default is a fallback and
// not a live path). It takes the KEY and not a profile because each job's guard has to ask
// about the encoder THAT JOB uses, which an encode profile may have overridden.
func targetCodecFor(key string) string {
	if codec, ok := encoder.TargetCodecOf(key); ok {
		return codec
	}
	return "hevc"
}

// inputsFor is what the configuration in force offers for THIS JOB right now, handed to its
// Claim. ts is the job's effective settings, resolved once per file from that file's own
// path, so the value handed to Claim is the value a decision on that path would record.
func (e *Engine) inputsFor(prof config.Profile, ts config.Transcode) store.DecisionInputs {
	return DecisionInputsForJob(e.Cfg, prof, ts)
}

// inputsRead is the record ONE decision writes: the current value, under the settings that
// decided it, of exactly the keys that decision read, and no others. Called with no keys
// it records the empty set, which is a record (a verdict no configuration change can
// move) and not an absence.
//
// The values are taken from inputsFor rather than re-read from the config, which is what
// makes "recorded under" and "still matches" the same reading of the same key.
func (e *Engine) inputsRead(prof config.Profile, ts config.Transcode, keys ...string) store.DecisionInputs {
	current := e.inputsFor(prof, ts)
	read := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := current.Value(k); ok {
			read[k] = v
		}
	}
	return store.InputsRead(read)
}
