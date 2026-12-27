# Mutation testing

Line coverage proves that a line EXECUTED. It proves nothing about whether anything
asserted on it: a suite can run every statement of the swap path and assert nothing about
what it did. This repository deletes a source file once a replacement has passed its
gates, and the gates are the tests, so "the suite ran" and "the suite would have noticed"
are not the same claim and only the second one is worth anything here.

A mutation run measures the second. It introduces a deliberate fault into one line, runs
the tests of the package that line is in, and records whether they failed. A fault the
tests notice is KILLED; one they run straight past is LIVED.

The runner is [gremlins](https://gremlins.dev). The Makefile owns its pin, the way it owns
`staticcheck` and `govulncheck`, and it is installed from that pin into a temporary
directory that is thrown away with the run: it is not a requirement of this module and does
not appear in `go.mod`.

## The floor

<!-- mutation-floor -->
The floor is **70%**, and a run below it exits non-zero naming the measured score and the
floor.

It lives in `.gremlins.yaml`, as `unleash.threshold.efficacy`, and nowhere else. The
workflow does not carry it, the Makefile does not carry it, and neither run passes it on a
command line. `make mutation-shape` reads it out of that file and out of this document and
refuses to pass if the two disagree.

The remedy for a run below the floor is an assertion that kills a surviving mutant. It is
never a lower floor, and it is never a wider exclusion list: a floor moved to fit the
number it is measuring is not a floor.

## The score the floor is applied to

    mutation score = KILLED / (KILLED + LIVED)

That is the percentage of the faults the suite RAN that it also CAUGHT. Mutants the
compiler rejects (NOT VIABLE) are outside the calculation, and so are mutants on lines no
test reaches at all (NOT COVERED).

The other figure the runner reports, mutant coverage, is
`(KILLED + LIVED) / (KILLED + LIVED + NOT_COVERED)`. It measures REACH rather than
assertion, which is what the line-coverage figure already claims, and it is deliberately
NOT enforced here. One floor, one figure: a red run means the assertions are thin, and it
never means something else.

A mutant whose test run exceeded its time budget is TIMED OUT, and the runner puts it in
neither figure. The published report carries the count, because a run with many of them
measured the machine as much as it measured the suite. `.gremlins.yaml` sets the timeout
budget as a generous multiple of the coverage run, and gives each mutated test process one
CPU so that the runner's own parallelism does not oversubscribe the machine, because a
busy machine quietly shrinks the number of mutants the score is computed over.

The runner uses at most 4 workers (`unleash.workers` in `.gremlins.yaml`), whatever the
machine has. Each worker copies the module into the temp dir and links a test binary there
per mutant; with one worker per core on a 56-core shared host a diff-scoped run wrote 878 MB
to one disk in a minute (`/proc/<pid>/io`, 2026-10-03) and every other job on the host waited
behind it. A hosted CI runner has 4 cores, so the pull-request and scheduled runs are as they
were. `scripts/mutation.sh` puts the run's temp files and its Go build cache on a RAM-backed scratch directory where
the host has one with 3 GiB free (`/scratch`, or the directory `HOLDFAST_MUTATION_SCRATCH`
names), prints which directory it used, and otherwise leaves `TMPDIR` as the caller set it.

## The mutation domain

The domain is the module MINUS the list below, PLUS the slices further down (named files of
an excluded package, judged by named tests). Every Go file outside these paths is
mutable, including files in packages that carry no tests at all: those score NOT COVERED,
which the floor's figure ignores, and they begin to count on the day someone tests them.

An excluded path is an UNMEASURED path. That is the honest weak point of this gate, which
is why the list is short, why every entry carries its reason here, and why
`make mutation-shape` refuses to let this table drift away from `.gremlins.yaml`.

An entry earns its place one way: re-running that package's own suite once per mutant does
not finish. The timings below are wall-clock `go test` measurements of the suite, and a
mutant costs one of them.

Needing the real ffmpeg is NOT by itself a reason to be outside the domain. `internal/probe`
and `internal/encoder` drive the real `ffmpeg` and `ffprobe`, fail loud without them, and are
inside the domain at 1.2 and 0.7 seconds a suite - so the job that runs the mutation installs
the pinned build through `scripts/install-ffmpeg.sh`, exactly the way `ci.yml` does. The gate
runs the domain's suite before it mutates anything and refuses to measure a tree that is not
green, so a job that could not run those suites would publish no score at all rather than a
low one.

<!-- mutation-exclusions -->
| excluded path | why it is excluded |
|---|---|
| `^internal/engine/` | Real libx265 encodes behind the real verify gate. The Makefile records this suite at 524 to 568 seconds ALONE under `-race`, and a mutant re-runs it. |
| `^internal/vmaf/` | 24 seconds: every case measures VMAF over a real encode through libvmaf, once per mutant. |
| `^cmd/holdfast/` | 147 seconds: drives real oneshot runs end to end - a real encode, a real VMAF measurement, a real swap - once per mutant. |
| `^internal/store/` | 143 seconds: sqlite migrations and ledger-scale fixtures, once per mutant. |
| `^internal/server/` | 97 seconds: the HTTP surface's own suite, once per mutant. |
| `^internal/metrics/` | 23 seconds: collector registration and scrape fixtures, once per mutant. |

What that leaves measured is the decision logic: configuration and profile selection, the
ffprobe inspection every skip decision is read off, the encoder matrix, skip and holdback
rules, scheduling windows, the secret resolver and the secret scanner, notification routing,
disk accounting, filesystem classification and the startup checks.

## Slices: the deletion path of an excluded package

An exclusion is all or nothing, and the package whose suite is too slow to re-run per
mutant, `internal/engine`, is also the package that decides whether a source file may be
deleted. A SLICE brings named files of an excluded package back into the domain and judges
their mutants by NAMED tests of that package, so the real-encode suite never runs per
mutant.

The slices live in `.gremlins.yaml` under `holdfast-slices`, which the gate reads and the
runner ignores. Each names a package, its files and its tests. How a slice runs:

- The runner is pointed at the package with every file that is not the slice's excluded,
  and with `GOFLAGS=-run=^(<the named tests>)$` in its environment. The runner has no test
  filter of its own; `go test` takes the flag from `GOFLAGS` for the runner's coverage pass
  and for every mutant. A line only the unnamed tests reach is therefore NOT COVERED, never
  LIVED: the slice's score is a statement about what its named tests assert.
- Before anything is mutated the gate lists the package's tests and refuses a slice that
  names a test the package does not have (exit 6), because a renamed test would quietly make
  the slice run fewer tests than it says. It then runs the named tests once and prints what
  each costs, because every mutant of the slice pays for all of them.
- The floor applies to every slice ON ITS OWN as well as to the domain, so a weak slice
  cannot hide inside a strong domain. The report carries each slice's counts and score
  under `slices`.
- On a pull request a slice is diff-scoped like everything else: only a change to a slice
  file mutates it, so a pull request that does not touch those files does not pay for it.

`pr.yml` also runs the `internal/engine` slice's named tests once, under `-race` and with
nothing mutated, on every pull request that reaches the engine (`mutation-gate slice`).
It reads the same list, so a test named here is a test a pull request waits for.

The named tests are the fast ones: stubs for the prober and VMAF, real files built by the
test rather than real encodes, and the few real-ffmpeg cases that build a two-second
fixture. A test that needs a full encode stays out of the slice; what it asserts is
covered by the fixture suite, not by this score.

Measured on a hosted runner (run
[50862488965](https://github.com/NSchatz/holdfast/actions/runs/50862488965), the whole
domain): the `internal/engine` slice's 71 tests named then took 17.9 seconds; its 372 mutants
came out 277 KILLED, 0 LIVED, 95 NOT COVERED, 0 TIMED OUT (100%), and the slice took 14.5
of the run's 43 minutes. A pull request pays for it only when it changes a slice file, and
then only for the mutants on its changed lines.

<!-- mutation-slices -->
| sliced file | what it decides |
|---|---|
| `internal/engine/verify.go` | The verify gates: VMAF floors, duration and packet parity, the size gate, stream identity. |
| `internal/engine/swap.go` | The working-name construction and its parsers, the four-way decision after a failed swap, and the bound on what is recorded after a rename. |
| `internal/engine/undo.go` | The undo window: retention paths, expiry, release and restore. |
| `internal/engine/undo_live.go` | Whether a live undo record is in the way of a swap. |
| `internal/engine/release_copy.go` | Whether the copy an original was swapped for is there, before the original is released. |
| `internal/engine/freename.go` | Moving a file to a name only where nothing is there. |
| `internal/engine/storage.go` | Whether a missing file is a deleted one: the storage recorded for each root and mount. |
| `internal/engine/source_room.go` | Free-space admission: the margin and the reservations of other jobs. |

## The two runs

**On every pull request, diff-scoped.** Only the files inside the domain that the pull
request changed, measured against the merge base with its base branch, are mutated. That
is seconds of work, which is what makes it reasonable to bind every pull request. A small
diff is a harsh sample on purpose: one survivor out of two mutants is a 50% score and a
red run, and the remedy is a test that kills it.

A pull request that changes no Go file inside the domain reports that no mutant was in
scope and passes. Nothing to mutate is not a score of zero, and the published report says
`"in_scope": false` with a null score rather than inventing one.

**On a schedule, unscoped.** `03:23 UTC every Saturday`, against the default branch, in
`.github/workflows/mutation.yml`. This is the run the floor is a statement about: the
whole domain, every mutable line in it, re-running a package's suite once per mutant. It
is scheduled rather than gated because it is the run that can take a long time, and it
publishes its machine-readable report as an artifact of the run, red or green.

Both runs take the floor and the domain from `.gremlins.yaml`, through
`scripts/mutation.sh`. There is one definition of what a mutation run is.

## A red scheduled run

The run stays RED, and it also opens ONE issue on this repository, assigned to the
repository owner, carrying:

- the measured score, or the failure that prevented one,
- the floor,
- the URL of the failing run.

The issue carries a stable marker in its body, and the next consecutive failure UPDATES
that issue instead of opening a second one: a weekly job that files a fresh issue every
Saturday teaches its reader to close them unread. The job requests `issues: write` for
itself, because this repository's default workflow permission is read.

Nothing about the notification rescues the run. If the issue cannot be filed, that step
fails too, and the run was already red.

## Reproducing either run

    make mutation-diff REF=origin/main     # what a pull request runs
    make mutation-full                     # what the schedule runs
    make mutation-shape                    # the hermetic agreement gate, also part of `make check`
    make mutation-selftest                 # proves the gate still bites; ci.yml runs it too

`REF` is any git reference: the diff scope is taken against the merge base with it.

Either run needs the pinned ffmpeg and ffprobe on `PATH`, because `internal/probe` and
`internal/encoder` are inside the domain and their suites drive the real binaries:

    sudo mkdir -p /opt/ffmpeg && sudo chown "$USER" /opt/ffmpeg
    ./scripts/install-ffmpeg.sh /opt/ffmpeg
    export PATH="/opt/ffmpeg/bin:$PATH"

That is the same script and the same pin `.github/workflows/mutation.yml` and `ci.yml`
install, and beyond it a run needs no network except the module proxy the pinned runner
comes from.

Both runs write `mutation-report.json`: the mode, the reference, the floor, the score, the
mutant counts, and every file that was mutated with what became of its mutants. The file
is gitignored. It is the record of one run on one machine, and the run publishes it.

## What this gate cannot tell you

It cannot tell you that the excluded packages assert anything. `internal/engine` is the
most safety-critical code in this repository and, outside its slice, the largest thing
outside the domain; what covers the rest of it is the fixture suite, the verify gates and
the image smoke test, not this score. Inside the slice, a line only a full encode reaches
is NOT COVERED and is not in the slice's figure either.

It cannot see the case expressions of a tagless `switch`. Go's coverage tool counts the
statements of a block, and the expression after `case` in a `switch { case x > y: ... }`
belongs to no counted block, so the runner, which decides reach from that coverage
profile, reports every mutant on such a line NOT COVERED and never runs it, however
thoroughly a test exercises that case. `internal/node/lease.go` `decideAdopt` and
`internal/node/hub.go` `Job.validate` are asserted case by case in `pure_test.go` and are
listed NOT COVERED all the same; in scheduled run
[50470511083](https://github.com/NSchatz/holdfast/actions/runs/50470511083) at least 227 of
the 957 NOT COVERED mutants sit on `case` lines (the true number is higher: entries whose
file name was ambiguous were not counted). This is a known limit of the runner, not a gap
in those tests, and the code is not rewritten around it: a comparison on a `case` line is
covered by the test that names it, not by this score.

It cannot tell you that a KILLED mutant was killed by a MEANINGFUL assertion. A test that
fails because a panic escaped counts the same as one that checked a value.

And it cannot be read as coverage. A high score over a domain that excludes six packages
is a statement about those packages that remain, which is why the exclusion list is in
this document rather than only in a configuration file.
