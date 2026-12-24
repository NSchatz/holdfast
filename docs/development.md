# Development

The gate, the conventions and the identifier rule in full. `CLAUDE.md` carries the
must-knows and points here.

North star: a stranger can `docker run` it, point it at a library with a YAML
file, and trust it. It reclaims space, never trades a good file for a broken or
worse one, says what it did, survives crashes and restarts, and is declarable in
git.

<a id="build-from-source"></a>

## Build from source

Go 1.27 or later. [CONTRIBUTING.md](../CONTRIBUTING.md#setting-up) has the whole setup for changing holdfast; this is
what it takes to build and run it.

```bash
make build           # -> ./holdfast, without the web UI
make ui-build build  # the same binary with the web UI in it
make test            # go test -race ./...
make check           # THE gate, see below

make image           # build the container image (docker buildx)
make image-smoke     # build it, then drive a REAL encode inside it and assert the no-loss
                     # contract held. This - not "it built" - is the packaging gate CI runs
```

holdfast needs an ffmpeg with libx265 and libvmaf on `PATH`. `./scripts/install-ffmpeg.sh <dir>` puts the pinned
one, the one the image carries, in `<dir>/bin`, and `./scripts/install-dynhdr-tools.sh <dir>` puts the two tools
beside it that Dolby Vision and HDR10+ sources need. `make ui-build` needs Node in the version `web/.node-version`
names and pnpm in the one `web/package.json` names, and refuses any other. If you change holdfast and run it for
others over a network, build it with [your own source address](docker.md#source-offer).

The Go test suite drives **real ffmpeg**: it fails loudly if `ffmpeg` or `ffprobe` is missing, and
the tests of the quality gate fail without `libvmaf`. It does not skip, because a skipped safety
proof is a false green.

## Test and gate

The gate is `make check`, and the `check:` target IS its definition -
read the target rather than any prose about it (`make tier-full` is `check`; `make tier-fast` its quick subset). The Makefile owns the tool pins
and derives the nightly run's parallel parts from the `check:` line, so the nightly run, a release and a human run the
identical checks.

**CI is where the gate runs, and the only place** ([`AMENDMENT-2026-10-03-owner-2026-09-holdfast.md`](https://github.com/NSchatz/holdfast/blob/2fd9d5986a101e4ae9d5394d2a42a3a158e3a4bf/.claude/goals/AMENDMENT-2026-10-03-owner-2026-09-holdfast.md)). On
the development host no gate, tier, whole-package or `-race` suite or mutation run happens: push the branch, open the
PR, and read CI. A PR merges when its checks are green on its branch with main merged in, with the run's link in the
PR body.

**A PR runs only what its change touches, in 2 minutes or less** (`pr.yml`): `scripts/pr-scope.sh` picks the packages
the diff touches and every package that depends on them, and each check or selftest whose inputs changed. The job
`elapsed` is the run's one verdict: red when a job failed or was cancelled, or was skipped though the plan asked for it. It
prints the elapsed time and warns, never fails, past 2 minutes. internal/engine's real-encode suite never runs on a PR. A PR
that touches the engine or anything it depends on vets it and runs its fast tests under `-race` in their own job
(`engine-fast`): the tests its mutation slice names in `.gremlins.yaml`, which is their only list. The job is red if the
list cannot be read or is empty, if it names a test that does not exist, or if a named test did not run and pass. The
same job runs `TestProbeBudget_ProgressAddsNoSubprocess` in a step of its own: it encodes for real, so it is not in the
slice, where every mutant would pay for it. A
change to the Makefile, a workflow or `go.mod` runs every package, every check and those fast tests, but not the rest of
the engine's suite.
The tests run in 8 shards dealt by expected duration (`scripts/pr-shard.sh`, weights in
`scripts/pr-shard-weights.tsv`); when the shards drift apart, `scripts/pr-shard-weights-refresh.sh <run id>` rebuilds
the weights from a green run's uploaded `go test -json`.
`mutation.yml` stays diff-scoped on every PR and holds it to a mutation-score floor
([mutation-testing.md](mutation-testing.md)). Dependabot's weekly pin updates run
these same checks, and none merges on its own ([how the pins stay current](docker.md#the-image)). **The full gate runs nightly on main** (`ci.yml`: `make check` with the
engine suite, every selftest and the image smoke gate, plus `workflow_dispatch` to run it by hand); a red nightly
run is fixed on main before anything else merges. It runs in parallel jobs: `make gate-checks`, `make gate-selftests`,
and `make gate-tests`, which deals every package's tests, `internal/engine`'s included, over the `test` job's matrix (its
length is the shard count; the weights are the PR's file, refreshed from a `ci.yml` run). The job `build` is the run's
one verdict: green only when every other job succeeded, red on a failed, skipped or cancelled one. While working, one focused test (one
package, one `-run` filter) is the inner loop, not a gate.

The nightly run adds what `check` deliberately does not: the selftests that mutate a copy of the tree or grade the gate's
own wiring (`mutation`, `happy-path-log`, `api-schema-diff`, `pr-scope`, `gate-targets`), the config-schema self-test
(proves `validate` reds on a bad config) and the image smoke gate (`scripts/smoke-image.sh`, needs Docker).

The gate needs the pinned ffmpeg (`scripts/install-ffmpeg.sh`), and it is not
skipped when absent - a grader that skips is a false green. A focused test that needs a real encode
may run on the shared host; nothing larger runs there.

Never claim green without a green CI run. Every change that touches the engine
extends the fixture suite so it reds on that specific regression: a data-safety
tool proves its unhappy paths.

## Conventions

- Small, testable functions; fail safe; match Go idiom and the existing layout.
- No secrets, ever, and it is MECHANICAL now: `make secret-scan` refuses a tracked
  file carrying an issued credential or named like a credential store, and
  `make install-hooks` (the one setup step) puts it on the pre-commit path. Both `secret-scan` and
  its self-test ride `make check`. Synthetic `config.example.yaml` only; real `config.yaml` is gitignored.
- A credential is reached BY REFERENCE. `server_auth_token`, `server_read_token`, `notify_url`,
  `tautulli_api_key`, `radarr_api_key`, `sonarr_api_key`, `plex_token`, `jellyfin_api_key`, `webhook_token`, `node_token` and `server_tls_key` carry
  `file:<path>` or `cmd:<argv>`, never a value, and a literal in the file or in `HOLDFAST_*` refuses to
  start - a credential in holdfast's environment is inherited by every `ffmpeg` child.
  `config.SecretBearingKeys` is the closed list; a new credential-bearing key joins it or it is not one. A
  resolved value is a `secret.Value`, which renders as `<redacted>` through `fmt`, `slog`, JSON and text;
  `Expose()` is the only route to the plaintext, so grep for it. `docs/secrets.md` is the reference.
- Commit as the repository's configured git identity; no `Co-Authored-By` and no AI
  co-author trailer.
- No owner identity in a tracked file: the owner's name and email appear only in `LICENSE`
  and `NOTICE`, and synthetic identities stand in everywhere else. `make identity-scan`
  enforces it in `check`, reading the identity from the repository's first commit at run
  time, so the rule carries no copy of what it guards.
- Conventional Commits.
- Plain hyphens only - no en or em dashes, anywhere: " - " for a clause break, "1-5" for a
  range, and a Go escape (`\u2014`) where a test needs the character as input.
  `scripts/check-pins.sh` (section 13) fails on either character in any tracked file, in the
  worktree or the index, on every PR and in `check`; `LICENSE` and `NOTICE` alone are exempt,
  because licence text stays exactly as its upstream wrote it. `scripts/check-pins-selftest.sh`
  proves it still bites.
- No dates and no narrated history in `CLAUDE.md`. Git holds that. Work arrives as tasks
  from the owner's agent harness, not from a roadmap in the umbrella (decided by the owner,
  T2, T8); the retired program's brief, goal files and ledgers are pinned at
  https://github.com/NSchatz/holdfast/tree/2fd9d5986a101e4ae9d5394d2a42a3a158e3a4bf/.claude/goals.

## Identifier rule

Identifier rule: the phase IDs `TRANSCODE-1`...`TRANSCODE-17` (there is no
`TRANSCODE-10`) are historical labels and must survive - git log names the work by
them. The underscore forms are pre-rename identifiers and must not exist;
`scripts/check-pins.sh` fails on any that reappear and is mutation-tested to
prove it still bites. A line may quote a banned identifier only to prohibit it,
and only with a `rename-guard-allow` marker.

## Where holdfast comes from

holdfast is the Go port and build-out of a config-as-code HEVC transcoder that was a Bash script in a
private repository. That script held the same contract (verify, then swap, then delete; HDR-aware;
crash-safe) against a real-ffmpeg fixture suite, and `TRANSCODE-1`, the data-safety core, is its port:
skip guards, an encode to a temp in the source's directory, the full verify gate, the atomic swap, and
only then the delete. The persistent queue, the worker pool, the encoder matrix, the API, scheduling and
the image are built on top of it. Coming from the script: [migration.md](migration.md). The plan of
record and the research behind it are pinned in
[`.claude/goals/`](https://github.com/NSchatz/holdfast/tree/2fd9d5986a101e4ae9d5394d2a42a3a158e3a4bf/.claude/goals)
([the program brief](https://github.com/NSchatz/holdfast/blob/2fd9d5986a101e4ae9d5394d2a42a3a158e3a4bf/.claude/goals/2026-09-holdfast.md)).
A minor `v*` tag follows [release.md](release.md), which is the ordered runbook and says which of its steps
can be undone.

## References

`docs/features.md` what holdfast can do, what each part's default is, and what it will not do · `docs/configuration.md`
where a value comes from, the encoders, how much runs and when, and the queue order · `docs/commands.md` what each
command does and whether it can change a film, `plan` against `dry_run`, the bounds of `run`, the web UI and the API's
fail-safes · `docs/secrets.md` the reference forms, the resolver contract and its documented timeout bound, the
scanner's ruleset, exit codes and one setup step, and the identity scan · `docs/docker.md` deployment
(volumes, permissions, TZ, GPU passthrough, security posture) · `docs/upgrading.md` what to copy before an
upgrade, what changes and how to go back · `docs/migration.md` the cutover from the
Bash transcoder and Tdarr · `docs/post-swap-hook.md` the Radarr, Sonarr, Plex and Jellyfin clients: their keys and
requests, the arr re-download warning, the drain bound and the play hold · `docs/requeue.md` what a
terminal row records about the configuration it was decided under, and the lever for the rows a
configuration change cannot reason about · `docs/reroot.md` carrying the ledger across a library root
that moved: what it rewrites, the evidence it takes and what it refuses · `docs/test-mass.md` how much
of this repository is test code, what `scripts/test-mass.sh` counts, what was retired for grading presentation rather than behaviour, and
why line coverage is not assertion · `docs/mutation-testing.md` the mutation score floor, the figure it
is applied to, which packages are in the mutation domain and why each exclusion is there, what a pull
request runs against what the schedule runs, and how to reproduce either by hand ·
`docs/hardware-reports.md` how a hardware report is run, what it records and what it redacts · `docs/client-reports.md` the same for the owner's live check of Plex, Jellyfin, Sonarr and Radarr ·
`docs/encode-memory.md` the encode memory watchdog, the mux-queue bounds on every ffmpeg argv, and the
reproduction attempt behind them · `docs/encode-stall.md` why an encode can get stuck, when it counts as stuck, what the
limit rests on and what ending it does, and the encode that is ended because its output is already too large.
