# What holdfast can do

Each part of holdfast, its default, and the document that has it in full. The first section is
always on. Everything after it is **off until you turn it on**. What holdfast will not do is
[at the end](#non-goal-library-manager).

| You want | Read |
|---|---|
| to know what stands between a film and its replacement | [the swap](#the-swap) |
| to deinterlace, limit the height, cut black bars, change audio | [changes to the picture and sound](#on-request) |
| to know what happens to HDR, HDR10+ and Dolby Vision | [HDR](#dynamic-hdr-carried) |
| Plex, Jellyfin, Radarr and Sonarr to work with it | [the rest of your media server](#integrations) |
| to be told about damaged files, or files that stall in a player | [looking after the library](#library-checks) |
| to use a second machine | [worker nodes](#worker-nodes) |

<a id="the-swap"></a>

## The swap: always on

**Encode beside, check, then swap.** The new copy goes to a working file in the source's own
directory. It replaces the source only by an atomic rename on the same filesystem, and only after it
passed *every* gate ([the swap](design/swap.md#swap-invariant)):

- it is in the codec that was asked for, and it is strictly smaller;
- its length and packet count are the source's, and
  [every frame is shown at the source's time](design/swap.md#timing-parity);
- it has as many streams of each type, and [the same chapters](design/swap.md#chapter-parity);
- it carries [the bit depth, chroma, colour tags and HDR10 metadata](design/encode-plan.md#fidelity)
  the job's plan declares;
- its video decodes from end to end, and it [starts](design/swap.md#playability) from a sample of its
  keyframes and as HLS-style segments, each on its own, the way players and media servers start it;
- it looks like the source, measured with VMAF (below).

Any failure leaves the source byte for byte as it was.

**The picture is judged by three numbers, not one.** VMAF scores how alike two videos look to a
person, from 0 to 100. holdfast holds its **average** (`min_vmaf`, default `95`), its **worst frame**
(`vmaf_min_pool`, default `60`) and the **colour** (`vmaf_min_chroma`, default `30`, in dB), which VMAF
itself cannot see. An average hides a short destroyed stretch in a good encode, and every structural
check passes one too: it decodes, and its length and streams are right. All three are on by default
(`vmaf_enable: true`) and every frame is scored (`vmaf_subsample: 1`). Both files are compared in one
pixel format that holdfast names and records, not one ffmpeg picked. An output that cannot be
*measured* is rejected, not assumed good ([the quality gate](design/quality-gate.md#vmaf-pooling)).

**A source that changed during the encode is not overwritten.** An encode can take hours. Right before
the swap holdfast looks at the source's size and modification time again. If Plex, an *arr or you wrote
a new file there meanwhile, the swap is **refused**: it would put a re-encode of the old bytes over the
newer content. [What that look cannot see](filesystem.md#residual-window-local) is written down. A
source that is a **symbolic link** is skipped, because the swap would replace the link and orphan the
file it points at.

**The swap is made to last, not just atomic.** The new file is flushed to disk before the rename and
its directory after it. If that last step fails the source is kept. What that can and cannot promise
after a power cut is in [the swap](design/swap.md#swap-invariant).

<a id="not-carried"></a>

**What a replacement does not carry.** The gates compare pictures, sound, streams, chapters and colour.
They do not look at everything a file can hold. A re-encode loses closed captions that are stored
inside the picture (CEA-608/708; subtitle *tracks* are kept), and the recording date a phone writes
into its videos. POSIX ACLs and extended attributes of the file are not carried either
([what a swap changes](docker.md#swap-metadata)). If you need any of these, keep holdfast away from
those files with [`exclude_paths`](profiles.md#path-filters).

<a id="on-request"></a>

## Changes to the picture and sound: on request

By default the picture keeps its size and every frame, and audio and subtitles are copied as they are.
Each change below is one you ask for. Each replaces what you had by something that is no longer the same
content, each has checks of its own before the swap, and none lowers a floor.

<a id="interlacing-posture"></a>

**Interlaced sources are deinterlaced on request, and skipped otherwise.** `deinterlace` is **off by
default**. Set it (`yadif` or `bwdif`) and a root's interlaced sources are deinterlaced before the
encode, so **the replacement is no longer the same content as the source**: the fields are gone and the
swap deletes the original, as a startup notice says. **Frame-rate-preserving** only: one frame per
field is refused, since it doubles the frame count that two parity gates compare. **Telecined sources
are skipped** under their own guard whatever the key says, because they need inverse telecine, which
this build does not do. So is a source whose cadence nobody could establish. The quality gate scores
the encode against the source put through the **same filter at the same parameters**.

<a id="downscaling-posture"></a>

**Resolution downscaling is available, and `max_height` is off by default.** Set it on a root (or one
band of its `rules`) and every taller source is scaled to it in the source's aspect ratio before
encoding, so **the replacement is no longer the same content as the source**: those pixels are gone and
the swap deletes the original. 4K to 1080p is the largest reclaim most libraries have, and it is a
trade. So where it cannot be walked back it takes a second yes: with `undo_window_hours` at its default
of `0` a swap is final, and a file this key would scale is **skipped** until the root also sets
`downscale_acknowledged: true` (or you open the window). The gate scales the **output back up**, and it
is **scored at the source's resolution** against the source as it is, so the figures carry what was
lost. Scoring against a source resampled *down* would take that detail out of both sides and hide it.
The row says which resolution it was measured at. Keys: [docs/profiles.md](profiles.md#resolution-rules).

<a id="crop-posture"></a>

**Black bars are cropped on request, and kept otherwise.** `crop` is **off by default**. Set
`crop: auto` on a root and each source's bars are found by
[sampling it at ten points](design/crop.md#detection) and cut away before encoding, so **the replacement
is no longer the same content as the source**: those rows are gone and the swap deletes the original.
It is cut only where the samples agree and the area removed is black on **every frame**. A Dolby Vision
source is cut only to the active area its own metadata names, with that metadata zeroed and gated in the
replacement. The whole frame is encoded, and the row says why, where the samples disagree (a mixed
aspect ratio), where the bars have anything in them, where the Dolby Vision metadata disagrees with the
picture, and wherever it cannot decide. The quality gate scores the encode against the source put
through the **same crop**, and [the crop gate](design/crop.md#crop-gate) holds the output to the declared
size and the removed area to black. A cropped Dolby Vision output also passes
[the L5 gate](design/crop.md#l5-gate). Where a root also sets `deinterlace` or `max_height`,
[the filters run in one fixed order](design/crop.md#order). Key: [docs/profiles.md](profiles.md#crop). The
reasoning: [docs/design/crop.md](design/crop.md#crop).

<a id="audio-posture"></a>

**Audio is re-encoded on request, and copied otherwise.** Every audio key is **off by default**.
Which tracks a root carries is a question of its own: `audio_languages`, `subtitle_languages`,
`keep_commentary` and `remux_only` ([stream selection](profiles.md#stream-selection)).

- `audio_reencode: on` with an `audio_codec` (`aac`, `ac3`, `eac3` or `opus`) re-encodes a root's
  **lossless** tracks (TrueHD, DTS-HD MA, PCM, FLAC) at a bitrate per layout. It **replaces** the source
  track unless `keep_original_audio: true` keeps both.
- `audio_downmix: stereo` adds a stereo track beside a surround one.
- `audio_loudness: ebu_r128` brings the re-encoded and added tracks to the EBU R 128 loudness in two
  passes.

A layout the codec cannot carry (7.1 into AC-3 or E-AC-3) is copied, and the row says why. Every changed
track passes gates of its own before the swap: decoded length, channel count and layout, sample rate, a
full decode of every audio stream, and loudness within tolerance. The whole file must still be strictly
smaller. The defaults: `audio_reencode: off`, `audio_downmix: off`, `audio_loudness: off`,
`keep_original_audio: false`, no `audio_codec`, and the four bitrates (`audio_mono_kbps`,
`audio_stereo_kbps`, `audio_51_kbps`, `audio_71_kbps`) at `0`, which is the codec's own default. Keys:
[docs/profiles.md](profiles.md#audio). The reasoning: [what is re-encoded](design/audio.md#reencode),
[loudness](design/audio.md#loudness) and [the audio gates](design/audio.md#audio-gates).

<a id="subtitle-files"></a>

**Text subtitles can also be copied out beside a replacement** (`subtitle_sidecars`, default `off`). With
`subtitle_sidecars: text`, each carried SubRip, ASS and WebVTT stream is written, unconverted, to
`<name>.<lang>[.forced].<ext>` once the swap has committed. It never overwrites a file, and it is
published only after it parses back complete. The embedded streams stay in the replacement. Picture-based
and `mov_text` subtitles are skipped with a reason
([sidecars](design/subtitles.md#sidecars), [the parse-back gate](design/subtitles.md#sidecar-gate)).

## HDR, HDR10+ and Dolby Vision

HDR10 and HLG need nothing from you: the job's plan declares the source's colour tags and HDR10
metadata, and an output that does not carry them [is rejected](design/encode-plan.md#fidelity). HDR10+
and Dolby Vision carry data for each frame, and need more:

<a id="dynamic-hdr-carried"></a>

**Dolby Vision profile 8.1 and HDR10+ are carried through libx265, and only through it.** On the `cpu`
encoder, by default:

- a [profile 8.1](design/dynamic-hdr.md#profile-8) source keeps its RPU, Dolby Vision's data for each
  frame (`-dolbyvision 1`, with [the VBV ceiling](design/dynamic-hdr.md#vbv) and mastering display x265
  requires);
- an [HDR10+](design/dynamic-hdr.md#hdr10-plus) source keeps its SMPTE2094-40 metadata: `hdr10plus_tool`
  extracts it, it is validated against the source's frame count, and x265 writes it back;
- a source carrying [both](design/dynamic-hdr.md#both) keeps both.

holdfast converts Dolby Vision profile 7 only on request: `dolby_vision_p7: convert` rewrites it to 8.1
with `dovi_tool` before the encode, discarding the enhancement layer, and the default
(`dolby_vision_p7: skip`) skips it ([profile 7](design/dynamic-hdr.md#profile-7)). Profile 5 stays skipped,
and so does any other profile. Every other encoder skips such a source, as does a remux-only root,
because only libx265 is shown to carry the metadata.

The quality gate compares pixels, and an RPU is not pixels. So the swap waits on
[gates of its own](design/dynamic-hdr.md#gates): the output's DOVI configuration record must name the
planned profile and compatibility id, and every frame must carry its RPU and its HDR10+ metadata. A
source whose metadata cannot be read, or whose [tool](design/dynamic-hdr.md#tools) is not installed, is
skipped by name, never encoded flat ([what its skips record](design/dynamic-hdr.md#rows)). One limit: an
HEVC source is skipped as already at the `cpu` encoder's target codec before any of this is asked, and
every Dolby Vision profile 7 and 8 source is HEVC ([how far it reaches](design/dynamic-hdr.md#reach)).

<a id="integrations"></a>

## The rest of your media server

**Radarr, Sonarr, Plex and Jellyfin are told, and a file being played is left alone.** Off by default.
With a service's address and credential set, a committed swap asks the one Radarr movie or Sonarr series
that owns the file's directory to rescan (`RescanMovie`, `RescanSeries`), asks Plex for a partial scan of
that directory, and tells Jellyfin that the directory changed. Each is asked once, off the encode
workers, and a failed request is a warning that changes nothing about the job. With Plex or Jellyfin
configured, a file either is playing is not started and not swapped until it stops.
[The hold only delays](design/media-clients.md#play-hold), and it fails open. Each service has its own
[path map](design/media-clients.md#path-maps) (`radarr_path_map`, `sonarr_path_map`, `plex_path_map`,
`jellyfin_path_map`), since each usually sees the library under different mounts.
**Read [the re-download warning](post-swap-hook.md#x265-warning) before you turn on Radarr or Sonarr**: a
common custom format scores x265 files down, and the arr may then fetch the film again. Set it up:
[docs/post-swap-hook.md](post-swap-hook.md). The reasoning:
[docs/design/media-clients.md](design/media-clients.md#media-clients).

**Sonarr and Radarr tell holdfast.** Off by default. With `webhook_token` set, a `Connect > Webhook`
connection pointed at `/api/webhook/sonarr` or `/api/webhook/radarr` queues every imported, upgraded or
renamed file, through the same targeted scan `POST /api/scan` feeds. No script is needed. The credential
is one of its own that can only queue a file. It is sent as the connection's Password or an
`Authorization` header, never in the URL ([how to set it
up](docker.md#telling-holdfast-about-one-file-sonarr--radarr),
[the reasoning](design/media-clients.md#webhook-intake)).

**It can wait while somebody is watching.** With `tautulli_url` and `tautulli_api_key` set, no new file
starts while Tautulli reports an active stream. With `run_window` or `max_load`, none starts outside the
hours you name or while the host is busy ([how much runs, and when](configuration.md#how-much-and-when)).

**Metrics and notifications.** Prometheus metrics are on at `/metrics` (`metrics_enable: true`).
Notifications are off until `notify_url` carries a reference
([docs/api-reference.md](api-reference.md)).

<a id="library-checks"></a>

## Looking after the library

**A library health sweep that only reports.** Off by default (`health_sweep_interval_hours: 0`). With the
interval set, `serve` decodes the video of [every source a scan would
offer](design/health-sweep.md#which-files) to its end on
[that schedule](design/health-sweep.md#schedule), inside the run window and below the encodes, one decode at
a time (`health_sweep_workers`, default `1`). Audio and subtitles are read and not decoded. It [resumes after a
restart](design/health-sweep.md#resume), and reports each file as
[`ok`, `corrupt` or `unreadable`](design/health-sweep.md#classify) over the read API (`GET /api/health`),
the `holdfast_health_sweep_*` metrics and a notification
([what is reported where](design/health-sweep.md#reporting)). It **never moves, renames, deletes or
repairs a file**: what to do about one is up to you
([docs/design/health-sweep.md](design/health-sweep.md#health-sweep)). `holdfast analyze --health` decodes
the video of the whole library once, from the command line, and prints what does not decode.

**A swapped file that people cannot get through is reported.** Off by default. With
`playback_source: tautulli`, `serve` reads Tautulli's session history, ties each session to the swapped
file it played, and reports a file whose sessions keep ending at one point well before the end as a
[suspected stall](design/playback-evidence.md#verdicts): in the log, in `GET /api/playback` and in the
`holdfast_playback_*` metrics, with the `holdfast restore` command while the original is still held. It
never restores or re-encodes anything itself
([docs/design/playback-evidence.md](design/playback-evidence.md#playback-evidence)). An original can also be
[held until its replacement has been played](undo.md#retain-until-played).

<a id="worker-nodes"></a>

## Worker nodes: encoding on other machines

**Encodes can run on other machines, and the swap still cannot.** Worker nodes are **off until
`node_token` is set**; with it unset nothing about an existing deployment changes. A worker
(`holdfast worker`) only encodes. The server that owns the library names the working file a node's
output lands in, runs every gate again against **its own copy of the source**, and makes the atomic
same-filesystem `rename(2)` itself. No verdict of a worker licenses a swap
([docs/design/nodes.md](design/nodes.md#leases)).

Each node reaches the media one of two ways, chosen per node: through its own read-only mount of the
library with a path map (`worker_mode: mapped`, the default), or by the server streaming the source to it
over HTTP (`worker_mode: http`, no mount at all). Either way the output comes back over HTTP with its
length and a sha-256 digest, on a lease the server can refuse, and the node reports the sha-256 of the
source bytes it read, which the server compares with its own before any gate. The transport is TLS or
loopback: a worker refuses a plain `http://` server on any other host unless `worker_insecure_http: true`
says so, and logs that at every start ([the transport](design/nodes.md#transport)). A complete deployment,
both modes, is in **[docs/docker.md](docker.md#worker-nodes)**.

The limits a node deployment runs under, at their defaults (each read only once `node_token` is set):

| key | default | what it limits |
|---|---|---|
| `node_lease_ttl_sec` | `60` | seconds a lease lives without a heartbeat |
| `node_max_leases` | `4` | live leases across every node |
| `node_max_leases_per_node` | `1` | live leases on one node |
| `node_max_transfers` | `2` | source streams and uploads in flight at once |
| `node_gate_slots` | `1` | node outputs the server gates at a time ([the gate slots](design/nodes.md#gate-slots)) |
| `worker_slots` | `1` | encodes one worker runs at once |

The server's built-in TLS is off until `server_tls_cert` and `server_tls_key` are both written.

Not every job can go to a node. Only a plan whose command line is self-contained on another host is
leased: a software encoder, software decode, no loudness-normalised track, no dynamic HDR. Every other
job, hardware encodes included, is encoded by the server ([which jobs](design/nodes.md#leasable)). Every
node output costs the server a source hash, a full decode and a VMAF run, so nodes move the encode off the
server and not the proof. To use more of ONE machine, raising `workers` (default `1`) is still the lever
([docs/docker.md](docker.md#workers-cpus-and-max-load)).

The rest of the reasoning: [the one seam a node job differs at](design/nodes.md#seam),
[http mode](design/nodes.md#http-mode), [what the worker does](design/nodes.md#worker),
[the command lines it refuses](design/nodes.md#refused-plan),
[how a lease that ended without an output is read](design/nodes.md#endings) and
[what a server restart does with live leases](design/nodes.md#restart).

## What it will not do

**It does not convert what it cannot carry.** A source with a pixel format it does not know
(`exotic-pixel-format`) or with more than one moving picture (`multi-video-stream`) is **skipped, not
converted**. A transport stream (`.ts`, `.m2ts`) that lists its video under a programme, as recordings
do, is skipped under that second name too, and so is an MP4 or MOV that holds data beside a timecode track,
such as a camera's telemetry. Every reason a file is skipped for is in [the guard table](api-reference.md#skip-guards).

<a id="non-goal-library-manager"></a>

**Library management is a permanent non-goal.** No renaming to a scheme, no moving between folders, no
metadata fetch, no duplicate detection, no deletion of anything but a source whose verified replacement
passed.

Every gate here is one judgement made by comparing two video files, and not one of those operations can
be judged that way. Whether a file belongs in another folder, under another name, or is a duplicate worth
losing is a question about a library's conventions that no decoder can answer. Shipping them would mean
shipping changes with nothing to gate them, in a program that offers a gate for everything else. Plex,
Jellyfin and the *arr tools are where that work belongs.
