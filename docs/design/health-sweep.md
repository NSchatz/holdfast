# Health sweep

What the library health sweep does, what it never does, and why it is shaped the way it is.
This document is that argument's single home: the [design index](README.md) names the rule and links here rather
than restating it. The keys are described in [`docs/profiles.md`](../profiles.md#health-sweep);
the code is `internal/health`, the engine's half is `internal/engine/healthsources.go`, and the
daemon's wiring is `cmd/holdfast/healthsweep.go`.

## The rule

<a id="health-sweep"></a>

**The health sweep reads every source and reports; it never moves, renames, deletes or repairs a
file.** Under `holdfast serve`, with `health_sweep_interval_hours` above 0, it decodes the video of
every source the enumeration offers to its end, once per interval, and records for each file `ok`,
`corrupt` or `unreadable` with the reason. The record is the whole of its output: the ledger,
`GET /api/health`, the `holdfast_health_sweep_*` metrics and one notification per sweep that
found a problem. With the key at 0 (the default) none of this runs and nothing is decoded.

The owner chose report-only (decision T29). Quarantine and a repair re-encode were considered and
not chosen, and neither is built: a file the sweep found damaged is an operator's decision, and a
tool that moved or rewrote it on the strength of a decode would be acting on a guess about the
cause. No route of the read API acts on a finding, and there is no command that does either.

## What "report-only" means here

The sweep holds no handle that can write a library file. Each check is three reads:

1. `stat` of the path - its size and modification time are the fingerprint the result is keyed
   against.
2. `open` for reading, closed at once - so a file this process may not read is reported
   `unreadable` rather than handed to ffmpeg and reported `corrupt`.
3. ffmpeg's decode to the null muxer, with the input named through the `file:` protocol. The
   null muxer writes nothing, and `-nostdin` keeps ffmpeg off the terminal.

Nothing is created beside a source: no temp, no sidecar, no marker. The ledger rows live in the
state directory, which is never under a library root. A read can move a file's access time where
the mount records one; that is the kernel's bookkeeping of a read, not a write by holdfast, and
it is why the proof below compares the modification time and not the access time.

The proof is `TestHealthSweep_IsReportOnly_NoFileMovedRenamedOrDeleted` in `internal/health`. It
builds a synthetic library (lavfi clips, a truncated copy, a copy with its middle overwritten, a
zero-byte file, a text file under a video name, a FIFO and a subdirectory), snapshots every
entry's name, size, modification time, mode, inode and sha256, sweeps it through the pinned
ffmpeg, and asserts the two snapshots are identical and that each file was classified as it
should be.

## What it decodes, and how it classifies

<a id="which-files"></a>

The sweep reads exactly the set a scan would offer: it is the engine's own enumeration
(`HealthSources`), so the path filters (`exclude_paths`, `include_paths`), the retention area,
the work-in-progress names and the record-based hold-backs apply to it as they apply to a scan.
A file a filter keeps out of the pipeline is kept out of the sweep.

The decode is the one `holdfast analyze --health` and the engine's decode-integrity gate run:
every video stream (`-map 0:v`) to the null muxer with `-xerror -err_detect +explode`, so a
concealable decode error fails the file instead of being hidden. Audio streams are demuxed and
not decoded.

<a id="classify"></a>

| Result | When |
| --- | --- |
| `ok` | ffmpeg exited 0 and printed no error. |
| `corrupt` | ffmpeg ran and either exited non-zero or printed an error. The reason is the last line it printed. |
| `unreadable` | The path could not be stat'd or opened for reading, is not a regular file (a FIFO is never opened: opening one for reading blocks), or its fingerprint moved during the decode twice in a row. |

The `corrupt` reading is stricter than the gate's on one point, deliberately. A truncated file
decodes up to where its bytes stop, prints `File ended prematurely` and exits 0. The encode-side
gate has length and packet checks of its own for that; the sweep has nothing else, so an error
ffmpeg prints is a failed file even when it exits 0. A false positive costs a line in a report.

A verdict is about one set of bytes. The fingerprint is taken again after the decode and, if it
moved, the file is decoded once more; a file that changes under both attempts is `unreadable`,
never `ok`. A file gone between the listing and the check is not recorded: there is nothing
there to report on. Neither is a file that is gone or fails while its storage is away: see
[storage that goes away](#storage-away).

No verdict is not a verdict. If ffmpeg cannot be started, or the daemon is stopping, nothing is
recorded for that file, the sweep stays unfinished, and it resumes at the next attempt.

## Scheduling, and its place below encodes

<a id="schedule"></a>

A sweep is due `health_sweep_interval_hours` after the previous one FINISHED, read from the
ledger, so a restart neither resets the interval nor forgets a sweep it interrupted. With no
sweep recorded, the first is due as soon as the daemon starts. The daemon asks once a minute
(ASSUMED fine-grained enough for an interval in hours and a window in minutes).

The sweep is lower in importance than an encode, and is wired to be:

- **It starts no decode the encode workers would not start.** Before every decode it asks the
  operator's pause and then the host-fair scheduler: the run window (`run_window`), the load cap
  (`max_load`) and the streaming pause (Tautulli). While any says no, it starts nothing new; a
  decode already running finishes, as an encode in flight does. A sweep that falls due outside
  the window opens no ledger row until the window opens, and one that crosses the window's end
  continues from the same file when it opens again.
- **It is small by default.** `health_sweep_workers` decodes run at once, one by default, at
  most 16.
- **It runs at the lowest CPU priority.** Each decode is set to nice 19 as it starts, so where
  an encode and a decode compete for the CPU the encode is favoured (the behaviour of nice(2),
  https://man7.org/linux/man-pages/man2/nice.2.html, read 2026-10-01). How much an encode loses
  to a niced decode on a given host is not measured here (ASSUMED).

It runs beside the encode workers rather than only between scans, because a library under
conversion may never be idle and a sweep that waited for idleness might never run. The
interactions an operator should know:

- A decode adds to the host's load average whatever its priority. With `max_load` set, a sweep
  decode counts toward the cap, so it can delay the next encode start. Keep
  `health_sweep_workers` at 1 on a host near its cap.
- A decode reads every byte of a file. On a spinning disk shared with encodes, it competes for
  the disk's bandwidth; the priority above is CPU priority only.

## Resuming

<a id="resume"></a>

Progress is in the ledger, schema v24: one `health_sweeps` row per sweep (started, finished,
and its counts once finished) and one `health_checks` row per file it checked, keyed by sweep and
path, carrying the size and modification time it was checked against, the time, the result and
the reason. A restart mid-sweep resumes the same sweep: a file already checked in it is skipped
while its size and modification time still match, and decoded again if either moved. A sweep is
finished only when the enumeration has been exhausted with every offered file checked and no
library storage was [away](#storage-away) while it ran.

When a new sweep starts, the per-file checks of every sweep older than the newest finished one
are dropped, so the ledger holds the sweep under way and the last finished one and does not grow
with every interval. The sweep rows, with their counts, are kept.

<a id="storage-away"></a>

### Storage that goes away

A mount that goes away leaves an empty mountpoint, so a sweep over it would find few files or
none, finish, and stand as the library's health; the next one would then drop the last full
results. So **a sweep does not finish while library storage is away.** Whether it is away is
asked of the same guard that keeps ledger rows and undo records
([what counts as away](../filesystem.md#storage-that-goes-away)), as each directory is listed and
again for each file that is gone or fails.

With part of the library away, the report shows both halves for what they are:

- `last_completed`, and the metrics that describe it, stay the last sweep that saw everything.
- `current` holds the sweep under way. It checks every file it can reach, so damage on the storage
  that is present is listed there. A file it could not reach is in neither its counts nor its
  problems: missing storage is not a damaged file.
- `state` is `waiting` once only the missing part is left, and `waiting` names the path and why.

While it waits it looks at the missing paths once a minute and does not walk the library. When the
storage is back the same sweep reads the library again, decodes only what it has not checked, and
finishes. Until then no new sweep starts, so the storage that is present is not swept a second time
and the notification for this sweep is not sent. Merging old results for the missing part
into a finished sweep was considered and not chosen: its counts would cover two dates.

**Putting the storage back is not always enough.** Storage that comes back as another device, as
network mounts and renumbered disks can, is not the storage of the start, and neither is a change
that is meant, such as a mount added or emptied for good. The sweep then waits until holdfast is
restarted, as the rows and records do; the log line and `waiting` say so.

What it does not see:

- **A restart** takes what is mounted then as the library. A sweep after a restart with a root or
  mount still empty finishes over what is there, so mount the library before holdfast starts.
- **A file that is a link** to storage outside the library roots is judged by the folder the link
  is in. If that other storage goes away the link leads nowhere, and the file counts as gone.

<a id="unread-folders"></a>

### A folder that cannot be read

A folder can fail to be looked at or listed on storage that is there: its permissions changed, or a
disk or network error. The listing is tried once more, and then the sweep goes on without the
folder and finishes, because waiting would hold up the rest of the library for one folder. Only a
library root or a mount that cannot be looked at counts as storage that is away.

- **The last results of the files in it are kept.** They are copied into the sweep that finishes,
  each with the time it was really checked, so `last_completed` counts them and the next sweep
  does not delete them. This lasts for as long as the folder is not read.
- **The folder itself is reported as `unreadable`**, with the reason, and counts as one. It is the
  topmost folder that is the cause: one that nobody may enter is one entry, however many folders
  are in it. The reason says that results were kept only where some were.
- **Folders that systems make by themselves are not reported**, unless there are earlier results in
  them: those whose name begins with a dot, and the
  [folders in this list](../filesystem.md#storage-that-goes-away), with all that is in them. Many are
  for root alone, such as the `lost+found` of every ext4 disk, and would be a problem in every
  sweep. Any other folder is reported whether or not it ever held a result.
- **A notification says of a kept result** that this sweep did not read it, and when it was last
  checked.

**A folder or nested mount that could not be read when holdfast started** is not read by the sweeps
of that run, not even once it is repaired. Its results are kept in the same way, and its reason
asks for a restart, which is what has it read again.

The copy is made 1000 results at a time, so the ledger is free for everything else in between. One
that is interrupted, by a restart say, is dropped and made again when the sweep resumes, and the
sweep before it is whole until then.

A folder that was deleted, excluded or taken out of the roots is not kept, and neither is a second
path to a folder that is read.

### Less is kept than of the ledger's rows

[The rows and undo records](../filesystem.md#storage-that-goes-away) of files missing from an empty
folder may be kept where the results here are not: for the sweep, a file missing from an ordinary
folder that lists, empty or not, is gone. A row that is kept too long costs nothing, and one that is
dropped too soon can cost an encode or an original. A result kept too long is a wrong report:
the problems of files somebody deleted on purpose would be listed for good, and the next sweep takes
new results of every file that is there.

Nothing in the encode pipeline reads either table. What a sweep records cannot hold a file back
from an encode, license one or move a gate.

## Reporting

<a id="reporting"></a>

- **`GET /api/health`**, behind the read token like every other read: the sweep's state (`off`,
  `idle`, `running`, `waiting` with the reason), the sweep under way and the last finished one,
  each with its counts and up to 500 of the files it found corrupt and the files and folders it could not read. Times are Unix
  seconds, and a time that does not exist is `null`. See
  [`docs/api-reference.md`](../api-reference.md#health).
- **Metrics:** `holdfast_health_sweep_files_checked_total{result}` counts results as they are
  recorded; `holdfast_health_sweep_corrupt_files`, `holdfast_health_sweep_unreadable_files` and
  `holdfast_health_sweep_last_completed_timestamp_seconds` describe the newest finished sweep and
  are absent until one has finished, because a library nobody has swept is not a library with no
  corrupt files.
- **One notification per finished sweep that found a problem**, through `notify_url`, naming up
  to ten files and folders with their reasons and counting the rest. A clean sweep sends nothing.
