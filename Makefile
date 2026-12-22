# holdfast - developer tasks.
#
# `make check` IS the gate, and this file is where it is defined: CI runs its parts, the release
# workflow runs it, and so do you. The tool pins below are therefore the only ones - they
# used to be restated in ci.yml, which meant bumping one drifted the PR gate away from
# the release gate. (CI adds the selftests outside `check`, a config-schema self-test, and the
# image smoke gate - scripts/smoke-image.sh - which needs Docker.)
STATICCHECK_VERSION ?= 2026.2.2
GOVULNCHECK_VERSION ?= v1.10.0
GREMLINS_VERSION ?= v0.6.0

# Where a mutation run publishes its machine-readable result. The workflow uploads this
# exact path as the run's artifact, and scripts/mutation-shape refuses a workflow that
# uploads a different one.
MUTATION_REPORT ?= mutation-report.json

# The git reference a diff-scoped mutation run scopes against. In a pull request it is the
# base branch; by hand it is whatever you are working away from.
REF ?= origin/main

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# The Corresponding Source URL the served page offers (AGPL-3.0 section 13, LICENSE-3).
# It rides the SAME -ldflags invocation as the version stamp below, because the offer is
# the link PLUS the build identity and the two have to name the same tree.
#
# A fork running a MODIFIED holdfast over a network points it at its own tree, and does
# not patch the embedded HTML to do it:
#
#   make build SOURCE_URL=https://git.example.org/me/holdfast
#   make image SOURCE_URL=https://git.example.org/me/holdfast
#
# The value must be an absolute http:// or https:// URL; `serve` REFUSES to start on
# anything else rather than serving an offer nobody can follow. This default is checked
# against internal/sourceoffer.Upstream by a test inside `make check`, so this copy
# cannot drift from the built-in one.
#
# Its -X assignment below is SINGLE-QUOTED, which the others do not need to be: go splits
# the -ldflags value with shell-like quoting, so an unquoted URL carrying a space would be
# split into two flags and fail the build. A value is only ever escaped at render time,
# never rejected for being unclean, so the build path carries the same values the page does.
SOURCE_URL ?= https://github.com/NSchatz/holdfast

LDFLAGS := -s -w \
  -X github.com/NSchatz/holdfast/internal/version.Version=$(VERSION) \
  -X github.com/NSchatz/holdfast/internal/version.Commit=$(COMMIT) \
  -X github.com/NSchatz/holdfast/internal/version.Date=$(DATE) \
  -X 'github.com/NSchatz/holdfast/internal/sourceoffer.URL=$(SOURCE_URL)'

IMAGE    ?= holdfast:dev
PLATFORM ?= linux/amd64

.PHONY: build test check tier-fast tier-full gate-quick gate-full gate-checks gate-selftests gate-tests fmt vet staticcheck govulncheck govulncheck-selftest \
        release release-tag-selftest pr-shard-selftest pr-scope-selftest gate-targets-selftest \
        check-pins check-pins-selftest install-ffmpeg-selftest install-dynhdr-tools-selftest check-pin-live \
        secret-scan secret-scan-selftest identity-scan identity-scan-selftest \
        install-hooks snapshot-bench \
        check-enumeration-memory \
        api-schema api-schema-baseline api-schema-diff api-schema-diff-selftest \
        happy-path-log-selftest \
        mutation-diff mutation-full mutation-shape mutation-selftest \
        ui-toolchain ui-install ui-lint ui-typecheck ui-test ui-build \
        tidy clean image image-smoke compose-check

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o holdfast ./cmd/holdfast

# The per-package timeout is EXPLICIT, and it is a wall clock rather than a gate: it
# removes no assertion, skips nothing, and cannot turn a failing test green. Go's default
# is 10 minutes per test binary, and internal/engine is a suite of real libx265 encodes
# behind the real verify gate: measured under `-race` on a 56-core container it takes 524s
# ALONE at the commit before this line was written, and 568s with S0085's swap-metadata
# fixtures added. That is 87% and 95% of the default budget respectively, before the
# packages that run beside it (internal/probe, internal/store, internal/server,
# cmd/holdfast) have spent a core - and `go test ./...` runs them concurrently, so the
# contention is what tips it. The package then dies with "panic: test timed out" one
# second into a test that takes one second, with nothing having failed.
#
# A suite whose slowest package sits that close to an arbitrary clock reds for reasons
# that are not about the code, and every fixture anyone adds to the engine after it
# inherits the problem. The answer is the clock, not the coverage: deleting a proof to
# fit a timeout is exactly the trade a data-safety tool must not make.
#
# Raised from 30m to 45m when a full `make check` in a container with a 2-CPU quota
# measured internal/engine at 1627.4 s under -race - 90% of 30m, past the 80% line at
# which the clock is moved rather than waited on - on the gate of 52f96ed (goal 2 of the
# program, PR #102). It is raised HERE and never by an environment override, so CI and a
# release run the identical gate.
#
# Raised from 45m to 60m when the baseline `make check` of goal 10 of the program, at
# 6e1058f under -race with GOFLAGS=-p=4 on a host shared with other work, measured
# internal/engine at 2283.9 s - 84.6% of 45m, past the same 80% line. Goal 9's gates had
# measured 2036.9 s to 2176.5 s (75% to 81%) on the same tree a day earlier, so the spread
# is the host's load and not a new fixture: the clock moves, no proof does.
#
# Raised from 60m to 90m when the baseline `make check` of goal 14 of the program, at
# dfaca59 under -race with GOFLAGS=-p=4 while four builders ran package tests on the same
# CPUs, measured internal/engine at 2984.4 s - 82.9% of 60m, past the same 80% line. Goal
# 13's last gate had measured 1983.0 s (55.1%) on the same tree hours earlier, so again
# the spread is the host's load: the clock moves, no proof does.
TEST_TIMEOUT ?= 90m

# The packages `test` runs: every package unless a caller narrows it (only tier-fast does).
TEST_PKGS ?= ./...

# How `test` runs them. Only gate-tests (below) replaces TEST_RUN, with one shard of the same run.
TEST_FLAGS = -race -covermode=atomic -timeout $(TEST_TIMEOUT)
TEST_RUN = go test $(TEST_FLAGS) $(TEST_PKGS)

# The suite runs the REAL ffmpeg and ffprobe, never a version manager's shim in front of
# them: scripts/ffmpeg-dir.sh names the directory of the binaries a shim on PATH would
# exec, only when their whole `-version` output is identical to what the shim runs, and
# that directory goes first on PATH for the suite. The engine suite calls the two tools
# thousands of times in series, and a shim start is roughly 30 ms each on the gate's host.
# When the script prints nothing (the binaries are already first on PATH, as in CI, or
# there is no ffmpeg at all) PATH is untouched, so a missing ffmpeg still fails the suite
# loudly: this can make the gate faster and can never make it skip.
test:
	@d="$$(./scripts/ffmpeg-dir.sh)"; \
	if [ -n "$$d" ]; then echo "ffmpeg: the suite runs $$d/ffmpeg and $$d/ffprobe (the binaries the shim on PATH runs)"; PATH="$$d:$$PATH"; export PATH; fi; \
	echo "go test $(TEST_FLAGS) $(TEST_PKGS)"; \
	$(TEST_RUN)

# --- the web UI (web/) ----------------------------------------------------------
# Every target here is scripts/ui.sh and nothing else. The script reads the Node pin from
# web/.node-version and the pnpm pin from web/package.json's packageManager field, runs
# the step on exactly that pair, and REFUSES where it cannot get it - so this file
# restates neither version, and a gate run on some other Node is a red gate rather than a
# gate about that Node. Svelte, Vite and every other package are exact versions in
# web/package.json, resolved by the committed lockfile; scripts/check-pins.sh section 12
# holds each of those pins to its shape.
#
# No browser: lint, a typecheck, unit tests under jsdom, and the production build
# (decided by the owner, T22).
ui-toolchain:
	./scripts/ui.sh toolchain

# --frozen-lockfile: the lockfile is installed as written or the step fails. Lifecycle
# scripts do not run (web/pnpm-workspace.yaml, which check-pins section 8 reads).
ui-install: ui-toolchain
	./scripts/ui.sh install

ui-lint: ui-install
	./scripts/ui.sh lint

ui-typecheck: ui-install
	./scripts/ui.sh typecheck

ui-test: ui-install
	./scripts/ui.sh test

# Builds web/dist and COPIES it into internal/ui/dist, the directory the binary embeds,
# beside the committed placeholder that keeps `go build` and `go vet` passing on a tree
# with no UI built. It runs before `build` and `test` in `check`, so the binary the gate
# builds and the tests it runs see the UI this tree produces. A plain `make build` embeds
# whatever is in that directory: run `make ui-build build` for a binary with the UI.
ui-build: ui-install
	./scripts/ui.sh build

fmt:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needs:"; echo "$$out"; exit 1; fi

vet:
	go vet ./...

staticcheck:
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

# The vulnerability gate, and deliberately stricter than govulncheck's own exit status:
# that one is non-zero only for advisories your code is proven to CALL, so an advisory in
# a module you merely import is printed and then ignored. Here every advisory the report
# names must be answered: take the fix, or record it in .govulncheck-suppressions.yaml,
# which is the only surface that can make one non-fatal.
govulncheck:
	./scripts/govulncheck.sh $(GOVULNCHECK_VERSION)

# Proves the vulnerability gate still BITES. Every way that gate can fail is a way it
# fails SILENTLY: a skipped malformed record, a stale entry, an empty report from a
# scanner that crashed. So each is defeated on purpose here, on every run.
govulncheck-selftest:
	./scripts/govulncheck-selftest.sh

# Cross-file pins must AGREE, not merely be asked to. NOTICE has to name the exact ffmpeg
# the image bundles (it is the GPL source offer, and it ships inside the image), and the
# gate has to run on the Go that builds the shipped binary. Nothing else forces either.
check-pins:
	./scripts/check-pins.sh

# Proves check-pins.sh still BITES. While being written, the rename guard degraded to a
# silent GREEN seven times - each while printing "ok" - for seven different reasons (see the
# script's header). A guard nobody tries to defeat is a guard nobody knows works.
check-pins-selftest:
	./scripts/check-pins-selftest.sh

# Proves scripts/install-ffmpeg.sh FAILS THE WAY IT SAYS IT DOES. The pinned ffmpeg is
# both the encoder the image ships and the libvmaf instrument the no-loss verdict is
# measured with, so the one thing its installer must never do is quietly end up with
# some other ffmpeg, or a half-unpacked one, on disk. Every failure mode (expired pin,
# unreachable upstream, digest mismatch, unusable archive, unwritable destination) is
# driven for real here, offline, and each is asserted to be distinct, self-describing
# and to leave NO ffmpeg behind. A guard nobody tries to defeat is a guard nobody knows
# works.
install-ffmpeg-selftest:
	./scripts/install-ffmpeg-selftest.sh

# The same proof for scripts/install-dynhdr-tools.sh, which installs the pinned dovi_tool
# and hdr10plus_tool (the image's dynamic-HDR tools) for CI: every failure mode is driven
# offline, each is asserted distinct and self-describing, and none leaves either tool
# behind - including the case where one tool verified and the other did not.
install-dynhdr-tools-selftest:
	./scripts/install-dynhdr-tools-selftest.sh

# --- secrets (S0132) ----------------------------------------------------------
# The secret scanner (secrets K4). scripts/secret-scan.sh is the ONE invocation - this
# target, the pre-commit hook and the self-test all go through it - because `go run` does
# not propagate an exit code, and the scanner's whole interface is that "found a
# credential" (3) and "could not run" (4) are different answers.
#
# High-signal vendor prefixes and forbidden filenames only: no entropy heuristic, so it
# catches an ISSUED token and not a password typed into a config file. docs/secrets.md
# states the trade; nothing may read a clean run as coverage of what it does not look for.
secret-scan:
	./scripts/secret-scan.sh

# Proves the secret scanner still BITES, and proves the pre-commit path refuses a real
# commit. Every family, every forbidden name, every exit code and the hook itself are
# defeated on purpose against a THROWAWAY CLONE, so the mutations never touch the tree
# `check` is grading. The fixtures are COMPOSED at runtime and never committed: a fixture
# that sat in the scanned tree would make `make secret-scan` red by construction, and the
# only way out of that would be an allowlist that grows until the scanner stops scanning.
# A guard nobody tries to defeat is a guard nobody knows works.
secret-scan-selftest:
	./scripts/secret-scan-selftest.sh

# The repository is public, and the owner's name and email appear in no tracked file but
# LICENSE and NOTICE. The identity is READ FROM THE FIRST COMMIT at run time and never
# written down, so the guard carries no copy of what it guards; a shallow clone, which does
# not have that commit, is refused rather than scanned for whoever authored its cut-off
# commit. A finding names the path, the line and which part of the identity matched, never
# the text: a public repository's CI log is public.
identity-scan:
	./scripts/identity-scan.sh

# Proves the identity scan still BITES, against throwaway repositories whose first commit a
# synthetic owner made: every part of the identity, whole words only, the LICENSE and NOTICE
# exemption, binary files, the refusals (shallow clone, no repository, no usable name), and
# the wiring that puts the scan in `check` on a full-history checkout.
identity-scan-selftest:
	./scripts/identity-scan-selftest.sh

# --- the self-describing HTTP surface (S0128) ---------------------------------
# The document the running server serves at GET /api/schema, printed. It is GENERATED from
# the router internal/server builds and from the Go types its handlers encode, so there is
# no hand-maintained copy of it here or anywhere else (http-surface H4).
api-schema:
	@go run ./scripts/api-schema generate

# Rewrites docs/api-schema.json, the committed record of the LAST RELEASED version's
# surface, and reads back what it wrote - so this command's own exit status says the file is
# usable as a baseline and names the version whose surface it describes.
#
# DELIBERATELY NOT part of `check`. A gate that regenerated its own baseline would compare
# the tree against itself and pass on every change, which is the one answer this pair must
# never give. Run it as the numbered step in docs/release.md, after the tag is pushed: the
# version stamp below is `git describe`, so on a tagged commit the file records that tag.
api-schema-baseline:
	go run -ldflags="$(LDFLAGS)" ./scripts/api-schema baseline

# THE SURFACE GATE (http-surface H5). Generates this build's surface, compares it against
# the committed baseline, and refuses a BREAKING difference - an endpoint or method removed,
# a declared response field removed, a field's declaration narrowed, a status code removed,
# or the response recorded for a status code changed. Every addition passes: the baseline
# describes the last RELEASE, and additive drift between releases is the normal state.
#
# .api-schema-breaks.yaml is the only surface that can make one non-fatal, and only by
# naming that exact difference and the version that will carry it.
#
# Needs no browser, no Docker and no network: the baseline is committed.
api-schema-diff:
	@go run ./scripts/api-schema diff

# Proves the surface gate still BITES. Every way it can fail is a way it fails SILENTLY - a
# baseline it could not read reported as "unchanged", a break it classified as an addition,
# a record honoured that names nothing. So each is defeated on purpose here, against a
# THROWAWAY CLONE, on every run. A guard nobody tries to defeat is a guard nobody knows
# works. Outside `check` for the same reason every other selftest here is.
api-schema-diff-selftest:
	./scripts/api-schema-diff-selftest.sh

# --- the happy-path log grader (S0130) ----------------------------------------
# Proves cmd/holdfast/happy_path_log_test.go still BITES. That test asserts one completed
# oneshot run emits no record at `error` level (observability O3), and every way that
# assertion can be wrong is a way it goes GREEN: an error record it failed to see, a
# capture that held nothing, a line it could not read counted as not-an-error, a missing
# tool it skipped over, a run that never reached transcode reported as clean, a capture it
# could not read back. Each is defeated on purpose here as its own case against a mutated
# COPY, and the ADDITIONAL-warn case is required to stay green so "never fails on warn"
# is not satisfied by a grader that never met one.
#
# Outside `check` for the same reason every other selftest here is: it mutates a copy of
# the tree, and a gate grading a tree its own selftest had written would be grading the
# mutations. CI runs it as its own step beside the gate.
happy-path-log-selftest:
	./scripts/happy-path-log-selftest.sh

# --- the mutation gate (S0133) ------------------------------------------------
# Coverage proves a line EXECUTED. It proves nothing about whether anything asserted on
# it, and this is the repository that deletes a source file on the strength of its own
# tests. These targets measure the other half (testing T5): deliberate faults are
# introduced into the mutation domain one at a time, the suite is re-run, and the score is
# the percentage of them it noticed. The floor is 70% and it lives in .gremlins.yaml with
# the domain; docs/mutation-testing.md says what both mean.
#
# DIFF-SCOPED, against a git reference: only the files inside the domain that differ from
# the merge base are mutated. This is what every pull request runs, and it is seconds of
# work where the unscoped run is not. A change that touches no file in the domain reports
# that and passes - nothing to mutate is not a score of zero.
mutation-diff:
	./scripts/mutation.sh --version $(GREMLINS_VERSION) --mode diff --ref $(REF) --out $(MUTATION_REPORT)

# UNSCOPED: the whole mutation domain. This is the one the floor is a statement about, and
# the one that re-runs a package's suite once per mutant, so it is what the schedule runs
# and not what a pull request waits for.
mutation-full:
	./scripts/mutation.sh --version $(GREMLINS_VERSION) --mode full --out $(MUTATION_REPORT)

# THE AGREEMENT GATE, and the only part of this that rides `check`. It invokes no runner
# and needs no network: it reads .gremlins.yaml and docs/mutation-testing.md and refuses a
# floor or an exclusion that one carries and the other does not, and it decides the
# workflow's shape by EXECUTING that workflow's own planning shell rather than matching
# its text. A document that drifts away from the configuration is how a gate comes to be
# believed for a figure it no longer holds.
mutation-shape:
	@go run ./scripts/mutation-shape

# Proves the mutation gate still BITES. Every way this gate can fail is a way it fails
# SILENTLY: a report below the floor read as a pass, a runner that could not be obtained
# reported as nothing to do, an empty diff scope reported as a score of zero, a red
# scheduled run whose notification never fired. Each is defeated on purpose here, against
# a THROWAWAY CLONE, on every run. A guard nobody tries to defeat is a guard nobody knows
# works.
#
# Outside `check` for the same reason every other selftest that mutates a tree is: it
# writes to a copy of the repository and it drives the real runner. ci.yml runs it nightly as its
# own step beside the gate, in the job that installs the pinned ffmpeg, and pr.yml runs it on a
# pull request that changes its inputs, so it never waits for somebody to type it.
mutation-selftest:
	./scripts/mutation-selftest.sh

# THE ONE SETUP STEP a clone performs to get the pre-commit scan. It points
# core.hooksPath at the committed hooks directory, so there is nothing to copy and a hook
# that changes in the repository changes for everyone who has run this.
install-hooks:
	@git config core.hooksPath .githooks
	@echo "pre-commit secret scan installed (core.hooksPath = .githooks). Undo: git config --unset core.hooksPath"

# THE gate. The release workflow runs exactly this, and the nightly run (ci.yml) runs its parts in
# parallel jobs: gate-checks, gate-selftests and gate-tests below, which READ this target's line, so
# it stays on one line.
#
# `snapshot-bench` is DELIBERATELY NOT a prerequisite here, and no command this target
# runs passes -bench. The benchmark seeds ledgers of 10k, 100k and 500k rows, which is
# minutes of work that grades nothing: its output is a measurement to compare against the
# stored previous one (performance PB5), and an absolute number is never a gate here
# because run-to-run variation on a shared runner makes such a gate false-positive at
# roughly 45%. `test` above runs `go test` WITHOUT -bench, so the benchmark compiles on
# every gate run and executes on none of them.
#
# `mutation-shape` is here and the mutation RUN is not. The run needs a merge base with a
# base branch, which a pull-request checkout has and the tree a human types `make check`
# into does not, so binding it here would make this target mean two different things in
# the two places it runs. What is hermetic - that .gremlins.yaml and
# docs/mutation-testing.md still agree about the floor and the domain, and that the
# workflow still plans an unscoped run with no diff scope - rides the gate.
#
# The web UI's four steps - `ui-lint`, `ui-typecheck`, `ui-test`, `ui-build` - sit between
# `vet` and `build`. `fmt` and `vet` run first and so pass on whatever the embed directory
# holds, a fresh clone's placeholder included (internal/ui proves the placeholder case on
# every run, in a copy); `ui-build` then puts this tree's UI where `build` and `test`
# embed it.
check: check-pins check-pins-selftest release-tag-selftest pr-shard-selftest install-ffmpeg-selftest install-dynhdr-tools-selftest secret-scan secret-scan-selftest identity-scan identity-scan-selftest api-schema-diff mutation-shape fmt vet ui-lint ui-typecheck ui-test ui-build build test staticcheck govulncheck govulncheck-selftest

# The same gate in parts, for the parallel jobs of the nightly run (ci.yml). The parts are DERIVED
# from the `check:` line above and never listed: gate-selftests is its *-selftest prerequisites,
# gate-tests is one shard of `test` over the UI this tree builds, and gate-checks is everything
# else, so a prerequisite added to `check` joins a nightly job by itself.
# scripts/gate-targets-selftest.sh proves the parts add up to `check` and that ci.yml runs them all.
CHECK_PREREQS := $(shell sed -n 's/^check://p' $(firstword $(MAKEFILE_LIST)))

gate-selftests: $(filter %-selftest,$(CHECK_PREREQS))

gate-checks: $(filter-out test %-selftest,$(CHECK_PREREQS))

# `make gate-tests SHARD=<k> SHARDS=<n>`: shard k (from 0) of n, dealt by scripts/pr-shard.sh, with
# `test`'s own packages, flags and ffmpeg. A `go list` that fails or names nothing fails the shard.
gate-tests: TEST_RUN = pkgs="$$(go list $(TEST_PKGS))" && [ -n "$$pkgs" ] && \
	PR_SHARD_TEST_FLAGS="$(TEST_FLAGS)" ./scripts/pr-shard.sh \
	$(or $(SHARD),$(error gate-tests needs SHARD=<k>)) $(or $(SHARDS),$(error gate-tests needs SHARDS=<n>)) $$pkgs
gate-tests: ui-build test

# The gate tiers: tier-fast for a quick run while working, tier-full at a goal's end and nightly on
# main; each prints its elapsed time. tier-full is `check`. tier-fast is `check` with every package
# tested but internal/engine, the suite of real encodes behind the real verify gate: on a full run it
# took 2033 s of the test step's 2066 s, the next package 694 s. Neither changes what `check` is.
# `check` runs nightly on main (ci.yml); a pull request runs only what it touches (pr.yml).
FAST_TEST_PKGS = $(shell go list ./... | grep -v '/internal/engine$$')

tier-fast:
	@t0=$$(date +%s); if $(MAKE) --no-print-directory check TEST_PKGS='$(FAST_TEST_PKGS)'; then \
	  echo "tier-fast: PASS in $$(( $$(date +%s) - t0 )) s"; \
	else echo "tier-fast: FAIL in $$(( $$(date +%s) - t0 )) s"; exit 1; fi

tier-full:
	@t0=$$(date +%s); if $(MAKE) --no-print-directory check; then \
	  echo "tier-full: PASS in $$(( $$(date +%s) - t0 )) s"; \
	else echo "tier-full: FAIL in $$(( $$(date +%s) - t0 )) s"; exit 1; fi

# The standard gate names every repository in the harness answers to. gate-full is `check`, whose
# parts ci.yml runs nightly on main; gate-quick is tier-fast. Neither runs on the host, and neither is what
# a pull request waits for: that is still pr.yml, the scoped and sharded run scripts/pr-scope.sh plans.
#
# BUILD_RUNNER (the pipeline's repo contract): a machine that must queue heavy work sets it to the
# command that holds a build slot, e.g. `BUILD_RUNNER='slot run --class gate --'`. It is empty by
# default, so CI and a plain checkout run the gate directly, and RUN adds nothing, not even a space
# (scripts/gate-targets-selftest.sh reads the recipe line).
BUILD_RUNNER ?=
RUN = $(if $(strip $(BUILD_RUNNER)),$(BUILD_RUNNER) )

gate-full:
	@$(RUN)$(MAKE) --no-print-directory check

gate-quick:
	@$(RUN)$(MAKE) --no-print-directory tier-fast

# The one release path: `make release RELEASE_VERSION=v0.MINOR.PATCH` is steps 6 and 7 of
# docs/release.md. scripts/release-tag.sh refuses a version release.yml would refuse, a version
# already tagged, and a commit with no green release dry run; then it tags origin's main and
# pushes the tag, which starts release.yml. Pushing the tag is irreversible. RELEASE_RUNNER
# (empty by default) is the machine's wrapper for a release, as BUILD_RUNNER is for the gate.
RELEASE_RUNNER ?=
release:
	@$(if $(strip $(RELEASE_RUNNER)),$(RELEASE_RUNNER) )./scripts/release-tag.sh $(RELEASE_VERSION)

release-tag-selftest:
	./scripts/release-tag-selftest.sh

# Proves scripts/pr-shard.sh deals every test to exactly one PR shard, by weight, and falls back
# to round-robin on a missing or malformed weights file. Hermetic (no go test): rides `check`.
pr-shard-selftest:
	./scripts/pr-shard-selftest.sh

# Proves scripts/pr-scope.sh still selects what a pull request must run. Outside `check`: it runs
# `go test` through the shards and adds a worktree. pr.yml (on a change to its inputs) and ci.yml.
pr-scope-selftest:
	./scripts/pr-scope-selftest.sh

# Proves the gate's names and parts mean what they say, and that ci.yml runs them all. Outside
# `check`, whose wiring it grades: pr.yml runs it on every pull request, and ci.yml nightly.
gate-targets-selftest:
	./scripts/gate-targets-selftest.sh

# Asks UPSTREAM whether the pinned ffmpeg release, and the pinned dovi_tool and
# hdr10plus_tool release assets, are still served. Deliberately NOT part
# of `check`: the PR gate must not red because a third party had a bad afternoon. CI runs
# this on a schedule (.github/workflows/pin-health.yml) so the next expiry reports itself
# instead of surfacing as an unexplained red job on an unrelated pull request, which is
# exactly how the last one surfaced. Needs network.
check-pin-live:
	./scripts/check-pin-live.sh

# What one published frame costs at ledger scale, at 10k, 100k and 500k rows. Run it by
# hand when a change touches the reporting reads, and compare what it prints against
# internal/store/snapshot_cost_baseline.json - the figures there carry the machine, the
# build and the commit they were taken at, because a measurement means nothing without
# them. It fails on nothing; it reports. Minutes, mostly seeding.
snapshot-bench:
	go test ./internal/store -run '^$$' -bench BenchmarkSnapshot_AtLedgerScale -benchtime 1x -count=3

# What the ENUMERATION costs at library scale (S0099), and whether the figures it was
# measured at are still written down. Two commands, because the criterion has two halves and
# either alone would be believed for the other.
#
# The MEASUREMENT runs one whole scan over synthetic libraries of 100,000 and then 1,000,000
# media-shaped paths spread over the same fixed 10,000 directories, and refuses a peak heap or
# a time-to-first-file at the larger size that is twice the figure at the smaller one. What is
# asserted is the RATIO between two readings taken in one process against one baseline, never
# an absolute number: an absolute heap figure is a property of the machine, the build and the
# allocator, and a gate on one is false-positive often enough to be ignored inside a month.
# A materialising enumeration shows roughly ten; a streaming one shows roughly one.
#
# The RECORD check refuses a repository that measured something and wrote nothing down, or
# that wrote the numbers down without the hardware, the build, the date, the run count or the
# spread they were taken with - a figure missing those is a number nothing can be compared
# against, including the next measurement of the same thing. It rides `check` too (it is an
# ordinary test), and it is repeated here so this target fails on its own account.
#
# DELIBERATELY NOT part of `check`: the million-path run is a minute of work, which is too
# slow for the gate every commit waits on. Nothing here writes outside its own temporary
# directory and nothing touches real media - the library is generated through the scan's own
# listing seam, so a million paths cost no inodes.
check-enumeration-memory:
	go test ./internal/engine -run '^$$' -bench '^BenchmarkScan_EnumerationAtScale$$' -benchtime 1x -count=1 -v
	go test ./internal/docscheck -run 'EnumerationFigures' -count=1

# --- packaging (TRANSCODE-9) --------------------------------------------------
# The same commands CI runs, so the packaging gate is reproducible by a human and not
# something only the runner can do.
image:
	docker buildx build --platform $(PLATFORM) --load -t $(IMAGE) \
	  --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) \
	  --build-arg SOURCE_URL=$(SOURCE_URL) .

# Builds the image, then drives a REAL oneshot encode inside it and asserts the
# no-loss contract held. This - not "the build succeeded" - is the packaging gate.
image-smoke: image
	./scripts/smoke-image.sh $(IMAGE)

compose-check:
	docker compose -f docker-compose.yml config -q && echo "docker-compose.yml is valid"

tidy:
	go mod tidy

clean:
	rm -f holdfast transcode
	rm -rf dist out web/dist
	find internal/ui/dist -mindepth 1 -maxdepth 1 ! -name .gitkeep -exec rm -rf {} +
