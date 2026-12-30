# holdfast

holdfast makes the video files in your library smaller. It replaces an original only after the new file has
passed every check against it. It is for people who host their own films and series, want disk space back, and
do not want to pay for it with a broken film. One YAML file says what it may do.

## What happens to a film

1. **Found.** holdfast scans the folders you name for files worth re-encoding, such as large H.264 films.
2. **Encoded beside the original.** The new file (HEVC, unless you choose another codec) is written to a
   working file in the same folder. The original is not touched.
3. **Checked.** The new file is compared with the original: [the checks](#the-checks).
4. **Swapped, if every check passes.** The new file takes the original's place in one step.
5. **Otherwise nothing changes.** The new file is thrown away, the original stays as it is, and the log says why.

<a id="non-goals"></a>

## Before you start

- **A swap is final unless you turn the undo window on.** It is off by default. The quick start turns it on.
- **Many files are skipped**, each with a reason: already HEVC or AV1, under 2,500 kb/s, more than one hard link
  (files you still seed), interlaced, most Dolby Vision ([every reason](docs/api-reference.md#skip-guards)).
- **The result is 10-bit HEVC.** Some browsers and TVs cannot play it, and your media server then converts it on
  every play. Try one film on your own devices first ([how to keep 8-bit](docs/profiles.md#keep-bit-depth)).
- **Closed captions stored inside the picture are lost.** Subtitle tracks are kept
  ([what is not carried](docs/features.md#not-carried)).
- **Radarr and Sonarr may download a film again** once it is x265 ([when, and how to avoid
  it](docs/post-swap-hook.md#x265-warning)).
- **It does not rename, move or manage a library**, and changes nothing about size, bars or sound unless you
  [ask for it](docs/features.md#on-request). Do not run another transcoder on the same folders.
- **Software encoding is slow**: hours for a long film. It is the default because it gives the smallest file for
  the quality. [Hardware](docs/configuration.md#hardware) is faster.
- **Network storage needs one explicit line.** On NFS, SMB or mergerfs holdfast refuses to start and prints the
  line to add. The guarantee is weaker there ([why](docs/filesystem.md)).
- **It is major version zero.** Keys and behaviour may change between releases.

## Quick start

With Docker. Get the compose file:

```bash
mkdir -p holdfast/state && cd holdfast
curl -fsSLO https://raw.githubusercontent.com/NSchatz/holdfast/main/docker-compose.yml
```

Change two lines in it: `user:` to the numeric owner of your films (`stat -c %u:%g /path/to/films` prints it),
and `/srv/media` to the folder that holds them. Give `state` to the same owner, such as
`sudo chown 1000:1000 state`. Then write `config.yaml` beside it:

```yaml
library_roots: [/media]     # your library, as the container sees it
state_dir: /state
server_addr: 0.0.0.0:8080   # the compose file publishes it on 127.0.0.1 only
undo_window_hours: 336      # keep each original for two weeks after its swap
scan_interval_sec: 86400    # once a day: find new films, release old originals
x265_open_gop: false        # a player can start at any keyframe
```

**While an original is kept, its swap frees no space.** Two weeks is long enough to notice a bad file.

Run these one at a time and read what each prints:

```bash
# 1. Is the configuration right?
docker compose run --rm holdfast validate --config /config/config.yaml
# 2. What would it do? This only reads.
docker compose run --rm holdfast plan --config /config/config.yaml
# 3. ONE film, for real. Change the path and keep --file: without it, run takes the whole library.
docker compose run --rm holdfast run --config /config/config.yaml --file "/media/Film (2001)/Film.mkv"
# 4. Five more, the smallest first.
docker compose run --rm holdfast run --config /config/config.yaml --queue-order smallest --limit-encodes 5
# 5. Which originals are held, and for how long?
docker compose run --rm holdfast restore --config /config/config.yaml
# 6. Put one back.
docker compose run --rm holdfast restore --config /config/config.yaml "/media/Film (2001)/Film.mkv"
```

Each film ends in one line: `DONE` with the new size and the space reclaimed, or `skip` or `FAIL` with the reason.
Play the new files on the devices you use, and jump around in them. Only then start on the whole library:

```bash
docker compose up -d
```

Watch it at <http://127.0.0.1:8080> on that machine ([from
elsewhere](docs/docker.md#the-control-surface)) or with `docker compose logs -f`. You can stop it at any time:
an unfinished encode is thrown away.

**From source**, with Go 1.27 and an ffmpeg that has libx265 and libvmaf ([how to get one, and how to add the web
UI](docs/development.md#build-from-source)). Put the same `config.yaml` in the clone, with your own paths and
without `server_addr`.

```bash
git clone https://github.com/NSchatz/holdfast && cd holdfast && make build
./holdfast validate --config config.yaml
./holdfast analyze --config config.yaml   # what is in the library; like plan, it only reads
./holdfast plan --config config.yaml
./holdfast run --config config.yaml --file "/srv/media/Film (2001)/Film.mkv"
./holdfast run --config config.yaml --queue-order smallest --limit-encodes 5
./holdfast serve --config config.yaml
```

## The checks

Every one is on by default. One failure, or one thing that cannot be measured, and the original stays.

| Question | How it is answered |
|---|---|
| Is it complete? | [Same length, same number of frames](docs/design/swap.md#swap-invariant) |
| Is each frame shown at the right time? | [Every timestamp is compared](docs/design/swap.md#timing-parity) |
| Are all tracks there? | Streams of each type are counted, [chapters compared](docs/design/swap.md#chapter-parity) |
| Are the colours and HDR data there? | [Bit depth, colour tags and HDR10 metadata are compared](docs/design/encode-plan.md#fidelity) |
| Does it decode, and start in players? | The video is decoded from end to end, and [started at up to 16 keyframes](docs/design/swap.md#playability) |
| Are sound and picture stored side by side? | [The place of every packet is checked](docs/design/swap.md#interleave), so a player never has to hunt for the sound |
| Does it look the same? | [VMAF](docs/design/quality-gate.md#vmaf-pooling), a score for how alike two videos look: the average, the worst frame, and colour on its own |
| Is it smaller? | It must be, or it is not used |

## How it compares

holdfast is not the only tool that checks before it replaces. Alchemist does, and by default keeps the original
too. Optimisarr does, and by default waits for you to press Replace. Tdarr, FileFlows and Unmanic can do far more,
through flows and plugins; there, what is checked before the original goes is up to what you build. holdfast does
one job, with every check on from the start and its whole configuration in a file you can keep in git.
[docs/comparison.md](docs/comparison.md) has the sources.

## Documentation

- **Set it up:** [Docker](docs/docker.md), [configuration](docs/configuration.md), [NAS and other
  storage](docs/filesystem.md), [coming from Tdarr](docs/migration.md), [secrets](docs/secrets.md)
- **Decide what it does:** [everything it can do](docs/features.md), [settings for part of a
  library](docs/profiles.md), [Plex, Jellyfin, Radarr and Sonarr](docs/post-swap-hook.md)
- **Run it:** [the commands](docs/commands.md), [the undo window](docs/undo.md),
  [upgrading](docs/upgrading.md), [stopping without losing an encode](docs/quiet.md), [retrying files](docs/requeue.md), [moving a library](docs/reroot.md),
  [API and metrics](docs/api-reference.md)
- **Check the reasoning:** [the design documents](docs/design/README.md)
- **Work on it:** [contributing](CONTRIBUTING.md), [development](docs/development.md), [where things
  live](docs/layout.md)

## Status, licence and contributing

Major version zero. The [releases page](https://github.com/NSchatz/holdfast/releases) says what changed, and
[upgrading](docs/upgrading.md) how to go back.

[AGPL-3.0](LICENSE). If you run a modified holdfast for others over a network,
[offer them its source](docs/docker.md#source-offer).

Bug reports and pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) says how, and what to leave out of a
public issue.
