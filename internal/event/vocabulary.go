package event

import (
	"github.com/NSchatz/holdfast/internal/dynhdr"
	"github.com/NSchatz/holdfast/internal/store"
)

// The reasons a job reaches a terminal state, recorded on the row (TRANSCODE-13).
//
// The SKIP reasons are a closed, stable VOCABULARY, not prose: they are the answer to
// "which guard", which a UI cannot key off a sentence for, so treat them as a wire format
// - add to them freely, but renaming one changes what a stored row means. FAILURE reasons
// are NOT in this set, with one exception: a failure's reason is the error text itself,
// which is not drawn from a fixed set and where the detail is the whole value.
const (
	SkipAlreadyTargetCodec    = "already-at-target-codec"
	SkipLowBitrate            = "low-bitrate"
	SkipHardlinked            = "hardlinked"
	SkipInterlaced            = "interlaced"
	SkipDolbyVision           = dynhdr.ReasonDolbyVision
	SkipHDR10Plus             = dynhdr.ReasonHDR10Plus
	SkipIncompleteHDRMetadata = "incomplete-hdr-metadata"
	SkipExoticPixelFormat     = "exotic-pixel-format"

	// The DYNAMIC-HDR skips (docs/design/dynamic-hdr.md), each declared AS internal/dynhdr's
	// token so the wire format has one spelling. SkipDolbyVision and SkipHDR10Plus above are
	// what they always were for every encoder but cpu and for a remux-only root, and for the
	// Dolby Vision profiles this build does not carry; these are the cpu encoder's own reasons.
	//
	// SkipDolbyVisionProfile7: a profile 7 source under dolby_vision_p7: skip (the default).
	// It records that key, so turning conversion on offers the file back.
	SkipDolbyVisionProfile7 = dynhdr.ReasonProfile7
	// SkipDolbyVisionNoMasteringDisplay: a Dolby Vision source with no complete mastering
	// display, which x265 needs to code profile 8.1.
	SkipDolbyVisionNoMasteringDisplay = dynhdr.ReasonNoMasteringDisplay
	// SkipDolbyVisionFrameRate: a source whose frame rate gives no HEVC level for the VBV
	// ceiling, or a profile 7 source to convert whose rate is not one constant rate from 0.
	SkipDolbyVisionFrameRate = dynhdr.ReasonFrameRate
	// SkipDynamicHDRToolMissing: the dovi_tool or hdr10plus_tool a source needs is not
	// installed. A CONDITION of the host, so it is mutable (mutableGuardSkips): the file is
	// offered again on the first pass that finds the tool.
	SkipDynamicHDRToolMissing = dynhdr.ReasonToolMissing
	// SkipHDR10PlusUnreadable: the source's HDR10+ metadata could not be extracted, or did
	// not validate (it does not parse, or does not carry one entry per frame).
	SkipHDR10PlusUnreadable = dynhdr.ReasonHDR10PlusUnreadable
	// SkipDolbyVisionConversionFailed: the opted-in profile 7 to 8.1 conversion did not
	// complete.
	SkipDolbyVisionConversionFailed = dynhdr.ReasonConversionFailed

	// SkipBetterCodecFamily: the source is already in a codec family ranked above the one
	// this job's encoder writes (encoder.BetterFamily: H.264 < HEVC < AV1), so re-encoding
	// it would trade a more efficient codec for a less efficient one. It reads the target
	// codec exactly as SkipAlreadyTargetCodec does.
	SkipBetterCodecFamily = "better-codec-family"

	// SkipHardwareUnavailable: the job's hardware encoder - the one the configuration names,
	// or every one `encoder: auto` may choose - did not pass this host's start-time probe
	// at the depth the job's plan needs, and the root's hw_fallback is skip, so no other
	// encoder is used and the file stays as it is. It is a CONDITION of this host rather
	// than a verdict about the file, so it is re-derived on every pass (mutableGuardSkips):
	// the file is offered again once the hardware is there or the fallback changes
	// (docs/design/hardware.md#fallback).
	SkipHardwareUnavailable = "hardware-unavailable"
	SkipTargetExists        = "target-already-exists"
	SkipSymlink             = "symlinked-source"

	// SkipMultiVideoStream is the source-SHAPE guard: the source carries a video stream
	// beyond the first that is not an attached picture, or ffprobe could not establish what
	// its video streams are. Every property this pipeline derives is read from v:0 and the
	// VMAF gate compares v:0 against v:0, so a second moving-picture stream would be
	// re-encoded against a description of a DIFFERENT stream that no decision in front of
	// the swap ever inspected. An indeterminate probe answer skips under the same token
	// rather than encoding on a guess.
	SkipMultiVideoStream = "multi-video-stream"

	// SkipUnreadableStreamList is the source's FULL-shape guard: ffprobe could not
	// establish what streams the source carries at all, so the intended stream map this
	// job would be built from and checked against cannot be derived.
	//
	// It skips rather than encoding on a guess, for the reason every unknown in this
	// pipeline does: the map is what stands between a silently-dropped track and the
	// deletion of the source, and a map derived from a stream list nobody could read
	// would be a gate checking an answer it invented. Like the shape guard above it reads
	// no configuration key - what streams a file carries is a property of the file - so
	// its rows record nothing read and only a requeue (or a source that changed) revisits
	// them.
	SkipUnreadableStreamList = "unreadable-stream-list"

	// SkipSourceDamaged is the CONTAINER-DAMAGE guard: the probe every file already pays for
	// ran to completion and reported a video codec, and while it read the file the DEMUXER
	// logged an error - the container itself is damaged (a zeroed or overwritten stretch of a
	// Matroska file reads as `0x00 at pos ... invalid as first byte of an EBML number`).
	//
	// It is a SKIP and not a failure because nothing was attempted: a failure would count
	// toward max_failures and read as this tool's fault, where the file is what is wrong. It
	// is decided here rather than learned from the gate because the gate would reject the
	// encode only after paying for all of it and a VMAF pass besides, and because the one
	// action it asks for - replacing the file - is a human's, so it is the one skip logged at
	// `error`. A replaced file is a new size or modification time, so a new fingerprint and a
	// new row: the next scan decides it afresh with nothing to requeue.
	//
	// It reads no configuration key - whether a container is damaged is a property of the
	// file - so its rows record nothing read and `requeue --guard source-damaged` is the one
	// lever for them, for an ffprobe that can now read what the one before it could not.
	SkipSourceDamaged = "source-damaged"

	// SkipUndoRetentionFailed is the undo window's own guard (UNDO-6): the original could
	// not be retained, so the swap that would have destroyed it does not run. It is a
	// MUTABLE guard, like the hardlink one, so ProcessFile clears a stale one before the
	// claim rather than parking the file for ever.
	SkipUndoRetentionFailed = "undo-retention-failed"

	// SkipNoRoom is the free-space guard: the filesystem this job's working file would be
	// written to - the source's own, or the scratch filesystem when scratch_dir is set -
	// does not have room for the source plus job_min_free_gb, even with nothing the other
	// jobs in flight have reserved counted against it. Nothing is encoded and the source
	// is untouched.
	//
	// It is a SKIP and not a failure because nothing about the FILE is wrong: a failure
	// counts toward max_failures, and a file parked there stays parked after the disk is
	// cleared until an operator requeues it. It is a MUTABLE guard, like the hardlink one,
	// so the next scan clears the row before the claim and checks the free space afresh:
	// clearing the disk is the whole remedy, and nothing has to be requeued. The figures it
	// was refused on (the directory, the free space, the source size and the margin) are in
	// its log line, which is at warn because the operator has something to do.
	SkipNoRoom = "no-room"

	// SkipNoPermission is the permission guard: the system will not let this process put a new
	// file in the place of this one, or read it. Its folder cannot be written to, the mount is
	// read-only, or the folder is sticky and the film somebody else's. The usual cause is a
	// container that runs under another user id than the library's owner. Asked before the encode;
	// the source is untouched.
	//
	// It is a MUTABLE guard, like no-room: the permission is a condition of the host, so the next
	// scan asks again and the film is taken once it is corrected. What was refused, and whom
	// holdfast runs as, are in the log line.
	SkipNoPermission = "no-permission"

	// SkipNameTooLong is the name guard: the file system will not take the name the working file
	// beside this source would have. Asked before the encode, and of the file system itself.
	//
	// It is a MUTABLE guard, like no-room: a library moved to another file system may take the
	// name, and a renamed file is a new row.
	SkipNameTooLong = "name-too-long"

	// SkipStorageNotAccepted is the storage check repeated just before the swap, and ahead of
	// every failure recorded on the way there: while this job ran, the source's directory
	// stopped being the storage it was when the job started
	// (docs/filesystem.md#after-the-start). The encode is not used and the source is untouched. A file refused BEFORE its job starts records no row at all.
	//
	// It is a MUTABLE guard, like no-room: the storage is a condition of the host, so the row
	// is cleared at the next claim, which the same check stands in front of. The path, what was
	// found there and the declaration that would allow it are in its log line.
	SkipStorageNotAccepted = "storage-not-accepted"

	// SkipEarlierOriginalHeld is the undo window's other guard: a live undo record still names
	// this file's path, or the path its swap would publish to, so a swap there would leave the
	// original that record holds with nothing able to restore it. Nothing is swapped and the
	// record is untouched (docs/undo.md#an-earlier-original-is-still-held).
	//
	// It is a MUTABLE guard, like no-room: the record goes when its original is restored or
	// released, and the next scan then takes the file. The record in the way, when its window
	// closes and where its original is are in the log line.
	SkipEarlierOriginalHeld = "earlier-original-held"

	// SkipUndoLeftoverNotRemoved is the undo window's guard with the window OFF: an interrupted
	// run left a link of this original in the retention area, and holdfast could not remove it. The
	// swap records nothing then, so the link would keep the original where nothing restores or
	// releases it (docs/undo.md#turning-it-back-off). Nothing is encoded.
	//
	// It is a MUTABLE guard, like undo-retention-failed: the remedy is the permissions of the
	// directory its log line names, or removing the link by hand, and the next scan asks again.
	SkipUndoLeftoverNotRemoved = "undo-leftover-not-removed"

	// SkipUndeterminedSourceHeight is the SOURCE-HEIGHT guard: this file's configuration
	// cannot decide it without knowing how tall the source is, and the probe could not
	// establish that. Two configurations need it - a root carrying at least one rule whose
	// `when` selects on the source height, and a root or rule setting a `max_height` output
	// ceiling - and they share this token because they share a verdict and a remedy.
	//
	// It is the fail-safe rule applied to a height. With none there is no answer to which
	// rule applies, and no answer to whether this source is above the ceiling or below it;
	// every plausible fallback is a confident wrong result. Deciding the file under the
	// root's own profile ignores a band the operator wrote for it; reading an unreadable
	// height as 0 drops it into whichever band admits zero; encoding it against a default or
	// guessed height scales a file by a factor nobody measured and then hands the perceptual
	// gate a source resolution nobody measured either. Each judges a file against something
	// nobody chose, on a tool that deletes the source of every file it accepts. So the file
	// is decided under NO rule and under no ceiling at all, and the row says why.
	//
	// It READS the keys that needed the height - the rule list (InputRules) where the root
	// has rules, the ceiling (InputMaxHeight) where one is in force - which is what makes it
	// re-derivable: remove them and the next scan offers the file to the pipeline again.
	SkipUndeterminedSourceHeight = "undetermined-source-height"

	// SkipDownscaleUnacknowledged is the FINAL-SWAP guard, and it fires only where all three
	// of its conditions hold: this file would be scaled down by a configured `max_height`,
	// the undo window is disabled so the swap that replaces it is FINAL, and the governing
	// profile did not separately acknowledge that trade.
	//
	// The two keys are not one statement. `max_height` says what the replacement should look
	// like; `downscale_acknowledged` says the operator accepts that the original is not
	// coming back. With `undo_window_hours: 0` - the shipped default - those differ, because
	// the rename that publishes the replacement destroys the source and nothing retains it.
	// This build will not make an irreversible swap to a smaller picture on the strength of
	// one key, so it SKIPS: nothing is encoded, no temp is written, and the source is
	// byte-for-byte what it was.
	//
	// It is a skip and not a failure because nothing about the FILE is wrong. It reads both
	// keys it weighed (InputMaxHeight and InputUndoWindow), so either remedy - acknowledging
	// the trade, or opening the undo window so the swap can be walked back - offers every
	// held file straight back on the next scan.
	SkipDownscaleUnacknowledged = "downscale-unacknowledged"

	// SkipTelecineCadence is the CADENCE guard, and it fires only where a deinterlace was
	// configured: the source is telecined, or its cadence could not be established either
	// way, so the deinterlace that was asked for is not the right operation for it.
	//
	// Telecine is progressive film carried in an interlaced stream by repeating fields on a
	// 3:2 pattern. Deinterlacing one interpolates fields that were never a moving picture
	// and leaves judder that NO perceptual metric flags well - the frames it produces are
	// individually plausible, so VMAF scores them highly while the motion is visibly wrong,
	// and the swap then deletes the source. That is the worst outcome this pipeline has: a
	// wrong answer every gate agrees with. Undoing telecine is inverse telecine, a different
	// transformation with its own gates to argue, and it is not built here - so a telecined
	// source is left exactly as it is, whatever `deinterlace` is set to.
	//
	// An UNESTABLISHED cadence skips under the same token, for the reason every unknown in
	// this pipeline does: a detector that could not decide is not a licence to transform.
	// The two share a token because they share a remedy - this build leaves the file alone -
	// and the row's log line carries which of them it was.
	//
	// It reads the `deinterlace` key (it exists only because that key is on), so its rows
	// record that value and turning the key off re-derives them. `requeue --guard
	// telecine-cadence` is the lever for the rest: a re-encoded source, or a later build
	// that can tell the two apart where this one could not.
	SkipTelecineCadence = "telecine-cadence"

	// SkipUnknownFieldOrder is the FIELD-ORDER guard: ffprobe did not establish whether the
	// source is progressive or interlaced, so nothing in front of the encoder knows which it
	// is.
	//
	// It is the fail-safe rule applied to scan type. An unestablished field order used to
	// reach the encoder BY OMISSION - the interlace guard named the four interlaced
	// spellings and let everything else through - so an interlaced source whose container
	// never said so was re-encoded by a progressive-assuming pipeline, which bakes combing
	// in permanently, and the source was then deleted. That is a silent wrong result, which
	// is the one outcome this pipeline may never produce: an unknown is classified, not
	// assumed to be the common case.
	//
	// It reads no configuration key - what a file says about its own fields is a property of
	// the file - so its rows record nothing read and no configuration change re-derives one.
	// That is why the token is in SkipGuards: `requeue --guard unknown-field-order` is the
	// only lever, for a source that has since been remuxed or an ffprobe that can now read
	// what the one before it could not.
	SkipUnknownFieldOrder = "unknown-field-order"

	// SkipOperatorExcluded is the operator's OWN withholding: a path they took out of the
	// pipeline from the surface that showed them the file, recorded as runtime state this
	// daemon holds (store.PathExclusion) and never in the configuration file.
	//
	// It is a MUTABLE guard, like the hardlink one, and the mutation is the operator
	// removing the record: the stale row is cleared at the top of the next pass and the
	// file re-enters the ordinary path. That is what keeps a wrongly recorded withholding
	// from being a file that silently stops being worked on for ever, and it is why this
	// token is not in SkipGuards - there is nothing for a requeue to re-open, because
	// removing the withholding is the lever, and the control API offers it
	// (`DELETE /api/exclusions`).
	SkipOperatorExcluded = "operator-excluded"

	// SkipRestoredOriginal marks a file an operator has deliberately put back through the
	// undo window. It is NOT mutable: the next scan must not re-encode a file somebody just
	// rescued, through the very gates that passed the encode they rejected. Changing the
	// file clears it, because that is a new fingerprint and a new row; a configuration
	// change does not, and neither does a requeue. It is defined AS internal/store's
	// constant rather than beside it, because a wire format with two spellings has a silent
	// fork in it.
	SkipRestoredOriginal = store.GuardRestoredOriginal

	// FailUnreadable is the one failure whose reason is, or starts with, a token: there is no
	// error to quote where the probe simply reported no video stream. Where ffprobe gave no
	// answer, how it ended and the first line it wrote follow the token.
	FailUnreadable = "unreadable-or-no-video-stream"
)

// SkipVocabulary is the WHOLE skip vocabulary - every Skip* token declared above, in one
// place a consumer can enumerate at runtime.
//
// It is NOT SkipGuards and the two must not be confused. SkipGuards is the smaller set
// `requeue --guard` accepts, and it deliberately omits the MUTABLE guards (hardlinked,
// undo-retention-failed, no-room, no-permission, name-too-long, storage-not-accepted, earlier-original-held,
// undo-leftover-not-removed, operator-excluded) because a requeue has
// nothing to re-open for a verdict the next pass clears and re-derives by itself. Those guards fire in ordinary
// operation, so a consumer that has to account for every skip this engine can record -
// the /metrics label set is the standing one - reads THIS list. One built on SkipGuards
// would silently have no bucket for the live mutable guards (hardware-unavailable among them).
//
// Adding a Skip* constant means adding it here. The metrics surface asserts this list
// against the constants themselves (parsed out of this package), so a token added above
// and forgotten here reds that test rather than appearing unannounced at first use.
var SkipVocabulary = []string{
	SkipAlreadyTargetCodec,
	SkipBetterCodecFamily,
	SkipLowBitrate,
	SkipHardlinked,
	SkipInterlaced,
	SkipDolbyVision,
	SkipHDR10Plus,
	SkipIncompleteHDRMetadata,
	SkipExoticPixelFormat,
	SkipHardwareUnavailable,
	SkipTargetExists,
	SkipSymlink,
	SkipMultiVideoStream,
	SkipUnreadableStreamList,
	SkipSourceDamaged,
	SkipUndoRetentionFailed,
	SkipNoRoom,
	SkipNoPermission,
	SkipNameTooLong,
	SkipStorageNotAccepted,
	SkipEarlierOriginalHeld,
	SkipUndoLeftoverNotRemoved,
	SkipUndeterminedSourceHeight,
	SkipDownscaleUnacknowledged,
	SkipUnknownFieldOrder,
	SkipTelecineCadence,
	SkipOperatorExcluded,
	SkipRestoredOriginal,
	SkipDolbyVisionProfile7,
	SkipDolbyVisionNoMasteringDisplay,
	SkipDolbyVisionFrameRate,
	SkipDynamicHDRToolMissing,
	SkipHDR10PlusUnreadable,
	SkipDolbyVisionConversionFailed,
}

// SkipGuards is the closed vocabulary `--guard` accepts, in the order `requeue` lists
// them when it refuses one it does not recognise.
//
// The two mutable guards are deliberately absent. Both are cleared and re-derived on
// every pass already, so there is nothing for a requeue to re-open: the file is offered
// to the pipeline by the next scan whatever anybody does here. THAT IS THE ONLY
// EXEMPTION: every other skip token belongs here, and the ones that read no configuration
// key at all belong here most of all, because for those this verb is the only lever there
// is - no configuration change re-derives a verdict that read no configuration.
//
// SkipRestoredOriginal IS here, and that is not an oversight: an operator naming it must
// learn that the rows are protected rather than that the token does not exist. Requeue
// refuses to touch them and says so.
var SkipGuards = []string{
	SkipAlreadyTargetCodec,
	SkipBetterCodecFamily,
	SkipLowBitrate,
	SkipInterlaced,
	SkipDolbyVision,
	SkipHDR10Plus,
	SkipIncompleteHDRMetadata,
	SkipExoticPixelFormat,
	SkipTargetExists,
	SkipSymlink,
	// The source-SHAPE guard. It reads no configuration key (what video streams a file
	// carries is a property of the file), so its rows record nothing read and no
	// configuration change will ever offer one back to the pipeline. A re-muxed source,
	// or an ffprobe that can now establish a shape the one before it could not, is
	// exactly the change only an operator can see - so this is the lever for it.
	SkipMultiVideoStream,
	// The source's FULL-shape guard, here for exactly the reasons the shape guard above
	// is: it reads no configuration key, so no configuration change will ever offer one
	// of its rows back, and an ffprobe that can now enumerate a container the one before
	// it could not is a change only an operator can see.
	SkipUnreadableStreamList,
	// The CONTAINER-DAMAGE guard, here for the reasons the two shape guards above are: it
	// reads no configuration key, so no configuration change will ever offer one of its rows
	// back. A REPLACED file needs no requeue - it is a new fingerprint and a new row - so this
	// is the lever for the file that did not change: an ffprobe that now reads a container
	// the one before it reported damaged.
	SkipSourceDamaged,
	// The BAND guard. It reads the rule list, so removing the `when`-carrying rules from
	// that root does offer its rows back - but a re-muxed source, or an ffprobe that can
	// now read a height the one before it could not, is a change no configuration edit
	// expresses, and this is the lever for it.
	SkipUndeterminedSourceHeight,
	// The FIELD-ORDER guard, here for the reasons the two shape guards above are: it reads
	// no configuration key, so no configuration change will ever offer one of its rows back,
	// and a re-muxed source - or an ffprobe that can now read a field order the one before
	// it could not - is a change only an operator can see.
	SkipUnknownFieldOrder,
	// The CADENCE guard. It reads the `deinterlace` key, so turning that key off does
	// re-derive its rows - but a source that has since been re-encoded, or a build that can
	// tell telecine from interlacing where this one could not, is a change no configuration
	// edit expresses, and this is the lever for it.
	SkipTelecineCadence,
	// The FINAL-SWAP guard. It reads `max_height` and the undo window, so acknowledging the
	// trade or opening that window does re-derive its rows - but an operator who wants one
	// file scaled without changing either key has no configuration edit that says so, and
	// this is the lever for that.
	SkipDownscaleUnacknowledged,
	// The DYNAMIC-HDR skips of the cpu encoder (docs/design/dynamic-hdr.md). The profile 7
	// one reads dolby_vision_p7, so turning conversion on re-derives its rows; the others read
	// no key a configuration edit moves to a carry, and a source whose metadata has since been
	// repaired, or a tool that now reads what the one before it could not, is a change only an
	// operator can see. Rows an OLDER build wrote under dolby-vision and hdr10-plus recorded
	// nothing read, so no configuration change re-opens them: this is their lever too
	// (docs/requeue.md). The tool-missing skip is mutable and is not here.
	SkipDolbyVisionProfile7,
	SkipDolbyVisionNoMasteringDisplay,
	SkipDolbyVisionFrameRate,
	SkipHDR10PlusUnreadable,
	SkipDolbyVisionConversionFailed,
	SkipRestoredOriginal,
}

// The GATE vocabulary: WHICH gate or stage refused a job that failed. Like the skip
// tokens above it is a closed, stable wire format - it is published as a metric label,
// and a renamed one silently breaks every dashboard built on it.
//
// It is decided AT THE SITE that rejected the job and travels out on the Event beside the
// failure class, never derived from the error text: the text is unbounded, and a
// classifier matching on strings drifts the moment a message is reworded. The class and
// the gate are orthogonal and both are kept - the class answers "will retrying help", the
// gate answers "what rejected this".
//
// Each member is a rejection an operator acts on DIFFERENTLY; that is the whole test for
// membership. The three VMAF floors are three members rather than one for exactly that
// reason: a rise in chroma-floor rejections says something about the encoder or the
// content changed, and folded into a single "vmaf" it would be indistinguishable.
const (
	// GateProbe: the source could not be read, or it carries no video stream.
	GateProbe = "probe"
	// GateEncode: the encoder itself failed, or produced no usable output file.
	GateEncode = "encode"
	// GateCodec: the output is not the codec this job was asked to produce.
	GateCodec = "codec"
	// GateLength: duration parity or packet-count parity failed - a truncated encode - or
	// timing parity did: the output's video is not presented at the source's times, packet
	// for packet, or that could not be established (docs/design/swap.md#timing-parity).
	GateLength = "length"
	// GateSize: the min-savings reject. An output that did not reclaim enough space.
	GateSize = "size"
	// GateStreamParity: the output does not carry the streams this job intended, or its
	// streams could not be enumerated to check.
	GateStreamParity = "stream-parity"
	// GateChapters: the output's chapter table is not the source's - a chapter dropped,
	// added, retitled or moved - or one of its chapters lies past the output's end, or the
	// two tables could not be read to compare (docs/design/swap.md#chapter-parity).
	GateChapters = "chapters"
	// GateFidelity: the output does not carry what its encode plan declares - its bit
	// depth, chroma subsampling, a colour tag, an HDR10 static-metadata block the source
	// carries, or the closed GOPs x265_open_gop: false asks for - or that could not be
	// established.
	GateFidelity = "fidelity"
	// GateDecode: the decode-integrity healthcheck - the output does not fully decode. On a
	// job that transforms audio it covers every output audio stream too.
	GateDecode = "decode"
	// GatePlayability: the output does not decode the way a player or a media server starts
	// it - from a cold start at one of its keyframes, or one HLS-style segment on its own - or
	// it cannot be remuxed into the fragmented MP4 they stream it in, or that could not be
	// established (docs/design/swap.md#playability).
	GatePlayability = "playability"
	// GateAudio: an audio track the job transformed is not what its plan declares - its
	// codec, channel count, channel layout or sample rate - or decodes to a length too far
	// from its source track's, or that could not be established (docs/design/audio.md#audio-gates).
	GateAudio = "audio"
	// GateLoudness: a loudness-normalised track's measured integrated loudness is outside
	// the EBU R 128 tolerance of the target, or could not be measured.
	GateLoudness = "loudness"
	// GateCrop: a job that crops produced an output of another size than its plan declares,
	// or the area its crop removes from the source is not black, or that could not be
	// established (docs/design/crop.md#crop-gate).
	GateCrop = "crop"
	// GateDolbyVisionRecord: the output of a job carrying Dolby Vision has no DOVI
	// configuration record, or one naming another profile or compatibility id than its plan
	// declares, or one that could not be read (docs/design/dynamic-hdr.md#gates).
	GateDolbyVisionRecord = dynhdr.GateDoviRecord
	// GateDolbyVisionRPU: fewer of that output's frames carry a Dolby Vision RPU than it has
	// frames, or its frames could not be counted.
	GateDolbyVisionRPU = dynhdr.GateDoviRPU
	// GateHDR10Plus: fewer of the output's frames carry HDR10+ metadata than it has frames,
	// on a job carrying HDR10+.
	GateHDR10Plus = dynhdr.GateHDR10Plus
	// GateDolbyVisionL5: a Dolby Vision source cropped to its RPU's own active area produced
	// an output whose frames do not each carry exactly one zeroed L5, or whose L5 could not be
	// read (docs/design/crop.md#l5-gate).
	GateDolbyVisionL5 = dynhdr.GateDoviL5
	// GateVmafMean: the pooled harmonic mean fell below min_vmaf.
	GateVmafMean = "vmaf-mean"
	// GateVmafMin: the worst (sub)sampled frame fell below vmaf_min_pool - the encode is
	// locally broken however good its average is.
	GateVmafMin = "vmaf-min"
	// GateVmafChroma: the worst frame's chroma PSNR fell below vmaf_min_chroma - the
	// COLOUR planes were damaged, which the luma-only model cannot see.
	GateVmafChroma = "vmaf-chroma"
	// GateVmafUnmeasured: the perceptual gate could not MEASURE - libvmaf absent from the
	// build, the measurement failed, or no comparison pixel format could be named. An
	// unmeasured encode is refused, so this is a rejection like any other.
	GateVmafUnmeasured = "vmaf-unmeasured"
	// GateSwap: any refusal from the pre-swap steps onward - the collision re-check, the
	// copy back beside the source, the metadata carry, the fsync, the retention hook, the
	// re-fingerprint, the pre-swap attribute record, and the rename itself.
	GateSwap = "swap"
	// GateOther: the fallback, and a real member rather than an absence. A failure
	// attributable to no gate above is counted HERE, so the failures a consumer counts
	// always add up to the failures that happened.
	GateOther = "other"
)

// GateVocabulary is the whole gate vocabulary, in one place a consumer can enumerate.
// A member may be added; none may be renamed.
var GateVocabulary = []string{
	GateProbe,
	GateEncode,
	GateCodec,
	GateLength,
	GateSize,
	GateStreamParity,
	GateFidelity,
	GateDecode,
	GateVmafMean,
	GateVmafMin,
	GateVmafChroma,
	GateVmafUnmeasured,
	GateSwap,
	GateOther,
	GateAudio,
	GateLoudness,
	GateCrop,
	GateDolbyVisionRecord,
	GateDolbyVisionRPU,
	GateHDR10Plus,
	GateDolbyVisionL5,
	GateChapters,
	GatePlayability,
}
