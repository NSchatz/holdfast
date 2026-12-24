# Upgrading and going back

For the container deployment in [docker.md](docker.md). The commands assume the example
`docker-compose.yml`: a service called `holdfast`, `./state` mounted at `/state`, your library at
`/srv/media`. Run them in the directory that file is in, and change the paths if yours differ.

**Copy the ledger before every upgrade.** The ledger is `jobs.db` in your `state_dir`: what
holdfast did to each file, and which originals it still holds for you. The first start of a newer
build can move it to a newer schema version. An older build then refuses to open it, and no
command moves it back. The copy is the way back.

| release | ledger schema version |
|---|---|
| v0.3.0 | 20 |
| v0.4.0 to v0.6.1 | 25 |
| v0.7.1 and v0.7.2 | 26 |
| after v0.7.2 | 28 |

Steps 27 and 28 each add one index and change no row
([schema versioning](api-reference.md#schema-versioning)). They run once, at the first start. The
ledger grows by about 10 MB for every 100,000 files in it.

## Before you upgrade: copy the ledger

1. Stop holdfast. An encode in progress is thrown away and its source is not touched. Docker kills
   a container after 10 seconds unless you give it longer, as here. A kill just after a swap can
   leave an original with [no undo record](undo.md#an-earlier-original-is-still-held).

   ```bash
   docker compose stop -t 60 holdfast
   docker compose ps -a holdfast        # must say Exited
   ```

   If you run [worker nodes](docker.md#worker-nodes), stop those too: server and workers must run
   the same version.

2. Copy the ledger, with the two files that say what you ran:

   ```bash
   mkdir state-before-upgrade
   sudo sh -c 'cp -a state/jobs.db* state-before-upgrade/'
   cp -a docker-compose.yml config.yaml state-before-upgrade/
   ls -l state-before-upgrade           # must list jobs.db
   ```

   `cp -a` keeps the owner and mode, which holdfast needs when you put the files back.
   Use a new directory name each time, so that one copy never overwrites or mixes with another.

**Take `jobs.db-wal` whenever it is there.** The `*` above does. SQLite writes changes to that file
first and folds them into `jobs.db` later, so with a `jobs.db-wal` present, `jobs.db` alone can be
missing the newest rows. A clean stop should fold it in and remove it, but builds up to and
including v0.7.2 could leave it behind, and any build does when it is killed or the power fails.
If you see only `jobs.db`, that is complete. A command that only reads the ledger, such as
`validate`, can also leave a `jobs.db-wal`; copy it all the same. A `jobs.db-shm` may be copied or
left out: SQLite makes it again.

**Copy only while holdfast is stopped.** The files change under a running one, and the copy may
not be usable.

## Upgrade

1. Find the digest of the release you want, and change both the tag and the digest in the
   `image:` line of `docker-compose.yml`:

   ```bash
   docker buildx imagetools inspect ghcr.io/nschatz/holdfast:vX.Y.Z
   ```

2. Make sure your library is mounted. A start
   [accepts what is mounted then](filesystem.md#storage-that-goes-away): files missing from an
   empty mount point count as deleted.

3. Pull the image, check the configuration with it, and start:

   ```bash
   docker compose pull holdfast
   docker compose run --rm holdfast validate --config /config/config.yaml
   docker compose up -d holdfast
   docker compose logs -f holdfast
   ```

   The log has one `migration step applied` line for each schema step.

`run`, `serve`, `restore`, `requeue`, `resolve` and `reroot --apply` all move the ledger to the
new version, so take the copy before you run any of them with the new image. `validate`, `plan`,
`analyze`, `export` and `reroot` without `--apply` do not.

## If it does not start

`docker compose logs holdfast` names the reason. With `restart: unless-stopped` the container
tries again and repeats it, so stop it while you look.

| the log says | what it means |
|---|---|
| `refusing to start - N problem(s) with the storage` | a library root is missing or cannot be read, or storage is not local and not declared. The message names each path and, where one helps, the line to add: [filesystem.md](filesystem.md#opting-in). This is decided before the ledger is opened |
| `opening job store: store: migration N (...)` | that schema step failed and was undone, for example because the disk is full. Steps before it are kept, so the ledger may already be too new for the old build |
| `refusing to start: the ledger ... cannot be written` | the account holdfast runs as may not write `jobs.db` or its folder, for example after files were put back as root. The message names both: [ledger permissions](docker.md#ledger-permissions) |
| `database schema version 28 is newer than this build supports (26)` | you are running an older build on a newer ledger: [go back](#going-back) with the copy, or run the newer build. Nothing was changed |
| `unknown config key` | the configuration has a key this build does not know: a typing error, or a key from a newer release |

## What you will see change after v0.7.2

- **Each file's storage is checked, not only at the start.** holdfast looks before a file's job
  begins and again before the swap. A file on storage the start did not accept is left alone, with
  a `warn` in the log: [after the start](filesystem.md#after-the-start).
- **A start can ask for an `allow_non_local` entry it did not ask for before.** If a share is
  mounted over the folder your disk is mounted in, the path leads to the share, although the disk
  is still listed. holdfast used to name the disk and start. It now names the share and refuses:
  [how to tell, and what to do](filesystem.md#hidden-mount).
- **A drive that goes away no longer looks like deleted files.** holdfast keeps the ledger rows
  and the undo records there, logs a `warn`, and carries on with the rest of the library. Some
  cases stay held until a restart:
  [storage that goes away](filesystem.md#storage-that-goes-away).
- **Four new skip reasons**, `no-room`, `storage-not-accepted`, `earlier-original-held` and
  `undo-leftover-not-removed`. None counts as a failure, and the file is tried again on later scans:
  [the list of reasons](api-reference.md#skip-guards).
- **With the undo window on, a file can wait.** While holdfast still holds an earlier original for
  the same path, it does not replace the file there:
  [an earlier original is still held](undo.md#an-earlier-original-is-still-held).
- **A full disk skips a file instead of failing it.** A job now also leaves `job_min_free_gb`
  free, 1 GiB unless you set it, so a nearly full drive can skip files it used to take. A file an
  earlier build already gave up on over a full disk stays that way until you
  [requeue it](requeue.md).
- **The default audio or subtitle track of a new encode can differ.** If a language selection
  drops the default track, another kept track takes its place, and a source with no default track
  no longer gains one: [stream selection](profiles.md#stream-selection).
- **A path pattern with a final `/` or a leading `./` now works.** `Extras/`, `./Extras` and `Extras`
  name one directory. The first two used to match nothing, so an `exclude_paths` entry written like
  that starts to protect its directory, an `include_paths` entry starts to offer it, and an encode
  profile with `match: "**/4K/"` starts to apply. An older build reads them as nothing again: write
  them without the slash before you go back.
- **A pattern that matches nothing in the library is named**, with a `warn` at each start and in
  `holdfast plan`: [the list](profiles.md#unmatched-patterns).
- **A new ledger is readable by holdfast's own account only** (mode `0600`). **Yours keeps the
  mode it has.** After a new install, or if you start again with an empty ledger, a backup or an
  `export` that runs as another account needs access of its own:
  [ledger permissions](docker.md#ledger-permissions).
- **A ledger that cannot be written stops the start.** holdfast used to start, log a `warn` for
  every file and do nothing: [ledger permissions](docker.md#ledger-permissions).
- **A start without a ledger says so.** It makes a new one as before, and logs one `warn` with its
  path. If you see it after an upgrade, stop holdfast and look at the state volume.
- **`restore`, `resolve` and `requeue` are safe beside a running holdfast.** They could make its own
  writes to the ledger fail, so that a file it had just replaced had no row. Now each waits for the
  other.
- **`restore` and `resolve` need a ledger.** Without one they exit 1 and say where they looked.
  They used to make an empty one and answer that nothing is retained, or no job is parked.
- **`holdfast run` exits 1 when the ledger could not record every file**, for example on a full
  disk. It used to exit 0.

## Going back

First read [what you lose](#what-you-lose). If the new build stopped at the storage check, it
never opened the ledger: put the old image and configuration back and start.

1. While the new build still runs, write down the paths you have withheld since the upgrade. They
   are in the ledger you are about to replace. `$TOKEN` is your control token:

   ```bash
   curl -s -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/api/exclusions
   ```

2. Stop holdfast, and its workers if you have any:

   ```bash
   docker compose stop -t 60 holdfast
   docker compose ps -a holdfast        # must say Exited
   ```

3. If you use the [undo window](undo.md), save the list of originals the new build holds. The old
   ledger does not know the ones added since the upgrade:

   ```bash
   docker compose run --rm -T holdfast restore --config /config/config.yaml > originals-held.txt
   ```

   To put one back, do it now, while a build that knows it is in place:

   ```bash
   docker compose run --rm holdfast restore --config /config/config.yaml "/media/films/A Film.mkv"
   ```

4. Move the new ledger out of the way, **all of its files**, and put the copy back:

   ```bash
   mkdir state-after-upgrade
   sudo sh -c 'mv state/jobs.db* state-after-upgrade/'
   sudo sh -c 'cp -a state-before-upgrade/jobs.db* state/'
   sudo ls -l state                     # must list jobs.db
   ```

   If `jobs.db` is not in that list, do not start holdfast: it would begin an empty ledger without
   an error.

   Never leave a `jobs.db-wal` from one ledger beside the `jobs.db` of another: SQLite can apply
   it to the wrong file and damage it. Keep `state-after-upgrade` until you are sure.

5. Put the old image line back in `docker-compose.yml`, and take out of `config.yaml` every key
   you added for the new release, because the old build refuses a key it does not know. If you
   changed nothing else since, copy both files back:

   ```bash
   cp -a state-before-upgrade/docker-compose.yml state-before-upgrade/config.yaml .
   ```

6. Add the paths from step 1, and any original you restored since the upgrade, to
   [`exclude_paths`](profiles.md#path-filters) in `config.yaml`. Otherwise the old build may encode
   them. The entries are patterns, so put a backslash before each `[`, `]`, `{`, `}`, `*` and `?` in
   a name, and single quotes around it:

   ```yaml
   exclude_paths:
     - '/media/films/A Film \[1080p\].mkv'
   ```

7. Make sure the library is mounted, then start:

   ```bash
   docker compose pull holdfast
   docker compose run --rm holdfast validate --config /config/config.yaml
   docker compose up -d holdfast
   ```

   v0.7.2 and earlier do not have the protection for a drive that goes away: an undo record whose
   window has closed is dropped if its original is not there.

### What you lose

Going back changes the record, not your library. **A file the new build replaced stays replaced.**

- **Everything recorded since the copy**: history, quality scores, totals, health results and
  playback evidence. The old build looks at those files again. One that is already in the target
  codec is skipped; one the new build had skipped or failed for another reason may be tried again.
- **The undo records made since the copy.** Those originals stay on disk in `.holdfast-undo`
  folders beside your files, but the old build cannot restore them and never deletes them, so
  their space does not come back by itself. Compare `originals-held.txt` with what the old build
  lists and with what is on disk:

  ```bash
  docker compose run --rm holdfast restore --config /config/config.yaml   # with holdfast stopped
  sudo find /srv/media -path '*/.holdfast-undo/*' -type f
  ```

  An original on disk that the old build does not list is yours to deal with. Check that the
  replacement plays before you delete it by hand.
- **Restores made since the copy.** The file itself stays restored, but the old build does not know
  that and may encode it again. Step 6 prevents it.
- **Withheld paths added since the copy**, and swaps with an unknown outcome found since then that
  `holdfast resolve` would list.
- **What the newer build does better**, the storage checks above included.

If you upgrade again later, holdfast moves the ledger in `state/` forward as before. You can
instead put `state-after-upgrade` back, but that one does not know what the old build did.

### Without a copy

The old build cannot use the new ledger, so it can only start with an empty one. Do steps 1 to 3,
then move `state/jobs.db*` away as in step 4 without copying anything back, and go on from step 5.
You then lose all of the above for **every** file and not only since the upgrade: every undo
record, every withheld path and all history. The whole library is looked at again.
