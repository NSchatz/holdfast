# API and record reference

Every endpoint the daemon answers, what every field on a job row means, what the
whole-ledger figures are computed over, how the ledger is bounded, how to take the
record elsewhere, and the observability and scheduling surfaces. This is the
per-field reference the other documents point at rather than restate.

### The HTTP surface

| Method & path | Auth | Purpose |
|---|---|---|
| `GET /` | - | a plain-text page naming the endpoints and carrying the AGPL section 13 source offer. Never gated: it holds no library datum. A request whose `Accept` header names `text/html` is answered, on a build that embeds the web UI, with the web UI's page instead, carrying the same offer ([design](design/web-ui.md#root)). The web UI shows the summary, queue, history, health and node reads and drives pause, resume, the two scans and the exclusions through the endpoints in this table, with the token it is given sent as `Authorization: Bearer`; it calls nothing else, so this API remains the full interface ([views](design/web-ui.md#views), [controls](design/web-ui.md#controls)) |
| `GET /assets/*` | - | the static files the web UI's page names (its script and stylesheet), by exact name, compressed where the client accepts gzip; `404` for anything else and on a build that embeds no UI. Never gated: they hold no library datum |
| `GET /api/summary` | read | counts per status + bytes reclaimed (**lifetime** and this-run) + paused/scanning + the **whole-ledger aggregates** + `bytes_held_by_undo_window` (the figure the SSE snapshot and the `/metrics` gauge report) + the **per-root sizing figures** under `roots` and `roots_unattributed` (see *Sizing a run* below) + `undo_retention`, what is held past the undo window (null unless `undo_retain_until_played` is set). With `dry_run: false` the per-status counts report `would-transcode` rows inside `pending` |
| `GET /api/queue` | read | pending + active jobs, capped, with `queue_total` - see *The total behind a cap* |
| `GET /api/history?limit=N&status=S&cursor=C` | read | terminal jobs (done/skipped/failed, plus `would-transcode`, `indeterminate` and `applied-despite-error`) with their recorded outcome, newest first, one capped page at a time, optionally filtered by status, with `history_total` and `next_cursor` - see *`GET /api/history` - filtering and paging* |
| `GET /api/events` | read | SSE: a fresh snapshot on every state change |
| `GET /api/health` | read | the library health sweep: its state, the sweep under way and the last one that finished, each with its counts and the files it found corrupt or unreadable - see *`GET /api/health`* below. Report only: no route acts on a finding |
| `GET /api/playback` | read | playback evidence: whether it is collected, where the poll of Tautulli's history has got to, every current swap counted by verdict, and every **suspected stall** with the sessions it rests on and the `holdfast restore` command while the original is retained - see *`GET /api/playback`* below. Report only: no route restores, re-encodes or releases anything on the strength of it |
| `GET /api/nodes` | read | the worker nodes this server knows of and the leases it has granted them, newest first, capped, with `leases_total` - see *`GET /api/nodes`* below. A read only: it serves no lease id and acts on no lease. The node token does not open it |
| `GET /api/schema` | - | a machine-readable document of this surface, GENERATED from the router and the response types this build actually serves. Never gated: it carries endpoint paths, methods, status codes, media types, field names and field types, and no value of any kind - see below |
| `GET /metrics` | - | Prometheus metrics (when `metrics_enable`, default on). Never gated: it names no file |
| `POST /api/rescan` | control | start a library scan (409 if paused / scanning / outside the run window / shutting down) |
| `POST /api/scan` | control | look at exactly the paths in the body now, rather than the whole library - see *`POST /api/scan`* below |
| `POST /api/pause` | control | stop feeding **new** files (in-flight encodes finish safely) |
| `POST /api/resume` | control | clear the pause flag |
| `GET /api/search?path=TERM` | control | terminal rows whose path contains TERM, over the **whole ledger** rather than the capped view, with the match count. In the control group because it serves per-file rows the capped reads never have |
| `GET /api/exclusions` | control | the paths this daemon is **withholding** from the pipeline - runtime state it holds, never a configuration key |
| `POST /api/exclusions` | control | withhold one path. It only ever takes a file OUT; nothing here writes `config.yaml` |
| `DELETE /api/exclusions` | control | stop withholding one path, after which it is eligible again on the next scan |
| `POST /api/webhook/sonarr`, `POST /api/webhook/radarr` (each also `PUT`) | webhook | the native intake for a Sonarr or Radarr `Connect > Webhook` connection: an import, an upgrade or a rename queues the file through the same targeted scan `POST /api/scan` feeds - see *The webhook intake* below |
| `POST /api/node/v1/leases`, `POST /api/node/v1/leases/{id}/heartbeat`, `PUT /api/node/v1/leases/{id}/output`, `POST /api/node/v1/leases/{id}/complete`, `POST /api/node/v1/leases/{id}/fail` | node | the worker-node lease protocol: a node leases one job's encode, heartbeats, uploads the output and reports completion or failure - see *The node lease endpoints* below |

**read** = required only while `server_read_token` is set, which it is not by default;
**control** = always required, and the endpoint answers 403 until `server_auth_token` is
configured. The control token is accepted on a read; a read token is never accepted for a
mutation. **webhook** = always required, and the endpoint answers 403 until `webhook_token`
is configured. The webhook token opens the two intake endpoints and nothing else, and
neither the control token nor the read token is accepted on them. **node** = always required,
and the endpoint answers 403 until `node_token` is configured. The node token opens the five
lease endpoints and nothing else, and no other token is accepted on them.

### Compression and conditional requests

A `200` from `GET /api/summary`, `/api/queue`, `/api/history`, `/api/health`, `/api/playback`,
`/api/nodes`, `/api/exclusions`, `/api/schema` and the text files under `/assets/` is sent with
`Content-Encoding: gzip` where the request's `Accept-Encoding` accepts gzip and the body is 1400
bytes or more; a client that does not ask gets the same document uncompressed. Each carries
`Vary: Accept-Encoding`, except an asset that is only ever sent one way. No refusal, no `GET
/api/search` answer, no event stream and no node lease endpoint is compressed. A `Range` header is
ignored everywhere but on the leased source. The reasons are in the
[design](design/web-ui.md#transfer).

`GET /api/schema` also carries a strong `ETag`, one per encoding, and `Cache-Control: no-cache`; a
request whose `If-None-Match` names the copy this build serves in that encoding is answered
`304` with no body. No gated read has an `ETag` or answers `304`.

### `GET /api/schema` - the surface describing itself

The document is built once per process, on the first request for it, from the router `internal/server` constructs and by
reflection over the Go types its handlers encode. There is no hand-maintained copy of it:
a route that is registered is listed, a route that is not registered cannot be listed, and
a response field renamed or retyped moves the document in the same build. That is the whole
of why it is worth reading - a description that could disagree with the service would be
worth less than no description at all.

It names its own format (`schema`) and that format's version (`schema_version`) at the top
level, the version this binary reports (`holdfast_version`), and then every endpoint with
its method, its path, and every status code it answers with - each carrying the media type
and the body shape that goes out under it. A body shape is a closed set of named fields,
each with a type, whether it may be `null` and whether it is always present.

`docs/api-schema.json` is the same document for the LAST RELEASED version. `make
api-schema-diff` compares this build against it on every `make check` and refuses a breaking
change - an endpoint or method removed, a declared field removed, a field's declaration
narrowed, a status code removed, or the response recorded for a status code changed - unless
`.api-schema-breaks.yaml` names that exact difference and the version that will carry it.
Additions pass: the baseline describes a release, and additive drift between releases is the
normal state.

`POST /api/scan` and the webhook intake each have a section of their own below. The control-guarded endpoints are disabled
entirely until a control token is configured, and the read surface is open until
`server_read_token` is set: the posture that follows from that is in
[docs/docker.md](docker.md#reverse-proxy-posture).

### The skip guards, and what each token means

A skipped row's `reason` is a stable token, not prose: it is what `/api/history`, the export, the
`holdfast_skips_total{guard}` metric and `holdfast requeue --guard <token>` all key off. Every one this
build can record is here, and a token with no row fails the documentation check.

<a id="skip-guards"></a>

| guard | what it means |
|---|---|
| `already-at-target-codec` | the source is already in the codec this configuration targets |
| `better-codec-family` | the source is already in a codec family ranked above the one this configuration targets (H.264 < HEVC < AV1): an H.264 target leaves HEVC and AV1 sources alone, an HEVC target leaves AV1 sources alone. A codec holdfast does not write has no rank and is never skipped by this guard |
| `low-bitrate` | the source is below `min_bitrate_kbps`: there is nothing worth reclaiming |
| `hardlinked` | the source has more than one link and `skip_hardlinked` is on - replacing it by rename would break the link and reclaim nothing |
| `symlinked-source` | the source is a symbolic link; the swap would replace the LINK and orphan its target |
| `interlaced` | the source is interlaced and no `deinterlace` is configured for its root ([on request](features.md#interlacing-posture)) |
| `telecine-cadence` | a deinterlace was configured and the source is telecined, or its cadence could not be established either way. Both need inverse telecine rather than a deinterlace, which this build does not do |
| `unknown-field-order` | ffprobe could not establish whether the source is progressive or interlaced, so encoding it either way would be a guess |
| `dolby-vision` | a Dolby Vision source this build does not carry: the job's encoder is not `cpu` (only libx265 carries the RPU), the root is remux-only, or it is profile 5, a profile 8 whose base layer is not HDR10-compatible, another profile, or a configuration record that could not be read ([docs/design/dynamic-hdr.md](design/dynamic-hdr.md)) |
| `hdr10-plus` | an HDR10+ source under an encoder other than `cpu`, or a remux-only root |
| `dolby-vision-profile-7` | a Dolby Vision profile 7 source under `dolby_vision_p7: skip`, the default; set it to `convert` and the file is offered back |
| `dolby-vision-no-mastering-display` | a Dolby Vision source with no complete mastering display, which x265 needs to code profile 8.1 |
| `dolby-vision-frame-rate` | a Dolby Vision source whose size and frame rate give no HEVC level for the VBV ceiling, or a profile 7 source to convert whose frame rate is not one constant rate starting at 0 |
| `dynamic-hdr-tool-missing` | the `dovi_tool` or `hdr10plus_tool` the source needs is not installed; re-decided on every pass, so the file is offered again once the tool is there |
| `hdr10-plus-unreadable` | the source's HDR10+ metadata could not be extracted, does not parse, or does not carry one entry per frame |
| `dolby-vision-conversion-failed` | the opted-in profile 7 to 8.1 conversion did not complete |
| `incomplete-hdr-metadata` | HDR10 static metadata is present but this build cannot fully parse it, so re-encoding would silently drop part of it |
| `exotic-pixel-format` | the source's pixel format is one this build will not map, rather than silently subsample it; or the output pixel format (derived or a forced `pixel_format`) is one the job's encoder lists no format for with the same chroma subsampling and bit depth (4:2:2 into `svtav1`, 12-bit into `vaapi`), rather than let ffmpeg silently subsample or cut depth |
| `multi-video-stream` | the source carries a moving-picture stream beyond the first, or what ffprobe answered about its streams could not be read: every decision here reads `v:0`. An ffprobe that gave no answer is a failure instead, which is tried again |
| `unreadable-stream-list` | what ffprobe answered about the source's streams could not be read, so the intended stream map cannot be derived. An ffprobe that gave no answer is a failure instead, which is tried again |
| `source-damaged` | while ffprobe read the source, its demuxer reported the container as damaged (for Matroska, `0x00 at pos ... invalid as first byte of an EBML number`). Nothing is encoded and the file needs replacing: it is logged at `error` with the demuxer's own message, and a replacement at the same path is decided afresh by the next scan |
| `undetermined-source-height` | this root needs the source's height - it bands its thresholds by it, or it sets a `max_height` output ceiling - and the probe could not establish one |
| `downscale-unacknowledged` | this file would be scaled down by `max_height`, the undo window is disabled so the swap would be final, and the root did not set `downscale_acknowledged`. Set that key, or set `undo_window_hours` |
| `target-already-exists` | the output container differs from the source's and a distinct file is already at the target name |
| `undo-retention-failed` | the original could not be retained for the undo window, so the swap that would have destroyed it did not run |
| `no-room` | the filesystem the job's working file would be written to (the source's own, or the scratch filesystem when `scratch_dir` is set) has less free space than the source's size plus `job_min_free_gb`, even with nothing the other jobs in flight reserved counted against it. Nothing is encoded and the source is untouched; its `warn` log line names the directory, the free space, the source size and the margin. Re-decided on every pass and never counted toward `max_failures`, so the file is offered again on the first scan after space is freed. Also recorded where a disk filled while the job ran, and where a finished encode did not fit beside its source ([docs/scratch.md](scratch.md#startup-refuses-rather-than-failing-mid-encode)) |
| `no-permission` | the system does not let holdfast put a new file in this one's place, or read it: its folder or the `scratch_dir` cannot be written to, the mount is read-only, or the folder is sticky and the file is somebody else's. The usual cause is a container that runs under another uid:gid than the library's owner ([docs/docker.md](docker.md#volumes-and-permissions)). Found out before the encode, and the source is untouched; the log line names what was refused, who owns the folder and whom holdfast runs as. Re-decided on every pass and never counted toward `max_failures`, so the file is taken on the first scan after the permission is corrected |
| `name-too-long` | the file system does not take the name of the working file beside this source, `<name>.__transcoding__.<ext>`, which is 16 bytes longer than the file's own: with the usual limit of 255 bytes, a name of more than 239. Nothing is encoded and the source is untouched. Re-decided on every pass and never counted toward `max_failures`; a renamed file is taken on the next scan |
| `storage-not-accepted` | while this file encoded, its directory stopped being the storage it was when the job started ([docs/filesystem.md](filesystem.md#after-the-start)). That is asked before an encode error or a gate's rejection is recorded, and again before the swap. The encode is not used, no undo link is taken and the source is untouched; its `warn` log line names the path, what was found and the `allow_non_local` entry that would allow it. Re-decided on every pass and never counted toward `max_failures`. A file refused before its job starts records no row |
| `earlier-original-held` | a live undo record still names this file's path, or the path its swap would publish to, so a swap would leave the original that record holds with nothing able to restore it ([docs/undo.md](undo.md#an-earlier-original-is-still-held)). Nothing is swapped and the record is kept; the log line names the record, its original and when its window closes. Recorded too where the ledger could not say just before the swap. Re-decided on every pass and never counted toward `max_failures`, so the file is taken on the first scan after that original is restored or released |
| `undo-leftover-not-removed` | the undo window is off, and a link an interrupted run took of this original could not be removed from `.holdfast-undo`, so a swap would leave the original there with nothing to restore or release it ([docs/undo.md](undo.md#turning-it-back-off)). Nothing is encoded; the `warn` log line names the link and the error. Re-decided on every pass and never counted toward `max_failures`, so the file is taken on the first scan after the link can be removed or is gone |
| `operator-excluded` | an operator withheld this path from the pipeline |
| `hardware-unavailable` | the job's hardware encoder (the one configured, or every one `encoder: auto` may choose) did not pass this host's start-time probe at the depth the job needs, and the library root's `hw_fallback` is `skip`; re-decided on every pass, so the file is offered again once the hardware or the fallback allows it |
| `restored-original` | an operator put this original back through the undo window; it is never re-encoded by a later scan |

### The recorded outcome - the proof a swap was safe

A terminal job carries the evidence the engine used to decide, so you can audit a swap after the fact
instead of trusting it. Every terminal row in `/api/history` (and in the SSE snapshot) reports:

| Field | On | What it is |
|---|---|---|
| `reason` | failed | the error that rejected it (the encode error, or **which gate** refused the output). Where ffprobe gave no answer about the source: how it ended, and the first line it wrote. A file with no video stream it could read starts with `unreadable-or-no-video-stream` |
| `reason` | skipped | **which guard** fired - `already-at-target-codec`, `better-codec-family`, `low-bitrate`, `hardlinked`, `symlinked-source`, `interlaced`, `dolby-vision`, `hdr10-plus`, `incomplete-hdr-metadata`, `exotic-pixel-format`, `multi-video-stream`, `unreadable-stream-list`, `source-damaged`, `undetermined-source-height`, `downscale-unacknowledged`, `unknown-field-order`, `telecine-cadence`, `target-already-exists`, `undo-retention-failed`, `no-room`, `no-permission`, `name-too-long`, `storage-not-accepted`, `earlier-original-held`, `undo-leftover-not-removed`, `restored-original`, `operator-excluded`, `hardware-unavailable`, `dolby-vision-profile-7`, `dolby-vision-no-mastering-display`, `dolby-vision-frame-rate`, `dynamic-hdr-tool-missing`, `hdr10-plus-unreadable`, `dolby-vision-conversion-failed` |
| `encoder` | any job that reached the encoder | the encoder that ran (`cpu`, `svtav1`, `nvenc`, …) - a skip, or a file with no readable video stream, never gets that far and records none |
| `profile` | every terminal row | the `encode_profiles` entry that supplied this job's settings, `""` for the top-level ones. `encoder` alone stops answering "what ran" once two encoders can run in one scan, and a **skip** carries it too - the profile is what decided the file was already at its target codec. `""` is a **real value**, not a missing measurement, so the key is always present |
| `vmaf_mean`, `vmaf_min` | done, and a VMAF-rejected failure | the pooled harmonic mean **and the worst frame** |
| `vmaf_model` | as above | the libvmaf model that produced them |
| `vmaf_pix_fmt` | as above | the single pixel format **both streams were converted to** before scoring - chosen and named by holdfast, so a score says which pixels were compared |
| `vmaf_stream` | as above | **which video stream** of each file was compared, in the specifier every ffprobe read here uses: `v:0`, the first video stream. A source can carry more than one, so this is what lines a score up against the file it was measured on. Absent on a row whose gate never ran - never a fabricated `v:0` |
| `vmaf_chroma`, `vmaf_chroma_metric` | as above | the worst frame's chroma measurement and what it is (`psnr_cb/psnr_cr min (dB)`) - the only figure on the row that says whether the **colour** survived |
| `deinterlaced` | any job that reached the encoder | whether the replacement was produced by **deinterlacing** the source. `true` or `false` is a measurement this build took; `null` is NOT RECORDED - a row written before the column existed, or a job that never reached an encode. The two are different facts about a source that has since been deleted, so `null` is never reported as not-deinterlaced |
| `deinterlace_filter` | a job that deinterlaced | the filter and its parameters, whole (`yadif=mode=send_frame:parity=auto:deint=all`) - the same filter the perceptual gate produced its reference with, so the score beside it is a measurement of THIS encode. `null` on a job that deinterlaced nothing, which `deinterlaced: false` already states |
| `source_codec` | would-transcode | the video codec the SOURCE was in when a dry run decided it - `null` when it was never read |
| `source_codec` | skipped | the video codec the SOURCE is in, as the probe snapshot the skip was decided off named it - under a real run and a dry run alike. `null` when no snapshot named one: a guard that fired in front of the probe (`restored-original` always; `hardlinked`, `operator-excluded` and `symlinked-source` under a root whose configuration needs no source height, where nothing had probed the file yet), a file with no readable video stream, or a row written before skips recorded it. No probe is ever spent to fill it, and a row already written is never backfilled |
| `source_codec` | encoding, verifying | the codec the guards judged when they admitted this attempt to the encoder (see [An in-flight job](#an-in-flight-job---how-far-it-has-got)). A `done` and a `failed` row record none |
| `source_bytes`, `output_bytes` | done | the sizes either side of the swap |
| `output_bytes` | skipped `no-room` | the size of a finished encode that did not fit beside its source, where that is why it was skipped. `null` where nothing was encoded |
| `source_bytes` | would-transcode | the size of the file that was decided. `output_bytes` is `null`: nothing encoded it, so there is no output to have a size |
| `source_bytes` | encoding, verifying | the size of the source this attempt was decided on, from the same read its row is keyed by. `output_bytes` is `null` until the job is done |
| `encode_ms` | done, and a failure after the encode ran | wall-clock encode time |
| `source_width`, `source_height` | any row a probe reached | the SOURCE's pixel dimensions. A library root can band its thresholds by source height (see [docs/profiles.md](profiles.md#resolution-rules)), so this is what says which band the file was judged in. `null` when nothing measured it: a guard that fired in front of the probe, or a row written before these columns existed. A `hardlinked`, `operator-excluded` or `symlinked-source` skip carries them where its root's configuration had already probed the file (a `max_height` ceiling, or rules that band on source height) and `null` elsewhere. An **encoding** or **verifying** row carries them too, from the decision that admitted it |
| `output_width`, `output_height` | any job whose encoder produced a file | the OUTPUT's pixel dimensions, measured on the file the encoder wrote and recorded whether the gates then accepted it or rejected it. A job under no `max_height` ceiling changes nothing about the picture's size, so they are the source's own dimensions on such a job - which is what makes a row where they are not a fact worth having. `null` when no output was produced |
| `downscaled` | any job that reached the encoder | whether the replacement was produced by **scaling the picture down** to a configured `max_height`. `true` or `false` is a measurement this build took; `null` is NOT RECORDED - a row written before the column existed, or a job that never reached an encode. The two are different facts about a source that has since been deleted, so a `null` is never reported as a job that scaled nothing |
| `downscale_scaler` | a job that scaled | the resampler that did it (`lanczos`). Two resamplers produce two different pictures from one source, so "scaled" with none named is not a provenance claim. The dimensions it produced are `output_width`/`output_height`. `null` on a job that scaled nothing, which `downscaled: false` already states |
| `vmaf_scored_width`, `vmaf_scored_height` | a job that scaled and was then scored | the resolution the **perceptual comparison was made at**, which for such a job is the SOURCE's: the output is scaled back UP to meet the source and scored there, against the source exactly as it is, so the figures carry what the scaling cost. Scoring against a source resampled DOWN to meet the output would hide it, and nothing else on this row distinguishes those two numbers. `null` on every job that scaled nothing, whose comparison was made at the size `output_width`/`output_height` already state |
| `guard_attributes`, `guard_time_resolution` | any job that reached the swap | which source attributes the source-mutation guard compared (`size,mtime`) and the resolution of the timestamp it compared (`1s`) - the granularity that check actually achieved |
| `guard_residual_window` | as above | which of the two documented residual windows applies to the storage the guard ran against: `residual-window-local` or `residual-window-network`. A **class label**, never a duration - see [docs/filesystem.md](filesystem.md#residual-window-local) |
| `swap_cause` | a swap failure with a distinct cause | today only `cross-filesystem` - the temp and the target were not on the same mounted filesystem. Absent for every other failure |
| `library_root` | any row this build decided, and an encoding or verifying row | the **cleaned path of the library root** whose profile decided the file. `null` when it was not recorded: a row written before per-library profiles existed, one no profile decided (a `restored-original` skip is an operator's act, not a gate's), or a `probing` row, whose attempt has not decided yet |
| `profile_digest` | as above | a stable identifier for that root's **resolved** overridable knobs. `null` on the same rows `library_root` is null on |
| `priority` | every row, on `/api/queue`, `/api/history`, the SSE snapshot and `/api/search` | the file's **queue priority as the configuration states it now**: its deciding rule's, else its encode profile's, else its library root's, else `0` ([design](design/queue-order.md#priority)). It is not read from the row - a priority is recorded on no row - but worked out when the row is served, from the path and the `source_height` the row carries; serving it reads no file. `null` when it is not known: the path lies under no configured library root, or the root's rules band on the source height and name a priority while the row records no `source_height` (a queued file nothing has probed yet). `0` is a real priority and is never used for "not known". **Display only**: no request sets it, it orders nothing in this response, and `holdfast export` always writes it as `null`, because the export reads a ledger and no configuration |
| `dropped_streams` | any job that reached the encoder | the source streams this job **selected away**, each as `{index, type, language}` - the index it sat at in the container, its ffprobe `codec_type`, and the language tag as the SOURCE spelled it (`null` when it carried none). `[]` means the job applied a selection and dropped **nothing**; `null` means **not recorded** - a row written before this existed, or one that never reached a selection. The two are different facts and the dropped bytes are not recoverable from the replacement, so this row is the only record there is. See [docs/profiles.md](profiles.md#stream-selection) |
| `audio_tracks` | any job whose configuration transforms audio and that reached the encoder | what the job did to each audio track (see [docs/design/audio.md](design/audio.md)), each as `{source_index, output_index, action, reason, codec, layout, sample_rate, bitrate_kbps, loudness, measured_lufs, achieved_lufs}`. `action` is `copied`, `reencoded`, `kept`, `added`, `downmix` or `downmix-skipped` (no track added; `output_index` is then `null`); `reason` says why a track was copied or a downmix not added; `codec` to `bitrate_kbps` are `null` on a copied track; `loudness` is `linear` or `dynamic` as the encoder reported, `not-recorded` where no report came back, and `null` where the track was not normalised. `null` for the whole field means **not recorded**: every job whose configuration sets no audio key, and every row written before this existed |
| `subtitle_sidecars` | a `done` job under `subtitle_sidecars: text` | per carried subtitle stream, `{index, codec, language, forced, path, skipped, detail, events, fonts_lost}`: `path` is the sidecar this job published, or `null` with `skipped` naming why none was (a token such as `bitmap-subtitle`, `mov-text-not-converted`, `sidecar-exists-never-overwritten` or `sidecar-event-count-mismatch`, with `detail` carrying the error of a failure); `events` is the event count the parse-back gate compared; `fonts_lost` marks an ASS sidecar of a source with font attachments. `[]` means the source carried no subtitle stream; `null` means **not recorded** - the key was off, or the row predates the field. See [docs/design/subtitles.md](design/subtitles.md#sidecars) |
| `crop` | any job under `crop: auto` that reached the encoder | what the job did about its source's black bars, as `{applied, rect, frame, reason, detail, l5_zeroed}`: where `applied` is `true`, `rect` is the rectangle of the source kept (`W:H:X:Y`, cropdetect's spelling) and `frame` the source's `WxH`, and `l5_zeroed` is `true` where the source was Dolby Vision cropped to its RPU's own active area with L5 zeroed and gated; where it is `false`, `reason` is a token - `no-bars`, `too-few-samples`, `samples-disagree`, `unknown-frame`, `unknown-pixel-format`, `unaligned`, `dolby-vision`, `bars-not-black`, `detect-failed`, `remux-only`, or a Dolby Vision refusal (`dolby-vision-l5-unreadable`, `dolby-vision-variable-frame-rate`, `dolby-vision-l5-zero-or-absent`, `dolby-vision-l5-varies`, `dolby-vision-l5-odd-offset`, `dolby-vision-l5-disagrees`, `dolby-vision-l5-zeroing-failed`, `dolby-vision-l5-gate-failed`; [docs/design/crop.md](design/crop.md#dolby-vision)) - and `detail` says why in words. `null` means **not recorded**: the root does not crop, or the row predates the field. See [docs/design/crop.md](design/crop.md#crop) |
| `selection_not_applied` | a job whose selection was not applied in part | today only `audio-selection-would-leave-no-audio`: applying the audio selection would have produced a file with **no audio at all**, so every audio stream was carried forward instead. Absent when the selection applied |
| `vmaf_skipped` | a job whose perceptual gate did not run | today only `remux-only-video-identical`: the job was a `remux_only` remux and every video stream it carries was established **identical** to the source's before the gate was declined. Such a row carries **no VMAF figure of any kind** - not a zero, and not a model, format or stream either |

**A `null` means "not recorded", and you must read it that way.** It is never a zero. A numeric field is
`null` - not `0` - whenever the fact was not measured (VMAF disabled, or a row written before these
columns existed), because a VMAF of `0.0` is a *destroyed frame*, not a missing measurement, and rendering
one as the other would be inventing evidence about a swap nobody checked.

**A VMAF score is not interpretable without its model, the format it was measured in or the stream it was
measured on**, which is why they all travel together. Read `vmaf_mean`/`vmaf_min` with the limits in mind: VMAF is a regression onto
a *subjective* opinion scale under one viewing condition, `vmaf_v0.6.1` is **luma-only** (structurally
blind to chroma damage - that is what `vmaf_chroma` is for), and the scores are **not comparable across
different sources**. The number bounds measured perceptual quality against *your* source; it is not a
proof of fidelity.

**The comparison format is a fact, not a guess.** `pixel_format: auto` floors output bit depth at 10, so
an 8-bit source and its replacement routinely disagree - and upconverting the source is not the same
measurement as downconverting the output. holdfast converts both streams to one named format before
scoring (the richer chroma subsampling of the two, at the deeper of the two bit depths, so nothing is
averaged or quantised away on the way in) and records it in `vmaf_pix_fmt`. The same source and output
scored twice are compared in the same format both times.

**The scored stream is a fact too, and it is pinned rather than inferred.** Every ffprobe property read
selects `v:0` and the decode-integrity check decodes `0:v:0`, so the quality gate names the same stream
explicitly in its filtergraph and records it in `vmaf_stream`. On a file carrying more than one video
stream that is what stops the gate measuring a stream the other checks never inspected, and what lets a
reader of the row say which one it was. It is not configurable, for the same reason the probes' stream is
not.

**Which library profile decided the file is part of the record, because it is no longer derivable from
the configuration.** Each `library_roots` entry may carry its own encoder, crf, bitrate floor and VMAF
floors, so the file was judged by *one* of several profiles and the configuration cannot say which. The
row therefore carries both `library_root` and `profile_digest`, and the digest is what makes the pair
survive an edit: the path alone would go on naming `/mnt/tv` after `/mnt/tv` had been changed to mean
something else. Two rows decided under identical resolved values carry the same digest; a row decided
under any different value carries a different one. Run `holdfast validate` to see which of your roots
currently digests to what, beside the resolved value of every knob and the layer that supplied it.

An outcome is recorded per *attempt*, not per file: **claiming a job for a retry clears it**, so a file
that is being re-encoded never advertises the rejected attempt's score while it is in flight.

### `POST /api/scan` - look at THESE files now

A targeted scan. Give it a list of paths and it examines exactly those files, instead of
re-examining the library. It is how an *arr import, a Jellyfin plugin or a shell script
tells holdfast that one file landed, and it is what lets a steady-state deployment run with
`scan_interval_sec: 0`. The worked Sonarr/Radarr wiring, including what to do when the
container paths differ, is in [docs/docker.md](docker.md#telling-holdfast-about-one-file-sonarr--radarr).

It is **token-gated**, like `rescan`, `pause` and `resume`: `Authorization: Bearer <the
value server_auth_token points at>`. With no control token configured it answers **403**
and the endpoint is off. A `server_read_token` buys nothing here: the read token authorises
reads and never a mutation, and presenting it on this endpoint is a **401**.

It adds **no gate and skips none**. An accepted path is handed to the same pipeline entry
point a whole-library scan's worker uses, so every guard, the claim, the decision-input
re-opening rule and the swap discipline apply to it unchanged, and it records the verdict a
scan would have recorded. It is **not** `requeue`: it clears nothing a terminal row
recorded and resets no failure count, so a row parked at `max_failures` stays parked and a
`done` or `skipped` row whose recorded inputs still match still holds its file out. Like
`restore` and `requeue`, re-opening a row remains a **local command** and is not on this
surface.

**Request.** A JSON object carrying `paths`, an array of absolute path strings:

```json
{ "paths": ["/library/tv/Show/Season 01/Show - S01E01.mkv", "/library/film/Film.mkv"] }
```

**Limits, enforced and refused against:**

| Limit | Value | On breach |
|---|---|---|
| paths per request | **256** | **413**, the whole request refused, nothing enqueued |
| request body size | **262144** bytes (256 KiB) | **413**, the whole request refused, nothing enqueued |

Both are refused **whole**. A partially-accepted oversized request would leave a caller
unable to tell which half was taken, so there is no such thing here.

**Response.** **202** when at least one path was accepted, and it comes back *before* the
files have been processed - an HTTP handler is never held open across an encode. Every
submitted path gets a line, in the order it was submitted:

```json
{
  "accepted": 1,
  "rejected": 2,
  "retryable": false,
  "results": [
    { "path": "/library/film/Film.mkv", "accepted": true, "resolved": "/library/film/Film.mkv",
      "retryable": false },
    { "path": "/etc/passwd", "accepted": false, "rule": "outside-library-roots", "retryable": false,
      "detail": "/etc/passwd does not lie at or beneath any configured library root (library_roots: /library)" },
    { "path": "/library/film/notes.txt", "accepted": false, "rule": "not-a-video-extension", "retryable": false,
      "detail": "\"notes.txt\" carries no configured video extension (video_exts: mkv, mp4)" }
  ]
}
```

`resolved` is the path the pipeline will act on. It is **not always the path you sent**: a
submitted path is resolved (symbolic links followed, `..` resolved away) before it is
judged, and the root check is answered against the resolved form - so a path that climbs
out of your library, or a link pointing outside it, is refused rather than acted on.

`rule` is a stable token from a closed set, so a client can key off it:

| `rule` | What it means |
|---|---|
| `path-not-absolute` | the path is not anchored; holdfast never resolves a submitted path against a working directory |
| `unsupported-path-characters` | the path carries a literal tab or newline, which this pipeline does not process |
| `path-unresolvable` | the real path could not be established - usually a directory on the way to it that holdfast may not read |
| `not-a-regular-file` | nothing is there, or what is there is a directory, device, socket or named pipe |
| `outside-library-roots` | the **resolved** path is not at or beneath any configured `library_roots` entry |
| `retention-area` | the path is inside a `.holdfast-undo` retention area, which holds originals the undo window is keeping |
| `holdfast-working-file` | a work-in-progress temp, a retained original or a retained replacement - a file holdfast wrote, never a source |
| `not-a-video-extension` | the extension is not one of the configured `video_exts` |
| `excluded-by-path-filter` | the `exclude_paths`/`include_paths` in force for that library root keep the path out of this run ([docs/profiles.md](profiles.md#path-filters)) |
| `duplicate-in-request` | the same file was named more than once in one request; it is accepted at most once |
| `submission-queue-full` | the path passed every rule and could **not** be taken - retry it |

Every one of those except the last two is the rule the **scan's own enumeration** applies,
asked of a path instead of a directory listing. There is one implementation of them, so a
`video_exts` entry added, a working-file name form added or a library root added moves both
routes together.

`retryable` says whether sending that path again, unchanged, could succeed. In a **per-path
result** it is `true` only for `submission-queue-full`, because the queue drains and nothing
about the path was decided. Every other rule there is a property of the path and of the
configuration, neither of which changes because the same request arrives again, so a retry
loop around one of those is a retry loop that never ends. The response also carries a
`retryable` of its own, for the request as a whole; the table below gives it per status.

**Every status it can answer with:**

| Status | `rule` | `retryable` | When |
|---|---|---|---|
| **202** | - | `false` | at least one path was accepted and enqueued |
| **400** | `malformed-body` | `false` | the body was not a readable `{"paths": [...]}` object |
| **400** | - | `false` | **every** submitted path was refused; the per-path report says why for each |
| **400** | `unreadable-body` | `false` | the body could not be read off the connection |
| **401** | - | `false` | a control token is configured and the request did not carry it. A proxy identity header is never authorization |
| **403** | - | `false` | no control token is configured, so the mutating endpoints are disabled outright |
| **409** | `paused` | `true` | holdfast is paused; nothing was enqueued. `POST /api/resume` first |
| **413** | `too-many-paths` | `false` | more than 256 paths. Nothing was enqueued - split the request |
| **413** | `body-too-large` | `false` | a body over 262144 bytes. Nothing was enqueued - split the request |
| **503** | `submission-queue-full` | `true` | the queue could not take the accepted paths. The report names which were not taken |
| **503** | `targeted-scanning-not-wired` | `false` | no submission queue is wired behind the route. Not reachable in the daemon |

**Whole-request refusals answer in the same envelope**, so a client reads one shape and
branches on `rule` and `retryable` rather than parsing an English sentence. `results` is
empty, because no path was reached:

```json
{
  "accepted": 0,
  "rejected": 0,
  "rule": "too-many-paths",
  "retryable": false,
  "error": "request names 300 paths, more than the maximum this endpoint accepts in one request (256); the whole request was refused and nothing was enqueued - split it",
  "results": []
}
```

A malformed body is a **400** carrying `rule: "malformed-body"` and nothing else happens:
not valid JSON, not a JSON object, no `paths` key, `paths` that is not an array, an empty
`paths`, or an entry that is not a string. No path is enqueued and no ledger row is written.

**401 and 403 are answered by the shared token gate** in front of every mutating endpoint,
not by this one, so they carry that gate's body rather than this envelope.

**What the 202 cannot tell you** is what was *decided* about the file, because it comes
back before anything looked at it. Two outcomes are therefore reported in the **log**
rather than in the response: a submission whose file a terminal row still holds out says
so by name (nothing was re-encoded and the row was left exactly as it was - see
[docs/requeue.md](requeue.md) for the lever), and a submission whose file a record holds
back - a parked incident's source or replacement - is logged as not processed, with the
reason. Neither writes a ledger row, because neither is a decision anybody took.

**Hold-backs are read when the file is processed**, not when the daemon started. A swap
that parks an incident records two paths that must not be touched again, and the next
submission naming either of them is refused - even in a deployment running with
`scan_interval_sec: 0`, where no later library scan ever happens.

**On shutdown**, work already in flight is finished before the job store is closed, and
submissions still waiting in the queue are discarded - unprocessed, and with no ledger row,
because nothing looked at those files and a row would be a record of a decision nobody took.

### The node lease endpoints - `/api/node/v1`

<a id="node-leases"></a>

The worker-node lease protocol. A node only encodes: an upload lands in a working file the server
named and is a candidate for the server's own gates, never more. The rule and its reasons are in
[docs/design/nodes.md](design/nodes.md#leases). A node asks for work in **mapped mode** (it
reads the source through its own mount) or **http mode** (the server streams the source on the
lease: [docs/design/nodes.md](design/nodes.md#http-mode)). A `serve` with `node_token` set answers these
endpoints 503 `not_ready` only until its start-up recovery has run; `holdfast worker` is the client.
With `server_tls_cert` and `server_tls_key` set the whole surface is served over TLS
([docs/design/nodes.md](design/nodes.md#transport)).

**Authentication.** `Authorization: Bearer <token>` with the value `node_token` points at, and
nothing else: no Basic form, nothing from the URL. With no `node_token` configured all six answer
**403** naming the key; a missing or wrong credential - the control, read and webhook tokens
included - is **401**. Every refusal past the credential check is JSON,
`{"error": "<typed reason>", "detail": "..."}`.

| endpoint | request | answers |
|---|---|---|
| `POST /leases` | `{"node", "version", "slots", "mode", "encoders": [...]}`, where `mode` is `"mapped"` or `"http"` | **200** one lease: `lease_id`, `epoch`, `ttl_sec`, `heartbeat_sec`, `mode` (the mode it was granted in: the one asked for), `path`, `source_size`, `source_mtime_ns`, `encoder`, `pre`, `body`, `max_output_bytes`. **204** with `Retry-After`: no work arrived inside the long-poll. **400** `bad_request`, or `unsupported_mode` for any mode but `mapped` and `http`. **409** `version_mismatch`, with `server_version` and `worker_version`. **503** with `Retry-After`: `not_ready`, `node_cap`, `global_cap`, `no_room`, `refused`, `draining`, `node_cooling_off` (this node's leases kept ending without an output; `Retry-After` is the time left) |
| `POST /leases/{id}/heartbeat` | `{"epoch", "progress"}` (progress 0 to 1) | **200** `{"ttl_sec"}`. **410** `lease_gone` |
| `GET /leases/{id}/source` | no body; `Holdfast-Lease-Epoch`, and optionally `Range`. No request names a path: the source is the lease's own. `If-Match`, `If-None-Match`, `If-Modified-Since`, `If-Unmodified-Since` and `If-Range` are ignored: there is no `304` and no `412` | **200** the whole source as `application/octet-stream`, with `Content-Length` and `Cache-Control: no-store`; the server records the sha-256 of what it sent and holds the lease's `complete` to it (over HTTP/2 a `Repr-Digest` trailer carries it too). **206** the part a `Range` asked for; a ranged response records no digest. **409** `source_not_offered` (the lease was not granted in http mode by this server process, or has already admitted an output), `source_changed` (the file is not the size and modification time the lease was granted on, or a symbolic link stands at its path; the lease stays live). **410** `lease_gone`. **416** (plain text) a range outside the source. **503** with `Retry-After`: `transfers_full`, `not_ready` |
| `PUT /leases/{id}/output` | the output as the body, with `Content-Length`, `Content-Digest: sha-256=:<base64>:` and `Holdfast-Lease-Epoch` | **200** `{"state", "output_bytes", "output_digest"}`, also for a repeat of the accepted upload, which rewrites nothing. **400** `digest_mismatch` (the working file is deleted; the upload may be sent again, and the third mismatch fails the lease), `bad_digest`, `short_body`, `bad_request`. **408** `upload_stalled`. **409** `digest_conflict` (a different output after acceptance), `upload_in_progress`. **410** `lease_gone`. **411** `length_required`. **413** `too_large` (past `max_output_bytes`, one byte under the source). **503** with `Retry-After`: `transfers_full`, `no_room` (the filesystem holding the working file has less free space than the declared length plus `job_min_free_gb`; nothing is written and the lease stays live), `not_ready` |
| `POST /leases/{id}/complete` | `{"epoch", "output_digest", "source_digest", "output_bytes", "encode_sec"}` | **200** `{"state", "output_bytes", "output_digest", "source_digest"}`, idempotent on a repeat. **409** `not_uploaded`, `digest_conflict`, `source_digest_mismatch` (`source_digest` is not the sha-256 of what the server streamed on this lease: the lease has failed and nothing is gated). **410** `lease_gone` |
| `POST /leases/{id}/fail` | `{"epoch", "reason"}` (1 to 64 characters from a-z, 0-9 and `_`) | **200** `{"state", "reason"}`, idempotent on a repeat. **410** `lease_gone` |

Every call on one lease also answers **404** `unknown_lease` for an id no lease carries, **500**
`internal` when the ledger could not record it, and **503** `not_ready` until the server has
recovered its leases after a start. An upload, a completion or a source request on a lease the
server is not waiting on is **503** `not_ready` too. `node_max_transfers` counts source streams
and uploads together. Every **410** carries `Cache-Control: no-store`. No endpoint
here restores, requeues, resolves or re-opens anything.

### `GET /api/nodes` - the worker nodes and their leases

<a id="nodes-read"></a>

Which nodes this server knows of, what each is doing, and how each lease it granted stood. A **read**
endpoint, gated exactly as `GET /api/queue` is: open unless `server_read_token` is set, and then the
read token or the control token. It is not one of the lease endpoints and `node_token` does not open
it: with a read token set the node token is answered `401`.

```json
{
  "enabled": true,
  "now": 1700000000,
  "nodes": [
    { "node": "n1", "mode": "mapped", "encoders": ["libx265"], "waiting": false,
      "cooling_until": null, "leases_active": 1 }
  ],
  "leases": [
    { "node": "n1", "path": "/library/films/a.mkv", "state": "granted", "epoch": 3,
      "granted_at": 1700000000, "updated_at": 1700000010, "expires_at": 1700000070,
      "ended_at": null, "reason": null, "source_bytes": 123456, "output_bytes": null }
  ],
  "leases_total": { "available": true, "unavailable": "", "covers": "every lease in the ledger",
                    "cap": 200, "age_seconds": 0, "count": 12 }
}
```

| Field | Meaning |
|---|---|
| `enabled` | whether this server takes worker nodes: `true` once the lease protocol is wired (a `serve` with `node_token` set). `false` answers `nodes: []`, `leases: []` and a `leases_total` of 0 without reading the ledger |
| `now` | the server's clock, unix seconds, the basis for every time below |
| `nodes` | one entry per node name the server knows of or a listed lease names, by name ascending. Always an array |
| `nodes[].mode` | the mode of the node's most recent poll, `"mapped"` or `"http"`. `null` when this server process has seen no poll from it, as after a restart, when a node is known only by its lease |
| `nodes[].encoders` | the encoders that poll reported. `null` on the same terms as `mode` |
| `nodes[].waiting` | a poll of the node's is open right now |
| `nodes[].cooling_until` | the instant until which the node is offered nothing because its leases kept ending without an output; `null` when it is not cooling off |
| `nodes[].leases_active` | the node's leases in a live state (`granted` or `uploaded`) as this server process holds them |
| `leases` | at most **200** leases, live and ended alike, newest `granted_at` first, then `path` ascending, then `epoch` descending. Always an array |
| `leases[].state` | `granted`, `uploaded`, `completed`, `failed` or `expired` |
| `leases[].epoch` | the lease's fencing number: one more than the last lease of the same path carried |
| `leases[].expires_at` | when the lease runs out without a heartbeat |
| `leases[].ended_at` | when the lease became terminal; `null` while it is live |
| `leases[].reason` | why a `failed` or `expired` lease ended: the server's word (`expired`, `digest_mismatch`, `source_digest_mismatch`, `canceled`, `server_restart`, `not_adopted`, `poll_gone`) or, on a `failed` lease, the word its node stated. `null` on every other lease |
| `leases[].source_bytes` | the source's size when the lease was granted |
| `leases[].output_bytes` | the admitted upload's size; `null` until an upload is admitted, never `0` |
| `leases_total` | the count of every lease in the ledger, in the shape `queue_total` has: `count` is `null` and `available` is `false` when it could not be read, and the leases still ship |

**Never served:** a lease id, the path of a working file, any digest and any token. A lease id is what
a heartbeat, an upload and a completion are authorised by, so a reader of this endpoint is given
nothing it could act on a lease with. A node that states its own lease id as its failure reason has
that reason served as `node_failed`.

The endpoint grants, ends, adopts and re-opens nothing, and writes no row. If the listed leases
cannot be read it answers `500`, as the other reads do. Terminal leases older than seven days are
pruned, except the newest of each path ([design](design/nodes.md#leases)), so the listing is recent
history and not a full one.

### The webhook intake - `POST /api/webhook/sonarr` and `POST /api/webhook/radarr`

<a id="webhook-intake"></a>

The native intake for a Sonarr or Radarr `Connect > Webhook` connection. The arr posts its own
JSON; holdfast reads the event type and the imported files' paths out of it, maps each path back
from the arr's view of the library to its own, and hands the paths to the **same targeted scan**
`POST /api/scan` feeds. Both endpoints also route `PUT`, because an arr's Webhook connection sends
one or the other. The setup, field by field, is in
[docs/docker.md](docker.md#telling-holdfast-about-one-file-sonarr--radarr), and the rule is in
[docs/design/media-clients.md](design/media-clients.md#webhook-intake).

It adds **no gate and skips none**, exactly as `POST /api/scan` does not: an accepted file goes
through the same eligibility rules, the same claim and the same swap discipline, it is **not**
`requeue`, and the per-request limits are the same two (256 files, a 262144-byte body).

**Authentication.** The credential is the value `webhook_token` points at - a key of its own,
reached by reference like every other credential ([docs/secrets.md](secrets.md)). A request
presents it in one of two ways, the two an arr's Webhook connection can send:

- `Authorization: Bearer <token>` - the connection's advanced **Headers** field; or
- `Authorization: Basic ...` with the token as the **password** and any username - the
  connection's **Username** and **Password** fields.

Nothing is read from the URL: a credential in a query string or a path segment reaches access
logs, so there is no such form. With no `webhook_token` configured both endpoints answer **403**
and queue nothing. With one configured, a request without it answers **401** with the body
`unauthorized` and a `WWW-Authenticate` challenge for each scheme, as the other gates do.

The credential is **least privilege**: it authorises these two endpoints and nothing else, so the
secret an arr holds can queue a file inside a configured library root and do nothing more. No
other gate compares against it, so presenting it elsewhere is the same as presenting no credential
that gate knows:

- on a **control** endpoint it is answered **401** while `server_auth_token` is configured, and
  **403** while it is not (control is then disabled for every caller);
- on a **read** endpoint it is answered **401** while `server_read_token` is configured. While
  that key is unset the reads are open to every caller, with or without a credential, exactly as
  they are without this key: the webhook token neither opens nor closes them.

The reverse holds too: `server_auth_token` and `server_read_token` are **not** accepted here
(401), so there is no reason to hand an arr the control token. A `webhook_token` written as the
same reference as either of them refuses to start, and so does `serve` when it resolves to the
same value as either by a different reference.

**What it reads.** Property names are matched exactly as the arr serialises them (camelCase, the
event type capitalised), from the payload classes at Sonarr `v4.0.20.3014` and Radarr
`v6.4.4.10685` (`src/NzbDrone.Core/Notifications/Webhook/` in each; read 2026-10-02):

| `eventType` | Sonarr | Radarr | What happens |
|---|---|---|---|
| `Download` | `episodeFile.path` (one imported file), or `episodeFiles[].path` (the import-complete shape) | `movieFile.path` | every file named is queued. An upgrade is a `Download` with `isUpgrade: true` and is handled the same way; the files it replaced (`deletedFiles`) are never read |
| `Rename` | `renamedEpisodeFiles[].path` | `renamedMovieFiles[].path` | the file is queued under its **new** path. `previousPath` is read by nothing, and no queued job for the old path is dropped: when its turn comes the old path no longer exists, and it ends with nothing claimed and nothing recorded |
| `Test` | - | - | **200**, nothing queued: the connection reached holdfast and its credential was accepted |
| anything else | - | - | **200**, nothing queued |

**Response.** JSON, in one envelope for every answer past the credential check:

```json
{
  "app": "sonarr",
  "event_type": "Download",
  "accepted": 1,
  "rejected": 1,
  "retryable": false,
  "results": [
    { "path": "/tv/Show/Season 01/Show - S01E01.mkv", "mapped": "/library/tv/Show/Season 01/Show - S01E01.mkv",
      "accepted": true, "resolved": "/library/tv/Show/Season 01/Show - S01E01.mkv", "retryable": false },
    { "path": "/anime/Show/Show - 01.mkv", "mapped": "/anime/Show/Show - 01.mkv", "accepted": false,
      "rule": "outside-library-roots", "retryable": false,
      "detail": "/anime/Show/Show - 01.mkv does not lie at or beneath any configured library root (library_roots: /library)" }
  ]
}
```

`path` is the path as the arr sent it; `mapped` is that path in holdfast's view after
`sonarr_path_map` or `radarr_path_map` was applied in reverse, and it is the path every rule was
answered against; `resolved` is the path the pipeline will act on. A per-file `rule` is one of
`POST /api/scan`'s tokens above, `no-file-path` for a file entry that carries no `path` (the key
is matched exactly, like every other), or `path-not-clean` for an absolute path that is not in its
clean form - a `.` or `..` segment, a doubled slash or a trailing slash. Such a path is not
mapped, not cleaned and not judged: a path map rewrites a prefix by spelling, and `..` is resolved
by the filesystem through whatever the segment before it really is, so cleaning one by spelling
could name a different file from the one `POST /api/scan` would judge for the same string. An arr
builds its paths by joining a folder and a relative path and sends none of these.
`event_type` is the event type the payload carried where it is one either arr declares, and
`unrecognised` otherwise. When nothing was queued, `rule` and `reason` at the top level say why.

**Every status it can answer with:**

| Status | `rule` | `retryable` | When |
|---|---|---|---|
| **202** | - | `false` | at least one file was accepted and enqueued. Files refused beside it are in `results` |
| **200** | `test-event` | `false` | a `Test` event |
| **200** | `event-not-consumed` | `false` | an event type other than `Download` and `Rename`, one neither arr declares, or none at all |
| **200** | `wrong-app-shape` | `false` | the payload carries a key only the **other** arr sends (a Sonarr connection pointed at `/api/webhook/radarr`, or the reverse). Nothing is queued even where the endpoint's own key names a file |
| **200** | `no-file-path` | `false` | a `Download` or `Rename` naming no file under the keys above |
| **200** | `nothing-accepted` | `false` | every file was refused by a rule; `results` names the rule for each. A path outside every library root lands here, and usually means the path map is missing |
| **200** | `paused` | `true` | holdfast is paused; nothing was enqueued |
| **400** | `malformed-body` | `false` | the body is not a JSON object (`null` included), or a key above carries the wrong JSON type |
| **400** | `unreadable-body` | `false` | the body could not be read off the connection |
| **400** | `wrong-app-shape` | `false` | a `Test` event carrying the other arr's shape, so the arr's own Test button reports the wrong URL |
| **401** | - | - | a `webhook_token` is configured and the request did not carry it |
| **403** | - | - | no `webhook_token` is configured, so the intake is disabled outright |
| **413** | `body-too-large` | `false` | a body over 262144 bytes |
| **413** | `too-many-paths` | `false` | the event names more than 256 files |
| **503** | `submission-queue-full` | `true` | the queue could not take every accepted file. `results` names which were not taken |
| **503** | `targeted-scanning-not-wired` | `false` | no submission queue is wired behind the route. Not reachable in the daemon |

**Why nothing-queued is a 2xx here and a 4xx on `POST /api/scan`.** An arr treats any answer
outside 2xx as a failed delivery, marks the connection unhealthy and backs off sending to it. An
event holdfast does not act on, a file in a library holdfast is not pointed at, and a pause an
operator chose are not failed deliveries, so each answers **200** with the rule and the reason and
writes **one log record** (`webhook queued nothing`, carrying the arr, the event type, the rule and
the status). A body that is not the arr's JSON, a full queue and a missing or wrong credential are
answered as failures. While holdfast is paused, the file is found by the next whole-library scan
after `POST /api/resume`; an arr does not send the event again.

**The log** carries the arr's name, the event type, the rule and the counts at `info`. The mapped
paths are logged at `debug` only, and a file name can spell a title, so a title can appear there
and nowhere else. The log never carries the credential and never any other payload field: an event
type neither arr declares is logged as `unrecognised`, not echoed.

### `GET /api/health` - the library health sweep

<a id="health"></a>

What the report-only health sweep (`health_sweep_interval_hours`, off by default;
[docs/design/health-sweep.md](design/health-sweep.md#health-sweep)) is doing and what it found.
It is a read behind `server_read_token` like the others, and it is answered whether or not a
sweep is configured. Nothing on this surface acts on a finding: the sweep never moves, renames,
deletes or repairs a file, and there is no endpoint that does.

| field | meaning |
|---|---|
| `enabled`, `interval_hours` | whether this daemon's configuration schedules a sweep, and `health_sweep_interval_hours` |
| `state` | `off` (no sweep configured), `idle` (not due), `running`, or `waiting` - due or under way, and no new decode may start now, or only files on [storage that is away](design/health-sweep.md#storage-away) are left |
| `waiting` | why, while `state` is `waiting`: the pause, the run window, the load cap or the streaming pause, in the scheduler's words, or the storage that is away. Where storage is back and still named here, restart holdfast |
| `next_due_at` | Unix seconds the next sweep is due: the last one's finish plus the interval. `null` while a sweep is under way, before any has finished, or with the sweep off |
| `current` | the sweep under way - or interrupted and waiting to resume - or `null` |
| `last_completed` | the newest sweep that ran to the end, or `null`. A sweep does not end while library storage is away, so this stays the last one that saw all of it. A [folder it could not read](design/health-sweep.md#unread-folders) is a problem of its own, and the counts then include the last results for the files in it |

Each sweep carries `id`, `started_at`, `finished_at` (`null` while it runs), `checked` (the files
it has recorded a result for; a sweep under way does not know how many are still to come),
`ok`, `corrupt`, `unreadable`, and `problems`: the files it found corrupt, and the files and folders it could not read, by path,
at most 500, with `problems_truncated` saying the list was cut. Each problem is `path`, `result`,
`reason` (for `corrupt`, the last error ffmpeg printed), `checked_at` and `size`. Every time is
Unix seconds.

A sample, after one weekly sweep over a library holding a truncated episode and a text file
under a video name (the paths are synthetic):

```json
{
  "enabled": true,
  "interval_hours": 168,
  "state": "idle",
  "next_due_at": 1791469938,
  "current": null,
  "last_completed": {
    "id": 1,
    "started_at": 1790865138,
    "finished_at": 1790865138,
    "checked": 4,
    "ok": 2,
    "corrupt": 2,
    "unreadable": 0,
    "problems": [
      {
        "path": "/media/Show/episode-03.mkv",
        "result": "corrupt",
        "reason": "[in#0/matroska,webm @ 0x55d9dcd94480] File ended prematurely",
        "checked_at": 1790865138,
        "size": 19562
      },
      {
        "path": "/media/readme.mkv",
        "result": "corrupt",
        "reason": "Error opening input files: Invalid data found when processing input",
        "checked_at": 1790865138,
        "size": 12
      }
    ],
    "problems_truncated": false
  }
}
```

That body is printed by `TestHealthEndpoint_ReportsASweepThroughTheReadAPI`
(`go test -v -run TestHealthEndpoint_ReportsASweepThroughTheReadAPI ./internal/server/`), which
runs a real sweep through the pinned ffmpeg and reads this endpoint.

### `GET /api/playback` - playback evidence

<a id="playback"></a>

What playback evidence (`playback_source`, off by default;
[docs/design/playback-evidence.md](design/playback-evidence.md#playback-evidence)) has learned about
the files holdfast swapped from the sessions Tautulli recorded on them. It is a read behind
`server_read_token` like the others, and it is answered whether or not a source is configured.
Nothing on this surface acts on a finding: the restore command it names is a local command an
operator runs, and there is no endpoint that restores, re-encodes or releases a file.

| field | meaning |
|---|---|
| `enabled`, `source`, `poll_minutes` | whether this daemon polls a source, which (`tautulli`, or `""`), and `playback_poll_minutes` (`0` when off) |
| `rules` | what the verdicts were derived under: `played_fraction` (`playback_played_fraction`), `end_margin_seconds` (180), `stall_before` (0.85: a stop past it is no part of a stall), `stall_tolerance_seconds` (90, widened by one percent of the file where an offset came from a whole percent), `stall_min_sessions` (2), `retry_window_seconds` (300) and `stall_window_days` (60) |
| `last_attempt_at` | Unix seconds of the newest poll, `null` before the first |
| `last_failure` | the class the newest poll failed with - `request-failed`, `error-result`, `unparseable-response` or `ledger-failed` - or `null` when it succeeded |
| `covered_through` | Unix seconds the newest poll that read the history to its end began, `null` until one has. A file swapped before it has had every session since its swap read |
| `unresolved_sessions` | how many sessions the newest successful poll read whose item Tautulli resolved to no single file - several versions, an item it no longer knows, or an answer it refused - so they are evidence about nothing; `null` before any poll. Every session of a poll here is what a Tautulli that cannot reach Plex looks like |
| `counts` | every current swap - the newest swap of each path that is still the file there, whatever its jobs row's status ([swap identity](design/playback-evidence.md#swap-identity)) - by verdict: `swapped` (the total), `suspect_stall`, `played_through`, `unplayed` and `unknown` ([the verdicts](design/playback-evidence.md#verdicts)) |
| `suspects` | every suspected stall, path order (`[]` when none) |

Each suspect carries `path`, `fingerprint` and `swapped_at` (the swap the evidence is about),
`verdict`, `sessions` (every session on the file since the swap) and `played_through` (how many of
them reached the mark), `duration_seconds` (the file's length as Tautulli stated it, `null` when it
did not), `stall_at_seconds` (the middle session's end), `stall_from_seconds` and
`stall_to_seconds` (the first and last), `stall_sessions` (how many ended there), `stall_clients`
(on how many distinct clients) and `stall_retries` (how many played for no more than the retry
window: resumes that got nowhere) - one of the last two is what made the point a stall rather than
a choice - `restore` (the command that puts the original back while a live retention of this very
swap holds it, quoted for a shell, `null` otherwise) and `stalled_sessions`: each session that ended
there, with `started_at`, `stopped_at` (`null` when Tautulli did not say), `offset_seconds`,
`offset_from_percent` (the offset was computed from a whole percent rather than read),
`played_seconds` (`null` when Tautulli did not say), `platform`, `player` and `decision`
(Tautulli's stream decision).

A sample: a swapped film whose sessions on three clients ended near 34 minutes - the last a resume
that played for 200 seconds and got nowhere - its original still retained, beside a film one session played
through and one no session has played (the paths are synthetic):

```json
{
  "enabled": true,
  "source": "tautulli",
  "poll_minutes": 15,
  "rules": {
    "played_fraction": 0.9,
    "end_margin_seconds": 180,
    "stall_before": 0.85,
    "stall_tolerance_seconds": 90,
    "stall_min_sessions": 2,
    "retry_window_seconds": 300,
    "stall_window_days": 60
  },
  "last_attempt_at": 1795493994,
  "last_failure": null,
  "covered_through": 1795493994,
  "unresolved_sessions": 0,
  "counts": {
    "swapped": 3,
    "suspect_stall": 1,
    "played_through": 1,
    "unplayed": 1,
    "unknown": 0
  },
  "suspects": [
    {
      "path": "/media/movies/Film (2001)/Film (2001).mkv",
      "fingerprint": "3200000000:1790000000",
      "swapped_at": 1795061994,
      "verdict": "suspect-stall",
      "sessions": 3,
      "played_through": 0,
      "duration_seconds": 8700,
      "stall_at_seconds": 2040,
      "stall_from_seconds": 1999,
      "stall_to_seconds": 2042,
      "stall_sessions": 3,
      "stall_clients": 3,
      "stall_retries": 1,
      "restore": "holdfast restore '/media/movies/Film (2001)/Film (2001).mkv'",
      "stalled_sessions": [
        {
          "started_at": 1795321194,
          "stopped_at": 1795323594,
          "offset_seconds": 1999,
          "offset_from_percent": false,
          "played_seconds": 2400,
          "platform": "Chrome",
          "player": "Plex Web",
          "decision": "copy"
        },
        {
          "started_at": 1795328394,
          "stopped_at": 1795330994,
          "offset_seconds": 2040,
          "offset_from_percent": false,
          "played_seconds": 2600,
          "platform": "Firefox",
          "player": "Plex Web",
          "decision": "transcode"
        },
        {
          "started_at": 1795407594,
          "stopped_at": 1795407794,
          "offset_seconds": 2042,
          "offset_from_percent": false,
          "played_seconds": 200,
          "platform": "macOS",
          "player": "Plex for Mac",
          "decision": "direct play"
        }
      ]
    }
  ]
}
```

That body is printed by `TestPlaybackEndpoint_ReportsASuspectedStallThroughTheReadAPI`
(`go test -v -run TestPlaybackEndpoint_ReportsASuspectedStallThroughTheReadAPI ./internal/server/`),
which seeds the ledger and reads this endpoint; the times there are relative to when it runs.

### The decision inputs a row was taken under

Beside the proof, a terminal row records **the configuration values the decision that wrote it actually
read** - and only those. It is what makes a row re-derivable rather than permanent: a scan offers a
`done` or `skipped` file back to the guards when the values it recorded no longer match the
configuration in force, so an edit to the YAML reaches the files a previous configuration already
answered. Per-guard table, the re-opening rule, and the `holdfast requeue` lever for the rows a
configuration change cannot reason about: **[docs/requeue.md](requeue.md)**.

These values are internal to the store and are **not published on the HTTP surface**, and neither is
requeue: it changes what the engine will do to a media file, which is the same reason `restore` is not
an endpoint either.

### `would-transcode`: what a dry run decided

`dry_run: true` is how you answer "which files would this transcode?" before you let holdfast delete
anything. Every guard runs and **nothing is encoded, swapped or deleted**; a file that passes every guard
is one a run with `dry_run: false` would transcode, and that conclusion is **recorded** as a terminal
`would-transcode` row carrying that file's **source codec** and **source size**. Without that record those
files sit in the state the worker parked them in while deciding (`probing`), so the summary, the outcomes
breakdown and `/metrics` all report the run as having concluded nothing, and an operator reading that page
concludes "nothing qualifies".

Two properties are load-bearing and neither is negotiable:

- **It counts decisions, never transcodes.** Nothing has encoded these files, so the row carries no output
  size, no percentage reclaimed and no VMAF, and no row carries a projected saving. The
  figure beside the candidate rows is the **total source bytes** they account for and nothing else: the
  size of what is under consideration, with the rows it left out for want of a recorded size counted and
  reported beside it. `GET /api/summary` reports those totals per library root, with a projection measured
  on that root's own completed encodes where it has any (see *Sizing a run*).
- **It is terminal, but re-claimable.** Unlike `done` and `skipped`, a recorded decision does not exclude
  the file from a later run: set `dry_run: false`, run again, and exactly the files that list named are
  the files that get transcoded. Two dry runs over an unchanged file still report **one** candidate.
- **Under `dry_run: false` it is reported as `pending`.** A daemon serving with `dry_run: false` over a
  ledger an earlier dry run wrote counts those rows inside `pending` on the three per-status surfaces - the
  `summary` map of `GET /api/summary`, the same map on the SSE snapshot, and `holdfast_queue_depth{state}` -
  and reports no `would-transcode` key or label value there. The row is work a run will claim, exactly as a
  `pending` row is, and a dry run's conclusion sitting beside real states said nothing about what the engine
  would do. The total is conserved: `pending` is the pending rows plus the `would-transcode` rows, and a
  ledger with neither reports no `pending` key at all. **Only the report changes.** The ledger row keeps its
  `would-transcode` status and its recorded decision; `/api/queue`, `/api/history`, `holdfast export` and the
  `outcomes` aggregate still show it as the row it is; and a run that claims the file passes it through
  every skip guard again before any encode, so a file a guard now refuses ends `skipped` and is not encoded.
  Under `dry_run: true` all three surfaces report `would-transcode` as its own state.

**Every terminal row carries all of this per file** - size before → after and percent reclaimed, the
encoder, the encode duration, and the VMAF pair with its model, its pooling and its luma-only blind spot -
so the proof is in the record a client reads. A skipped row names its guard; a failed row shows its
reason; a fact that was never recorded is `null`, never `0`.

### An in-flight job - how far it has got

A terminal row says what happened; an **active** row says what is happening. Every job in `/api/queue`
(and in the SSE snapshot's `queue`) carries `updated_at`, the timestamp of its last transition, and the
snapshot carries `now`, the server's clock when the frame was built - together those are how a client
computes **how long a file has been in the state it is in**, from the timestamps in each frame rather
than by counting up locally.

An **encoding** or **verifying** row carries the **decision facts** of the attempt in flight - how big
the running job is, what it is and which drive it is on:

| Field | What it is |
|---|---|
| `source_bytes` | the size of the source, from the read the job's row is keyed by |
| `source_codec` | the codec the source-side guards judged |
| `source_width`, `source_height` | the dimensions the guards' probe established, `null` where it established none |
| `library_root`, `profile_digest` | the root whose profile admitted the file, and that profile's digest |

They are written once, when the source-side guards admit the file to the encoder, from values that
decision already held, and they are read from the ledger: no file is probed or opened to serve them, so
they are served the same whether or not the file is still at its path. They are the facts of THIS attempt.
A claim clears whatever an earlier attempt or a dry-run decision recorded, so a **probing** row carries
none of them - its attempt has not decided yet - and neither does a `pending` row that has never been
claimed. Should the ledger refuse the write, the job runs exactly as it would have and the row shows them
as `null` rather than as anything made up. The terminal write then defines the row's whole proof as it
always has. An active row's `source_bytes` is never counted into `bytes_reclaimed_lifetime` or the
`size_ratio` aggregate: only `done` rows contribute a size.

An **encoding** row additionally carries what the encoder itself reports, read from ffmpeg's documented
`-progress` stream rather than estimated from elapsed time:

| Field | What it is |
|---|---|
| `progress_seconds` | the encoder's position in the source timeline |
| `progress_duration_seconds` | the source duration that position is measured against |
| `progress_fraction` | the two divided, in `[0,1]` |

**Only** an encoding row. A figure here is a measurement taken by the encoder, so it is live exactly
while that encoder is running: the moment a job moves on - to `verifying`, or back to `pending` after a
crash, or to a terminal state - all three fields go back to `null`, because the process that produced the
figure has exited and nothing is measuring the verify phase. A carried-over percentage frozen beside a
state it does not describe is the one thing this surface must never show.

The same `null` rule applies, and it bites harder here: an encoder that has not reported yet, and a
source whose container reports no duration, are both **unrecorded**, and a `0` would read as "0% encoded"
- a figure nobody measured, so both are `null` and a client must read them as unknown. Progress is
**not persisted**: it is
state about a running process, so after a restart an in-flight job simply has none reported yet, and a
finished row never carries one. There is deliberately **no ETA** - every figure here is measured, and a
predicted finish time is not.

The reclaimed figure is a **durable lifetime total** (`bytes_reclaimed_lifetime`): a one-time baseline
summed from the recorded `source_bytes`/`output_bytes` on every done row, plus this process's reclaims - so
it survives a restart rather than resetting to zero. `bytes_reclaimed_session` is kept alongside it as the
honest this-run number.

**Known limitations.** Rows written before these columns existed carry no outcome and read as "not
recorded" - a measurement never taken cannot be reconstructed, and such a row also contributes nothing to
the lifetime total (never counted as a zero-reclaim). Queue/history views are still capped at the most
recent rows, not the whole ledger - each now reports the total it was capped against (see *The total behind
a cap*), the aggregate figures below are over the whole table, and `holdfast export` writes all of it.

### Whole-ledger figures

The queue and history views ship at most a few hundred rows, so any statistic derived from that payload
would describe the most recent files while looking exactly like a statistic about your library. Every
published figure is therefore computed **in the server, over every matching row in the `jobs` table**, and
rides both `GET /api/summary` and the SSE snapshot under `aggregates`:

| Figure | What it is |
|---|---|
| `outcomes` | how many rows reached each terminal status (done / skipped / failed) |
| `skips_by_guard` | every skipped row broken down by **which guard** skipped it |
| `size_ratio` | replacement size as a fraction of the original (0.35 = 35% of the original), low / mean / high |
| `encode_ms` | recorded encode wall-clock time, low / mean / high |
| `vmaf_mean`, `vmaf_min` | the spread of the two pooled VMAF statistics across files |

Each one carries the same envelope, and every part of it is load-bearing:

- **`covers`** names the SET the figure is over, and **`window`** is `""` unless the figure is bounded, in
  which case it names the bound. A number whose set is unstated gets read as covering everything you own.
- **`counted`** is how many rows contributed a value; **`excluded`** is how many matching rows recorded
  none. An unrecorded value is **excluded and reported**, never read as `0`: a VMAF of `0.0` is a destroyed
  frame, and an absent size would invent a 100% reclaim.
- **`min` / `mean` / `max`** are `null` (never `0`) when `counted` is 0. A figure nothing contributed to is
  "no data", not an average of zero. They are deliberately **not** a median or a percentile: those SQL
  functions are gated on the SQLite version AND a build flag, and a query that resolves on one build and
  fails on another is a runtime failure on somebody else's machine.
- **`age_seconds`** is how old the value is, in whole seconds, and `null` where no value is served. The
  figures are read at most once every 30 seconds, and only when somebody asks. The request that finds
  them 30 seconds old is answered at once with the ones there are, and they are read again behind it; at
  **60 seconds** or older the request waits for the new ones instead. An older figure is therefore served
  only when reading it again failed, or on an SSE frame that carries nothing but encode progress, and
  says so. Why: [docs/design/ledger-totals.md](design/ledger-totals.md#refresh).
- **`available`** is `false` when the figure could not be read at all, with a fixed `unavailable`
  statement. One unreadable figure never suppresses the rest: the summary, the queue rows and the history
  rows still ship, and the SSE broadcast still fires, so one unreadable figure costs a client that figure
  and nothing else.

Every aggregate ships beside the set it covers and the count of rows it had to leave out, so a client
never has to guess what a figure was taken over.

### Sizing a run - the per-root figures on `GET /api/summary`

"How big is this job, and will it fit" is answered by one `GET /api/summary`, with no access to `jobs.db`.
Beside the fields above the summary carries the held figure and a block per configured library root:

```json
"bytes_held_by_undo_window": 53687091200,
"roots": [
  {
    "root": "/mnt/media/tv",
    "candidate_files": 7421, "candidate_excluded": 32, "candidate_bytes": 18141941858304,
    "projection_basis_files": 310, "projected_savings_bytes": 11429423370731,
    "bytes_held_by_undo_window": 53687091200,
    "free_bytes": 212600881152
  }
],
"roots_unattributed": {
  "candidate_files": 0, "candidate_excluded": 0, "candidate_bytes": 0, "bytes_held_by_undo_window": 0
},
"roots_age_seconds": 12
```

| Field | What it is |
|---|---|
| `bytes_held_by_undo_window` (top level) | the bytes the undo window is still holding: the sum of the retained originals not restored. The same figure the SSE snapshot and the `holdfast_bytes_held_by_undo_window` gauge report |
| `roots` | one object per configured library root, in configuration order |
| `root` | the root's cleaned path, the spelling a job row records as `library_root` |
| `candidate_files` | `would-transcode` rows recorded under this root that carry a source size |
| `candidate_bytes` | the sum of those source sizes: what a real run over this root is being asked to encode |
| `candidate_excluded` | `would-transcode` rows under this root that recorded no source size. They are counted here and summed nowhere: an absent size is not a size of zero |
| `projection_basis_files` | `done` rows under this root that recorded both sizes: what the projection is measured on |
| `projected_savings_bytes` | `candidate_bytes` scaled by what this root's own completed encodes saved: floor(`candidate_bytes` x S / B), where over the basis rows S is the sum of source minus output and B the sum of source. It is weighted by bytes, not a mean of per-file ratios. `null` when the basis is 0 rows: a projection from nothing would be an invention. It covers the rows the ledger still holds, so rows removed by `history_retention_rows` are not in the basis |
| `bytes_held_by_undo_window` (per root) | the held figure restricted to retentions whose source path lies under this root |
| `free_bytes` | bytes available to holdfast on the filesystem holding the root: the figure the engine's own pre-encode space check reads. It is per filesystem, so two roots on one filesystem report the same figure and it is **never summed** |
| `roots_unattributed` | `candidate_files`, `candidate_excluded`, `candidate_bytes` and `bytes_held_by_undo_window` for rows and retentions no configured root accounts for: a row that recorded no library root, and a root since removed from the configuration. It has no projection and no free space |
| `roots_age_seconds` | how old the candidate and projection figures of `roots` and `roots_unattributed` are, in whole seconds, on the terms of `age_seconds` above; `null` where they are `null`. The held and free figures are read for the response |

- **Every figure is an integer or `null`, and `null` is never written as `0`.** `null` says the figure could
  not be read; a true zero (no candidates, nothing retained) is `0`. The three reads behind the block fail
  independently: an unreadable ledger nulls the candidate and projection figures, an unreadable retention
  table nulls every `bytes_held_by_undo_window`, and a root whose filesystem cannot be inspected - or does
  not answer within 2 seconds, as a hung network mount does not - has a `null` `free_bytes` of its own
  while every other root keeps its figure. The response is still `200` and every other field still ships.
  Why: [docs/design/ledger-totals.md](design/ledger-totals.md#null-is-not-zero).
- **The held figures add up.** The per-root `bytes_held_by_undo_window` values plus the unattributed one
  equal the top-level figure, which is the gauge's.
- **Candidates exist only where a dry run recorded them.** A root no dry run has looked at reports `0`
  candidates, which says nothing was recorded and not that nothing qualifies.
- **The candidate and projection figures are whole-ledger work**, so they are read when the
  aggregates are (`age_seconds` above) and state their age in `roots_age_seconds`. After a refresh that
  failed they are the last ones read, at their real age; they are `null` only where none has been read
  since the server started. The held and free figures are read on every request.
- **It is a read.** It writes no row, and it does not open, move, release or re-date a retained original.
- **`undo_retention`** is `null` unless `undo_retain_until_played` is set
  ([docs/undo.md](undo.md#retain-until-played)). With it set it is an object:

  | Field | What it is |
  |---|---|
  | `until_played_fraction`, `ceiling_hours`, `min_free_gb` | `undo_retain_until_played`, `undo_retain_ceiling_hours` and `undo_retain_min_free_gb` as the daemon runs them |
  | `originals_held_past_window` | live retentions whose undo window has closed and that are still held; the `holdfast_undo_originals_held_past_window` gauge |
  | `bytes_held_past_window` | their bytes: the part of `bytes_held_by_undo_window` held only because of the retention; the `holdfast_bytes_held_past_undo_window` gauge |
  | `evidence_source` | `playback_source` |
  | `evidence_covered_through` | Unix time the newest poll that read that source's history to its end began; `null` until one has |
  | `evidence_last_failure` | the failure class of the newest poll (`request-failed`, `unparseable-response`, `error-result`, `ledger-failed`), `null` when it succeeded or none has run. While it is set, nothing past its window is released before the ceiling except on a playback already recorded, or by the floor |

  The two held figures are `null` when the retention table could not be read, and the two evidence figures
  when the poll state could not be; the response is still `200`.
- The SSE snapshot carries the top-level `bytes_held_by_undo_window` and not the per-root block: a frame is
  published on every state change, and a filesystem read per root per frame is a cost no subscriber asked
  for.

### `GET /api/history` - filtering and paging

One response carries at most **200** rows, and the whole ledger is readable through it, one page at a
time. Three query parameters, all optional:

| Parameter | Meaning |
|---|---|
| `limit` | rows per page, 1 to 200. Anything else (0, a negative, more than 200, not a number) keeps 200 |
| `status` | serve only rows in these statuses. Terminal statuses only: `done`, `skipped`, `failed`, `would-transcode`, `indeterminate`, `applied-despite-error`. Repeat the parameter, separate values with commas, or both; the filter is their union, and `status=done,failed`, `status=failed&status=done` and `status=done&status=failed` are one request |
| `cursor` | the `next_cursor` of the previous page, exactly as it was served. Opaque: do not build one, and do not read one |

The 200 body:

```json
{
  "history": [ ... ],
  "history_total": { "available": true, "unavailable": "", "covers": "every row in the ledger with status done, failed",
                     "cap": 200, "age_seconds": 0, "count": 41237 },
  "next_cursor": "eyJ2IjoxLCJ1Ijox..."
}
```

- **Order.** Newest transition first (`updated_at` descending), then `path` ascending, then the row's
  internal key. The order is total: no two rows compare equal, so a page boundary always falls between
  two rows.
- **`next_cursor`** is a string while at least one more matching row follows the page, and JSON `null`
  on the last page. The key is always present. A last page that is exactly full still carries `null`:
  no cursor ever leads to an empty page. To read everything, send the request, then send it again with
  `cursor` set to each `next_cursor` until one is `null`, keeping `status` the same throughout.
- **`history_total`** is the count of matching rows in the whole ledger - under a filter, the rows in
  the requested statuses; `covers` names them. It is never the number of rows returned, and `cap` is
  the limit this response applied. If it cannot be read the page and its cursor still ship, with
  `available: false` and `count: null`.
- **`history`** is always an array. A valid filter that matches nothing answers 200 with `[]`,
  `next_cursor: null` and a `count` of 0.

**What a traversal guarantees.** A row that exists, stays in the requested statuses and is not
re-transitioned from the first page's read to the last page's is served exactly once. No row is served
twice when the changes made during the traversal are stamped in a later second than every row already
served. A cursor is a position, not a row: if the row it was issued from has since been deleted, the
next page is the rows that follow that position.

**What it does not.** `updated_at` is in whole seconds. A row that is re-transitioned in the same
second as the position a cursor stands at, and that sorts after it, can be served a second time in its
new state. A row not yet served that transitions again moves to the newest end and is not in this
traversal: it is at the top of the next one. A row the ledger retention deletes during a traversal is
not served. A consumer that needs every row as it stood at one instant should use `holdfast export`.

**Refusals.** A `status` or `cursor` this endpoint cannot accept is a `400` with a JSON body, and no
rows. It is never read as "no filter" and never answered with an empty page: an empty page for a
mistyped status reads as "no such rows". With `server_read_token` set, a request without a valid token
is a `401` before either parameter is looked at.

```json
{
  "rule": "invalid-query",
  "error": "nothing was read: the request's status and cursor could not be accepted, ...",
  "retryable": false,
  "parameters": [
    { "parameter": "status", "rule": "status-not-terminal", "error": "status takes the terminal statuses only (...)" },
    { "parameter": "cursor", "rule": "cursor-undecodable", "error": "cursor is not a token this server issued: ..." }
  ]
}
```

Every parameter that was wrong is named in the one response, once each, `status` before `cursor`.
`retryable` is always `false`. Branch on the tokens, never on the words:

| Token | Where | Meaning |
|---|---|---|
| `invalid-query` | top-level `rule` | a query parameter was refused; `parameters` says which |
| `status-not-terminal` | `status` | a value is not one of the six terminal statuses: an unknown word, a status the queue serves (`pending`, `probing`, `encoding`, `verifying`), or an empty element (`status=`, `status=done,`). Values are exact: no other case, no surrounding space |
| `cursor-undecodable` | `cursor` | not a token this server issued: empty, truncated, altered beyond reading, or given more than once |
| `cursor-filter-mismatch` | `cursor` | a readable token presented with a status set other than the one it was issued under, including a token from an unfiltered request presented with a filter and the reverse. The same set in another order or spelling is accepted. Reported only when `status` itself was accepted |

### The total behind a cap

`GET /api/queue` returns at most **500** rows and `GET /api/history` at most **200**. A truncated view that
says nothing about what it truncated reads as the whole ledger, and a client cannot work it out for itself
(the summary counts answer a different question - rows *per status*, not the rows a response selected). So
every capped response carries the total it capped against, counted in the server over **every matching row
in the `jobs` table**:

| Response | Field |
|---|---|
| `GET /api/queue` | `queue_total` |
| `GET /api/history` | `history_total` (over the requested statuses when `status` is given) |
| the SSE snapshot | both |

```json
"history_total": {
  "available": true, "unavailable": "",
  "covers": "every row in the ledger with status done, skipped, failed",
  "cap": 200, "count": 41237
}
```

- **`count`** is the number of matching rows in the ledger, **never the number of rows returned**. Asking
  for fewer rows than the cap (`?limit=5`) reports the *same* `count`; only `cap` moves with the request.
- **`available`** is `false` when the total could not be read, and `count` is then an explicit **`null`**,
  never `0`. Why it is never a zero, and why the rows ship anyway:
  [docs/design/ledger-totals.md](design/ledger-totals.md#null-is-not-zero).
- A client showing a capped table should say what it was capped against, and when the total is unavailable
  say so rather than putting a figure in its place.

#### When holdfast cannot tell what the swap did (`indeterminate`) - and how you get out of it

The swap is an atomic `rename(2)`, and on a **local** filesystem a failed rename means the source is
still there. On a network one it does not: `rename(2)` says outright that "on NFS filesystems, you can
not assume that if the operation failed, the file was not renamed" - a retransmitted request can report
a failure for an operation the server already performed. So after *every* failed swap holdfast re-stats
the source path and decides between four outcomes, and only one of them may say the source is untouched:

| Outcome | What it means |
|---|---|
| `failed` | the swap failed AND the re-stat confirmed the source untouched - which requires the storage to be **positively identified as local**, because a client attribute cache populated before the swap returns the pre-swap answer either way |
| `applied-despite-error` | the rename returned an error but the re-stat established that it **took effect**: the file at the source path is the replacement. Nothing is re-attempted, nothing is deleted, and a later run treats that path normally (the ordinary already-at-target-codec guard skips it) |
| `indeterminate` | holdfast **cannot establish** what happened. The job is **parked**: both files are kept, and nothing encodes, swaps, deletes or re-queues either path - in this run or any later one - until you say what happened |

An unrecognised filesystem counts as **not local**: a false warning costs you a look, a false clear costs
you a film. The set this build recognises as local is the **same one** the startup check prints and
[docs/filesystem.md](filesystem.md#filesystem-types-this-build-classifies-local) states - there is
exactly one such set in the binary, read by the startup check and by the swap-time and guard-time
lookups alike. NFS and SMB/CIFS are known to be network-backed; anything in neither set is
undetermined, and therefore not local.

A parked job is reported at the start of every run, naming both files, and:

```bash
holdfast resolve --config config.yaml            # list every parked job
holdfast resolve --config config.yaml --id 3     # report one: both paths, and what is at each RIGHT NOW
holdfast resolve --config config.yaml --id 3 \
    --determination swap-was-applied \
    --replacement delete                         # record what happened, and dispose of the replacement
```

The report is never conditional on observing either file: a recorded path with nothing at it, or one
that cannot be inspected, is reported as exactly that and the job is still resolvable. The record is
made **durable before** anything is removed, so a store failure costs you a repeated instruction and
never an unrecorded deletion - and a replacement holdfast kept is never handed back to enumeration as if
it were a source. Files holdfast retained this way are named `*.__holdfast-replacement__.*` and are left
alone by every later run, whether or not a record of them survived.

With the [undo window](undo.md) open, the report also names the link it holds to the original. If the
swap was applied, that link may be the only copy left, so holdfast neither restores nor releases it:
move it over the source path to go back, or remove it by hand once you are sure. Put back, it is a file
like any other: a later run encodes it again unless `exclude_paths` keeps it out.

Moving a replacement to that name is itself a write into the media directory, and the failure that
strands a replacement is often the same failure that denies the write - a library that has gone
read-only refuses the swap, the move to the held-back name and the record in the job store alike. So a
replacement can end up left at its `*.__transcoding__.*` working path with nothing recorded about it:
`<stem>.__transcoding__.<ext>.holdfast-part`, or `<stem>.__transcoding__.<ext>` where a build before
that suffix existed left it.
holdfast still will not touch it. The stale-temp sweep that reclaims a killed run's half-written encodes
**examines** each one rather than assuming it is disposable: a file at that path whose content is a
finished encode at the target codec, the length of the source beside it, is kept, reported at every
subsequent run, and stepped around when a fresh encode of the same source picks its own working path.
Removing it is your call, not the tool's. A genuinely half-written encode is shorter than its source and
is still swept, exactly as before.

When `container_ext` makes the output's extension differ from the source's, the swap's target is a
**different path** from the source, so a rename that took effect while reporting an error leaves the
replacement *there* rather than at the source path. holdfast follows the file: a parked job records where
it actually is and retains it under the held-back name, and where the source is instead established
untouched the recorded reason names the second file, so a duplicate is never something you have to
notice for yourself (the next scan's collision guard reconciles it).

### Bounding the ledger - `history_retention_rows` (off by default)

The `jobs` table only grows: one terminal row per file holdfast has finished with, for the life of the
install. At library scale that record becomes unbounded, so there is a bound - and it **ships disabled**.

```yaml
history_retention_rows: 0     # the DEFAULT, and what an absent key means: keep every row
# history_retention_rows: 50000   # keep at most 50,000 terminal rows; prune the oldest beyond it
```

With a value `n > 0`, holdfast brings the terminal rows back within `n` **after each scan completes** - no
operator action, no API call, no separate command. A negative or fractional value is a **startup refusal**
naming the key and the value, before the job store is opened.

**A prune cannot be undone, and that is why the default is 0.** Those rows are the record of what holdfast
did to your library *after it deleted your originals*. Nothing recreates them: a later scan re-derives the
file's **current** state instead, so a pruned `done` row for a file still on disk comes back as
`skipped / already-at-target-codec` - proof that the file is at the target codec, not proof that holdfast
put it there. **Export before you bound it** if the record matters to you.

What a prune will never do, whatever you set:

- **It cannot lower the lifetime reclaimed total.** A removed row's contribution to
  `bytes_reclaimed_lifetime` is carried forward durably, in the same transaction that deletes the row, so
  the figure is identical either side of a prune - on the running server *and* after the restart that
  re-reads it from the database. (That second half is where a naive prune fails silently: the server reads
  the total once, at startup, so deleting contributing rows shows a correct figure until the next restart.)
- **It cannot cause a file to be encoded again.** A terminal row is a *decision*, not only a record: it is
  what holds that file out of the encoder on every later scan, and the guards that would re-derive the same
  verdict run under whatever configuration is current. Deleting it therefore hands the file back with no
  recorded verdict at all - which is a re-encode outright for a row parked at `max_failures` (the count was
  the only thing holding it) and for a `skipped / restored-original` row (see below). **So a row is only ever
  removed when the scan listed the directory that file should be in, the file was not there** (gone, or
  replaced by different content), **the directory holds something else and the storage it was on is still
  there** ([storage that goes away](filesystem.md#storage-that-goes-away)). Retention bounds what your library has *finished with*.

  A row whose recorded decision inputs have MOVED is re-opened by the scan whether it was pruned or not -
  that is the point of recording them - but re-opening runs the guards again rather than the encoder, and a
  file that reaches the same verdict reaches it before anything is encoded. Pruning is what removes the
  verdict itself; a configuration change only asks for it again.
- **It cannot take anything the undo window is holding**, and it does not release it either. A retained
  original is a file that is still present, so the `done` row for the swap that produced it is a row the
  prune may not remove - and the retention itself lives in its own table the prune never reads or writes,
  so `holdfast restore` works exactly the same either side of a pass. That also holds for the row a
  restore leaves behind: putting an original back writes a `skipped / restored-original` row, and that row
  is the only thing standing between the rescued bytes and the same gates that passed the encode you just
  rejected, so retention keeps it for as long as the file is there. The two figures stay separate too - a
  prune returns no space, so `bytes_held_by_undo_window` does not move across one.
- **It never touches a media file.** The store records job state and nothing else.

**What that costs you, plainly.** A library that is not churning has one terminal row per file and every
one of them is load-bearing, so **its ledger is bounded by the library and not by `history_retention_rows`,
and a prune pass may remove nothing at all**. The ledger can therefore sit above the bound; the retention
pass logs how many rows it kept, and splits them into the files that are still in the library, the
directories this run could not list, and the files whose absence proves nothing: their folder is empty
or cannot be read, or their storage is not what it was at the start. Rows of that last kind are not
reported on every pass where they are the only ones kept. If your `jobs.db` is large because your library
is large, this key is not the tool for it: that is one row per file you own, and deleting it would cost
you a second lossy generation of the file it describes.

**Known limitations.** The bound is a **row count** only - there is no age-based or per-status policy. It
does not shrink `jobs.db` on disk: pruning bounds the rows, and SQLite reuses the freed pages (there is no
`VACUUM`). Non-terminal rows are never pruned - they are work, not history. Rows under a directory the run
could not list are kept, deliberately and indefinitely: an unmounted subtree looks exactly like a library
you emptied, and pruning on that absence would re-encode the lot when it came back. Rows of files missing
from an empty folder are kept until it holds something. With retention enabled, each pass stats the file
behind each terminal row it examines, on top of the scan that just ran; for one that is missing it looks
at the file once more and, before and after that, at its folder and its storage. And with retention disabled (the default) the table's growth is visible through the
metrics that already exist: `holdfast_queue_depth{state}` is read from the store on every scrape, over every
status including the terminal ones.

### Taking the record elsewhere - `holdfast export`

```bash
holdfast export --config config.yaml                        # newline-delimited JSON on stdout
holdfast export --config config.yaml --out ledger.ndjson    # or to a file
```

Every terminal row, oldest first, one JSON object per line, using **the same field names `/api/history`
publishes for a row** - the export calls that same projection, so the two cannot drift. It is a local,
operator-run read of your own store: no listener, no port, no network surface, and it never writes to the
store it reads.

The file `--out` creates is mode `0600`, like [a new ledger](docker.md#ledger-permissions), because its rows
name the files in your library. To let another account read it, `chmod` it afterwards, or redirect stdout to a
file of your own making.

**"Never writes" is enforced, not promised.** The ledger is opened `mode=ro`, so SQLite itself refuses
every write, and - unlike starting the daemon - the export **does not migrate**. That matters most in the
one situation you would reach for it: around an upgrade. A read that quietly bumped the schema would leave
your ledger unopenable by the holdfast still running against it, because a database from the *future* is a
refusal (see *Schema versioning*). So the rows, the schema and its version are exactly as the export found
them. Upgrading the store stays a deliberate act - `holdfast run` or `holdfast serve`.

**A `null` means "not recorded" here exactly as it does in the API.** An unmeasured VMAF, size or duration
is an explicit `null` and never a `0`, because a VMAF of `0.0` is a *destroyed frame* and a size of `0`
would invent a 100% reclaim. A *measured* zero exports as `0`, and the two stay distinguishable.

Failure is loud and leaves nothing behind. `--out` **refuses to overwrite an existing file** (the export it
would replace may be the only copy of rows a prune has since removed); a destination that cannot be created
or written exits non-zero naming that path with no partial file left; and a job store that is missing,
unreadable, or **at any schema version but this build's** - written by a newer holdfast, or by an older one
this command will not migrate on its way past - exits non-zero naming the store path and writes no export.
An empty ledger is an empty export and **exit 0** - distinguishable from every one of those.

**Known limitations.** The store must be at this build's schema version: export from an older ledger by
starting holdfast once (which migrates it) and exporting after, or by using the holdfast that wrote it.
SQLite needs to create its WAL index beside the database to read it, so the *directory* has to be
writable - exporting straight from a read-only copy of `state_dir` will not work. Run it as the account
holdfast runs as, because a new store is readable by that account only
([docker.md](docker.md#ledger-permissions)). And it is the **job**
ledger only: what the undo window is currently holding is separate state with a lifetime of hours, not a
record of what holdfast did, and `holdfast restore` with no argument is what prints it.

#### Schema versioning

The job store (`<state_dir>/jobs.db`) carries a schema version in SQLite's `PRAGMA user_version` and is
migrated forward on startup, in a transaction per step, so the version and the shape move together or not
at all. **A migration failure is a refusal to start**, never a silent downgrade to a partial schema - and
a database written by a *newer* holdfast is likewise refused rather than opened and quietly written
through a schema that cannot see all of its columns. What to copy before an upgrade, and how to go
back: [upgrading.md](upgrading.md).

**Every step asserts its row counts.** Each step declares what it means to do to each table's row count,
and the migration counts every table before and after the step, inside the same transaction that applies
it and stamps the version. A step whose observed change is anything other than what it declared is
**rolled back and the store does not open**, with an error naming the step, the table, the change it
declared and the change it made. Only one shipped step declares any change at all (the one that seeds the
singleton retention-totals row); every other step declares none, because adding a column or an index moves
no row. Under `run` and `serve` each applied step is also logged as a structured record - the step, the
version it stamps, and each table's count before and after - at `info` when it applied and at `error` only
for a step refused this way.

Migrating is the **daemon's** job, not a reader's: `holdfast export` opens the store read-only and refuses
a version mismatch in **either** direction rather than repairing one, so reading the ledger can never be
what upgrades it. A read-only open applies no step, takes no count and writes nothing to the database file.

**Each record names the schema version that wrote it.** A job ledger row, a retained original and a swap
incident each carry the version in force when the store last wrote them, so a reader holding a record can
tell which build's semantics filled it instead of inferring that from which fields are empty. The column is
nullable with no default and **nothing is backfilled**, which gives a reader three states to keep apart:

- a record carrying **no stamp** was written before the stamp existed. It is presented as exactly that and
  never as a schema version - naming one would be inventing evidence about which build wrote it - and every
  other field of it reads as it always did;
- a record whose stamp is a version in this build's history names that version;
- a record whose stamp is **anything else** - a number past the end of this build's history, a zero or
  negative, or a value that is not a whole number at all - is reported as *unrecognised* and never as this
  build's version. The rest of the record still reads: one unreadable field must not cost the evidence in
  every other one.

The stamp is a property of the record rather than of the job, and it is **not published**: no `/api`
response and no `holdfast export` line carries it, and the shapes documented above are unchanged.

### Observability & host-fair scheduling (`serve`)

- **Prometheus** (`/metrics`, default on): whether it is reachable is governed by `metrics_enable` and by
  nothing else - `server_read_token` does not gate it, and neither does `server_auth_token`. The exposition
  carries counters, a byte total, three histograms and eight gauges, labelled only by outcome, guard, gate,
  state and health result, so it **names no file**; a scrape credential is also the one thing a Prometheus deployment most
  often cannot supply. That premise is a test, so a later metric that labelled a series by path would fail
  the build. Metrics are read-only instrumentation - best-effort, never affecting file handling.

  **The series, what each counts, and what a movement in it means.** Every metric name here is PUBLISHED: a
  rename breaks every dashboard and alert built on it and there is no redirect, so the names do not change
  and a name this build registers without a line in this table fails `make check`.

  | series | what it counts | what a rise or fall means |
  |---|---|---|
  | `holdfast_files_total{outcome}` | files reaching a terminal outcome | the shape of the run. A rise in `failed` or `indeterminate` against a flat `done` is the first thing to look at |
  | `holdfast_skips_total{guard}` | files skipped, by the GUARD that skipped them | which guard is holding files back. A spike in `exotic-pixel-format` or `low-bitrate` after a configuration change says the change was wrong; a rise in `hardlinked` says something started hardlinking your library |
  | `holdfast_failures_total{gate}` | files that FAILED, by the gate or stage that rejected them | which check is rejecting encodes. A rise in `vmaf-chroma` says the encoder or the content changed in a way only the colour planes see; a rise in `size` says this configuration cannot beat the sources it is being given; a rise in `swap` is about the filesystem and not about quality; a rise in `fidelity` says outputs are losing a bit depth, a chroma plane, a colour tag or HDR10 metadata the plan declared, or the closed GOPs `x265_open_gop: false` declared; a rise in `playability` says outputs do not decode from a cold start at a keyframe, or segment by segment, the way players and media servers start them |
  | `holdfast_bytes_reclaimed_total` | bytes of disk reclaimed by successful transcodes | the point of the tool. Flat while `holdfast_files_total{outcome="done"}` climbs means the encodes are barely smaller than their sources |
  | `holdfast_encode_duration_seconds` | wall-clock duration of successful encodes | how long the queue will take. A shift right is a slower encoder, a busier host, or larger sources |
  | `holdfast_vmaf_score` | pooled harmonic-mean VMAF of accepted outputs | the AVERAGE fidelity being accepted. A fall toward `min_vmaf` says the encodes are getting worse and the floor is about to start rejecting them |
  | `holdfast_vmaf_min` | the WORST (sub)sampled frame's VMAF on accepted outputs | whether encodes are locally broken. The mean hides local damage, so a falling worst frame under a steady mean is the signal nothing else carries. Approaching `vmaf_min_pool` (60 by default) means files are about to be rejected |
  | `holdfast_vmaf_chroma` | the worst frame's chroma PSNR, **in dB** (not a 0-100 VMAF) | whether the COLOUR survived. The VMAF model is luma-only, so this is the only series that sees a flattened or desaturated encode. Around 40 dB is healthy; a fall toward `vmaf_min_chroma` (30 dB by default) is colour damage |
  | `holdfast_queue_depth{state}` | jobs in each status, read from the store at scrape time. With `dry_run: false` there is no `would-transcode` state: those rows are counted in `pending`, as they are in the summary | live queue depth and ledger growth. A `pending` that only climbs means work is arriving faster than it is being done |
  | `holdfast_bytes_held_by_undo_window` | bytes the undo window is still HOLDING, read at scrape time | why free space has not gone up. A retained original is a second link to the source's bytes, so reclaimed space is not returned to the filesystem until the window releases it. Falls as originals age out |
  | `holdfast_undo_originals_held_past_window` | retained originals whose undo window has closed and that `undo_retain_until_played` still holds, read at scrape time | how many swaps are waiting on a playback (or the ceiling, or the floor) before their original goes ([docs/undo.md](undo.md#retain-until-played)). Absent unless `undo_retain_until_played` is set |
  | `holdfast_bytes_held_past_undo_window` | the bytes of those originals, read at scrape time | the part of `holdfast_bytes_held_by_undo_window` held only because the retention kept it past the window: the space a playback, the ceiling or `undo_retain_min_free_gb` will return. Absent on the same terms |
  | `holdfast_health_sweep_files_checked_total{result}` | files whose video the library health sweep decoded to the end and recorded, by result (`ok`, `corrupt`, `unreadable`; each pre-created at `0`) | the sweep's progress, and its findings as they arrive. A rise in `corrupt` is damage on disk the encode pipeline never looked for. Flat while a sweep is due means it is waiting on the run window, the load cap or a pause |
  | `holdfast_health_sweep_corrupt_files` | files the newest FINISHED health sweep found corrupt, read at scrape time | the damage the library holds as of that sweep. Absent until a sweep has finished: nobody having looked is not zero. Alert on any rise |
  | `holdfast_health_sweep_unreadable_files` | files the newest finished health sweep could not read at all, and [folders](design/health-sweep.md#unread-folders) counted as one each, read at scrape time | permissions, a non-regular file under a video name, or a file that kept changing. Absent until a sweep has finished |
  | `holdfast_health_sweep_last_completed_timestamp_seconds` | Unix time the newest health sweep finished, read at scrape time | whether the sweep is keeping up. Older than the interval plus a sweep's length means it is not; absent until one has finished |
  | `holdfast_playback_suspect_files` | swapped files whose playback evidence is a suspected stall - recent sessions ending at one point well before the end, on two or more clients or with a resume that got nowhere - read at scrape time through the reporting door | replacements real viewers cannot get through. Alert on any rise: each is named, with the restore command while its original is retained, on `GET /api/playback` and in a `warn` record. Absent unless `playback_source` is set and until a poll has read the history to its end |
  | `holdfast_playback_played_through_files` | swapped files a session has played through since the swap and no stall is suspected in, read at scrape time | context for the figure above: how much of what was swapped has been watched to the end. Absent on the same terms |
  | `holdfast_playback_unresolved_sessions` | sessions the newest successful poll read whose item Tautulli resolved to no single file, read at scrape time | evidence being lost. A few is several versions of one film; all of a poll's sessions, poll after poll, is a Tautulli that cannot reach Plex, and no stall is seen until it can. Absent on the same terms as the two above |
  | `holdfast_playback_history_read_timestamp_seconds` | Unix time the newest poll that read Tautulli's history to its end began, read at scrape time | whether the evidence is current. Older than a few poll intervals means Tautulli is not answering (`GET /api/playback` says how); absent on the same terms |

  The `outcome` label set is `done | skipped | failed | would-transcode | indeterminate |
  applied-despite-error`. **`would-transcode` counts DECISIONS a dry run took, never transcodes that
  happened**: under `dry_run: true` holdfast applies every guard and encodes, swaps and deletes nothing, so
  that series is "how many files a real run would transcode" and not "how many it did". Every one of those
  series is pre-created, so each reads `0` before its first event and an alert can be written against the
  candidate count before the first dry run. Under `dry_run: true` the same value appears as a
  `holdfast_queue_depth{state}` series, where it is counted as itself and **not** inside `probing`: that
  state means claimed and not yet decided. Under `dry_run: false` the gauge has no `would-transcode` state
  and counts those rows inside `pending`, because a run will claim them; the ledger row keeps its status,
  and `holdfast_files_total{outcome="would-transcode"}` is unchanged - it counts the decisions this process
  took, so on a live engine it does not move.

  The `guard` label set is the skip vocabulary enumerated under [the recorded outcome](#the-recorded-outcome---the-proof-a-swap-was-safe),
  plus `unclassified` for a reason this build does not recognise. The `gate` label set is
  `probe | encode | codec | length | size | stream-parity | fidelity | decode | vmaf-mean | vmaf-min | vmaf-chroma |
  vmaf-unmeasured | swap | other | audio | loudness | crop | dolby-vision-record | dolby-vision-rpu | hdr10-plus | dolby-vision-l5 | chapters | playability`, decided where the rejection is made and never read off the failure's
  `reason` text. Both are CLOSED vocabularies pre-created at `0`, which is what lets an alert be written
  before the first such skip or rejection, and what keeps the number of series knowable in advance: a value
  outside the set is counted under its fallback (`unclassified`, `other`) and never becomes a label of its
  own. The per-gate counts always sum to `holdfast_files_total{outcome="failed"}`.

  `holdfast_vmaf_min` and `holdfast_vmaf_chroma` are observed **only where the figure was measured**. A
  remux, a disabled gate and a measurement that failed contribute nothing rather than a `0`: on these two
  series `0` is a destroyed frame and an obliterated colour plane, which is a reading and not an absence.

  The gauges are read from the store **on every scrape**, and they fail independently: a store read that
  fails omits that one gauge from that one scrape, leaves every other series in place, and still answers the
  scrape `200`. The next scrape reads again, and the daemon logs the degraded read at `warn` rather than
  going quiet about it.
- **Playback evidence** (`playback_source: tautulli`, off by default): `serve` reads Tautulli's session
  history and reports a swapped file whose sessions keep ending at one point well before the end as a
  suspected stall, on `GET /api/playback`, the `holdfast_playback_*` gauges and one `warn` record per file,
  with `holdfast restore <path>` while the original is still retained. It restores nothing itself and does
  not move the undo window ([docs/design/playback-evidence.md](design/playback-evidence.md#playback-evidence)).
- **Notifications** (`notify_url`, [shoutrrr](https://shoutrrr.nickfedor.com/)): one service URL fans out to
  ntfy/Discord/Gotify/… - a message per failed file and a per-scan summary. Sends run off the engine's path,
  and a send failure is logged, never crashing the daemon or altering files. An unconfigured key disables it.
  The key carries a **reference** (`notify_url: file:/run/secrets/holdfast-notify-url`), not a URL: the whole
  URL is a credential, and a failure names the key and its reference rather than any part of the destination.
  See [docs/secrets.md](secrets.md).
- **Host-fair scheduling**: a daily `run_window` (`HH:MM-HH:MM`), a per-core `max_load` cap, and an optional
  Tautulli-aware pause (`tautulli_url` plus a `tautulli_api_key` **reference**; `tautulli_pause: false` turns it
  off and keeps Tautulli for playback evidence alone) that holds off while someone
  is streaming.
  Scheduling only ever **delays** new work - it never interrupts an in-flight encode or bypasses a gate, and
  a Tautulli outage **fails open** (never halts transcoding). **Known limitation:** Plex-aware pause needs an
  operator-supplied Tautulli endpoint; otherwise the run-window + load cap are the fairness mechanism.
- **Media-server clients** (`radarr_url`, `sonarr_url`, `plex_url`, `jellyfin_url`, each with a credential
  **reference** and an optional path map; all off by default): after a committed swap each enabled target is
  asked once to rescan the file's directory, and with Plex or Jellyfin enabled a file being played in it is
  held until it stops. They add no
  HTTP endpoint, no response field and no metric: what they did is in the log. See
  [docs/post-swap-hook.md](post-swap-hook.md). The opposite direction - an arr telling holdfast about a file -
  is the webhook intake above, which reads the same `sonarr_path_map` and `radarr_path_map` in reverse.
