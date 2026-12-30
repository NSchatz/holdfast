# Cutting a release

This is the operator runbook for the release path. It is written as the ordered procedure
the FIRST release went through and every later one repeats, because that order is the whole
safety property: each step says what leaves the machine, whether it can be undone and by
what. Most of the second half cannot.

Nothing in this repository proves the workflow still has the shape this document describes:
the mechanical gate over the shape of `release.yml` is retired, and `docs/test-mass.md`
carries the register and the reason. This runbook, and whoever reviews a change to
`release.yml`, are what hold it - see "What holds the release path" below for the properties
that review covers. Renaming the repository and flipping its visibility were never machine
acts here, and they stay the owner's. Pushing a minor `v*` tag and dispatching the release
dry run are no longer the owner's alone - decided 2026-09-29 by the owner (T37; the scope,
minor `v*` tags and the dry-run dispatch only, is inferred as I2): the program that plans this
repository may cut a minor release by this runbook once a goal's work is merged and CI is
green.

## Where this repository actually stands

**`v0.8.1` is the newest published version, and its run ran every step of the path green, as
the runs of `v0.3.0`, `v0.4.0`, `v0.5.0`, `v0.6.1`, `v0.7.1`, `v0.7.2` and `v0.8.0` did.** `v0.6.0` and `v0.7.0`
are tags whose runs failed before the promotion: neither became `:latest` and neither has a
GitHub release. Read this before anything below: several of the steps are already done, and
the ones that are done are in the irreversible set.

| fact | evidence |
|---|---|
| the dry run has been dispatched | run `29646149489`, `workflow_dispatch` on `main`, 2026-07-18 13:26Z, green. Its five publishing steps all show `skipped`. |
| `v0.1.0` has been released | run `29646482337`, tag push, 2026-07-18 13:37Z, green. Every step ran, including the promotion and the release. |
| `v0.2.0` has been released | run `34350141882`, tag push, 2026-09-09 12:17Z. Its `build` job is green; its `publish` job pushed the version tag, re-smoked the pushed artefact on both arches and promoted `:latest` - and then reported FAILURE at `publish/promote-latest` over a promotion that had landed. The run's conclusion is `failure`. `scripts/release-promote.sh` was fixed afterwards (S0075, commit `7862862`), which is why `v0.3.0` did not repeat it. |
| `v0.3.0` has been released | run `35461530675`, tag push, 2026-09-19 18:33Z, green END TO END. Every step of both jobs ran and succeeded, `publish/resolve-compose` and `publish/github-release` included - the first run ever to reach them. The dry run before it is `35460830277`, dispatched on `main` the same day, green with the publishing steps skipped. |
| `v0.4.0` has been released | run `37168110898`, tag push, 2026-10-04 01:28Z, green END TO END: every step of both jobs ran and succeeded. The dry run before it is `37166751433`, dispatched on `main` at the same commit (`c95dbb9`) the same day, green with the `publish` job skipped. It is the first release cut by the program that plans this repository (T37) and not by the owner's hand. |
| `v0.5.0` has been released | run `37505485830`, tag push, 2026-10-06, green END TO END. The dry run before it is `37501855960`, dispatched on `main` at the same commit (`dbe2be1`) the same day, green with the `publish` job skipped. |
| `v0.6.0` was tagged, and its run failed after the push | run `44449730229`, tag push, 2026-11-19 03:11Z, conclusion `failure`. Its `build` job is green; its `publish` job pushed the version tag (`publish/push-version` green) and then failed at `publish/resmoke`, in its `linux/arm64` pass (the smoke could not load `/usr/lib/x86_64-linux-gnu/dri/iHD_drv_video.so` inside the image). `publish/promote-latest`, `publish/resolve-compose` and `publish/github-release` were skipped, so the `v0.6.0` image is published but was never promoted, and no GitHub release carries it. The dry run before it is `44445516673`, at the same commit (`3224137`), green with the `publish` job skipped. |
| `v0.6.1` has been released | run `44456526125`, tag push, 2026-11-19 04:10Z, green END TO END. The dry run before it is `44453979509`, at the same commit (`0ac6781`), green with the `publish` job skipped. |
| `v0.7.0` was tagged, and its run published nothing | run `44476111401`, tag push, 2026-11-19 06:58Z, conclusion `failure`: its `build` job failed in the full gate (`make check`, `TestCoverArt_AC9_AFailedInvocationLeavesNothingBehind` in `internal/engine`), so its `publish` job was skipped. There is no `v0.7.0` image and no `v0.7.0` GitHub release, and `:latest` did not move. The dry run before it, `44473079664` at the same commit (`85c29d2`), passed that gate. |
| `v0.7.1` has been released | run `44488001865`, tag push, 2026-11-19 08:29Z, green END TO END. The dry run before it is `44484797056`, at the same commit (`7305a82`), green with the `publish` job skipped. |
| `v0.7.2` has been released | run `44828442185`, tag push, 2026-11-20 22:22Z, green END TO END. The dry run before it is `44823994562`, at the same commit (`eb22104`), green with the `publish` job skipped. |
| `v0.8.0` has been released | run `52403107653`, tag push, 2026-12-28 22:53Z, green END TO END. The dry run before it is `52385237139`, at the same commit (`61e2b5a`), green with the `publish` job skipped. |
| `v0.8.1` has been released | run `52765497753`, tag push, 2026-12-30 14:02Z, green END TO END. The dry run before it is `52760808151`, at the same commit (`8a68275`), green with the `publish` job skipped. |
| the newest image is published | `ghcr.io/nschatz/holdfast:v0.8.1` at `sha256:3bba81c5da4d9018fc0f7634e3150df0632f5a4b559f4bb38220e28a84443af4` - the multi-arch index, `linux/amd64` and `linux/arm64` - pulled back and re-smoked on both arches by run `52765497753`. `v0.8.0` stays published at `sha256:084c21055ae14b38e987b2a81ab02d58e7774cb5519c194b8cf7d42bf841ed40`, `v0.7.2` at `sha256:6155fbbcdd3f0d8d8c1d435309b7bb58f4978e75362180373b89f990ed725a1e`, `v0.7.1` at `sha256:a664e73ac6943a3c17a91eb54b71e99d3f45df50ad49d46c7d8cfa9cb3745061`, `v0.6.1` at `sha256:ef0335a005ab0dfdbf933a87ecbe9d8580b6aadbd7a0ec08f9e7ed16ac0d1c00`, `v0.5.0` at `sha256:cc991456834900f03a29e43716a9c73ccd765cebfc8514b604515070a8d1e8a1`, `v0.4.0` at `sha256:019f4a722222428f95d285d96c63c9e2d15882c7d0941681d6f19b8cc9288c8b`, `v0.3.0` stays published at `sha256:7c588db698a86b1b789bed38a3916ed34b2d065c97cc5ca2a23ff66792bf9a34`, `v0.2.0` at `sha256:cb5125e1e95c93ee05256a37a8878c30349b75bb2ee2918c6e7b0ee9b4a5ec32` and `v0.1.0` at `sha256:302242b66f9c160e69b1e7c37d57925ec593bc7ed0ee9df851af0ec58c7cd4b2`. `v0.6.0` is published at `sha256:44f5647d37b9cb73754aa8b4c560086dfaafd1b8ad81ab181a3964e08c8244de` but failed its re-smoke and was never promoted; `v0.7.0` has no image. |
| `:latest` points at it | `ghcr.io/nschatz/holdfast:latest` resolves to `sha256:3bba81c5da4d9018fc0f7634e3150df0632f5a4b559f4bb38220e28a84443af4`, the same index digest as `v0.8.1`. That promotion was asserted against the registry by `publish/resolve-compose` in the same run rather than left to a later check. |
| the two steps no run had ever taken have now run eight times | `publish/resolve-compose` and `publish/github-release` both show `success` on runs `35461530675`, `37168110898`, `37505485830`, `44456526125`, `44488001865`, `44828442185`, `52403107653` and `52765497753`. So the reference `docker-compose.yml` pins has been resolved against the registry by a release, and the `v0.3.0`, `v0.4.0`, `v0.5.0`, `v0.6.1`, `v0.7.1`, `v0.7.2`, `v0.8.0` and `v0.8.1` release objects were cut by the workflow rather than by hand. |
| the example deployment pins the newest version | `docker-compose.yml` pins `ghcr.io/nschatz/holdfast:v0.8.1` by that index digest, so both architectures resolve under it. |
| a GitHub release exists for each, except `v0.6.0` and `v0.7.0` | tag `v0.1.0`, cut by the workflow token. tag `v0.2.0`, cut BY HAND because `publish/github-release` was skipped. tag `v0.3.0`, cut by the workflow in run `35461530675`, carrying `holdfast_v0.3.0_linux_amd64.tar.gz`, `holdfast_v0.3.0_linux_arm64.tar.gz` and `SHA256SUMS` from that run's own `build` job. tag `v0.4.0`, cut by the workflow in run `37168110898`, carrying `holdfast_v0.4.0_linux_amd64.tar.gz`, `holdfast_v0.4.0_linux_arm64.tar.gz` and `SHA256SUMS` the same way, tag `v0.5.0` in run `37505485830` likewise, tag `v0.6.1` in run `44456526125`, tag `v0.7.1` in run `44488001865`, tag `v0.7.2` in run `44828442185`, tag `v0.8.0` in run `52403107653` and tag `v0.8.1` in run `52765497753`. Tags `v0.6.0` and `v0.7.0` have none: neither run reached `publish/github-release`. |
| the repository is public | `NSchatz/holdfast`, `visibility: public`. |
| the annotated tags are on origin | `refs/tags/v0.1.0` -> `3468562c`, pointing at commit `38fb8b3`. `refs/tags/v0.2.0` -> `2b109243`, pointing at commit `f525a9e`. `refs/tags/v0.3.0` -> `93823d06`, pointing at commit `7aed827`. `refs/tags/v0.4.0` -> `c6ca619a`, pointing at commit `c95dbb9`. `refs/tags/v0.5.0` -> `df612320`, pointing at commit `dbe2be1`. `refs/tags/v0.6.0` -> `c9e126ed`, pointing at commit `3224137`. `refs/tags/v0.6.1` -> `995d70fd`, pointing at commit `0ac6781`. `refs/tags/v0.7.0` -> `2f49f30a`, pointing at commit `85c29d2`. `refs/tags/v0.7.1` -> `ea24f1a5`, pointing at commit `7305a82`. `refs/tags/v0.7.2` -> `acf68f89`, pointing at commit `eb22104`. `refs/tags/v0.8.0` -> `61233d31`, pointing at commit `61e2b5a`. `refs/tags/v0.8.1` -> `0cf0fcf7`, pointing at commit `8a68275`. |

Re-derive any of it:

```sh
gh run list --workflow=release.yml --limit 30 --json conclusion,event,headBranch,createdAt
gh run view 34350141882 --json jobs --jq '.jobs[] | {name, steps: [.steps[] | {name, conclusion}]}'
gh api repos/NSchatz/holdfast/releases --jq '.[] | {tag_name, assets: [.assets[].name]}'
gh api repos/NSchatz/holdfast --jq '{name:.full_name, visibility:.visibility}'
docker buildx imagetools inspect ghcr.io/nschatz/holdfast:latest --format '{{.Manifest.Digest}}'
```

What this means for the steps below. Steps **1, 3 and 5** are done for good; they are
one-time acts and they have been taken. Steps **2 and 7** run again per release; step 7 has
run twelve times, `v0.1.0` to `v0.8.1`. Step **8** has been confirmed for `v0.8.1` against the
registry from an unauthenticated client, and a release asserts the compose reference on its
own. So the NEXT release is the same sequence it has always been: dispatch the dry run (2),
pick a version HIGHER THAN `v0.8.1` (4, 6), push that tag (7), confirm the pull (8),
regenerate and commit the API surface baseline (9). Every tag from `v0.1.0` to `v0.8.1` is
spent, `v0.6.0` and `v0.7.0` included: a released version's contents "MUST NOT be modified"
(semver.org), a pushed tag is not taken back, and nothing here can un-publish any of them.

## The irreversible set

These are the acts that cannot be taken back by re-running anything.

**The first ten are every step of `release.yml`'s `publish` job**, and that is the whole of
the inventory rather than a selection from it. `release.yml` is split so that every step
which could publish lives in that one job, and that job is the only one granted a write
permission - `packages: write` to push the image, `contents: write` to cut the release. A
step in the `build` job holds neither, so it can say `docker push` in any spelling it likes
and publish nothing; a step in `publish` holds both, whatever it says it does. The inventory
is therefore THE JOB, not the steps' text, and this table names every id in it: adding a step
to `publish` means adding a row here. That is stronger than a catalogue of publishing
commands and it is also the only version that survived review: deciding what an arbitrary
shell script does is undecidable, and six attempts to do it were each beaten by ordinary
shell.

**Every act below has already been taken**: all of them on 2026-07-18 for `v0.1.0`, and
every one up to and including `publish/promote-latest` again on 2026-09-09 for `v0.2.0`,
whose run skipped `publish/resolve-compose` and `publish/github-release` (the release object
at that tag was cut by hand instead). See the section above. Read the table as the standing
description of what each act costs, not as a list of decisions still open.

| act | what leaves this machine | can it be undone? |
|---|---|---|
| `publish/checkout` | nothing. It reads the tree the tag points at. It is listed because it runs inside the job that holds the write grant, and everything in that job is inventoried. | Yes, trivially: nothing left. |
| `publish/setup-qemu` | nothing. It installs the emulation the arm64 re-smoke needs. | Yes, trivially: nothing left. |
| `publish/setup-buildx` | nothing. It configures the builder. | Yes, trivially: nothing left. |
| `publish/setup-go` | nothing. It installs the pinned Go toolchain this job needs to build the single reader of `docker-compose.yml`'s image reference (`publish/resolve-compose` below). `make check` and its own `setup-go` are in the `build` job, on a different runner. | Yes, trivially: nothing left. |
| `publish/download-dist` | nothing. It fetches the tarballs the `build` job already gated, so the release ships exactly the bytes that were checked rather than a rebuild nobody smoked. | Yes, trivially: nothing left. |
| `publish/registry-login` | nothing yet, but this is where the job's `packages: write` token becomes a registry credential. Everything after it can publish. | Yes: a login is local to the runner and the runner is destroyed. |
| `publish/push-version` | the multi-arch image, at `ghcr.io/<owner>/<repo>:<version>`, pullable the moment it lands | No. A GHCR tag can be deleted, but not un-fetched: anyone who pulled it, and any cache that mirrored it, keeps the bytes. Deleting it also breaks the compose files of anyone who pinned it. Supersede it with a higher version instead. |
| `publish/resmoke` | nothing. It pulls the pushed artefact back, for BOTH architectures, and drives a real encode through it. It is the gate on what was published rather than on a local build of it, and it runs before the floating reference moves so that a failure here leaves `:latest` where it was. | Yes, trivially: nothing left. |
| `publish/promote-latest` | `:latest` starts resolving to that digest, for every user running `docker compose pull` | Partly. `:latest` can be re-pointed at an older digest by re-running `docker buildx imagetools create`, but everyone who pulled in between already has the new image, and containers already recreated from it stay recreated. |
| `publish/resolve-compose` | nothing. It resolves the exact reference `docker-compose.yml` hands users and fails the release if it does not resolve to the digest this run gated. | Yes, trivially: nothing left - but a failure here means something already published is wrong, which is not undone by this step failing. |
| `publish/github-release` | a GitHub release, its notes, and the source/binary tarballs | Partly. The release object can be deleted; the tarballs it served, the notification it sent to watchers, and any mirror of the tag cannot. |
| the git tag itself | an annotated tag on origin, which the Go module proxy may fetch | No, in the sense that matters. `git push --delete` removes the ref, but the Go module proxy caches a version permanently once anything requests it, and a released version's contents "MUST NOT be modified" (semver.org). `retract` in `go.mod` does not unpublish either: the Go modules reference is explicit that retracted versions "should remain available in version control repositories and on module proxies". |
| the repository rename | the module path, the image reference and every link that names the repository | No. Go has **no module-path rename primitive**, nothing rewrites an image reference sitting in a user's compose file, and GitHub's redirect from the old name survives only while the old name is left permanently vacant. This is why the rename is part of THIS set and not a cosmetic follow-up: after the first tag it can no longer be done cleanly at all. |
| making the repository public | the whole history, every commit message, every file ever committed | No. Anything fetched, forked, mirrored or indexed while it is public stays fetched. Making it private again removes access, not copies. |

Everything before step 5 is reversible in principle. From step 5 on, nothing is - and
steps 5 and 7 have already been taken, so this repository is past that line already.

## 1. Land the branch first

`workflow_dispatch` is offered by GitHub only for a workflow already on the DEFAULT
branch, so the dry run in step 2 cannot be run from a pull request. Merge first, then
dispatch.

Status: done. The workflow has been on `main` since 2026-07-13.

Undone by: reverting the merge. Nothing has left the machine at this point.

## 2. Dispatch the dry run, and read its artifacts

Actions -> Release -> Run workflow, on the default branch. `workflow_dispatch` is always a
dry run: the planning step sets `publish=false`, the whole `publish` job is guarded on that
value, and that job is the only one holding a write permission. So a dispatch runs the
`build` job alone, with `contents: read` and nothing else - it could not publish if a step
tried. It still does everything else, which is the point.

Status: done on 2026-07-18 (run `29646149489`), on 2026-09-19 (run `35460830277`, green,
publishing steps skipped) before the `v0.3.0` tag, and on 2026-10-04 (run `37166751433`, green, the
`publish` job skipped, the plan line `publish=false  version=0.0.0-dev-c95dbb9`) before the
`v0.4.0` tag, and on 2026-10-06 (run `37501855960`, green, the plan line
`publish=false  version=0.0.0-dev-dbe2be1`) before the `v0.5.0` tag, and before each later tag:
`44445516673` (`v0.6.0`), `44453979509` (`v0.6.1`), `44473079664` (`v0.7.0`), `44484797056`
(`v0.7.1`), `44823994562` (`v0.7.2`, the plan line `publish=false  version=0.0.0-dev-eb22104`),
`52385237139` (`v0.8.0`) and `52760808151` (`v0.8.1`),
each green with the `publish` job skipped. Dispatch it again after any change
to `release.yml` or to the gate: it is free, it publishes nothing, and it is the only way to
see the whole path run before a tag commits you to it.

Wait for a green run, then check that it actually did the work rather than skipping to the
end:

- The **plan** step's log line reads `publish=false version=0.0.0-dev-<sha> ...`. If it
  says `publish=true`, stop: the dispatch would publish. (`make check` refuses that state,
  so seeing it means the workflow on the default branch is not the one that was gated.)
- **the full gate (make check)** ran, and is green. This is the real-ffmpeg fixture suite,
  including the data-safety proof, not a subset.
- **both** image builds ran, and **both** smoke tests: `smoke test the image (real encode,
  real gate)` drove a real encode inside the amd64 container, and `smoke test the arm64
  image` executed the cross-built arm64 binary under QEMU.
- The run's **artifact** `release-dist-0.0.0-dev-<sha>` is present. Download it. It must
  contain `holdfast_<version>_linux_amd64.tar.gz`, `holdfast_<version>_linux_arm64.tar.gz`
  and `SHA256SUMS`. Untar one and confirm `LICENSE` and `NOTICE` are inside it beside the
  binary: holdfast is AGPL-3.0-only and a tarball that ships the binary alone distributes
  it with no licence at all.
- Confirm **nothing new** was published: the whole **`publish` job** shows as **skipped**.
  That is the assertion, and it is the only one available now that
  `ghcr.io/nschatz/holdfast` exists: "the package is absent" stopped being a check on
  2026-07-18. If that job ran, stop - a dispatch that starts the job holding
  `packages: write` is the state this whole path is shaped to make impossible, so seeing it
  means the workflow on the default branch is not the one this runbook describes.

Undone by: nothing to undo; a dispatch publishes nothing. This step exists precisely so that
a change to the release path is exercised before a tag commits it.

## 3. The repository must already carry the name the example deployment pulls

`release.yml` never spells the image out. It derives it:
`ghcr.io/$(echo "$GITHUB_REPOSITORY" | tr '[:upper:]' '[:lower:]')`. So the GitHub
repository's name IS the published image reference, and the NAME half of what
`docker-compose.yml` pins has to be that same reference.

Check, before anything is published:

```sh
gh repo view --json nameWithOwner -q .nameWithOwner   # must be NSchatz/holdfast
go run ./scripts/compose-image-ref                    # ghcr.io/nschatz/holdfast:vX.Y.Z@sha256:…
make check                                            # refuses a floating or undigested pin
```

That second command is the ONE reader of the compose file's image reference, and it is the
same one `scripts/resolve-compose-image.sh` uses at release time. Do not grep for `image:`
instead: a second reader agrees on today's file and diverges on the shapes that matter.

Reading the two and comparing the NAME halves is YOURS: nothing here holds the compose
file's name against the repository's own. What `make check` still refuses, in
`scripts/check-pins.sh`, is a compose reference that carries no `@sha256:` digest, and one
that pins the tag a release MOVES: the example deployment pins a version, and `:latest` is
published rather than depended on.

Status: done. The repository is `NSchatz/holdfast` and `docker-compose.yml` pins
`ghcr.io/nschatz/holdfast:v0.8.1` by digest, which is the multi-arch index `v0.8.1` published
under.

The window for this closed with the first release. A rename now would not just be
irreversible, it would strand what is already out: `ghcr.io/nschatz/holdfast:v0.1.0` and
`:latest` stay published under the old name, the old module path is in the Go proxy, and
nothing rewrites the reference in a compose file somebody already copied. If the repository
must ever be renamed, treat the published references as permanent and plan a redirect for
them, not a rename of them. When you do rename anything, leave the old name permanently
vacant: GitHub redirects it, but reclaiming the old name kills the redirect and silently
serves a different repository in its place.

Undone by: nothing, now that a release has published under this name. Before the first
release it was undone by renaming back.

## 4. Pick a version nothing has used

Every tag from `v0.1.0` to `v0.8.1` is taken, `v0.6.0` and `v0.7.0` included (the table at
the top names each tag object and its commit). An annotated `v0.1.0` is on origin (`3468562c`,
pointing at commit `38fb8b3`) and an annotated `v0.2.0` is too (`2b109243`, pointing at
commit `f525a9e`); a release run stands behind each, and a GitHub release and a published
image carry each name.

**Do not delete and re-create it.** The runbook used to say you could, on the premise that
nothing had consumed it; that premise is false. Semantic Versioning is explicit that "the
contents of that version MUST NOT be modified", and re-pointing the tag would do exactly
that: one version name, two different artefacts, with the first one already pulled and
already in the release object. Deleting the tag would not un-publish either of them - a
GHCR tag can be removed but not un-fetched, and the Go module proxy caches a version
permanently once anything requests it.

So:

- **Cut the next release at a HIGHER version** than every tag on origin. That is
  the only supported move.
- Do not re-push an existing tag. `release.yml` triggers on `push: tags: ["v*"]`, so
  re-delivering `v0.1.0` or `v0.2.0` would build and publish an image from that stale tree
  under a name that already means something else.
- If a released version turns out to be broken, supersede it. Deleting it breaks the compose
  file of everyone who pinned it and takes back nothing.

Undone by: nothing needs undoing; choosing a version costs nothing until step 7.

## 5. Make the repository public

The image inherits the repository's visibility: while the repository is private, GHCR
serves the package only to authenticated users, so a stranger cannot pull it and the north
star is not testable.

Status: done. `NSchatz/holdfast` is public. This was the first irreversible act, and
everything in the history became public with it.

Undone by: nothing. See the table above. Making the repository private again removes access,
not copies.

## 6. Choose the tag

The major version must be zero. `release.yml` refuses anything else before it publishes,
and says why. See "Before a major version above zero" below for what would have to be true
first.

- Format: `v0.MINOR.PATCH`, optionally with a pre-release suffix (`v0.3.0-rc1`).
- A suffixed tag is a pre-release: it publishes the version tag and cuts a pre-release, but
  does NOT become `:latest`. Use one if you want a rehearsal that real users will not pull.
- Pick a version nothing has used. See step 4.

Undone by: nothing yet; choosing is free.

## 7. Push the tag

```sh
git tag -a v0.4.0 -m "v0.4.0"
git push origin v0.4.0
```

`make release RELEASE_VERSION=v0.4.0` does exactly this, on origin's `main`, after refusing a
version step 6 rules out, a version already tagged, and a commit with no green release dry
run (`scripts/release-tag.sh`; `scripts/release-tag-selftest.sh` defeats each refusal).

That is the whole trigger. There is deliberately no "publish" checkbox: the only thing that
can publish is a tag, so a release always carries a real version name.

**This is the second irreversible act, and it starts the other three.** The run then, in
this order: runs the full `make check`; builds and smokes both architectures; pushes the
version tag ONLY; pulls that artifact back for both architectures and re-smokes it;
promotes `:latest` onto the same digest; resolves BOTH `:latest` (which must now carry the
digest this run gated) and the reference `docker-compose.yml` pins (which must resolve to an
image at all) against the registry; cuts the GitHub release. `make check` refuses any
reordering of that, and refuses any step before the promotion being marked
`continue-on-error`.

If any gate or smoke run fails, the run stops there and `:latest` stays exactly where it
was: the `publish` job `needs: build` and its `if:` calls no status function, so GitHub does
not start it when what it needs failed - and it is the only job that holds a write
permission, so nothing else could publish in its place. On the first release
`:latest` did not exist yet, so a failure would have left nothing published at all; from
now on it means `:latest` keeps resolving to the previous release, which is the property
`make check` asserts by re-deciding every guard with the run marked failed.

Status: done twelve times. For `v0.1.0` on 2026-07-18 (run `29646482337`), which ran in
exactly the order above. For `v0.2.0` on 2026-09-09 (run `34350141882`), which ran that order
as far as the promotion and then reported FAILURE at `publish/promote-latest` over a promotion
that had landed, so `publish/resolve-compose` and `publish/github-release` were skipped and
that release object was cut by hand afterwards. For `v0.3.0` on 2026-09-19 (run
`35461530675`), which ran the whole order green, the two skipped steps included. For `v0.4.0`
on 2026-10-04 (run `37168110898`), which ran the whole order green again, on the commit the dry
run and CI had both passed. For `v0.5.0` on 2026-10-06 (run `37505485830`), green the same
way. For `v0.6.0` on 2026-11-19 (run `44449730229`), which pushed the version tag and then
failed at `publish/resmoke`, so `:latest` stayed where it was and no release object was cut.
For `v0.6.1` the same day (run `44456526125`), green. For `v0.7.0` the same day (run
`44476111401`), which failed in the `build` job's gate and published nothing. For `v0.7.1` the
same day (run `44488001865`), green. For `v0.7.2` on 2026-11-20 (run `44828442185`), green, on
the commit its dry run had passed. For `v0.8.0` on 2026-12-28 (run `52403107653`), green, on the
commit its dry run had passed. For `v0.8.1` on 2026-12-30 (run `52765497753`), green, the same
way. Doing it again means a higher version, per step 4.

Undone by: nothing. See the table above.

## 8. Pull it the way a stranger would

From a machine that is not yours, with no credentials:

```sh
docker pull ghcr.io/nschatz/holdfast:latest
docker run --rm ghcr.io/nschatz/holdfast:latest version
mkdir -p /tmp/holdfast-check && cd /tmp/holdfast-check
curl -fsSLO https://raw.githubusercontent.com/NSchatz/holdfast/main/docker-compose.yml
docker compose config -q
docker compose pull
```

`docker compose pull` is the acceptance test for the whole phase: it resolves the exact
reference the published compose file pins, tag and digest together. Every release from now
on asserts it on its own (`scripts/resolve-compose-image.sh` runs after the promotion, fails
the release if `:latest` does not resolve to the digest the run just gated, and fails it if
the reference `docker-compose.yml` pins does not resolve at all), so this is confirmation,
not the only check.

Status: confirmed for `v0.8.1`, from an unauthenticated client: an anonymous registry token
and a manifest HEAD for `ghcr.io/nschatz/holdfast:v0.8.1` and `:latest` both answer
`sha256:3bba81c5da4d9018fc0f7634e3150df0632f5a4b559f4bb38220e28a84443af4`, so the package is public and a stranger can
pull it. The `v0.8.1` reference `docker-compose.yml` now pins resolves to that same index
digest. What this record does NOT confirm is the rest of the sentence below: that a release
has been pointed at a real library on a machine that is not the builder's. If a pull ever 401s
or 404s, the package has been made private again: link it to the repository and set it public
in the package settings.

Then point it at a real library and let it run. That is the north star, and until this step
passes on someone else's machine, nothing above proves it.

Undone by: nothing to undo.

## 9. Regenerate the API surface baseline and commit it

`docs/api-schema.json` is the committed record of the HTTP surface of the LAST RELEASED
version, and `make api-schema-diff` compares every later build against it on every
`make check`. Until this step runs, that record still describes the PREVIOUS release, so
every addition made since it shipped goes on being reported as an addition - which is
harmless but is not what the file claims to be.

From a clean checkout of the tag you just pushed:

```sh
git fetch --tags && git checkout v0.4.0
make api-schema-baseline      # prints the endpoint count and the version it recorded
```

The command writes the file and then reads back what it wrote, failing if the result does
not parse as the document the gate consumes or records no version. The version it records is
`git describe`, so run it ON the tag: a run from an untagged commit records a development
build's identity and the file then names a version nobody released.

Commit the result to the default branch, on its own, with a message naming the tag:

```sh
git checkout main && git checkout v0.4.0 -- docs/api-schema.json
git commit -m "chore: record the v0.4.0 HTTP surface baseline" docs/api-schema.json
```

This is the step the release workflow cannot take for you: a tag-triggered run has
`contents: read` in the job that could do it and cannot push to the default branch, and the
job that holds a write grant is the one that publishes. So it is yours.

Also clear `.api-schema-breaks.yaml` of any entry this release has now carried. The gate
fails on a record whose difference the tree no longer has, so a stale entry reds the next
`make check` rather than sitting there as a standing exemption - but deleting it here is
what makes that a tidy-up instead of a surprise.

Undone by: `git revert` of that commit. Nothing has left the machine - the file is a record
this repository keeps about itself, and no published artefact reads it. It is the only step
after the tag push that is fully reversible.

Status: done for `v0.8.1` on 2026-12-30 - `docs/api-schema.json` records 38 endpoints at
`holdfast v0.8.1` (38 at `v0.8.0` and at `v0.7.2`, 36 at `v0.5.0` and at `v0.4.0`, 23 at `v0.3.0`), regenerated on
the tag and committed to `main` through the pull request that records the release, which CI gates. The baseline was
not regenerated for `v0.6.1` or `v0.7.1`, so it moved from `v0.5.0` straight to `v0.7.2`, and from
there to `v0.8.0` and `v0.8.1`. Every difference is additive: from `v0.5.0` to `v0.7.2` `GET /api/playback` and
`QUERY /metrics`, from `v0.7.2` to `v0.8.0` a `304` and the fields `roots_age_seconds` and
`undo_retention`, and from `v0.8.0` to `v0.8.1` nothing. `.api-schema-breaks.yaml` is empty, which is its correct state: no release since
`v0.5.0` carried a recorded break.

## Known limits

### Backport tags move `:latest` backwards

`release.yml` records this and does not fix it. A backport tag (`v0.2.4` cut after
`v0.3.0`) is not a pre-release, so the promotion would move `:latest` back onto the older
release. Until the promotion is gated on a version comparison, cut backports from a
maintenance branch and accept it, or push the backport as a pre-release so it never
promotes. Nothing catches this: no check in this repository compares the version a run is
publishing with the version `:latest` already points at.

### Before a major version above zero

The release path refuses a tag whose major version is not zero, and points here.

Semantic Versioning: major version zero "is for initial development. Anything MAY change at
any time. The public API SHOULD NOT be considered stable." Version 1.0.0 "defines the
public API", and once released, "the contents of that version MUST NOT be modified". So
cutting a non-zero major is not a bigger number, it is a promise, and it is one this
project has not made about three surfaces:

- **the configuration keys** - every key `internal/config` accepts, and the `HOLDFAST_*`
  environment overrides that shadow them
- **the HTTP surface** - the routes `internal/server` serves and the JSON shapes they
  return, including which fields may be `null`
- **the metric names** - the `holdfast_*` Prometheus namespace, where a rename silently
  breaks every dashboard built on it

The HTTP surface is now enumerated and drift-gated: the running server generates it at
`GET /api/schema`, `docs/api-schema.json` records the last release's copy, and
`make api-schema-diff` refuses a breaking change to it on every `make check`. That is one of
the three. The configuration keys and the metric names are still neither enumerated nor
drift-gated, and declaring the set stable means doing for them what step 9 and that gate do
for this one, and only then editing the refusal in `release.yml`'s plan step. Until those
records exist, a non-zero major would be a promise nobody could check.
## What holds the release path, now that no gate does

A committed program used to decide, on every `make check`, that `release.yml` still had the
shape this document describes. It is retired: its subject was the shape of a workflow file
rather than the transcode-and-delete behaviour this repository exists to be trusted about,
and that grading belongs to review (`docs/test-mass.md` carries the register and the
reason). What it asserted is written here instead, as the properties a reviewer of
`release.yml` holds it to. Nothing below is checked by a machine.

**A dispatch publishes nothing, because it holds no credential.** `release.yml` is split so
that every step which could publish lives in the `publish` job. That job is the only one
granted a write permission, and its `if:` runs it only when the planning step says a tag is
being released. The `build` job - the whole of a dry run - holds `contents: read`, so a step
in it may say `docker push` in any spelling, quoting or nesting at all and publish nothing:
the registry refuses a read-only token. The workflow's top-level `permissions:` is
`contents: read`, so a job that forgets to declare its own inherits read rather than write.

That split is the design, and it replaced a question nobody could answer. Six adversarial
reviews found six fail-opens in one direction in a reader that tried to decide whether a
step's text publishes: a publishing input the decision could not see, detectors that could
not cross a shell line continuation, a command catalogue that knew spellings and no
destination, a push inside a quoted `sh -c "..."` or `eval "..."`, and buildx's attached
shorthand `-otype=registry` read as "local". Running each step in a stubbed environment
moved the hole rather than closing it: every control such an environment has is an ordinary
shell object the step owns, `export PATH=/usr/bin:/bin` is one line, and `exec docker push`
never reaches a recorder at all. **Do not reintroduce a reader of step text.** If a step
needs to publish, put it in the job that holds the grant and give it a row in the table at
the top of this file. If it must not publish, put it in the job that holds none.

**What a reviewer checks, on any change to `release.yml`:**

- `on:` admits a tag push and a dispatch, and nothing else. A `push:` filter that admits a
  branch is the trap: `branches: ["v0.**"]` beside `tags: ["v*"]` makes a push to a BRANCH
  named `v0.9.9` an event whose `ref_name` is `v0.9.9`, which the planning logic - which
  cannot tell a branch from a tag - reads as a release. A bare `on: push` carries no filter
  at all, and a `workflow_dispatch:` with `inputs:` is how a publish tick-box gets added.
- No job that can run on a dispatch holds any `write` scope, declares an `environment:`,
  takes `secrets: inherit`, or carries registry `credentials:` on a `container:` or
  `services:` block. Each of those hands over something `permissions:` does not bound.
- The order in `publish` is: push the version reference, pull it back, smoke it on both
  architectures, and only then move `:latest` onto the digest that was smoked. The promotion
  is last and it is skipped for a pre-release. Nothing before it tolerates its own failure
  with `continue-on-error:`.
- Every step in `publish` has a row in the irreversible-set table above, by its `id:`.
- Each value a step is HANDED names this run's own planning output rather than a literal.
  `REF: ${IMAGE}:latest` on the re-smoke is one line that leaves the order, the grant and
  the step names untouched while the release pulls back and smokes the PREVIOUS release,
  and then promotes `:latest` onto the one it never smoked. `IMAGE:
  ghcr.io/nschatz/holdfast` written into the release notes is the same edit again. A literal
  that happens to equal what a real run produced is the failure mode a sample cannot catch,
  which is why the rule is "it must BE the output", not "it must look right".
- `FLOATING_TAG` is the one value a release DECLARES rather than derives, and it is a
  literal on purpose: `release.yml` names it once and `scripts/release-promote.sh` and
  `scripts/resolve-compose-image.sh` read it from there. It must not be the tag
  `docker-compose.yml` pins - retagging the version the example deployment pins would leave
  that file's tag and digest disagreeing the day the next release lands, and would modify
  the contents of an already-released version, which semver.org forbids outright.

**What a reviewer cannot see, stated rather than left to be found.** An earlier step in a
job can neuter a later one: writing `MAKEFLAGS=-n` to `$GITHUB_ENV`, or a `make` shim
directory to `$GITHUB_PATH`, makes the full gate run nothing while its step reads exactly as
it does today, and overwriting the `check:` target is as total as either. This is house
style rather than obfuscation - `release.yml` already puts the pinned ffmpeg in front of
`PATH` that way, three steps above the gate. What it costs, precisely: a release can publish
having gated less than its own log says it did. What it does not cost: nothing there can
hand a dry run a credential, because the `build` job holds `contents: read` whatever an
earlier step in it wrote.

**The example deployment's image reference has exactly ONE reader**, and it is
`scripts/compose-image-ref`. `scripts/resolve-compose-image.sh` asks that program rather
than parsing `docker-compose.yml` a second time, because two readers agree on today's file
and diverge on a quoted scalar, a second service with an `image:`, or an `image:` key nested
outside `services:` - the same "held in step by hope" shape the ffmpeg pin is parsed out of
the Dockerfile to avoid.

**What the release SCRIPTS do is proved by running them, not by reading them.**
`scripts/release-promote.sh`, `scripts/release-resmoke.sh` and
`scripts/resolve-compose-image.sh` are the bodies of three publishing steps. Each carries
its own named failure modes and its own exit code per mode; the promotion retags the exact
gated version reference onto the floating one and nothing else, and the re-smoke pulls the
pushed reference back for BOTH architectures and drives the packaging gate over each. They
live in files rather than inline in `release.yml` so each step invokes one program a
reviewer can read whole.
