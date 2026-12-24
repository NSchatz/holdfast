# The encode plan

What one job's encode does to its source, and the argument behind the rule the [design index](README.md)
states about it. This document is that argument's single home: the [design index](README.md) names the rule
and links here rather than restating it.

## The rule

<a id="encode-plan"></a>

**Every job's encode is declared once, as one plan, before anything is encoded, and the
command line and every acceptance gate read that plan and derive nothing of their own.** The
plan is derived in one place (`deriveEncodePlan` in `internal/engine/encodeplan.go`), from the
profile that decides the file, the job's effective encode settings (resolved once per job,
before the guards read them, and handed to the derivation), the working path, the intended
stream map and the probe snapshot the guards already read. The encoder takes every
job-specific argument of its command line from it; the gates take from it the source and the
output they measure and every job-specific expectation they hold the output to; the terminal row records
the picture operations it declares. None of them resolves any part of that answer for itself.

## Why one plan

holdfast deletes a source on the strength of its gates. A gate is only worth that trust if
what it checks is what was encoded, and "what was encoded" is decided by the same handful of
inputs every time: the encoder and its quality value, the pixel format, the streams carried,
the deinterlace, the `max_height` scale, the colour description. Before the plan, the encoder
resolved all of those for itself, and the engine resolved the ones its gates check - the target
codec, the deinterlace, the scale - again, through the same helpers from the same inputs. Two
resolutions that agree today are two answers waiting to
disagree, and the disagreement lands where it costs most: a gate that checks an output
against something other than what was encoded, passes it, and licenses the deletion of the
source.

The intended stream map already followed this rule: it was derived once and handed to both
the command line and the stream-parity gate, and a test proves the two read one derivation
rather than two that happen to agree. The plan extends that rule from which streams are
carried to everything the encode does.

A plan is also where later transformations are meant to land. A hardware decode path, a
device chosen at run time, an audio re-encode, a subtitle sidecar, a crop and dynamic HDR
metadata would each add a declaration to the plan, to be read by the command line and by the
gate that proves it happened, from the same value. This build declares each such slot with the
one value it derives, and refuses a plan carrying any other (below).

## What the plan declares

| Part | What this build declares | Read by |
|---|---|---|
| `Video` | the registry encoder and the device it opens (the render node for `vaapi`, none for every other encoder); the decode path (software, `DecodeSoftware`); the pixel format (forced, or derived from the source's); the quality value (`crf`, or `bitrate_kbps`, and the preset); the GOP libx265 is told (`x265_open_gop`, [below](#gop)), and nothing for any other encoder; the sample entry HEVC is written under in an MP4, M4V or MOV ([below](#sample-entry)), and nothing anywhere else; the codec the output must be in, or a copy of the source's video on a remux-only root | the command line; the codec gate; the fidelity gate's sample-entry check, and its closed-GOP check where the GOP is declared closed ([below](#closed-gop)); on a copy, the video-identity check and the skipped playability gate |
| `Audio`, `Subtitles` | every carried stream is copied (`CopyStreams`) | the command line |
| `AudioTracks` | what the encode does to each audio track: copied (and why), re-encoded in place, kept beside its added re-encode, a stereo downmix added, the codec, layout, sample rate and bitrate of each, and the first loudness pass's figures where one is normalised ([docs/design/audio.md](audio.md)); the zero plan copies every track | the command line; the stream-parity gate's additions; the audio and loudness gates; the row's `audio_tracks` |
| `Streams` | the intended stream map: which source streams the output carries (the same value the row's dropped streams are recorded from) | the command line; the stream-parity gate |
| attached pictures | how the attached pictures the map carries travel: pinned to copy in the map, or copied out of the source and carried as Matroska attachments | the command line |
| `Picture` | the deinterlace applied, the crop decision (the rectangle kept, or why none was; [docs/design/crop.md](crop.md)), and the `max_height` scale applied to the picture the crop kept | the filter chain; the reference and the scale the perceptual gate builds; the crop gate; the row's provenance |
| `Metadata` | the colour description (`hdr.Color`): the source's tags and, for HDR10, its mastering display and content light level; whether HDR10+ and a Dolby Vision RPU are carried, declared only from the job's dynamic-HDR pre-pass and only for libx265 ([docs/design/dynamic-hdr.md](dynamic-hdr.md#dynamic-hdr)), with the VBV ceiling, the metadata file and, for a converted profile 7 source, the raw stream and its rate; and the fidelity declaration (`hdr.Fidelity`, [below](#fidelity)): the bit depth and chroma subsampling of the pixel format, the colour tags, and the HDR10 static-metadata blocks the source carries | the command line (`-color_*`, the libx265 parameters, `-dolbyvision 1` and a converted stream's input); the output fidelity gate; the dynamic-HDR gates |
| `Profile`, `Settings` | the effective library profile, whose floors the size and perceptual gates apply and whose playability keys the playability gate runs under, and the job's effective encode settings with the encode profile that supplied them | the size, playability and perceptual gates (`Profile`); `Settings` is the record the plan's quality value (`Video.Quality`) was taken from, and nothing reads it after the derivation |
| container | the muxer the output is written in, named from the working file's name | the command line |
| `Source`, `Output` | the file the encode reads and the working file it writes: the two paths the plan was derived for | the command line (`-i` and the output); every gate, for the files it measures |

## Declared, then built or refused

The plan declares; the command-line builder (`EncodePlan.args`) performs what it declares
and refuses what it cannot. A plan declaring an operation this build has no way to perform -
an audio or subtitle action other than copy, a crop its derivation could not have made, a hardware decode path, a device an
encoder does not open, dynamic HDR metadata its derivation did not declare from a pre-pass or that
an encoder other than libx265 would write - is refused with an `UnbuildablePlanError` before any
subprocess runs. An operation silently left out would be an output that is not what its plan
says, checked by gates that believe the plan.

A plan is also refused when it claims a picture operation on a stream copy, which re-encodes
nothing, and when no derivation produced it.

Two refusals exist twice on purpose: a source pixel format with no faithful derivation, and a
deinterlace that would emit one frame per field. The guards refuse both before a plan is
derived, and the derivation refuses them again, so that neither can reach a command line when
a check in front of it is bypassed.

A plan that cannot be derived - an output container this build cannot name, an attached
picture Matroska cannot carry, an unknown encoder - fails the job with the gate and the reason
the encoder's own refusal always recorded, and the encoder is then never called.

## The explicit pixel format and the per-encoder quality

<a id="explicit-pixel-format"></a>

**The plan names the format the encoder is handed, from the encoder's own list, and a plan
the encoder cannot carry exactly is never derived.** `Video.PixelFormat` is what the output
is meant to be (the source's chroma subsampling, depth floored at 10 or - under
`keep_bit_depth` - [kept](#bit-depth), or a forced `pixel_format`); `Video.InputFormat` is the format the encoder receives: that format where
the encoder lists it, else the planar or semi-planar spelling of the same chroma and depth
that it lists (`yuv420p10le` is `p010le` on NVENC, QSV and AMF), chosen once by
`encoder.Spec.InputFormat` from the registry's copy of the pinned binary's "Supported pixel
formats" line. The command line names it explicitly: `-pix_fmt` for every encoder but VAAPI,
whose encoder takes only hardware surfaces, so its format is the software layout uploaded
(`format=p010le,hwupload` with the Main 10 profile, or `nv12`) and it gets no `-pix_fmt`.

Before this, the command line said `-pix_fmt <plan format>` to every encoder. An encoder that
does not list it makes ffmpeg pick the least-lossy format it does list, with a warning that
`-loglevel error` hides; that is harmless where a listed format carries the same chroma and
depth, and a silent subsample or depth cut where none does (4:2:2 into libsvtav1 becomes
4:2:0). VAAPI uploaded 8-bit `nv12` whatever the plan said. Now the engine's pixel-format
guard skips such a file (`exotic-pixel-format`, recording `pixel_format` and `encoder`) before
a plan is derived, the derivation refuses it again as a backstop, and the builder refuses a
plan whose input format is not the one the encoder's list gives for its pixel format.

<a id="encoder-quality"></a>

**The plan's quality value is on the encoder's own scale.** `Video.Quality.Value` is the
job's `quality.<key>` for a hardware encoder that has one, and its `crf` otherwise;
`Video.Quality.CRF` stays the job's `crf`. Each scale - its option, its range and the key
that sets it - lives on the registry's `encoder.Spec.Quality`, and the derivation refuses a
value off it naming `quality.<key>` and the scale (an inherited `crf: 0` is NVENC's
"automatic" and VAAPI's "unset", neither a quality target). An absent key keeps the value
the command line always carried, so its argv does not move.

Both are recorded argv changes, not refactors: the golden command lines of the hardware
encoders moved to name their input format (and VAAPI to upload `p010le`), and every one is
held by `TestGoldenArgv_EveryArgvNamesItsPixelFormat` to name a format its encoder lists.
libx265 and libsvtav1 are handed every format they list unchanged.

## The timestamps

<a id="timestamps"></a>

**Every re-encode carries each source frame at the time the source presents it, on the source's
own time base.** Every encoder's command line, on the quality and the bitrate path alike, names
`-fps_mode passthrough -enc_time_base:v demux` (`timestampArgs` in `internal/engine/encode.go`): the
first encodes every decoded frame, none dropped or duplicated to make a variable-frame-rate source
constant; the second makes the encoder's time base the source stream's own. It is not on the plan
because it is not a per-job choice: no job has a reason to encode on any other base.

Without the second, fftools gives a video encoder a time base of one over the frame rate the
demuxer guessed for the stream, and rescales every frame's timestamp onto that grid
(`choose_out_timebase`, `fftools/ffmpeg_filter.c:2386-2458` at the pinned revision,
https://github.com/FFmpeg/FFmpeg/tree/5d4d3bdc61 , read 2026-11-18). A constant-rate source's frames
sit on that grid and come back at their own times. A variable-rate source's do not: measured with
the pinned `N-125875-g5d4d3bdc61` on a source of 6 s at 24 fps, 1 s at 60 and 1 s at 30, which every
demuxer guesses at 24 fps, the encode presented frames up to 17 ms off their times and stacked 42
of its 234 frames on another's timestamp in Matroska, FLV and WebM, and 29 in MP4, MOV and
MPEG-TS - libx265, libx264 and libsvtav1 alike, since the rounding happens before the encoder.
Every gate then in place passed such an output: its duration and packet count are the source's, it
decodes, and the perceptual gate compares frame by frame. (An AVI, which stores no timestamp but
each frame's slot, came out retimed onto 24 fps and 1.75 s longer, which the duration check did
catch.) With the source's base every frame lands on its own tick in each of them, and within one
tick of the coarser base written from one container into another
(`internal/engine/timing_test.go`).

The `:v` scope keeps an audio encoder on its default of one over the sample rate. fftools reads
the option only for a stream it encodes (`fftools/ffmpeg_mux_init.c:1250-1345`, inside
`if (ost->enc)`), so a copied stream and a remux are untouched. `demux` is the decoder's own base,
so it holds under a deinterlace (yadif and bwdif halve the filter's time base and double its
timestamps, which divide back exactly: `ff_yadif_config_output_common`,
`libavfilter/yadif_common.c:214-223`, which `vf_bwdif.c` shares), a crop, a scale, `setparams`,
and the converted Dolby Vision profile 7 stream, whose raw input is timed at its declared rate on
the raw demuxer's 1/1200000 base (`libavformat/rawdec.c:89`): each was measured with the pinned
build, and the Dolby Vision, deinterlace, crop and scale suites pass the timing check unchanged.
A hardware encoder's command line carries the same two options (the golden argv holds it); no
device is reachable here to measure one, and the timing check measures whatever it wrote.

What it changes on a constant-rate encode, where no frame's time moves: the encoder's time base is
now the source's rather than one over the frame rate, and two encoders and one muxer write it down
(measured with the pinned build, a 24 fps Matroska source). libx264 writes its VUI timing from the
time base, so its stream now says `time_scale=2000`, `num_units_in_tick=1` (it said 48 and 1); the
frame rate a demuxer reports is unchanged (24/1), and libx265's VUI is unchanged (it writes the frame
rate). A Matroska source written into MP4 (`container_ext: mp4`) gets the MP4 muxer's timescale
for a millisecond base, 1/16000 (it was 1/12288 for 1/24), and frames carry the source's own
millisecond times, so their durations alternate 41 and 42 ms where they were all 41.667 ms; the
reported frame rates are unchanged. Both are the source's own times written exactly, which is the
point; neither is a gate's concern.

The timing-parity check holds the result ([swap](swap.md#timing-parity)): an encode that moved a
frame or stacked two on one instant is refused, whatever its command line said.

## Open and closed GOPs

<a id="gop"></a>

**libx265 is told about GOPs only where a root sets `x265_open_gop`, and an unset key passes
nothing.** The plan declares `Video.GOP` from the effective profile, only for libx265:
`x265_open_gop: false` appends `:open-gop=0` to `-x265-params`, after the run's parallelism and
ahead of the colour block, and `true` appends `:open-gop=1`, on the quality and the bitrate path
alike. Every other encoder's plan declares nothing, and the builder refuses a plan whose GOP is
not the one its derivation gives (`gopFor`).

Unset is the default because a new instruction to the encoder changes the command line and so the
profile digest every terminal row records: a configuration that did not ask for it keeps the
argv and the digest it had. The key is digested only where it is set, on the conditional terms
the deinterlace knob set.

The recommendation is closed GOPs (`false`) for any library a media server streams. libx265's
own default is open GOPs: each keyframe after the first is a CRA, and its leading pictures in
display order (RASL) reference the GOP before it. A decoder that starts at a CRA - a player
seeking or resuming, a segmenter cutting HLS, DASH or fragmented MP4 there, a hardware decoder
handed one segment - must drop those pictures. That path is legal and most decoders take it,
but it is the one the gates do not exercise: the decode-integrity gate is one linear decode from
the first frame, which never starts at a CRA. Under closed GOPs every keyframe is an IDR with no
picture referencing across it, so a cold start anywhere decodes everything it is handed. It costs
a little compression, which is why it is a choice rather than a change to every library.

The key is a libx265 parameter. A root whose files libx265 can encode - its own encoder, a
rule's, an encode profile's, or the software fallback `hw_fallback: software` gives a hardware
HEVC encoder or `auto` - accepts it, and it applies to exactly the jobs libx265 encodes. A root
none of whose files libx265 can encode refuses it at start, naming the key: on such a root it is
a setting nothing reads, and an operator who wrote it would believe their library had closed
GOPs. A real libx265 encode under each value proves what reaches the bitstream: a CRA with RASL
pictures at the keyframe interval unset or under `true`, and an IDR with none under `false`
(`TestX265OpenGOP_ReachesTheBitstream`).

<a id="closed-gop"></a>

**A plan that declares closed GOPs holds its output to them: no RASL picture, and every keyframe
the container flags an IDR or BLA picture.** Under `x265_open_gop: false` the output fidelity gate
([below](#fidelity)) also reads the output's GOP structure, as the field `closed-gop`. The command
line saying `open-gop=0` is a declaration, and the fidelity gate's rule is that it measures the
file and does not trust the command line: an encoder that ignored the parameter, or a later change
that dropped it, would write open GOPs on every job while every row recorded closed ones, and the
outputs would pass every other gate.

How it is read. The output's video is copied out (never decoded) into an Annex B byte stream by
ffmpeg's `hevc_mp4toannexb`, and the NAL unit type of each picture's first slice in the base layer
is read off it in Go (`playability.Checker.ReadGOP`), in decode order. The pictures are matched one
to one with the output's packet listing, the same listing the timing check and the playability gate's
cold starts read ([docs/design/swap.md](swap.md#one-listing)), so the keyframe flag of each packet meets the type of
its picture. The output is refused where any picture is RASL (`RASL_N`, `RASL_R`), or where a
keyframe is anything but `IDR_W_RADL`, `IDR_N_LP` or a BLA picture: a CRA is the open-GOP keyframe,
and a trailing picture is no keyframe at all. RADL pictures decode from their IDR and are allowed.
The mismatch names how many keyframes are not IDR or BLA pictures and the first one's time and
type, and how many RASL pictures there are and the first one's time. A GOP structure that cannot be
read off the file (a stream whose pictures do not match its packets one to one) is a mismatch,
never a pass; a read that could not be run at all is the gate's one transient refusal.

It costs one copy of the output's video, a read of the whole file, paid only by a job whose plan
declares closed GOPs; the packet listing is shared with the timing check and the playability gate. A plan that declares
open GOPs or says nothing is not checked: libx265's open GOP is a legitimate stream, and holding it
to closed GOPs would refuse every encode of a root that never asked for them. The fixture is an
output coded with open GOPs under a plan declaring closed ones, refused naming `closed-gop`, while
the same output passes under an unset or `true` plan and holdfast's own closed-GOP encode passes
(`TestClosedGOP_AnOpenGOPOutputUnderAClosedPlanIsRefused`,
`TestClosedGOP_TheSameOutputUnderAnOpenOrUnsetPlanPasses`,
`TestClosedGOP_HoldfastsOwnClosedEncodePasses`).

## The output bit depth

<a id="bit-depth"></a>

**Under `pixel_format: auto` an 8-bit source is encoded at 10 bits unless the root asks to keep
its depth; no setting ever plans a source shallower than it is.** `hdr.DeriveOutputPixFmt` is
the one derivation, and `planPixelFormat` the one place the engine reads it, so the
pixel-format guard, the crop's decision and the plan cannot disagree about a depth:

| source | `keep_bit_depth` unset or `false` (default) | `keep_bit_depth: true` |
|---|---|---|
| 8-bit (`yuv420p`, `yuvj420p`, `yuv422p`, `yuv444p`) | 10-bit, same chroma (`yuv420p10le`): HEVC Main 10 under libx265 | 8-bit, same chroma (`yuv420p`): HEVC Main under libx265 |
| 10-bit or 12-bit, SDR or HDR10/HLG | its own depth | its own depth (identical plan) |
| exotic, or deeper than 12 bits | skipped (`exotic-pixel-format`) | skipped (`exotic-pixel-format`) |

**Why 10 bits is the default.** An 8-bit source encoded at 10 bits compresses slightly better at
the same quality target and does not add banding in smooth gradients, because the encoder's
quantisation and in-loop filters work in the finer steps; libx265 and the AV1 encoders all do
it well. That is why the derivation has floored at 10 since the first build, and why every
configuration that does not set the key keeps doing so: `keep_bit_depth` unset or `false`
contributes nothing to `Profile.Digest()` and changes no command line (the golden argv cases
`keep-bit-depth/false` are byte-identical to `base`).

**Why a library would keep 8 bits.** The 10-bit output changes which clients can direct play the
file. 8-bit HEVC Main decodes in hardware on more devices, browsers and TVs than HEVC Main 10,
and a client that cannot direct play the replacement makes the media server transcode it on
every play (issue #200). An H.264 output at 10 bits (High 10) has almost no hardware decode
support at all. So a library whose clients direct play 8-bit HEVC but not Main 10 sets
`keep_bit_depth: true` and accepts the slightly larger, banding-prone 8-bit output.

**What it never does.** It never lowers a depth: a 10-bit HDR10 or HLG source is a 10-bit plan
with or without it, so it cannot push an HDR source to 8 bits. It changes only how `auto`
derives a depth, so it is refused at start beside a forced `pixel_format` on the same root (one
of the two would be silently ignored); an encode profile's own `pixel_format` names the format
for the files it selects and wins there.

**Every encoder in the registry carries an 8-bit 4:2:0 plan** (`TestKeepBitDepth_ThePlanOnEveryEncoder`):
libx265, libsvtav1, libx264, NVENC and AMF are handed `yuv420p`, QSV is handed `nv12`, and
VAAPI uploads `nv12` with no `-profile:v main10` (the Main 10 profile is named only for a
`p010le` upload). An 8-bit 4:2:2 or 4:4:4 plan, and a deeper source the key keeps, are held to
the encoder's list exactly as any plan is ([above](#explicit-pixel-format)): where it lists no
format of that chroma and depth the file is skipped as `exotic-pixel-format` and the derivation
refuses it again by name, never handed to ffmpeg to auto-select. The key widens what two
encoders carry: `h264_qsv` and `h264_vaapi` list 8 bits only, so under the floor they skip
every 8-bit source, and under the key they encode it. That skip records `keep_bit_depth` beside
`pixel_format` and `encoder`, so turning the key on offers those files back.

**The gates agree with it by construction.** The fidelity declaration is taken from the plan's
pixel format ([below](#fidelity)), so an 8-bit plan holds the output to 8 bits and an encoder
that promoted it to 10 is rejected by `bit-depth`; the VMAF gate's comparison format is the
deeper of the two streams' depths, which for an 8-bit source and an 8-bit output is `yuv420p`
(`TestKeepBitDepth_An8BitSourceIsReplacedAt8Bits` encodes one with the pinned ffmpeg and checks
both).

## The sample entry of an MP4

<a id="sample-entry"></a>

**HEVC that holdfast encodes into an MP4, M4V or MOV is written under `hvc1`, and the output is
held to it.** Those files name their video by a four-character code, and HEVC has two. `hev1`,
which ffmpeg writes when it is told nothing, says the parameter sets may be repeated among the
pictures; `hvc1` says they are in the sample entry and nowhere else. Apple's players take `hvc1`:
its HLS authoring specification asks for it by name (rule 1.10,
https://developer.apple.com/streaming/hls-authoring-specification-for-apple-devices.html ), its
description of HDR video requires it
(https://developer.apple.com/av-foundation/High-Dynamic-Range-Metadata-for-Apple-Devices.pdf ), and
Jellyfin's web client lets Safari play no other HEVC tag but Dolby Vision's `dvh1`
(https://github.com/jellyfin/jellyfin-web/blob/v10.11.0/src/scripts/browserDeviceProfile.js#L1384-L1392 ).
So a film that played there as H.264 would stop playing when an `hev1` file replaced it, with
nothing else about it wrong and nothing in the log.

`Video.SampleEntry` declares it where the encoder writes HEVC and the container is one the `mp4`
or `mov` muxer writes, and is empty on every other plan. The command line carries it as
`-tag:v:N hvc1` on each stream the encoder writes, never as a blanket `-tag:v`: a cover picture is
a video stream too, and the muxer refuses the whole file where one is told it is HEVC. A node is
leased the same options.

**The file keeps the promise the code makes.** Under `hvc1` the muxer flags the sample entry's
parameter sets as complete and takes any the encoder repeated out of the samples
(https://github.com/FFmpeg/FFmpeg/blob/5d4d3bdc61/libavformat/movenc.c#L7127-L7146 ). It does so for
an encoder whose headers are a byte stream with start codes, as every HEVC encoder in the registry
writes them (libx265 measured; the hardware ones read in ffmpeg's source, not run). It matters for
the encoders that repeat them whatever they are asked: libx265 under Dolby Vision, VAAPI at every
IDR. Dolby Vision changes nothing else here: profile 8.1 stays under `hvc1`, with its
configuration record beside the parameter sets, as Apple documents for profile 8.4
(https://developer.apple.com/documentation/technotes/tn3145-hdr-video-metadata ).

**A copied video keeps the code it came with.** A remux-only job writes the source's own samples,
and the muxer takes nothing out of a copied stream, so `hvc1` on a film that came as `hev1` would
be a promise the file may not keep. ffmpeg carries an MP4's or MOV's own code through the copy, and
writes `hev1`, which is true of any stream, for HEVC from a container that has none (Matroska).

The output fidelity gate reads the code back in a probe it already runs, as the field
`sample-entry`; another code is a deterministic mismatch. The proofs are in
`internal/engine/mp4_family_test.go`: whole jobs on an MP4, a MOV and an M4V whose replacements are
read box by box and sample by sample, the pinned muxer with an encoder that repeats its parameter
sets, a copy under each code, and an output right in all but its code, refused with the source kept.

## The output fidelity gate

<a id="fidelity"></a>

**An output replaces its source only when it carries what its plan declares: the bit depth and
chroma subsampling of the pixel format it was encoded to, every colour tag the plan writes,
and every HDR10 static-metadata block the source carries, with the same values** - and, where the
plan declares them, the sample entry of an MP4 ([above](#sample-entry)) and closed GOPs
([above](#closed-gop)). The
declaration is part of the plan (`MetadataPlan.Fidelity`, derived once by `hdr.FidelityOf`
from the plan's pixel format, its colour description and the source's side data), and the gate
(`Engine.outputFidelity`, gate 5b of `verifyAgainst`, `GateFidelity`) holds the output to it
with `hdr.Fidelity.Check`, naming every field that differs. A mismatch is a deterministic
rejection, and the source is kept.

Why a gate of its own. None of these properties is visible to the perceptual gate: the VMAF
model extracts luma features only, and it scores pictures, not metadata
([quality-gate](quality-gate.md#vmaf-pooling)). An output encoded 8-bit where the plan said
10, subsampled to 4:2:0 from a 4:2:2 source, tagged bt709 over PQ samples, or stripped of its
mastering-display block can score like a faithful one, pass every other gate, and replace a
source this tool then deletes. Two ways it happens were known before this gate existed: every
VAAPI job uploaded `nv12` (8-bit) whatever its plan said, and an encoder whose pixel format list
cannot carry a plan has ffmpeg auto-select another with only a warning, which `-loglevel error`
hides (`fftools/ffmpeg_mux_init.c` at the pinned revision,
https://github.com/FFmpeg/FFmpeg/blob/5d4d3bdc61/fftools/ffmpeg_mux_init.c , read 2026-09-29 by
proposal P2). The gate does not depend on the command line being right: it measures the file.

What the plan declares it changes is part of the declaration, so it is never a mismatch: the
bit-depth floor (8 to 10) or its absence under `keep_bit_depth`, a configured `pixel_format`, and the HDR10 tag defaults a source
carrying HDR10 metadata but under-signalling its tags is given. A tag the plan writes nothing
for - the source signals none - has nothing to lose and is not compared.

How the output is read. Two probes (`probe.OutputFacts`): the stream level - the pixel
format, the codec tag, the colour tags and the side data - and the first decoded frame - its colour tags and
side data. The side data is read in the flat form, and the frame-then-stream order, the guards
read a source's in, by the same HDR10 readers. The stream-level tags of a Matroska file are the
container's colour elements, and the decoded frame's are the bitstream's. The two can disagree, and a player may trust either one, so a declared tag is
carried when some level of the output signals it and no level signals anything else; an
output that signals it at neither level has lost it. A level that signals nothing is not a
contradiction, because on the pinned ffmpeg it is ordinary: the encoder takes its colour
primaries and transfer from the decoded frames rather than from `-color_primaries` and
`-color_trc` (measured here, 2026-09-30, with the pinned `N-125875-g5d4d3bdc61`: those two
options change neither level where the frames carry the tag, and leave the Matroska elements
unset where they do not, while `-colorspace` and `-color_range` take effect), and libx265
writes them into the bitstream from its own parameters. Anything the gate cannot establish -
an output pixel format it cannot take apart, a plan's format it cannot, a block present on the
source whose values could not be read - is a mismatch, never a pass. The declaration itself is
held to the same rule: a source whose side-data probe did not answer is not declared to carry
no HDR10 block (which would hold the output to nothing); the plan is refused and the source
kept (`probe.VideoProps.SideDataAnswered`,
`TestFidelityGate_AnUnreadSourceSideDataIsRefusedNotDeclaredAbsent`).

The same measurement is why the command line stamps the declared primaries and transfer
onto the frames (`hdr.Color.SetParams`, a `setparams` filter at the head of the chain, after
the picture operations and before any upload to a hardware surface) for every encoder but
libx265, which writes them from its own parameters and whose command line does not change.
Before it, an `svtav1` or hardware encode of an HDR10 source whose bitstream under-signals
those two tags - the plan declares the HDR10 defaults - wrote PQ samples tagged with neither:
a silent loss this gate now rejects, and the stamp now prevents
(`TestFidelityGate_EveryEncoderCarriesTheDeclaredPrimariesAndTransfer`).

A remux is not held to this gate: it re-encodes nothing, and the video-identity check holds
its video to bit-identity, which is stronger.

The proofs, one fixture per field, are in `internal/engine/fidelity_gate_test.go`: a 4:2:2
10-bit HDR10 source is encoded by an encoder faithful in every field but one - bit depth,
chroma subsampling, primaries, transfer, matrix, range, the mastering-display block, the
content-light block - and each is rejected by this gate naming exactly that field, with the
source byte-identical; holdfast's own encoder over the same source passes, and a stand-in for a
hardware encoder's ffmpeg that writes 8-bit for a 10-bit plan is rejected by bit depth.
`TestEncodePlan_EveryGateReadsThePlan` shows the verdict moving with the plan's declaration
alone.

## What the plan does not declare

The plan says what the output is. How the encode is scheduled on this machine is not part of
that. The libx265 thread pools, the progress channel and the mux queue bounds are execution
parameters of the run: the encoder joins them to the command line, and no gate reads them. The
resident-memory watchdog and the ffmpeg binary the encoder runs are the run's too, and are not
on the plan; the gates take their measurements through the prober, whatever the encoder ran.
The length gate's thresholds
are not on the plan either: its tolerance (`duration_tolerance_sec`) is a run-wide setting,
read from the engine's configuration exactly as the stray-temp sweep that asks the same
question reads it, its packet-count bound is a constant, and its timing check's tolerance is one
tick of the coarser of the two files' own time bases ([swap](swap.md#timing-parity)). The guards are not part of it either: they decide
whether a file is encoded at all, run before a plan exists, and read the same probe snapshot
the derivation reads.

A working file a killed run left behind has no plan to read: the job that derived one is gone.
The startup sweep that finds such a file asks the length gate's own question of it
(`lengthParity`, the same function) only to decide whether to keep it, and it never licenses a
swap.

The plan is not the `holdfast plan` command, which predicts what a pass would do to a library
and encodes nothing.

## How the refactor kept behaviour

The plan changed how a command line is derived and nothing about what it says. The golden
command lines under `internal/engine/testdata/golden-argv` were written by the build before
the refactor and are read back unchanged after it (`TestGoldenArgv`): through the encoder
directly, every registry encoder over every option combination the existing fixtures drive,
and the refusals; through a whole pass of the engine, 76 combinations the engine resolves
(root and band profiles, encode profiles, the guards' snapshot, the intended stream map, the
working path, scratch, progress) for the default encoder and 16 core ones for every registry
encoder, with the terminal row's status and reason each pass recorded. The tests written against the builder and the
gates before the plan still grade them, through adapters that assemble the facts they hand in
into a plan; no assertion was removed or relaxed. The identity of the plan the command line
was built from and the plan the gates read is checked on a real job
(`TestEncodePlan_TheCommandLineAndTheGatesReadOneDerivation`). Every gate's verdict is shown
to move with the plan it is handed (`TestEncodePlan_EveryGateReadsThePlan`): the exists, codec,
length, size, stream-parity and decode gates, the perceptual gate's three floors, and the
video-identity check a stream copy is held to. The perceptual gate is also shown to build its
comparison through the plan's picture operations.

A golden command line moves only by a recorded argv change, regenerated in the commit that makes
it. The timestamp change is one: `-enc_time_base:v demux` after `-fps_mode passthrough` on every
re-encode line, and nothing else on any line ([above](#timestamps)).

One recorded fact changed, deliberately, and it is not a decision or a command line. A
remux-only job under a `max_height` below its source used to record that its picture was
scaled, naming a scaler, for a stream copy that scaled nothing: the row's scale was resolved
apart from the encode, without asking whether anything re-encoded the video. It now records
the plan's answer, which is no scale, as the deinterlace beside it always did
(`TestEncodePlan_ARemuxRecordsNoPictureOperationItDidNotApply`).

Three edges move with the derivation's new place, and none is reachable from a running
holdfast, whose one encoder is the production one, built with the engine's own configuration
and a prober. A job whose plan cannot be derived never reaches its encoder, so a test's
stand-in encoder that ignores its configuration no longer runs for it. An encoder the engine
hands a plan does not consult the configuration it was built with. And it needs no prober,
because it takes no snapshot of its own.
