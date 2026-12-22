#!/usr/bin/env bash
# Proves scripts/pr-scope.sh and scripts/pr-shard.sh still select what a pull request must run. Its one silent failure
# is selecting too LITTLE - a PR green because the package it broke never ran - so each case
# names a change and something its plan must include (or, for internal/engine, must not).
set -euo pipefail

here="$(git rev-parse --show-toplevel)"
m="$(cd "$here" && go list -m)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
fail=0

plan() { printf '%s\n' "$@" > "$tmp/files"; "$here/scripts/pr-scope.sh" --files "$tmp/files"; }
# A here-string, not a pipe: grep -q exits at the first match, and a printf still writing then
# dies of SIGPIPE, which pipefail reads as no match.
want() { # description, plan output, extended regex the output must match
  if grep -qE "$3" <<<"$2"; then echo "  ok: $1"
  else echo "::error::pr-scope selftest: $1 (no match for /$3/)"; fail=1; fi
}
deny() {
  if grep -qE "$3" <<<"$2"; then echo "::error::pr-scope selftest: $1 (matched /$3/)"; fail=1
  else echo "  ok: $1"; fi
}

out="$(plan internal/queuekey/key.go)"
want "a changed package is tested"               "$out" "^pkgs=.*$m/internal/queuekey( |$)"
want "a package that imports it through another is tested" "$out" "^pkgs=.*$m/cmd/holdfast( |$)"
deny "an unrelated package is not tested"        "$out" "^pkgs=.*$m/internal/vmaf( |$)"
deny "internal/engine's encodes never run on a PR" "$out" "^pkgs=.*$m/internal/engine( |$)"
want "internal/engine is still vetted"           "$out" "^vet=.*$m/internal/engine( |$)"
want "a dependency of internal/engine runs its fast tests" "$out" "^engine_fast=true$"

out="$(plan internal/engine/engine.go)"
deny "a change to internal/engine runs no encodes" "$out" "^pkgs=.*$m/internal/engine( |$)"
want "its dependents are tested"                 "$out" "^pkgs=.*$m/cmd/holdfast( |$)"
want "a package whose tests alone import it is tested" "$out" "^pkgs=.*$m/internal/server/enginetest( |$)"
# They read internal/event, so an engine change has nothing of theirs to break. A test in one
# of them that imports the engine brings its whole suite back: it belongs in enginetest.
deny "internal/server is not tested"             "$out" "^pkgs=.*$m/internal/server( |$)"
deny "internal/metrics is not tested"            "$out" "^pkgs=.*$m/internal/metrics( |$)"
want "a change to internal/engine runs its fast tests" "$out" "^engine_fast=true$"

out="$(plan internal/event/event.go)"
want "a package that imports it is tested"       "$out" "^pkgs=.*$m/internal/server( |$)"

# internal/config declares the values of its own keys and internal/encoder is a registry, so what
# only reads a configuration has nothing of these four to break. An import of one of them from
# internal/config, internal/encoder or their tests brings all of it back.
for f in crop/crop playability/playability vmaf/vmaf probe/probe; do
  out="$(plan "internal/$f.go")"
  want "a change to internal/${f%/*} tests it"   "$out" "^pkgs=.*$m/internal/${f%/*}( |$)"
  want "and the binary"                          "$out" "^pkgs=.*$m/cmd/holdfast( |$)"
  want "and runs the engine's fast tests"        "$out" "^engine_fast=true$"
  deny "but not internal/config"                 "$out" "^pkgs=.*$m/internal/config( |$)"
  deny "or internal/server"                      "$out" "^pkgs=.*$m/internal/server( |$)"
done

out="$(plan .gremlins.yaml)"
want "a change to the fast tests' list runs them" "$out" "^engine_fast=true$"

out="$(plan internal/ui/ui.go)"
deny "a package internal/engine does not import leaves it unvetted" "$out" "^vet=.*$m/internal/engine( |$)"
want "and does not run its fast tests"           "$out" "^engine_fast=false$"

out="$(plan docs/design/swap.md)"
want "a Markdown change runs the document checks" "$out" "^pkgs=.*$m/internal/docscheck( |$)"

out="$(plan web/package.json)"
want "a web/ change runs the UI steps"           "$out" "^ui=true$"
want "a web/ change tests what embeds the UI"    "$out" "^pkgs=.*$m/cmd/holdfast( |$)"

# A move out of a package must still test the package it left: a real two-commit diff.
git -C "$here" worktree add -q --detach "$tmp/wt" HEAD
( cd "$tmp/wt" && mkdir -p internal/zzmoved && git mv internal/queuekey/queuekey_test.go internal/zzmoved/queuekey_test.go \
    && git -c user.name=selftest -c user.email=selftest@example.invalid commit -qm move )
out="$(cd "$tmp/wt" && "$here/scripts/pr-scope.sh" HEAD~1 2>/dev/null || true)"
want "a file moved out of a package tests the package it left" "$out" "^pkgs=.*$m/internal/queuekey( |$)"
want "a commit that is no merge runs everything as --merge-commit" \
  "$(cd "$tmp/wt" && "$here/scripts/pr-scope.sh" --merge-commit 2>/dev/null || true)" "^mutation_selftest=true$"
# The move merged into a base that went on without it, as GitHub merges a pull request: the plan is
# the one the base ref gives, and what the base changed meanwhile is no part of it.
( cd "$tmp/wt" && move="$(git rev-parse HEAD)" && git checkout -q --detach HEAD~1 && echo >> internal/vmaf/vmaf.go \
    && git -c user.name=selftest -c user.email=selftest@example.invalid commit -qam base \
    && git -c user.name=selftest -c user.email=selftest@example.invalid merge -q --no-ff -m merge "$move" )
merged="$(cd "$tmp/wt" && "$here/scripts/pr-scope.sh" --merge-commit || true)"
[ -n "$merged" ] && [ "$merged" = "$(cd "$tmp/wt" && "$here/scripts/pr-scope.sh" 'HEAD^1')" ] && [ "$merged" = "$out" ] \
  && echo "  ok: a merge commit gives the plan its base ref gives" \
  || { echo "::error::pr-scope selftest: --merge-commit plans something else than the base ref: $merged"; fail=1; }
git -C "$here" worktree remove --force "$tmp/wt"

for f in Makefile .github/workflows/ci.yml go.mod scripts/pr-scope.sh; do
  out="$(plan "$f")"
  want "$f runs every package"                   "$out" "^pkgs=.*$m/internal/vmaf( |$)"
  want "$f runs every check"                     "$out" "^check_pins_selftest=true$"
  want "$f runs the engine's fast tests"         "$out" "^engine_fast=true$"
done

out="$("$here/scripts/pr-scope.sh" refs/does/not/exist 2>/dev/null)"
want "a base it cannot resolve runs everything"  "$out" "^mutation_selftest=true$"
want "a base it cannot resolve runs the engine's fast tests" "$out" "^engine_fast=true$"

# scripts/pr-shard.sh: the shards together run every top-level test exactly once.
q="$m/internal/queuekey"
count() { grep -c '^=== RUN   [^/]*$' || true; }
whole="$(cd "$here" && go test -v -count=1 "$q" 2>&1 | count)"
split=0
for k in 0 1 2; do split=$((split + $(GOFLAGS=-v "$here/scripts/pr-shard.sh" "$k" 3 "$q" 2>&1 | count))); done
if [ "$whole" -gt 0 ] && [ "$split" -eq "$whole" ]; then echo "  ok: three shards run the $whole tests one run does"
else echo "::error::pr-scope selftest: shards ran $split top-level tests, one run $whole"; fail=1; fi

[ "$fail" -eq 0 ] && echo "pr-scope selftest: OK" || exit 1
