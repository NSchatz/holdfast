# The tools that work this ground

*Every claim about another tool on this page was read in that project's own source, documentation,
licence or issue tracker, at Tdarr 3.14.00, Alchemist 1.0.0, Optimisarr 0.2.31, FileFlows 26.12 and
Unmanic 0.4.1. Other tools move: re-check before you choose.*

<a id="tdarr"></a>

## Tdarr, which holdfast was written to replace

- **Licence.** Tdarr is distributed under an
  [EULA](https://github.com/HaveAGitGat/Tdarr/blob/master/LICENSE.md) in three tiers - Personal Free,
  Personal Subscription, and Business Subscription & Trial - which prohibits redistribution and reverse
  engineering without Tdarr's explicit permission. holdfast is AGPL-3.0.
- **Configuration.** Tdarr is configured in its web UI, and it keeps that configuration in its own
  database, with backups and an export for flows. holdfast's configuration is one YAML file you can
  review and keep in git.
- **When the new file is checked.** Tdarr's own health check runs **after** the new file has taken the
  original's place ([#355](https://github.com/HaveAGitGat/Tdarr/issues/355)). In
  [#1478](https://github.com/HaveAGitGat/Tdarr/issues/1478), on 3.00.00, ffmpeg wrote a file with no
  video, exited 0, and the original was deleted seconds before the check failed. A flow can check first:
  a [Run Health Check](https://docs.tdarr.io/docs/plugins/flow-plugins/index/video/Run%20Health%20Check)
  step can stand before *Replace Original File*. You have to build that in, because no flow template
  Tdarr ships does. In holdfast the checks come before the swap, and there is no setting that moves them.

What carries over and what does not is in [migration.md](migration.md#from-tdarr).

## We are not the only tool that verifies before it replaces

Two other open-source tools do. If you are choosing between us, choose on the differences, which do not
all run one way.

<a id="optimisarr"></a>

[**Optimisarr**](https://github.com/Jellman86/optimisarr) (GPL-3.0, .NET with a web UI) "transcodes them
to reduce storage use, verifies the result, and only then replaces the original". It calls itself
early-stage software. **It is the more cautious of the two about your original:**

- A new installation starts in dry-run, a finished encode waits until you press *Replace*, and a replaced
  original goes to a quarantine folder from which you can roll back until you approve its removal.
  holdfast replaces by itself once every gate has passed, and that is final unless `undo_window_hours`
  is set ([undo.md](undo.md)).
- For a new video library it encodes short samples first and picks the setting that reaches the wanted
  VMAF score, and it retries once at a higher quality when the full encode misses it. holdfast encodes
  each film once at the quality you configured, and refuses the result when it misses the floor.
- It also takes audio and image files. holdfast takes video files only.

[**Alchemist**](https://github.com/bybrooklyn/alchemist) (AGPL-3.0, Rust) "never overwrites anything
until the new file passes its quality checks", and it ships its own *Migrate from Tdarr* guide.

- **By default it keeps your original** (`delete_source = false`) and writes the new file beside it, as
  `<name>-alchemist.mkv`. holdfast replaces it.
- **Its VMAF check is off by default** (`enable_vmaf = false`), and a VMAF run that fails is a warning.
  In holdfast it is on by default, and a score that cannot be measured refuses the replacement.

**Where Alchemist is ahead.** Three capabilities, each of which holdfast only half has, said plainly
rather than left out:

- **Audio stream rules** - commentary stripping, language filtering, default-track retention. holdfast
  half has this: a root keeps audio and subtitle streams by language and can drop the tracks the
  container marks as commentary (`audio_languages`, `subtitle_languages`, `keep_commentary` -
  [profiles.md](profiles.md#stream-selection)). `default_audio_language` names the language whose
  first kept audio track that is neither commentary nor re-encoded is made the default one.
  Without it, or where no kept track is in that language, a selection which drops the default
  track marks the first kept track of that type that is not commentary as the default instead,
  and every other track keeps the default flag the source gave it (ffmpeg is not left to add
  one). There is no default-track rule by language for subtitles.
  What it keeps is stream-copied unless a root asks otherwise: a lossless track can be re-encoded, a
  stereo track added beside a surround one, and both normalised to EBU R 128, every one of those keys
  off by default and each transformed track behind gates of its own
  ([profiles.md](profiles.md#audio), [design/audio.md](design/audio.md#audio-gates)).
- **Named API tokens with access classes** - read-only, webhook and full access. holdfast half has
  this: four credentials at four access levels, `server_read_token` for the read endpoints,
  `server_auth_token` for control, `webhook_token`, which may only enqueue a file through the
  Sonarr/Radarr webhook intake, and `node_token`, which may only lease and upload as a worker node
  ([api-reference.md](api-reference.md)). They are four fixed keys, not named tokens an operator
  mints.
- **Automatic hardware selection with CPU fallback** across NVIDIA, Intel, AMD and Apple. holdfast half
  has this, and deliberately no more by default: `encoder: auto` chooses per job among the NVIDIA,
  Intel and AMD HEVC encoders that passed a real encode on this host at start
  ([design/hardware.md](design/hardware.md#auto)), it is opt-in, and a job whose hardware is missing
  or fails is left alone unless its root says `hw_fallback: software`
  ([design/hardware.md](design/hardware.md#fallback)). It has no Apple encoder.

**What both have, each in its own way:**

- **Per-library profiles**, giving movies, TV and home videos different behaviour per library. In
  holdfast a library root carries its own encoder, gates, stream selection, audio, crop, subtitle
  sidecars, queue priority and watch, and a resolution band inside it or a path glob overrides part
  of that ([profiles.md](profiles.md)).
- **An off-peak scheduler with a priority queue.** holdfast has a daily `run_window`, a per-core load
  cap, a `queue_order` (path, largest, smallest, newest, oldest, or the most bytes saved per hour of
  work) and a `priority` on a root, a rule or a profile that orders ahead of it
  ([design/queue-order.md](design/queue-order.md#priority)).
- **A Sonarr/Radarr webhook** behind a token that can do nothing else, with container path
  translations. holdfast's is the native intake in
  [docker.md](docker.md#telling-holdfast-about-one-file-sonarr--radarr).

## Two pipeline tools

Both are described from their own pages and source and nothing else - no ranking, no popularity.

[**FileFlows**](https://fileflows.com/) designs, schedules and runs automated file-processing pipelines
from a single server up to a distributed cluster, offloading tasks to multiple nodes, and transcodes to
AV1, HEVC or H.264 with hardware acceleration, VMAF-optimized encoding and Dolby Vision support. Its own
site offers a free tier and carries a pricing page, so "free" there names a tier and not the product.
Whether the new file is checked before it takes the original's place is up to the flow you build: a
health check and comparisons of duration and size are elements you can put in it.

[**Unmanic**](https://github.com/Unmanic/unmanic) (GPL-3.0, Python, plugin-based, with a web UI) calls
itself a library optimiser: it converts a library into a single uniform format, manages file movements
based on timestamps, and runs custom commands against a file based on its size. It monitors files and
directories, so a modified or newly added file is tested against its configured presets again. Its own
code replaces a file once the job ended without an error and the copy worked, and does not look at the
content of the new file; a plugin can add a check.

Where those pages name a web UI, nodes, hardware encoding or Dolby Vision, holdfast has its own answer
to each, described here from holdfast's side only and left for the reader to compare: an embedded web
UI that shows and drives only what the JSON API offers ([design/web-ui.md](design/web-ui.md#views)), worker nodes whose output is only ever a
candidate the server's own gates decide ([design/nodes.md](design/nodes.md#leases)), hardware
encoders that run only after a real encode came out faithful
([design/hardware.md](design/hardware.md#probe)), Dolby Vision profile 8.1 and HDR10+ carried through
libx265 ([design/dynamic-hdr.md](design/dynamic-hdr.md#dynamic-hdr)), and a report-only library
health sweep ([design/health-sweep.md](design/health-sweep.md#health-sweep)).

<a id="differentiator-gate"></a>

## What holdfast claims for itself

Its verify gate is **default-on**, **layered** and **fails closed**. Layered means every layer runs
rather than the first one that answers: structural parity (codec, duration, packets, per-type stream counts,
strictly-smaller), output fidelity (the bit depth, chroma, colour tags and HDR10 metadata the job's
plan declares - [design/encode-plan.md](design/encode-plan.md#fidelity)), full decode-integrity, and
three VMAF floors - the mean (`min_vmaf`), the worst
frame (`vmaf_min_pool`) and chroma (`vmaf_min_chroma`, which the luma-only VMAF model cannot see at
all). Fails closed means an output that cannot be measured is rejected rather than assumed good: an
ffmpeg without libvmaf stops the tool instead of quietly downgrading the gate, and a score that could
not be produced is never read as a score that passed. Every transformation holdfast makes on request -
audio, crop, subtitle sidecars, dynamic HDR, an encode on a worker node - adds checks of its own in front
of the same swap and removes none. That is the whole claim. It is about holdfast alone, and it is not
"the only one that checks".
