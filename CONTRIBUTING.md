# Contributing to holdfast

holdfast deletes people's original films once it has replaced them. So the first question about every
change is whether it can lose or damage a file, and most of the rules below come from that.

## Reporting a bug

Open an [issue](https://github.com/NSchatz/holdfast/issues). What helps most:

- what `holdfast version` prints, and how you run it: which image, or a binary; CPU or graphics card
- the part of your configuration that matters, or what `holdfast validate` prints for it
- the log lines about one affected file, from its first line to its last
- what `ffprobe -show_format -show_streams` prints about that file

The tracker is public. Take out titles, paths and host names you do not want there, and never attach
a film. A made-up file that shows the same thing is worth more than anything else, and often one line
makes it:

```bash
ffmpeg -f lavfi -i testsrc2=duration=20:size=1280x720:rate=24 -f lavfi -i sine=duration=20 \
  -c:v libx264 -crf 10 -c:a aac sample.mkv
```

**If a film was lost or damaged**, stop holdfast first and leave its `state_dir` and every
`.holdfast-undo` folder as they are: the original may still be there ([docs/undo.md](docs/undo.md)).
Put "data loss" in the title.

**A security hole** does not go into an issue: [SECURITY.md](SECURITY.md) says where it goes.

## Proposing a change

For anything larger than a small fix, open an issue before you write it. Much has been decided
already, with the reasons written down: [the design rules](docs/design/README.md) and the
[non-goals](docs/features.md#what-it-will-not-do). Two things are nearly always declined: a check before the swap that
gets weaker or optional, and a new default that changes what an existing setup does.

## Setting up

You need Linux, git, make, curl, tar, xz and Go 1.27 or later.

```bash
git clone https://github.com/NSchatz/holdfast
cd holdfast
make install-hooks                                    # refuses a commit that carries a credential
./scripts/install-ffmpeg.sh "$HOME/holdfast-tools"    # the pinned ffmpeg, about 250 MB
./scripts/install-dynhdr-tools.sh "$HOME/holdfast-tools"
export PATH="$HOME/holdfast-tools/bin:$PATH"
make build                                            # ./holdfast, without the web page
```

The tests run real encodes, so they need this ffmpeg and not your distribution's: that one usually
has no libvmaf, and every test that scores a picture then fails. `make ui-build build` builds the web
page in as well. It needs Node, in the version `web/.node-version` names.

## Making a change

1. **Write the test first and see it fail.** A change to the engine comes with a test that fails
   without it, and that test uses a real file where it can.
2. **Run one test at a time.** CI runs the rest. The whole suite encodes real video and keeps a machine
   busy for half an hour or more:

   ```bash
   go test ./internal/engine -run '^TestCase1_AlreadyHEVCSkipped$'
   ```

3. **Change the text that describes it in the same pull request.** [docs/layout.md](docs/layout.md)
   says where everything lives.
4. **Use made-up names in tests and examples**, and plain hyphens instead of long dashes: a check
   refuses the long ones.
5. **Name the commit and the pull request as a
   [Conventional Commit](https://www.conventionalcommits.org)**, like
   `fix(engine): keep the chapter names of an MP4`. A pull request is about one thing, and it is
   merged as one commit under its title.

[docs/development.md](docs/development.md) has the conventions in full.

## What happens to a pull request

- A maintainer may have to start the checks for your first one.
- They run only what your change touches and take a few minutes. `elapsed` is the result of all of
  them. `mutation` breaks the lines you changed and asks whether a test notices.
- The real encodes are not part of them. For a change to the engine a maintainer runs the full gate on
  your branch before it is merged, and it runs on the main branch every night.

## Licence

holdfast is under the [AGPL-3.0](LICENSE), and what you contribute to it is as well.
