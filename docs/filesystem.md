# The filesystem holdfast runs on

holdfast's whole promise is that it never destroys a source until the replacement
is provably faithful. That promise is stated against **local POSIX semantics**,
and three of the things it rests on are simply not true on a network filesystem:

- **A rename that fails did not happen.** On NFS you cannot assume that: "if the
  server does the rename operation and then crashes, the retransmitted RPC which
  will be processed when the server is up again causes a failure"
  (`rename(2)`). The swap can have happened while holdfast reports that it did
  not.
- **A stat can see a concurrent rewrite.** An NFS client refreshes a file's
  attributes only every few seconds, so the guard that re-checks a source
  immediately before the swap cannot see a change the client has not noticed.
  That guard's blind spot is stated in full below, separately for local and for
  network storage: see [the residual window](#residual-window-local).
- **The job store works at all.** SQLite is explicit: "WAL does not work over a
  network filesystem", and `jobs.db` is opened in WAL mode wherever `state_dir`
  points.

None of that is in holdfast's gift to fix. What it can do, and now does, is
**say so before it touches anything**: at startup it establishes what storage
every path it will act on sits on, tells you, and starts or refuses the whole run
in one decision.

## What gets checked

Every one of these is a **checked path**, and each gets its own classification
record at startup:

- every configured library root;
- the state directory (`state_dir`), or - where it does not exist yet - the
  storage it would be created on;
- every distinct mounted filesystem the startup walk finds beneath a configured
  library root, at any depth, whether or not a source lies on it. A directory an
  `exclude_paths` pattern reaches is inspected and not listed, so a mount point
  there is checked like any other while one beneath it is not a checked path:
  nothing under it is offered, swept, watched or swapped
  ([path filters](profiles.md#path-filters));
- the working location (`scratch_dir`), when one is configured. It is inspected,
  classified and reported exactly like the paths above, and it is refused for its
  own reasons - it does not exist, it is not a directory, it cannot be inspected,
  it overlaps a library root (other than from inside a directory that root's
  `exclude_paths` prune, [scratch.md](scratch.md#inside-a-root)), the filesystem holding it is already below
  `scratch_min_free_gb`, or this process cannot create and remove a file in it.
  What does NOT refuse it is storage that is not local: see
  [opting in](#opting-in) below and [the scratch directory](scratch.md).

A path is classified `local` only on a **positive** identification against the
set below. Anything else - a type this build does not recognise, a lookup that
fails, mount information that cannot be read, an overlay, an in-memory
filesystem, anything in user space (FUSE) - is `undetermined`, and
`undetermined` is **not local**. That is deliberate and it is the fail-safe
direction: a false warning costs you one line of configuration, and a false clear
costs you a film.

Three things that are **not** classifications, and are reported as themselves:
a configured library root that **does not exist** (reported as missing, never as
`undetermined` - there is no storage there to have a type, and nothing is wrong
with your filesystem); a path holdfast is **not permitted to inspect**; and a
path whose **resolved form cannot be established**, which holdfast cannot compare
against your `allow_non_local` entries and therefore will not start on. Each
refuses the run with its own cause and its own remedy, so you are never sent
looking for a storage problem that is not there.

### Your `state_dir` path is taken literally

The job ledger is opened through a SQLite `file:` DSN, which is a **URI**, and
three characters mean something in one: `#` opens a fragment, `?` opens a query,
and `%` introduces an escape. holdfast now percent-encodes all three before
building that DSN, so `jobs.db` is created and opened at exactly the path you
configured, whatever it contains.

**Upgrade note, and it is the only case where the ledger moves.** Builds before
this one passed the path through unescaped, so a `state_dir` carrying one of
those characters resolved somewhere else: `/srv/state#2` opened `/srv/state`
(truncated at the `#`), and `/srv/a%41b` opened `/srv/aAb` (the escape decoded).
If your `state_dir` contains a `#`, a `?` or a `%`, the first run of this build
opens a **different, empty** ledger at the real path and the old one is left
where it is - taking the undo window's retention records and the record-based
hold-backs with it. Nothing in your library is touched by that: the ledger is the
record of what holdfast did, not a claim on any file. Move the old database into
place before starting if you want that history back:

```sh
mv '/srv/state/jobs.db' '/srv/state#2/jobs.db'   # old resolved path -> the configured one
```

A `state_dir` with none of those three characters in it is unaffected, which is
every path this project has ever shipped an example of.

## Filesystem types this build classifies local

A type is on this list only if, for every file on storage of that type, the
storage is attached to the host holdfast runs on and no other host can modify
that file through it.

```text
btrfs ext2 ext3 ext4 f2fs jfs xfs zfs
```

This build prints that same set at startup (`local_filesystem_types`), so you
never have to read source or rebuild to find out what a running binary
recognises. The two are held in agreement by the gate: a build whose set moves
with this file left unedited fails `make check`.

Not on the list, and deliberately: `overlay`, `tmpfs`, `ramfs` and any `fuse.*`
type. The name of such a filesystem does not by itself say what storage is
underneath it, and what is underneath may be a NAS.

## The residual window of the source-mutation guard

holdfast re-checks the source immediately before the swap, so an encode that ran
for hours over a file somebody rewrote in the meantime is refused rather than
swapped over the newer content. That check compares the source's **size and its
modification time in whole seconds**, and it can only be as sharp as those two
facts are. What follows is the window it cannot see into. It is stated separately
for local and for network storage because the two windows have different causes
and different sizes, and holdfast **records which of the two applied to each job
it guards** (`guard_residual_window` on the job's row, carrying the same
identifier as the anchor below).

Neither window is something holdfast shrinks. Which attributes the guard compares
and at what time resolution is the storage's and the platform's to decide, not
holdfast's; what changed is that the window is now measured, recorded per job,
and written down here.

<a id="residual-window-local"></a>

**On a local filesystem.** The guard compares the byte count and the modification
time truncated to a whole second. A rewrite that leaves the byte count unchanged
and lands inside the same modification-time second is therefore invisible to it,
as is any change made between that observation and the `rename` syscall itself.
That whole-second resolution IS the local window: holdfast cannot see a same-size
rewrite inside one second of the check, and no amount of care in this program
narrows it, because a finer timestamp is not available to compare. Everything
outside that window is caught, and a caught mutation refuses the swap and keeps
the source.

<a id="residual-window-network"></a>

**On a network filesystem.** The same undetectability, widened by the **client's
attribute cache**, and the widening belongs to the client rather than to
holdfast's own timing. An NFS client does not read a file's attributes from the
server on every stat: it refreshes them periodically and answers from its cache
in between, so a change made on the server is invisible to holdfast until the
client next checks. `nfs(5)` describes this as happening "every few seconds" and
names **no interval and no tunable**, so this window has no value holdfast can
state without inventing one, and none is stated here or recorded anywhere in a
job's record. It is wider than the local window and it is not holdfast's to
close. What holdfast does instead is say so: a guard that runs against storage it
cannot positively identify as local records the network window, not the local
one, and an unrecognised filesystem counts as not-local for exactly this reason.

## Opting in

When a checked path is not local, holdfast refuses to start and prints the exact
line that would permit it. That is true of every checked path except the
configured working location, which is covered on its own below:

```yaml
allow_non_local:
  - /srv/media/tv
  - /var/lib/holdfast/state
```

It is **per path** and never a global switch: an entry covers the path it names
and no other, so opting the state directory in does not quietly opt a NAS mount
inside your library in too. Each entry must name a configured library root, the
state directory, or a path spelled **beneath a configured library root as you
configured it**; anything else is reported as malformed and refuses the run,
rather than being silently ignored. An entry that covers nothing - a typo beneath
a root, or a path that turned out to be local - is reported as unnecessary at
that same startup.

A covered path is not a fixed path. holdfast starts, and it says at startup that
the no-loss guarantee is **reduced** there. Nothing about the swap becomes safe
on a network filesystem; what changes is that you were told.

One refusal no declaration lifts: a path holdfast **cannot inspect** at all
(permission denied), and a configured library root it cannot **list**. An opt-in
permits a run on storage that is not local; it never permits a run on a path
holdfast cannot look at. A root whose contents are unknown to it would look
exactly like an empty library, so it refuses instead.

And one checked path the refusal does not reach: the configured **`scratch_dir`**.
Storage there that holdfast cannot positively identify as local **starts the run**,
with a startup notice saying so and no declaration required - nor could one be
written, since a well-formed entry names a library root, the state directory or a
path beneath a root, and the working location is none of those. The declaration
exists because the no-loss contract needs local rename semantics **where the
irreversible act happens**, and no irreversible act happens in the working area: the
encode's working file is disposable by construction, and the swap still runs beside
the source on storage the checks above adjudicated. Refusing there would be a gate
that protects nothing while training you to add declarations. It is reported rather
than refused, because "the encode is running over NFS" is the answer to a throughput
complaint you would otherwise chase for a week. [The scratch directory](scratch.md)
carries the rest of it.

<a id="after-the-start"></a>

## After the start

Storage can be mounted after holdfast has started, and a file on it can still be named: by
`POST /api/scan`, by a Sonarr or Radarr webhook, by a lease taken back after a restart, or by
a scan of a directory that has since become a mount point. So the storage is **checked again
for every file**, on every one of those routes, when its job is about to start and once more
just before the original is retained and replaced. An encode can run for hours in between.

- **A directory the start covered** must still be the one it listed. What is compared is the
  device number, the filesystem's id and the directory's inode number, and whether the
  directory is a mount point. Where they show other storage mounted over it, or a mount that
  was there gone, its files are left alone until the storage is back or holdfast restarts.
  That holds even where the new storage is local, or a declaration covers it, and whether the
  directory is named by its own path or by a link the start reached it through.
  Put the storage back rather than restarting: a restart accepts what is mounted then, and
  [files missing from it are taken as deleted](#storage-that-goes-away).
- **A directory made since the start** that no pass has read yet meets the startup checks above, one folder at a time
  from the nearest directory the start covered. A plain new folder is processed, and so is
  one deleted and made again on the same storage. A mount that is not local needs its
  `allow_non_local` entry. A bind mount or link to a folder the start already covered is
  declined, and so are a folder `exclude_paths` reaches and one the start could not list.
- **Between the two checks** the directory must not have changed at all. If it has, a guard,
  an encode or a gate that failed meanwhile is not held against the file: a mount hides the
  source and the working file, so each finds them missing.

A refused file is left byte for byte as it was. The log says at `warn` which path was refused,
what was found there and, where one would help, the exact `declaration` to add to
`allow_non_local`. Later files refused at the same path for the same reason are logged at
`info`. A declaration is read at the next start.

A file refused before its job starts gets no ledger row. One refused after its encode is
recorded as skipped, `storage-not-accepted`, its encode is not used, and it counts no
failure. Neither holds the file out: it is checked afresh whenever it is offered again.

When it refuses a file this way, holdfast removes the working file only where it is the one the
job made: another file at that path, on the storage that took the directory's place, is left
alone. Its smaller temporary files, a job interrupted by a shutdown and the start of a node's
upload still go by name, so a file with exactly such a name there could be removed. A mount
can also hide the job's working file, `<name>.__transcoding__.<ext>.holdfast-part`, which
holdfast then cannot remove, and says so at `info`. It is there again once the mount is gone. An unfinished one is
cleared by the next attempt or the next sweep. **A finished one is kept**: holdfast never
deletes a finished encode it has no record of, so the next attempt encodes the file again
under a numbered name and leaves the first where it is. Delete it by hand to get the space
back.

The limits:

- A mount that lands between the last check and the rename is not seen. A few file operations
  separate the two. The rename then fails, and the file can be recorded as `indeterminate`,
  which is resolved by hand.
- A network filesystem may get a new device number when it is mounted again. holdfast then
  sees different storage, and leaves the files there alone until it restarts.
- An automount is recorded and classified as what it mounts, because the start opens it. One
  that expires when idle may come back under a new device number, and is then refused until a
  restart.
- Other storage that has the same device number, filesystem id and inode numbers as what it
  replaced is not seen as changed.
- Two mounts made after the start that show the same new folder are not recognised as one until
  a pass has read one of them.

<a id="folders-made-after-the-start"></a>

## Folders made after the start

Every pass after the first walks the library roots again before it scans, so a folder made while
`serve` runs is found by the next pass and needs no restart. The next pass is the next
`scan_interval_sec` tick or the next rescan: with the default `scan_interval_sec: 0` there is
none until you ask for one.

A folder is read only if [a file in it would be accepted](#after-the-start): the walk asks the
same question of each folder that is not exactly what was recorded for it. So a walk

- **adds** a new folder on storage already accepted, and a new mount that is local or that
  `allow_non_local` already covers, together with what is beneath it. A mount added this way is
  from then on held to like one that was there at the start;
- **never replaces** what is recorded of a library root, of a mount or of a folder that is on
  other storage now. A mount over a folder the start read, even an empty one, is such a change.
  It waits for the first storage to come back or for a restart. To add storage without a
  restart, mount it at a folder no pass has read yet;
- **leaves out** what a start would refuse the run for, with everything beneath it: a mount that
  is not local and not declared, a mount that cannot be inspected. The rest of the library
  carries on. A new declaration is read at the next start. A mount refused for its type is
  refused from the mount table and not looked at, so one that has stopped answering does not hold
  the pass up. An idle automount made after the start is refused the same way unless it is
  declared, also where what it stands for is local. It is read once something else has opened it,
  or after a restart;
- **leaves out a library root** that is missing, cannot be listed, is on other storage, or lists
  nothing and did before. It is read again once it is as it was; an emptied one once it holds
  something. A restart accepts what is there then;
- **leaves out, as the start does**, folders `exclude_paths` reaches, links that lead outside the
  library, and a second path to storage that is read under another. A folder the start itself
  could not list stays out until a restart. One that a later pass could not list is tried again
  on the next.

**Snapshots** that appear inside a library, such as local ZFS or Btrfs snapshots mounted under
`.zfs/snapshot` or `.snapshots`, are new local storage and are read like any other folder. Keep
them out with `exclude_paths`.

A folder left out gets one `warn` with its path, the reason and, where one would help, the exact
`declaration`. It is not repeated on later passes unless the reason changes, and an `info` line
says when the folder is read again. Where the [storage that went away](#storage-that-goes-away)
has already been reported, the line is `info`. Folders that came or went are counted in one
`info` line per pass that finds any.

Leaving a folder out says nothing about the files in it: a root or a mount that is away stays
[known as away](#storage-that-goes-away), so no walk makes a file on absent storage look deleted.
A mount that a walk accepts is held to from that moment like one that was there at the start, so a
file missing from it is taken as deleted. The exception is a mount that hides a folder holdfast
has worked in, or a place where it has already seen other storage: there nothing is concluded
until holdfast restarts.

A folder that several names lead to keeps the one it is read by for as long as that name leads
to it, even when a link that sorts before it appears, or the folder is deleted and made again.
Ledger rows, undo records and withheld paths go by that name. A restart picks the name afresh.

A name that stops leading to the folder, because the folder was moved or the link to it removed,
gives way to the next one, as after a restart. The files are then judged as new ones: a restored
original or a parked failure can be encoded once more, and a withheld path has to be withheld
again. That happens only where the name is gone from storage that is there. While the storage that
held it is away, or the link leads nowhere, the folder is left out until the name works again or
holdfast restarts. The rows of the old name stay in the ledger and hold nothing back. Its undo
records can no longer be restored by command and are dropped when their window closes, which
leaves the retained originals in `.holdfast-undo`: restore what you want back before the name goes.
A library root that was read through a link in another root is read by its own name under the same
rule, and a `warn` says so while neither name can be used.

A folder made while a pass is running is found by the next. A shutdown during the walk ends the
pass there, with nothing changed; an accepted or declared mount that has stopped answering can
hold the walk up, and the shutdown with it.

## What the startup check costs

The check is not free and it is not lazy, so here is the bill.

holdfast **traverses the directory tree beneath every configured library root**
at startup, **before the first encode** and before the job store is opened. It
visits directories, because that is the only way to meet a symbolic link or a
mount that sits several levels down; reading the mount table alone would miss
both.

A run that **is going to be refused pays that traversal in full first**. The
decision is taken once, over the whole set of checked paths together, so the walk
finishes before anything is decided. That is the price of naming every problem in
one refusal instead of making you fix one, restart, and find the next.

The cost **grows with the size of the directory tree** beneath your roots -
**every entry** in it is read - and not with the size or the content of the media
files: **no media file is opened** by this check, not one byte read, not one
probe run. A library of ten files and a library of ten thousand in the same tree
cost the same here. What makes this expensive is a deep or wide tree, not a big
one.

That traversal is paid **once per pass**. The walk **keeps the entry names it read** and
hands them to the scan that follows, so the first scan after a start
**lists nothing the walk already listed**: a `run` reads your directory tree
once, where it used to read it three times (the walk, the sweep for orphaned
temp files, the enumeration of sources). What that costs instead is memory - the
entry names of one library, held from the end of the walk until that scan uses
them, and **released directory by directory** as it does.

The scan that reads them sees the library **as the walk saw it**. A file that
appeared in between is enumerated by the next scan, not that one: every later
pass in a `serve` process [walks again](#folders-made-after-the-start), so the wait
is until the next scan rather than until the next restart. That walk too lists each
folder once, for itself, the sweep and the scan together. A folder nothing happened
to costs it no more than the listing the scan needed anyway; a new one is checked
as the start checks it, once.

Five consequences worth knowing:

- On a cold cache over a slow network mount, startup can take a while. That is
  the traversal, not the encoder.
- The walk enters each region of storage **at most once**, so a bind mount that
  exposes a directory the walk already covered is reported and not descended
  again, and a bind loop or a symlink cycle terminates instead of running for
  ever. The same bound applies to the scan that follows: a source is enumerated
  only from a directory that the walk before it traversed successfully.
- A folder with several names is covered under one, and a submission may use another. A path you
  withheld, an original you restored and a failure that is parked hold the file under **every name
  the walk met**. A name stops counting once it leads to another file, or is gone from storage that is
  present, such as a removed link. While its storage is away or cannot be read it still counts: a file
  the ledger holds by that name is left for the next scan, and the log names it. If the name is gone
  for good and the log still says so, remove the empty folder it was mounted at and restart holdfast,
  or stop withholding that path: that is the way out where the withheld file itself was deleted and
  there is no empty folder to remove.
  That holds after a restart too, when the walk could not meet the name: a withheld, restored or
  parked path with the file name of the film at hand is asked about in the same way. **The exception**
  is a start while the drive is away and its mountpoint is gone with it, as with an automounter that
  removes it, or holds a stray file. The name then looks deleted, and the film is encoded. A fixed
  mountpoint that stays empty while the drive is away is the safe setup. A pass reads these paths
  once, so one that is withheld during a pass, by a name this start did not meet, counts from the
  next pass. A withholding
  records a path only, so while its storage is away **every film with that file name waits**. A folder
  that is left empty counts as storage that is away, until it is removed or holds something. A path
  under no configured root, or in an excluded folder, holds the film only while it can be reached and
  leads to it. The same file name in another case, on storage
  that ignores case, does not count. Past about 32 names of one folder some are not followed, which is
  a warning in the log.
- Each file costs one look at its directory before its job starts, and one before its
  swap ([after the start](#after-the-start)).
- A directory an `exclude_paths` pattern reaches is not listed at all, so the
  walk pays nothing beneath it - and neither does any scan after it.

## Storage that goes away

A mount that goes away while holdfast runs leaves its bare mountpoint behind, and that directory
still lists, empty. Every file on it is then "not there", exactly as if somebody had deleted it.
Two things holdfast does rest on a file being gone: the
[ledger retention pass](api-reference.md#bounding-the-ledger---history_retention_rows-off-by-default)
removes its row, and the [undo window](undo.md#when-the-window-closes) drops the record of a
retained original.

So holdfast keeps what the startup walk saw at each library root and each mount beneath one, and
what a later walk saw at a [mount it accepted](#folders-made-after-the-start): the
device, the filesystem and the directory's inode. It takes a missing file as deleted only while
the same directory is still there, and draws no conclusion beneath a root or a mount that

- is not there, or cannot be listed or identified;
- has another device, filesystem id or inode than the walk saw; or
- is empty and was not before.

It also takes a missing file as deleted only while **the nearest folder that is still there above
it holds something**. That one needs no memory of the start, so it covers a drive that was already
away when holdfast started, **as long as its mountpoint is still there and empty**. It does not cover
a mountpoint that goes with the drive. Desktop automounters such as udisks remove the folder; the
nearest one left is then the folder above it, and if that holds anything, the undo records of the
originals on the drive are dropped once their window has closed.

Every ledger row and every undo record beneath it is kept. This is asked again at the moment each
row or record is decided, not only at the start of the pass. The rest of the library carries on:
only what lies beneath that root or mount waits.

A [health sweep](design/health-sweep.md#storage-away) does not finish while such a root or mount is
away. It does not follow the rule about empty folders.

A `warn` names the path and the reason once, when it begins, and an `info` line says when it has
cleared. Neither is repeated on every pass.

While storage is away, or other storage is in its place, files at that path are not processed
either: a pass [leaves the folder out](#folders-made-after-the-start), and
[each file's storage is checked](#after-the-start) before its job starts and before its swap. Files
are processed again as soon as the first storage is back. The rows and records there are judged
again then too, except in the cases below, which wait for a restart.

**An ordinary outage clears by itself**: storage that held files, then an empty mountpoint, then
the same storage again. Where holdfast has seen two storages that may both have held files, it
cannot know which of them a missing file was on, so it concludes nothing there **until it is
restarted with the storage mounted**, and a second `warn` says so if the first storage returns.
That is the case for

- a root or mount that was **empty when holdfast started**, once other storage has been there;
- a mount that **appeared over a folder** after the start;
- **another library** in place of the first, or a mountpoint with a stray file of its own in it,
  where any of those three numbers differs.

What else to know:

- **An ordinary folder is not a mount.** Delete some of the files in it, or delete it from among
  others, on storage that is present, and those files are gone, as they always were.
- **An empty folder proves nothing**, because a bare mountpoint looks the same. Delete every film
  in a folder and keep the folder, or delete the only folder in another, and the rows and undo
  records of those files stay. One `info` line per folder says so, once and not on every pass, and
  claims neither a deletion nor a missing drive. There is nothing to do: it ends on the first pass
  that finds something in that folder. A film downloaded again to a path a kept record names is
  itself that something, so the record goes on the first pass after its undo window has closed, and
  holds the film up no longer than any other record does.
- **A folder that cannot be read** proves nothing either. That is a `warn`, once, until holdfast can
  list it.
- **What does not count as something**: holdfast's own `.holdfast-undo` and working files; names
  that begin with a dot, such as `.DS_Store` and `.keep`, unless they are a video holdfast would
  read (a `._` file a Mac wrote beside one is not); and `lost+found`, `Thumbs.db`, `desktop.ini`,
  `$RECYCLE.BIN`, `System Volume Information`, `@eaDir`, `@Recycle`, `#recycle`, `#snapshot`,
  `aquota.user` and `aquota.group`. Any of them can be in a bare mountpoint or on a drive that was
  just formatted. Every other file or folder counts, an empty folder included.
- **A root or a mount you empty on purpose** is held in the same way, until it holds something
  again.
- **A restart while the storage is away** keeps the rows and records only where the bare mountpoint
  is there and empty. **One other file or folder in the mountpoint is enough** for the files missing
  from it to be taken as deleted, and an app that writes to its library path while the drive is away
  leaves exactly that. **A mountpoint that is removed with the drive** is not covered either: a
  desktop automounter does that, so give a library drive a fixed mountpoint, in `/etc/fstab` for
  example. Mount the library before holdfast starts. A root that is missing refuses the start; an
  empty one is reported and does not.
- **Folders holdfast does not read** are not looked at: excluded ones, and any the startup walk
  met and could not inspect, could not list or declined. That holds for a mount that was broken
  at the start, even once it is repaired, until a restart. The undo record of a missing original
  in one is kept, and one `info` line says so.
- **The three numbers can repeat.** FUSE and network filesystems choose their own, and a disk
  attached under a device number that was in use before can answer with all three the same (XFS
  does). Another library put in place of the first is then not noticed, and files missing from it
  are taken as deleted.
- **A restart accepts what is mounted now**, unless it is empty. Put another library at a path and
  restart, and files of the first that are missing from it count as deleted. The rows and undo
  records of the first library are safe only if it is mounted there again before holdfast next runs.
- **An automount** is recorded by what it mounts, also where it was idle when holdfast started.
  One that goes idle later is mounted again by the look itself, and is held only if it comes
  back under another device number or inode.
- **Some mounts come back as another device**, or with another inode at their root: network and
  FUSE mounts, and a disk that is given another device number. They stay held until a restart.
  That keeps rows and records for longer than needed and loses nothing. The same goes for a
  filesystem whose inode numbers change while it stays mounted.
- **Every root and mount is looked at first**, at the start of each pass, so one that has stopped
  answering holds up the pass. `holdfast run --file` checks only the root its file is under and
  the mounts beneath that root, but it does still look for expired originals under every root.
- **A mount moved to another folder** while holdfast runs is left out there until it is back or
  holdfast restarts, because its bare old mountpoint looks as it does while a mount is away.
- **A mount removed for good** while holdfast runs is held like one that is away, and stays on
  its list until a restart: its rows and records are kept, and nothing else waits for it.
- **Mounts that give two names of one file different inode numbers** cannot be used with the undo
  window ([undo.md](undo.md#what-it-costs)).
- **A mount that comes and goes between two passes**, with no swap on it, is never seen.
- **A pool that loses one of its disks** is still the same directory and still lists the rest, so
  the files that were on that disk look deleted. holdfast cannot see that from the outside.
- **A file that is a symbolic link** is judged by the folder the link is in. If the link leads to
  other storage and that goes away, its ledger row can be removed, and the file is looked at
  again when it returns.
- **A link to a folder** that leads nowhere is not a deleted folder: what was behind it is kept
  until the link leads somewhere again or is deleted too. A link into a mount that went away is
  not noticed if the bare mountpoint holds a folder of the same name.
- **Storage that goes away and comes back within one decision**, between two checks a moment
  apart, is not noticed.
