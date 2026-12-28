# The commands

What each command does, and whether it can change a film. The safe order for a first run is in the
[quick start](../README.md#quick-start). `holdfast <command> -h` prints a command's flags.

| Command | What it does | Can it change a film? |
|---|---|---|
| `validate` | checks the configuration, and prints every value and where it came from | no |
| `analyze` | counts what is in the library: files, sizes, codecs. `--health` also decodes every video and lists what does not decode | no, it only reads |
| `plan` | [what a run would do](#plan-versus-dry-run) with this configuration | no, it only reads |
| `run` | [one pass](#run) over the library, one film or a handful, then exits | **yes** |
| `serve` | [scans, encodes and swaps](#serve) until you stop it, with the web UI and the API | **yes** |
| `worker` | encodes for a `serve` on [another machine](features.md#worker-nodes) | no, the server swaps |
| `restore` | lists the originals [the undo window](#restore) holds, or puts one back | **yes**, it puts the original back |
| `requeue` | offers a file again that holdfast [has already answered](#requeue) | no, the next run may |
| `reroot` | carries the ledger along when [a library moves](#reroot) to a new path | no |
| `resolve` | settles a job whose swap [nobody could confirm](api-reference.md#when-holdfast-cannot-tell-what-the-swap-did-indeterminate---and-how-you-get-out-of-it) | only what you tell it to |
| `export` | writes [the record](#the-record), every done, skipped and failed file, as NDJSON | no |
| `version` | prints the version | no |

**Use one process per `state_dir`.** Do not start a `run` while `serve` is up on the same one
([why](docker.md#one-process-per-state_dir)). `restore` is made to be used beside a running `serve`.

`run` and `serve` need `ffmpeg` and `ffprobe` on `PATH` (or `HOLDFAST_FFMPEG` and `HOLDFAST_FFPROBE`), and
exit non-zero if they are missing. Use a build with **libx265** and **libvmaf**. A distro ffmpeg typically
lacks the latter, which is why [the image](docker.md) carries its own.

<a id="plan-versus-dry-run"></a>

## `plan`, and how it differs from `dry_run`

`dry_run` is a full daemon pass that probes, guards and **records a terminal row per file it decided**
without encoding anything: a record of what THAT RUN decided, written into the ledger. `holdfast plan` is a
read that walks the configured coverage set, runs every skip guard and reports what a run would do. It
**claims nothing and writes nothing**: not a job row, not a ledger row, not a byte anywhere. So
`dry_run is a full daemon pass` and `plan is a read`: neither is an alias for the other, and a caller
invoking one never gets the other's observable effect.

```
holdfast plan --config config.yaml            # eligible files, eligible bytes, and which guard skipped the rest
holdfast plan --config config.yaml --json     # the same plan as one JSON document on stdout
```

`plan` counts files and does not name them. To see the names, set `dry_run: true` and use `run`: the log has
a line for each file it would transcode. Every skip token this build records has a row in
**[the guard table](api-reference.md#skip-guards)**.

Per library root, `plan` also publishes that root's **scope** (`roots` in the JSON document):

- the `exclude_paths` and `include_paths` in force for it;
- the whole source-named `library` under it before any filter;
- what a path filter kept out (`excluded_by_path_filter`), and what a parked job's record held back
  (`held_back_by_record`);
- what is `covered` and `eligible` after them;
- the directories it read and could not read.

So "how big is this library, and how much of it will holdfast consider" has one answer with the difference
named. A directory an exclude pattern reaches whole is not listed at all, so the files beneath it are in no
figure, and it is counted among the directories not read. No reclaim is projected per root.
`holdfast analyze` withholds a filtered file from its sources under the mechanism `path filter`, so the two
commands agree.

`plan` also names every `exclude_paths`, `include_paths` and `encode_profiles` pattern that matched nothing in
the library (`unmatched_patterns` in the JSON document). A folder such a pattern was meant to protect is not
protected: [a pattern that matched nothing](profiles.md#unmatched-patterns).

The reclaim figure is an **estimate and says so wherever it appears**. It is derived from the size ratios of
encodes **this install has already completed**, and published with the sample size and the spread it came
from. On an install that has never completed one it is **refused outright with the reason**, rather than
emitted as a zero or borrowed from somebody else's average. A refused projection still exits `0`, because the
report was produced. There is deliberately no estimated saving per file and no predicted VMAF: a
library-scale ratio printed against one file reads as a measurement of that file, and nothing here has looked
inside it.

<a id="run"></a>

## `run`: one film, a handful, or everything

`holdfast run` makes one pass over the library and exits. Three bounds make it smaller for a first pass. They
narrow the run and weaken nothing: every guard, gate and swap is the same.

| Flag | What it does |
|---|---|
| `--file <path>` | carries exactly one file to a terminal outcome |
| `--limit <n>` | stops offering files once *n* have reached a terminal outcome. A skip counts |
| `--limit-encodes <n>` | stops once *n* have reached an encode. A skip does not count |

`--queue-order` overrides [the configured order](configuration.md#queue-order) for that run alone.

**A film is named with `--file`, never as a bare path.** Without any of the three bounds `run` takes the whole
library.

Exit codes: `0` the run finished, and every file it offered has an outcome in the ledger, a rejected encode
included; `1` holdfast could not run; `2` the command line was wrong; `3` `--file` named a path this
configuration would never act on, and nothing was touched.

Stopping a run is safe. On `SIGTERM` or Ctrl-C the encode in progress ends, its working file is removed and the
source is as it was. The next run takes the file from the start.

<a id="restore"></a>

## `restore`: the undo window

The swap is the one irreversible thing holdfast does, and every gate in front of it is an **estimate**. The
delete is not. `undo_window_hours` buys a bounded period in which a swap can be walked back. It is **off by
default**: at `0` a swap is **FINAL**, and startup says so.

```
holdfast restore --config config.yaml                       # what is held, and for how long
holdfast restore --config config.yaml /media/tv/ep.mkv      # put that original back
```

The original is kept by a second **hard link**, so retention costs **no space at the moment it is taken**. But
the space a swap reclaimed **does not come back until the window closes**, which for a first library pass means
holding every original it replaced. So the API reports `bytes_held_by_undo_window` **separately** from the
reclaimed totals. A source whose original cannot be retained is **skipped, not swapped**, and a restore refuses
rather than overwrite a file that has changed since the swap. How to turn the window on and off, what it costs,
when it closes and what it deliberately does not offer: **[docs/undo.md](undo.md)**.

<a id="requeue"></a>

## `requeue`: edit the YAML and the tool obeys

A terminal row is an **answer computed from configuration**, and only for the configuration it was computed
under. Each records the values the guard that wrote it read, and a scan **re-opens** one whose values have
moved. So lowering `min_bitrate_kbps` or changing the target codec reaches the files a previous configuration
answered. An edit to a key no guard read reaches nothing, and re-opening is not re-encoding.

`holdfast requeue` is the LOCAL lever for the rest: one path, every row one guard skipped
(`--guard low-bitrate`), or every file parked after its attempts ran out (`--failed`). Use `--failed` after you
have corrected what made them fail, such as the permissions of a folder:
**[docs/requeue.md](requeue.md)**.

<a id="reroot"></a>

## `reroot`: moving a library

Every path the ledger records names the root it was recorded under. So mounting the same files at a new path
strands every row under the old one: decided files are decided again, deterministic failures are encoded and
fail again, and retained originals fall out of the undo window's reach. With holdfast stopped and
`library_roots` edited, `holdfast reroot --from <old> --to <new>` rewrites them in one transaction, after
checking that the new root is the same files moved, not a copy (files replaced since are carried as recorded).
Without `--apply` it only reports: **[docs/reroot.md](reroot.md)**.

<a id="serve"></a>

## `serve`: the web UI and the API

`holdfast serve` scans the library at once when it starts, and again
[on the interval you set](configuration.md#how-much-and-when). It runs a REST API with an
[SSE](https://developer.mozilla.org/docs/Web/API/Server-sent_events) live stream, and **the web UI is embedded
in the binary and served at `/` to a browser** ([docs/design/web-ui.md](design/web-ui.md#embed); it is built by
[one pinned toolchain](design/web-ui.md#toolchain)). There is no key that turns it on or off: it is part of
`serve`, on the same `server_addr` (default `127.0.0.1:8080`).

The web UI shows the summary and savings, the queue with each file's priority, the history with status filters
and paging, the health sweep's results and the worker nodes. It drives the controls the API already offers and
no others ([the controls](design/web-ui.md#controls)): pause, resume, a library scan, a scan of named paths and
the withheld paths, with a token [held in the page's memory only](design/web-ui.md#token). **The HTTP JSON API
remains the full interface**: the web UI calls nothing a script cannot, and every request to the root path that
does not ask for HTML gets the plain-text page naming the endpoints
([the views](design/web-ui.md#views), [the two representations of `/`](design/web-ui.md#root)).

It is a **read-and-control** surface on top of the engine: the YAML file stays the source of truth and the
SQLite store stays the source of job state. The API can only **read the store, start a scan, withhold a path,
and pause or resume the feeding of new files**. It never touches a media file. The one route group that carries
media bytes is the worker-node lease protocol under `/api/node/v1`, which is closed until `node_token` is set
and takes no other token. There a node's upload lands in a working file the server named, as a candidate the
server's own gates and rename then decide ([worker nodes](features.md#worker-nodes)).

Every endpoint, what it answers and which of them need a token: **[docs/api-reference.md](api-reference.md)**.

**Who can reach it.**

- The server **binds `127.0.0.1` by default**. With `server_read_token` unset, the shipped default, that bind is
  the whole of what protects the read endpoints, so a reverse proxy in front of them is the only barrier there
  is. Set the token and the `/api` reads (`summary`, `queue`, `history`, `events`, `health`, `playback`,
  `nodes`) require a bearer token of their own, which makes the proxy defence in depth instead. It does **not**
  gate the root path or `/metrics`, neither of which carries a library datum. **Read
  [the reverse-proxy section](docker.md#reverse-proxy-posture) before you give holdfast a hostname.**
- The endpoints that change something require a bearer token, reached **by reference**
  (`server_auth_token: file:/run/secrets/holdfast-token`; a literal token there, or in
  `HOLDFAST_SERVER_AUTH_TOKEN`, refuses to start: [docs/secrets.md](secrets.md)). They are **disabled entirely
  when no token is configured**.
- The Sonarr/Radarr webhook intake takes a third credential of its own (`webhook_token`) that authorises nothing
  else, and is likewise disabled without it.
- Pause only ever *delays* work. It never interrupts an encode or the atomic swap.
- `holdfast quiet` does the same for 2 hours without a token, and the process name says when nothing is at work any
  more, so a stop interrupts nothing: **[docs/quiet.md](quiet.md)**.

**Known limitation:** four single-value credentials (read, control, webhook, node) and no per-user accounts. The
queue and history endpoints are capped at the most recent rows, not the whole ledger. They say what they were
capped *against*, and `holdfast export` writes every done, skipped and failed row there is.

<a id="the-record"></a>

## The record, and what to read for it

A terminal job carries the evidence the engine used to decide, so a swap can be audited after the fact instead
of trusted: which gate refused an output, which guard skipped a file, which encoder ran, the VMAF mean AND worst
frame, the model and pixel format both streams were converted to before scoring, and the chroma measurement that
says whether the COLOUR survived.

An in-flight job reports how far it has got. The whole-ledger figures say what they are computed over and mark
what they cannot cover: a figure that could not be read is `null`, never a zero
([docs/design/ledger-totals.md](design/ledger-totals.md#null-is-not-zero)). The ledger can be bounded
(`history_retention_rows`, off by default) and exported (`holdfast export`).

Every field, every figure and the exact semantics: **[docs/api-reference.md](api-reference.md)**.
