# The undo window

holdfast never destroys a source until a replacement has passed every gate. The gates
are good and they are layered, but each of them is still an **estimate**: a machine's
verdict that two files look the same. The **delete is not an estimate**, and until this
existed it was final the microsecond it happened - the swap is a rename over the
source, so the original went with it.

The undo window is a bounded period in which that one irreversible act can be walked
back.

**It is off by default.** With `undo_window_hours: 0` - the shipped default - nothing
below applies, a swap is final, and `holdfast validate` and every startup say so.

The startup announcement is logged at **WARN**, so it survives `log_level: warn`. At
`log_level: error` it is silent - as is every other safety warning this tool prints, and
that is the level's meaning - while `holdfast validate` prints it whatever the level is.

## Turning it on

```yaml
undo_window_hours: 24     # keep each replaced original retrievable for a day
```

Then, at any point inside the window:

```bash
holdfast restore --config config.yaml                     # what is held, and for how long
holdfast restore --config config.yaml /media/tv/ep.mkv    # put that original back
```

`restore` is a **local command**, deliberately. Putting an original back overwrites a
library file with older bytes, and this tool's HTTP surface is read-and-control: it can
read the ledger, start a scan and pause one, and it touches no media file. A mutating
endpoint would need an authorization story the API does not currently have, so the undo
lives at the command line where the operator already is.

## What it costs

**Nothing at the moment it is taken.** The original is held by a second **hard link** to
the same data, not by a copy. One inode, two names, no additional bytes - which is the
only design a tool whose purpose is reclaiming disk could honestly offer.

holdfast tells its link from another file by the inode number. Some SMB and FUSE mounts give two
names of one file different numbers. holdfast tests that once on each file system, with a small file
and a link to it beside the first source, before anything is encoded. Where the numbers differ it
swaps nothing there while the window is on (`undo-retention-failed`), and one warning says so. Mount
it so that hard links share a number (for SMB, the `serverino` option) and restart holdfast, or turn
the window off.

Linux lets a process link a file only if it owns the file or may write to it
(`fs.protected_hardlinks`, on in most distributions). A film that belongs to another user, and that
holdfast can read but not write, is skipped before it is encoded (`undo-retention-failed`), with one
warning for each owner. Run holdfast as that user, give it write access to the files, or turn the
window off.

Storage without hard links, such as exFAT, needs `undo_window_hours: 0`. holdfast does not check for
that: with the window on, each film there is encoded on every scan and never swapped.

**But the space a swap reclaimed does not come back until the window closes.** That is
the real cost of the setting, and it is worth doing the arithmetic before choosing a
number: a first pass over a library holds **every original it replaced** for
`undo_window_hours`. A pass that reclaims 400 GB with a 24-hour window needs those 400
GB to still be free 24 hours from now.

Because that is easy to misread, the two figures are reported **separately** and are
never added together:

| figure | what it is |
|---|---|
| `bytes_reclaimed_lifetime` | space the swaps have returned |
| `bytes_held_by_undo_window` | space still allocated under a retained original, which has NOT been returned |

A reclaimed figure that quietly included held space would tell you a disk is free when
it is not.

`GET /api/summary` answers the arithmetic above per library root. Each entry of its `roots`
block carries that root's `bytes_held_by_undo_window` beside `free_bytes`, the room left on
the filesystem holding the root, and `candidate_bytes`, what a run is about to replace. On
a near-full drive those three are the question: a swap frees nothing until the window
closes, so what a run needs is room for its encodes while every original it has already
replaced is still held. A figure that could not be read is `null`, never `0`.

## How it behaves

**A source it cannot retain is skipped, not swapped.** The window's whole promise is
that a swap can be undone. If the second link cannot be taken - the retention area
cannot be created, the name is occupied, the filesystem refuses - the file is skipped
with the reason `undo-retention-failed` and the source is left byte-for-byte intact. That is
asked before the encode where it can be seen by then, and settled right before the swap. It
is a **mutable** skip, exactly like the hardlink guard: fix the condition and the next
scan reclaims the file.

**The retention lives beside the file it protects,** in a `.holdfast-undo` directory in
the source's own directory. That is not a preference, it is a constraint: a hard link
**cannot cross a mounted filesystem** (`link(2)` fails with `EXDEV`), so the only
location guaranteed to work is the one the source is already on. There is deliberately
no configurable retention path and no cross-filesystem trash directory - either would
be a setting that works until the day somebody's library spans two mounts. Every file of
one directory shares that one area, and with several workers several of them can be
retaining into it at once: the area is removed only when it is empty, and a job that finds
it removed by another job's release between creating it and linking into it creates it
again, rather than skipping its file.

**The retained original is named so a library scanner passes it by.** It is held at
`.holdfast-undo/<stem>.<fingerprint>.__undo__.<ext>.holdfast-undo`: the source's own name
and extension, the fingerprint of the file it was, the `__undo__` marker, and a final
`.holdfast-undo`. It is a complete, playable copy of the film for the whole window, and the
final extension is there so that a media server or an *arr app scanning the folder by
extension does not show it as a second copy of the film; whether one of them skips a
dot-directory is that app's behaviour, not something holdfast controls. The source's
extension is still in the name, ahead of the suffix, so you can see what it is if you want to
look at it before deciding. `holdfast restore` does not read the name at all: it renames the
file back to the original's own path and name, as the retention record names them.

A source whose name leaves no room for the final `.holdfast-undo` (it would take the retained
name past the filesystem's 255-byte name limit, or its path past 4095 bytes) is held under
the name earlier builds used, `<stem>.<fingerprint>.__undo__.<ext>`, rather than not held at
all; restore and release act on the recorded path either way.

**A retention an earlier build took keeps its name.** Builds before the suffix existed named
the retained original `<stem>.<fingerprint>.__undo__.<ext>`. Such a retention is not renamed:
it keeps its name and its expiry, `holdfast restore` restores it, the release at the start of
a pass releases it on its own schedule, and the hardlink guard counts it as holdfast's own.
Two leftovers are handled when a new retention of the same original is taken. A second link
an interrupted earlier run left at that name, with no record behind it, is moved to the new
name, so the original ends with one retained name. One a live record still names is an
earlier retention in its own right, and [the file waits for it](#an-earlier-original-is-still-held).

**A retained original is never a source.** The scan does not enumerate the retention
area, and a retained original is excluded by name whatever extension it carries - the
earlier name ends in a video extension, and adding `holdfast-undo` to `video_exts` changes
nothing either. Feeding one back to the encoder would re-encode the bytes you were given a
window to recover and swap the result over them.

**A retained original does not trip the hardlink guard.** holdfast skips a file with
more than one hard link (an *arr import that is also an active seed), and a retention is
a second link. A run interrupted between taking the link and completing the swap would
otherwise park the very file the window was protecting - so a link this tool can PROVE
is its own (the same inode, and either a live retention record or the retained name it
would itself have chosen) is discounted. A foreign extra link still skips, unchanged.

<a id="an-earlier-original-is-still-held"></a>

**A file waits while an earlier original is held at its path.** A record is the only thing that
can restore or release the original it names, and there is one per path. So while a live record
names a file's path, holdfast does not process that file: a film you download over a swapped one,
a file found there while the first storage is away, or holdfast's own output after you change
`encoder`. The record counts whether the path is the one its original came from or the one its
swap produced, and it counts for the path a container-changing swap would publish to. It holds
with the window turned off too, because the originals already held can still be restored.

The file is left as it is and recorded as skipped, `earlier-original-held`, with no failure
counted. The log line names the record, where its original is, and when its window closes. A file
that already has a row, such as the done row of the swap itself, keeps that row. There is nothing
to do: the first scan after that original is restored or released takes the file. With
`undo_retain_until_played` set that can be later than the window, up to the ceiling. To get the
earlier original back after its replacement was itself replaced, copy it by hand from the path the
log names: `holdfast restore` refuses to overwrite the newer file.

This is checked before the job starts, again before its encode, and once more just before the
swap. The last two also find a record that knows the file by another name, through a link to its
folder or in another case on storage that ignores case. That record always holds the file back. A ledger that cannot answer means no swap. The one record that does not hold a file back is
one an interrupted run left for that very file, still linked to it: the swap finishes and brings
the record up to date. With the window off that file waits as well, since no new record would be
written.

A record can also know the folder by a link that has been removed since. Where that record is of the
very file at hand, by the name of its retained original, nobody can tell whether the two share one
link. So a leftover link is kept and the file is not swapped, with the window on or off. This ends on the first scan after the record's window closes. A
record under no configured library root has no such end: the file waits, and counts towards `--limit`
on every run, until [`holdfast reroot`](reroot.md) moves the record. The log names the record.

What this does not cover is an original with no record. A shutdown waits for the record of a swap
that has happened, and a rename that reported an error but is seen to have taken effect
(`applied-despite-error`) gets its record like any other. Five things still leave an original in
`.holdfast-undo` that no command restores or releases ([one lists them](#originals-with-no-record)):

- a run that is killed between the swap and its record;
- a run that is killed between taking its link and the swap, where another program then replaces the
  file before holdfast looks at it again. No log line names that link, since the run that took it is
  gone. While the file stays as it was, the next run uses the link again;
- a ledger that cannot be written. The log line `swapped, but could not record the retained
  original` names the file;
- a swap nobody can vouch for (`indeterminate`). A record would release the original when its
  window closes, and it may be the last copy. The log names the link, and so does
  [`holdfast resolve`](api-reference.md), which leaves it for you to move back or remove;
- another program that replaces or removes the file in the instant before its swap. holdfast then
  swaps nothing, and keeps its link to the earlier file because it may be the last copy. The log
  line `the link to that original is kept` names it.

## When the window closes

At the **start of every scan pass**, holdfast releases every retention whose window has
passed (unless `undo_retain_until_played` holds it past the window; see
[below](#retain-until-played)), and reports what that returned:

```text
undo window: released retained original(s) released=3 bytes_returned=12884901888 unrestorable=0
```

`bytes_returned` is the space the filesystem actually got back, which is not always the
size of the file whose name was removed. `unlink(2)` frees a file's data only "if that
name was the last link to a file"; if something else has since linked the same data, the
release removes its name and returns **zero**, and says zero. (The same manual page
notes the space is also held while any process still has the file open, which nothing
can observe from here - so a returned figure is what became available, at best,
immediately.)

**A release and a swap can want the same original.** An interrupted run can leave a source whose
undo link is still there, with a record whose window closes later. A job that then swaps that file
uses the link again. If that window has closed, or closes within ten minutes, the record gets a new
one just before the rename. A record that knows the file by another name, through a link to its
folder, always gets a full one, because it goes on holding the same link. The release claims a record in the ledger just before it removes the
file. Whichever is first wins, also between two processes on one ledger: the release leaves a record
that was given a new window, and the job skips a file whose original is being released
(`undo-retention-failed`) until the next scan. It skips it too while a record that may name the same
link lies in a folder that cannot be looked at. `holdfast restore` holds a release back in the same
way, for ten minutes. A claim left by a process that died is finished by the first pass ten minutes
later. Until then the record still leads to the original, and is listed as `being released`.

If a record's retained original is no longer on disk - somebody deleted it - it is
reported as **unrestorable**, the record is dropped, and zero bytes are reported. A
ledger that promises a restore it cannot perform is worse than one that says nothing.

That holds only where the file is **not there** - no entry at the recorded path, or a component of
it that is not a directory. A retained original that could not be read for any other reason (a
permission, an I/O error, a stale network handle) is no finding about the file: its record is kept,
the pass logs a `warn` and tries again next time, and `holdfast restore` refuses it, keeping the
record.

And it holds only where the recorded path lies under a **configured library root**. A record
whose retained original is missing and lies under **no** configured root is **kept**: the
commonest way to get one is to mount the same library at a new path and edit
`library_roots` to match, and nothing on disk is gone. Dropping that record would orphan the
original for good, because the scan never enumerates a retention area and nothing else
releases one. The pass counts such records and logs a `warn` naming one of them and
[`holdfast reroot`](reroot.md), which carries them to the root's new path; the next pass
after the reroot releases them there.

And it holds only while the **storage is there**. A library that is not mounted looks exactly
like one somebody emptied, so where the root or a mount above the recorded path
[is not what it was when holdfast started](filesystem.md#storage-that-goes-away), the record is
**kept** and the original is released on a later pass, once that storage is back. The record is
kept too where the nearest folder still there above that path is empty, whether a drive is away or
the files were deleted, until that folder holds something. (A retained original that IS on disk is released at its
recorded path as always, under a configured root or not.)

## Holding an original until it has been played

<a id="retain-until-played"></a>

The window closes on a clock, and a playback fault does not. In
[issue #200](https://github.com/NSchatz/holdfast/issues/200) a replacement passed every gate and
stalled most players 34 minutes in; the first failed playback came three days after the swap, a day
after the 24-hour window had released the original, so `holdfast restore` could not help. Three
keys, all off unless `undo_retain_until_played` is written, keep an original past its window until
the file has actually been played:

```yaml
undo_window_hours: 24
playback_source: tautulli          # required: the evidence the hold waits on
undo_retain_until_played: 0.9      # off unset (0); above 0 and at most 1
undo_retain_ceiling_hours: 720     # at most this long after the swap, played or not (default 720, 30 days)
undo_retain_min_free_gb: 0         # free-space floor per filesystem; 0 (default) is no floor
```

With `undo_retain_until_played` set, an original whose window has closed is **not** released by
the window. The release at the start of each scan pass releases it on the first of:

- **A playback past the fraction.** The playback evidence ([playback_source](design/playback-evidence.md))
  has recorded a session on the swapped file - its path and the fingerprint of the bytes swapped in -
  that ended at or past `undo_retain_until_played` of the file, or within 3 minutes of its end (the
  same reading the evidence gives a play-through, so a long film's credits do not hold it), **and**
  the evidence does not call the file a suspected stall. A suspected stall holds its original
  whatever else played it: in the issue the film played to the end on one client and stalled on
  three others.
- **The ceiling.** `undo_retain_ceiling_hours` have passed since the swap, played or not. Many files
  in a library are never watched, and without a ceiling their originals would be held for ever.
- **The floor.** The filesystem holding the original has less than `undo_retain_min_free_gb` free.
  The originals held past their window on that filesystem are released **oldest first**, the free
  space read again after each one, until it is back at the floor or none is left, each one a `warn`
  record. A filesystem whose free space cannot be read releases nothing.

None of the three ever releases an original **earlier** than the window would: one still inside its
window is untouched by all of them, the floor included. The retention only ever delays a release.

**No evidence is never a yes.** The hold reads the sessions the playback poll has recorded in the
ledger; it asks no media server anything itself. A Tautulli that is down, a poll that has never read
the history to its end, or sessions that cannot be read from the ledger leave every original past
its window held to the ceiling (or the floor), and each pass says so at `warn`. Only a playback
already recorded releases one early. `holdfast run` reads the same ledger and polls nothing, so
under `run` alone only what an earlier `serve` recorded can release an original before the ceiling.

**Validation.** The fraction must be above 0 and at most 1; the ceiling at least
`undo_window_hours`; and the hold needs `undo_window_hours` above 0 and `playback_source` set.
Each refusal names the keys. A floor written without `undo_retain_until_played` is refused too,
rather than read as a guard that is not there. All three are daemon-level keys.

**What it costs and where it shows.** Every original held is still inside
`bytes_held_by_undo_window`. `GET /api/summary` carries an `undo_retention` block (null while the
hold is off) with how many originals are held past their window, their bytes, and the evidence
source's last failure and coverage; `/metrics` carries `holdfast_undo_originals_held_past_window`
and `holdfast_bytes_held_past_undo_window` ([docs/api-reference.md](api-reference.md)). A pass that
released any says how many went on a playback and how many at the ceiling, and `holdfast restore`
lists a held original as held until a playback, with the ceiling's time left. `holdfast restore`
restores a held original exactly as it does one inside its window.

**Turning it off** releases, on the next pass, every original whose window has closed: the window
closes them as it always did.

## Turning it back off

Setting `undo_window_hours` back to `0` stops **new** retentions and does nothing else.
It is the documented way to stop paying for the window, so it has to be the setting that
returns the space rather than the one that keeps it for ever. Everything the window has
already left behind keeps its own promise:

- **Each retention keeps the expiry it was given**, and the next scan pass releases it
  on exactly that schedule. The release sweep is not conditioned on the setting.
- **`holdfast restore` still works** on anything still inside its own window.
- **A link this tool holds is still discounted** by the hardlink guard, so a retention
  left behind by an interrupted run does not turn into a `hardlinked` skip the moment
  the key changes - which would park that file for good, since what would clear the skip
  is the extra link going away and the extra link is this tool's own. Before such a file is
  encoded, and again right before its swap, the leftover link is removed: with the window off the
  swap records nothing, and the link would be left holding an original that nothing restores or
  releases. If it cannot be removed the file is skipped, `undo-leftover-not-removed`, without an
  encode, and the log names the link. Fix the permissions of its directory, or remove the link by
  hand, and the next scan takes the file.
- **A stale `undo-retention-failed` skip is cleared** on the next scan. With the window
  off no retention is attempted, so a retention failure is no longer a reason to skip
  anything.

There is deliberately no "release everything now" command. The same command would be the
one that throws away an original an operator is still deciding about, and
`holdfast restore` already lists what is held and how much longer each has.

## What a restore refuses to do

Every refusal exits non-zero and has changed **nothing** on disk.

- **Nothing is retained for that path** - never was, or the window closed and the
  retention was released, or it has already been restored.
- **The retained original is gone**, and the file holdfast swapped in is still there, unchanged.
  Reported as unrestorable; the record is dropped.
- **The retained original is not there, and neither is the file holdfast swapped in**, or what is
  at its path is another file or cannot be read. The record is **kept**: that is what storage that
  is not mounted looks like. Mount it and restore again. If the original really was deleted, the
  running daemon drops the record once its window has closed, unless
  [the folder was left empty](filesystem.md#storage-that-goes-away).
- **The retained original could not be read**, for a reason other than its absence. The record is
  kept: that is no finding about the file.
- **The retained original is not at its recorded path, and that path lies under no configured
  library root.** The record is **kept**, and the refusal names
  [`holdfast reroot`](reroot.md): if the root moved, a reroot carries the record to the new
  path and the restore then works there. `holdfast restore` with no path says how many of the
  records it lists lie under no configured root.
- **The file at that path is not the one holdfast swapped in.** The record carries the
  `size:mtime` fingerprint of what the swap left behind. If it has moved - a
  re-download, an *arr upgrade, a human - restoring would destroy that newer content
  exactly as a swap over a rewritten source would. Both fingerprints are named.
- **A file has appeared at the original's own path** after a container-changing swap
  removed it. Restoring would clobber it, so it does not.

<a id="originals-with-no-record"></a>

## Originals with no record

The record is written after the swap. A run killed in between, a ledger that could not be written
or a swap whose outcome is unknown leaves an original in `.holdfast-undo` that no record names, and
nothing restores or releases it. So does another program that replaces or removes the file just before
the swap: holdfast then swaps nothing, the job ends as failed, and the link in `.holdfast-undo` may be
the last copy of the earlier file. Earlier builds could leave one in two more ways: a rename that
reported an error and took effect, and a leftover undo link once the window was turned off. A
leftover that is still a second name of the file in place is no loss, and holdfast deals with it
before it next swaps that file. To find them all:

```bash
holdfast restore --config config.yaml --unrecorded
```

It works beside a running daemon and changes nothing: no file, no record. SQLite may make its own
`jobs.db-wal` and `jobs.db-shm` beside the ledger, as for any reader. For each file it shows the
size, the path it came from, what is there now (nothing, holdfast's own output made from it,
another file, or the same file), and whether it is only a second name (hard link) that holds no
space of its own.

**Steps** are printed only for a file it is certain about. Stop holdfast before you use them, run
the report again, and act on what it still lists. Each step is one command of several lines for `sh`
or `bash`: copy it whole, from its `(` to its `)`. If whole lines or the ends of lines are lost on the
way, the shell reports a syntax error or waits for more, and does nothing (Ctrl-C ends the wait). With
a part lost inside a line it can run, but overwrites nothing and claims nothing it has not seen. The
command looks again before it acts and never overwrites a file. It says `put back` only once it has
seen the files where they belong. Otherwise it says that nothing, or not everything, was put back, or
that the put-back is not confirmed, and where each file is or may be. Delete nothing then.

- **To put it back**, the file that is there now is first moved aside, to a free name ending in
  `.replaced`. The next scan may encode the original again, unless `exclude_paths` covers it. Where a
  move has to copy and fails, on a full disk say, an incomplete copy can stay at the new path. The
  message says where, and the original is still in `.holdfast-undo`.
- **To remove it**, a command is given in two cases only: holdfast's own output from that very
  original is in place, with the size it had in the report (it asks first), or the file is a second
  name of the one in place.

No removal is offered where nothing is at the path it came from: the original may be the only copy.
Nor where another file is there, which is what a killed run leaves. The ledger then shows an
interrupted job and not what that file is. It may be cut short, or somebody else's, and the
original the only whole copy. Nor where two files of the report are names of the same data, since
removing both could remove the original.

A prompt can drop the end of a long line: BusyBox takes about 1,023 bytes. No line of a command is
over 1,000. Where a path is too long for that, or holds `$(`, `<(`, `>(` or a backquote, which a
shell could run if a quote were lost on the way, the report gives the moves in words and no removal.

**It says `cannot tell`**, and prints no steps, where

- the ledger is missing or cannot be read, or was written by another version of holdfast;
- the ledger has no trace of the job that kept the file: no finished swap of a source of that size
  at that path, and no interrupted job on that very file. The ledger may then be the wrong one,
  the row was pruned, or a scan reaches the folder by another path than it did then;
- the last job on that very file failed and the ledger shows no swap of it. Another program may have
  replaced or removed the file just before the swap, and the original be the last copy of it;
- a job is at work on that path, or a swap there is waiting for `holdfast resolve`. A killed run
  looks like a job at work until holdfast has started again and begun a scan;
- the file was put there, or changed in any way, less than an hour ago;
- a live record holds another original for the same path;
- a swap of it was settled with `holdfast resolve`, which does not say whether the original is still
  needed;
- a live record names a file with the same name in another place: the folder may have moved, see
  [`holdfast reroot`](reroot.md);
- a record says the file was restored;
- the name is not one holdfast gives, the file's size or time is not the one in its name, or the
  `.holdfast-undo` folder is itself a link or a mount. The path it came from is then not certain;
- what is at that path is a link or could not be read.

**It looks where a scan looks**, and names the folders it did not look in: excluded ones, any it
could not read, and a library root that is missing or holds no media, which is what storage that
is not mounted looks like. Storage missing further down is not noticed.

It exits 0 when it could look, whatever it found, and 1 when the ledger or a library root could
not be read. If two holdfast installs work on one library, each knows only its own records, and what
one holds looks unrecorded to the other. Run it for both, and remove nothing the other one lists as
retained.

## After a restore

The restored file is recorded in the ledger as `restored-original`, which does two
things: a ledger read for that path reports the restore rather than the swap that has
just been undone, and the next scan does **not** re-encode the file - through the very
gates that passed the encode you rejected. Change the file and it is a new fingerprint,
a new row, and an ordinary candidate again.

That row is written before the original is moved back, and it replaces any other row for the same
file. So a daemon that scans while you restore finds it in place. If the ledger cannot be written,
the restore refuses with nothing moved: without the row, the next scan would encode the file again.

## Deliberately not offered

- **No copy-based retention.** A copy doubles the disk cost of a tool whose purpose is
  reclaiming disk, and cannot be taken atomically before a rename.
- **No configurable retention path, no cross-filesystem trash.** See `EXDEV` above.
- **No automatic restore.** Nothing here decides on its own that an encode was bad. The
  window buys you the time to decide; the decision stays yours.
- **No HTTP endpoint.** See the authorization note above.
