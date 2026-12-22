#!/usr/bin/env bash
# Proves the standard gate names still mean what they say (`make gate-full` is `check`,
# `make gate-quick` is tier-fast), that the parts the nightly run splits the gate into add up to
# `check`, and that ci.yml runs every part unconditionally and reports them in one verdict.
# The same for pr.yml's verdict, the job `elapsed`: every job, and no skip the plan did not ask for.
# Dry runs only (`make -n`): nothing here builds, tests or encodes. pr.yml runs it on every pull
# request, ci.yml nightly.
set -euo pipefail
export LC_ALL=C

here="$(git rev-parse --show-toplevel)"
fail=0

ok()  { echo "  ok: $1"; }
bad() { echo "::error::gate-targets selftest: $1"; fail=1; }

# The first command a dry run prints is the alias's own recipe line.
first() { make -C "$here" -n --no-print-directory "$1" 2>/dev/null | head -1 || true; }

# Every command a dry run prints, one per line, sorted. DATE is fixed: it is stamped into `build`.
commands() { make -C "$here" -n --no-print-directory DATE=fixed "$@" | sort -u; }

# ci.yml without its comments, and one job of it: from its name line to the next job's.
ci="$(grep -vE '^[[:space:]]*#' "$here/.github/workflows/ci.yml")"
job() { awk -v want="$1:" '/^  [A-Za-z0-9_-]+:[[:space:]]*$/ { on = ($1 == want) } on' <<<"$ci"; }
has_line() { grep -qxF -- "$2" <<<"$1"; }

test_gate_full_is_check() {
  local got; got="$(first gate-full)"
  if grep -qE '(^|/)make --no-print-directory check$' <<<"$got"; then ok "gate-full runs check"
  else bad "gate-full does not run check (dry run's first line: '$got')"; fi
}

test_gate_quick_is_tier_fast() {
  local got; got="$(first gate-quick)"
  if grep -qE '(^|/)make --no-print-directory tier-fast$' <<<"$got"; then ok "gate-quick runs tier-fast"
  else bad "gate-quick does not run tier-fast (dry run's first line: '$got')"; fi
}

test_parts_add_up_to_check() {
  local whole checks selftests tests diff
  whole="$(commands check)"; checks="$(commands gate-checks)"
  selftests="$(commands gate-selftests)"; tests="$(commands test)"
  diff="$(diff <(echo "$whole") <(printf '%s\n' "$checks" "$selftests" "$tests" | sort -u) || true)"
  if [ -n "$whole" ] && [ -z "$diff" ]; then ok "gate-checks, gate-selftests and test run exactly check's commands"
  else bad "the parts and check run different commands: $diff"; fi
  diff="$(comm -12 <(echo "$checks") <(echo "$selftests"))"
  if [ -z "$diff" ]; then ok "no command is in both gate-checks and gate-selftests"
  else bad "gate-checks and gate-selftests both run: $diff"; fi
}

test_gate_tests_is_test_sharded() {
  local flags shard
  flags="$(commands test | sed -n 's/^go test \(-.*\) \.\/\.\.\.$/\1/p')"
  shard="$(commands gate-tests SHARD=1 SHARDS=3)"
  if [ -n "$flags" ] && grep -qF "go list ./..." <<<"$shard" \
     && grep -qF "PR_SHARD_TEST_FLAGS=\"$flags\" ./scripts/pr-shard.sh 1 3 \$pkgs" <<<"$shard"; then
    ok "gate-tests runs one shard of every package with test's flags ($flags)"
  else bad "gate-tests is not one shard of test (flags '$flags'): $shard"; fi
  if make -C "$here" -n gate-tests SHARDS=3 >/dev/null 2>&1; then bad "gate-tests accepts a missing SHARD"
  else ok "gate-tests refuses a missing SHARD"; fi
}

test_ci_yml_runs_every_part() {
  if has_line "$(job checks)" '        run: make gate-checks'; then ok "ci.yml runs gate-checks"
  else bad "ci.yml's checks job has no \`run: make gate-checks\`"; fi
  if has_line "$(job selftests)" '        run: make ${{ matrix.targets }}' \
     && has_line "$(job selftests)" '          - gate-selftests'; then ok "ci.yml runs gate-selftests"
  else bad "ci.yml's selftests job does not run gate-selftests"; fi
  # The matrix numbers and counts the shards, so none can be left out of the deal.
  if has_line "$(job test)" '        run: make gate-tests TEST_TIMEOUT=10m SHARD=${{ strategy.job-index }} SHARDS=${{ strategy.job-total }}'; then
    ok "ci.yml runs every shard of gate-tests"
  else bad "ci.yml's test job does not run gate-tests over its whole matrix"; fi
  # Every selftest the Makefile has is in `check` or in the selftests job.
  local t in_check missing=""
  in_check="$(sed -n 's/^check://p' "$here/Makefile")"
  for t in $(sed -nE 's/^([a-z-]+-selftest):.*/\1/p' "$here/Makefile"); do
    grep -qE "(^| )$t( |\$)" <<<"$in_check" && continue
    job selftests | grep -E '^          - ' | grep -qE "[- ]* $t( |\$)" || missing="$missing $t"
  done
  if [ -z "$missing" ]; then ok "every selftest is in check or in ci.yml's selftests job"
  else bad "selftests that run nowhere nightly:$missing"; fi
}

test_ci_yml_skips_nothing() {
  # The only conditions: the verdict that must always run, and the timings upload.
  local loose
  loose="$(grep -nE '(^|[[:space:]{,])(if|continue-on-error|exclude):' <<<"$ci" |
    grep -vE '^[0-9]+:(    if: always\(\)|        if: \$\{\{ !cancelled\(\) \}\})$' || true)"
  if [ -z "$loose" ]; then ok "no part of ci.yml can be skipped or its failure ignored"
  else bad "ci.yml has a condition that can skip a part or ignore its failure: $loose"; fi
}

test_build_is_the_one_verdict() {
  local build others needs script result
  build="$(job build)"
  others="$(awk '/^jobs:/ { on = 1 } on' <<<"$ci" | sed -nE 's/^  ([A-Za-z0-9_-]+):[[:space:]]*$/\1/p' | grep -vx build | sort)"
  needs="$(sed -nE 's/^    needs: \[(.*)\]$/\1/p' <<<"$build" | tr -d ' ' | tr ',' '\n' | sort)"
  if [ -n "$others" ] && [ "$needs" = "$others" ] && has_line "$build" '    if: always()'; then
    ok "ci.yml's build job waits for every other job and always runs"
  else bad "ci.yml's build job needs '$needs' (want '$others') and must carry \`if: always()\`"; fi
  # Its own shell, run on each result a job can end with.
  script="$(awk 'on { sub(/^          /, ""); print } /^        run: \|$/ { on = 1 }' <<<"$build")"
  [ -n "$script" ] || { bad "could not read the build job's script"; return; }
  verdict() { PARTS="$1" bash -c "$script" >/dev/null 2>&1; }
  if verdict '{"a":{"result":"success"},"b":{"result":"success"}}'; then ok "all parts green is green"
  else bad "the build job fails when every part succeeded"; fi
  for result in failure cancelled skipped; do
    if verdict "{\"a\":{\"result\":\"success\"},\"b\":{\"result\":\"$result\"}}"; then bad "the build job passes a part that ended '$result'"
    else ok "a part that ended '$result' is red"; fi
  done
  if verdict '{}'; then bad "the build job passes with no parts"; else ok "no parts at all is red"; fi
}

test_pr_yml_has_one_verdict() {
  local ci elapsed others needs script flag flags all_flags j result reads passed=1 checked=0
  ci="$(grep -vE '^[[:space:]]*#' "$here/.github/workflows/pr.yml")"  # what `job` reads
  elapsed="$(job elapsed)"
  others="$(awk '/^jobs:/ { on = 1 } on' <<<"$ci" | sed -nE 's/^  ([A-Za-z0-9_-]+):[[:space:]]*$/\1/p' | grep -vx elapsed | sort)"
  needs="$(sed -nE 's/^    needs: \[(.*)\]$/\1/p' <<<"$elapsed" | tr -d ' ' | tr ',' '\n' | sort)"
  if [ -n "$others" ] && [ "$needs" = "$others" ] && has_line "$elapsed" '    if: always()'; then
    ok "pr.yml's elapsed job waits for every other job and always runs"
  else bad "pr.yml's elapsed job needs '$needs' (want '$others') and must carry \`if: always()\`"; fi
  # Its first step's own shell.
  script="$(awk '/^      - / { if (seen++) exit } on { sub(/^          /, ""); print } /^        run: \|$/ { on = 1 }' <<<"${elapsed#*steps:}")"
  [ -n "$script" ] || { bad "could not read the elapsed job's verdict"; return; }
  job_if() { job "$1" | awk '/^    if:/ { on = 1; print; next } /^    [a-z]/ { on = 0 } on'; }
  # The plan's flags a job's own `if` reads, as `<flag>=<a value that asks for the job>`: only when
  # none of them asks may the job be skipped.
  job_flags() {
    job_if "$1" | grep -oE "needs\.plan\.outputs\.[a-z_]+ (== 'true'|!= '')" |
      sed -E "s/^needs\.plan\.outputs\.//; s/ == 'true'$/=true/; s/ != ''$/=some/" | sort -u || true
  }
  all_flags="$(for j in $others; do job_flags "$j"; done | sort -u)"
  # parts <job> <its result> <a flag that asks, or ->: every other job succeeded.
  parts() {
    jq -n --arg job "$1" --arg result "$2" --arg on "$3" --arg jobs "$others" --arg flags "$all_flags" '
      ($jobs | split("\n") | map({ key: ., value: { result: "success", outputs: {} } }) | from_entries)
      | .plan.outputs = ($flags | split("\n") | map(. as $f | split("=") | { key: .[0], value:
          (if $f == $on then .[1] elif .[1] == "true" then "false" else "" end) }) | from_entries)
      | .[$job].result = $result'
  }
  verdict() { PARTS="$1" bash -c "$script" >/dev/null 2>&1; }
  wrong() { bad "pr.yml's verdict $1"; passed=0; }
  verdict "$(parts plan success -)" || wrong "fails when every job succeeded"
  verdict '{}' && wrong "passes with no jobs at all"
  for j in $others; do
    flags="$(job_flags "$j")"
    reads="$(job_if "$j" | { grep -oE 'needs\.plan\.outputs\.' || true; } | wc -l)"
    [ "$reads" -eq "$(wc -w <<<"$flags")" ] && { [ "$reads" -gt 0 ] || [ -z "$(job_if "$j")" ]; } ||
      wrong "cannot be graded for $j: its \`if\` has a condition this selftest does not read"
    for result in failure cancelled; do
      verdict "$(parts "$j" "$result" -)" && wrong "passes when $j ended '$result'"
    done
    if [ -z "$flags" ]; then
      verdict "$(parts "$j" skipped -)" && wrong "passes when $j, which always runs, was skipped"
    else
      verdict "$(parts "$j" skipped -)" || wrong "fails when the plan did not ask for $j and it was skipped"
      verdict "$(parts "$j" skipped - | jq '.plan.outputs = {}')" && wrong "passes when $j was skipped and the plan gave no answer"
      for flag in $flags; do
        verdict "$(parts "$j" skipped "$flag")" && wrong "passes when $j was skipped though the plan says $flag"
        checked=$((checked + 1))
      done
    fi
  done
  if [ "$passed" -eq 1 ] && [ "$checked" -gt 0 ]; then
    ok "pr.yml's verdict is red on a failed or cancelled job and on a skip against each of $checked plan flags"
  elif [ "$checked" -eq 0 ]; then bad "found no conditional job in pr.yml to skip"; fi
}

test_gate_full_is_check
test_gate_quick_is_tier_fast
test_parts_add_up_to_check
test_gate_tests_is_test_sharded
test_ci_yml_runs_every_part
test_ci_yml_skips_nothing
test_build_is_the_one_verdict
test_pr_yml_has_one_verdict

[ "$fail" -eq 0 ] && echo "gate-targets selftest: OK" || exit 1
