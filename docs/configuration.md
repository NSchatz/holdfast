# Configuration

One YAML file says what holdfast may do. `config.example.yaml` has every key with its default and a
comment. This page explains the keys most people meet, by the question they answer. The smallest file
that works is in the [quick start](../README.md#quick-start).

## Where a value comes from

Three layers, the last one to name a key wins:

1. the built-in default;
2. the YAML file;
3. an environment variable named `HOLDFAST_<KEY>`, such as `HOLDFAST_CRF=20`.

On top of them a library folder, a resolution rule or an encode profile can change some keys for
[part of a library](#part-of-a-library).

`holdfast validate --config config.yaml` checks the file and prints, for each library folder, every
value and the layer it came from. Run it after each change.

- **A key or a `HOLDFAST_*` variable that nothing reads refuses to start**, so a typo is found at once, and
  so does [everything else that would be ignored](#what-refuses-to-start).
- **A list goes in brackets, in a variable too**: `HOLDFAST_EXCLUDE_PATHS='["extras", "samples"]'`, and `[]`
  is an empty one. Any other value of a list key is one entry.
- **A credential is never written as its value**, in neither place. It is a reference to a file or a
  command ([docs/secrets.md](secrets.md)).
- **After a change, the files an earlier configuration answered are looked at again** where the answer
  could differ now ([`requeue`](commands.md#requeue)).

<a id="what-refuses-to-start"></a>

## What refuses to start

holdfast replaces originals, so a setting that would not be in force stops it before the first film. Every
command that reads the configuration refuses these, `validate` in the same words as `run` and `serve`:

| Refused | Write instead |
|---|---|
| a key, or a `HOLDFAST_*` variable, that nothing reads | the nearest name, which the message gives. A variable of your own needs another prefix |
| a key with no value, `crf:` | a value, or no line at all. Only `preserve_mtime:` and `x265_open_gop:` read as no line |
| an empty variable, or an empty text on a number or a switch | a value, or nothing at all. An empty credential variable still clears the one in the file |
| a variable with quotes in its value, as the compose line `- HOLDFAST_CRF="20"` gives it | the value without them |
| a fraction or a unit on a whole number, `undo_window_hours: 0.5` | a whole number |
| a list as one text, `4K,TV` | `["4K", "TV"]`. The comma in `**/{Extras,Trailers}` belongs to the pattern and stays |
| a second document below a `---` line in the file | one document |
| an argument that is not a flag, `holdfast run film.mkv` | `--file film.mkv`. Only `restore` and `requeue` read a path |

A text or a list that is meant to be empty is written `""` or `[]` in the file.

The variables that are not keys are `HOLDFAST_FFMPEG`, `HOLDFAST_FFPROBE`, `HOLDFAST_DOVI_TOOL`,
`HOLDFAST_HDR10PLUS_TOOL` and `HOLDFAST_CGROUP_ROOT`. What Kubernetes puts into a pod beside a Service called
`holdfast` is left alone.

<a id="encoders"></a>

## What is encoded, and with what

`encoder` defaults to `cpu` (libx265, HEVC), at `crf: 22`, `preset: slow`, `pixel_format: auto` (the
source's chroma kept, bit depth floored at 10) and `container_ext: source` (the output keeps the source's
container). `svtav1` (AV1) and `x264` (H.264) are the other software encoders.

**An 8-bit film becomes a 10-bit one.** It compresses better, and some browsers, TVs and set-top boxes
cannot play it directly, so a media server converts it on every play. `keep_bit_depth: true` keeps 8 bits
([what each choice costs](profiles.md#keep-bit-depth)). Decide before the first big run: a film that has
been re-encoded is in the target codec and is not taken again.

A file is taken only where re-encoding can pay: a source below `min_bitrate_kbps: 2500` is skipped, as is
one with more than one hard link (`skip_hardlinked: true`). The replacement keeps the source's modification
time (`preserve_mtime: true`).

A failure that would come out the same again, such as a copy that is not smaller, is not repeated. One a
later attempt could answer differently is tried `max_failures: 3` times. Then the file is **parked**, and it
stays parked, whatever you change or repair, until [`holdfast requeue --failed`](commands.md#requeue) or
until the file itself changes.

Every job's encode is declared once, as a plan the command line and every gate read
([docs/design/encode-plan.md](design/encode-plan.md#encode-plan)). The plan names
[the pixel format the encoder is handed](design/encode-plan.md#explicit-pixel-format) from the encoder's
own list, and the output replaces its source only when it carries what the plan declares.

<a id="open-gop"></a>

**For a library a media server streams, set `x265_open_gop: false`.** Every keyframe is then a place where
a player, a seek or an HLS/DASH segmenter can start decoding without dropping pictures
([docs/design/encode-plan.md](design/encode-plan.md#gop)), and the fidelity gate holds each output to it
([closed GOPs](design/encode-plan.md#closed-gop)). The key is unset by default: nothing is passed and
libx265 keeps its own default, open GOPs, so an existing configuration's command line and profile digest do
not move. [The key](profiles.md#x265-open-gop) applies to what libx265 encodes.

<a id="hardware"></a>

## Hardware encoders

Hardware is faster and gives a larger file for the same quality. It is opt-in, and none runs on a guess.
`nvenc`, `qsv`, `vaapi` and `amf` write HEVC, and each has an H.264 and an AV1 sibling (`h264_nvenc`,
`av1_qsv` and the rest: [docs/profiles.md](profiles.md)). At start, every encoder the configuration can
reach is put through [a real encode at each bit depth](design/hardware.md#probe), on
[the render node this host assigned it](design/hardware.md#detection), and one that does not come out
faithful is not used. Four keys decide the rest, each off or absent by default:

- **`encoder: auto`** chooses per job the first HEVC hardware encoder that passed the probe, in the
  order `nvenc`, `qsv`, `vaapi`, `amf` ([docs/design/hardware.md](design/hardware.md#auto)). It is never the
  default: a configuration that does not say `auto` runs exactly the encoder it names.
- **`hw_fallback`** (default `skip`) decides a job whose hardware is missing or fails: `skip` leaves the
  source as it is, and `software` hands it to the software encoder of the same codec. Nothing falls back to
  the CPU unless a root says so ([docs/design/hardware.md](design/hardware.md#fallback)).
- **`hw_decode`** (default `software`) may be set to `hardware` to decode on the encoder's vendor hardware.
  Every frame comes back to system memory first, so the filters, the encoder and every gate see the frames
  a software decode would ([docs/design/hardware.md](design/hardware.md#decode)).
- **`quality.<encoder>`** sets a hardware encoder's quality on that encoder's own scale. Absent, the job's
  `crf` is passed ([docs/design/encode-plan.md](design/encode-plan.md#encoder-quality),
  [docs/profiles.md](profiles.md)).

`amf` is refused at start in the container image, which cannot carry AMD's runtime, and works on a host
install. On AMD hardware the image runs `vaapi` ([docs/design/hardware.md](design/hardware.md#amf)). CI has
no GPU, so every hardware path is proven there on stand-ins; the evidence from a real device is a redacted
[hardware report](hardware-reports.md). Passing a GPU to the container:
[docs/docker.md](docker.md#gpu-passthrough).

<a id="part-of-a-library"></a>

## Settings for part of a library

- `encode_profiles` overrides the top-level encode settings per job. The list is ordered, and the first
  profile whose `match` glob selects a source wins. A `match` with a `/` in it is weighed against the file's
  whole path, and an `exclude_paths` pattern against the path below the library folder: `**/4K/**` in the one
  and `4K` in the other name the same folder.
- `bitrate_kbps` swaps the quality target for a target bitrate.
- `exclude_paths` and `include_paths` say which paths under a root holdfast may touch at all. Both default
  to empty, and exclude wins over include.

None of them is reachable from a flag: **[docs/profiles.md](profiles.md)**.

`scratch_dir` moves the encode's **working file** elsewhere and nothing else. The accepted result is still
copied back beside the source and finalized by the same atomic rename: **[docs/scratch.md](scratch.md)**.

<a id="how-much-and-when"></a>

## How much runs at once, and when

`workers` (default `1`) is how many files are in flight. `workers: auto` sizes the pool once, at load, from
the CPU quota the process really has: `max(1, floor(quota / cores_per_worker))`, with `cores_per_worker`
defaulting to `16`. `x265_cpus` (default `0`) leaves one libx265 encode sized from the same quota, and the
quality gate's threads are divided across the gates that may score at once
([docs/design/quality-gate.md](design/quality-gate.md#gate-threading)). An encode that grows toward the
container's memory limit fails fast instead of sitting at the limit
([docs/encode-memory.md](encode-memory.md)), and one whose ffmpeg has done nothing at all for 30 minutes is
ended and its job fails ([docs/encode-stall.md](encode-stall.md)). How these meet a container's `cpus:`
limit: **[docs/docker.md](docker.md#workers-cpus-and-max-load)**.

**When `serve` looks for work.** It scans once at start and on demand. `scan_interval_sec` (default `0`)
adds a rescan every that many seconds. A library root carrying `watch: true` (absent, so off, by default)
also offers a new file as soon as its size has held still for `watch_settle_sec` (default `60`), through the
same guards, gates and swap as a scanned one ([docs/profiles.md](profiles.md)).

**Three ways to keep the host free**, all off by default: a daily `run_window` (unset: always), a per-core
load cap `max_load` (`0`: none), and a pause while Tautulli reports an active stream (`tautulli_url` with a
`tautulli_api_key` reference; unset; `tautulli_pause: false` keeps Tautulli for playback evidence without the
pause). They hold back new files and never interrupt an encode in flight.

**Set `scan_interval_sec` with any of the three.** When one of them says stop, the scan in progress ends, and
the files it did not hand out wait for the *next scan*. With `scan_interval_sec: 0` there is none until you ask
for one or restart. A `serve` that starts outside its `run_window` then does nothing, also once the window
opens. The [undo window](commands.md#restore) needs an interval too: the originals it holds are released at
the start of a scan.

Prometheus metrics are on (`metrics_enable: true`, at `/metrics`), and notifications are off until
`notify_url` carries a reference ([docs/api-reference.md](api-reference.md)).

<a id="queue-order"></a>

## The order files are offered in

`queue_order` picks which candidate a scan offers its workers first: `path` (the default, the library's own
traversal, the only order that streams), `largest`, `smallest`, `newest`, `oldest`, or
[`savings_per_hour`](design/queue-order.md#savings-per-hour): the source whose encode is estimated to reclaim
the most bytes per hour of encode plus verify work. That last one probes every candidate not already decided
once before the first is offered. Its estimate is an ordering key and nothing more. It is published nowhere,
in keeping with there being no estimated saving per file.

A [`priority`](design/queue-order.md#priority) on a library root, a resolution rule or an encode profile (a
whole number from -1000 to 1000, default `0`) orders ahead of it, higher first. Both decide **sequence only**:
never which files are offered, never any guard, gate or recorded decision input, so changing either re-opens
no row. **[docs/design/queue-order.md](design/queue-order.md#queue-order)** has the reasoning.
