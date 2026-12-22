#!/usr/bin/env bash
# Runs shard <k> of <n> of a `go test`, its packages' top-level tests dealt across the shards, so
# the slow integration suites run in parallel jobs: a pull request's (pr.yml, the packages
# scripts/pr-scope.sh chose) and the nightly full gate's (ci.yml through `make gate-tests`, every
# package, internal/engine included).
#
# Dealing is by expected duration: scripts/pr-shard-weights.tsv holds `<import path>\t<TestName>\t
# <seconds>` per test; a name's weight is the sum over the in-scope packages that define it (a
# test missing from the file weighs the file's median), and the names go heaviest first, each to
# the shard where its own package has the least to do so far (then the lightest shard, then the
# lower one), so the same inputs always deal the same shards. Each package is balanced on its own
# because go test runs packages in parallel and a package's tests mostly one after another: a
# shard lasts as long as its longest package, not as long as the sum. A missing or malformed weights file deals round-robin by name and says so;
# it never fails the shard or drops a test. scripts/pr-shard-weights-refresh.sh rebuilds the file.
#
# Fail-safe: shard k < n-1 runs `-run` of the names dealt to it; the LAST shard runs `-skip` of
# every name dealt to the others, so a test this name scan missed still runs there.
#
# PR_SHARD_TEST_FLAGS replaces go test's flags; `make gate-tests` passes the Makefile's TEST_FLAGS.
#
# PR_SHARD_JSON=<file> (both workflows set it) runs `go test -json` into <file> and prints a readable
# log instead: the package lines as plain `go test` prints them, then every failed test's output,
# then this shard's slowest tests. Unset, it is the plain `go test`.
#
# Usage: scripts/pr-shard.sh <k> <n> <import-path>...
#        scripts/pr-shard.sh --pair <k> <n> <import-path>...
#          runs shards 2k and 2k+1 of 2n side by side, for runner k of n: a package's tests mostly
#          wait for ffmpeg one after another, so one shard leaves most of a runner idle. The second
#          shard's log follows the first's, and its JSON goes beside PR_SHARD_JSON as <file>-2.json.
#        scripts/pr-shard.sh --plan <n> < lines of "<import path>\t<TestName>"
#          prints the whole deal (`deal\t<k>\t<name>\t<weight>`), each shard's load
#          (`load\t<k>\t<seconds>`) and flag (`args\t<k>\t-run|-skip\t<regex>`); runs no test.
# PR_SHARD_WEIGHTS overrides the weights file (scripts/pr-shard-selftest.sh uses it).
set -euo pipefail
export LC_ALL=C

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
weights="${PR_SHARD_WEIGHTS:-$here/scripts/pr-shard-weights.tsv}"
tab="$(printf '\t')"

# weights_ok: the file exists and every line is a comment, blank, or `<path>\t<Name>\t<seconds>`,
# with at least one such line. Says why not on stderr.
weights_ok() {
  if [ ! -r "$weights" ]; then echo "pr-shard: no weights file $weights; dealing round-robin" >&2; return 1; fi
  local bad
  bad="$(awk -F'\t' '
    /^#/ || /^[[:space:]]*$/ { next }
    NF != 3 || $1 !~ /^[^[:space:]]+$/ || $2 !~ /^[A-Za-z_][A-Za-z0-9_]*$/ || $3 !~ /^[0-9]+(\.[0-9]+)?$/ { bad = NR; exit }
    { rows++ }
    END { if (bad) print bad; else if (!rows) print "none: no weights" }
  ' "$weights")"
  if [ -n "$bad" ]; then
    echo "pr-shard: weights file $weights is malformed (line $bad); dealing round-robin" >&2; return 1
  fi
}

# plan <n>: reads "<import path>\t<TestName>" lines on stdin and prints `<k>\t<name>\t<weight>`
# for every distinct name.
plan() {
  local n="$1" input names
  input="$(sort -u)"
  names="$(cut -f2 <<<"$input" | sed '/^$/d' | sort -u)"
  [ -n "$names" ] || return 0
  if weights_ok; then
    local median
    median="$(grep -v '^#' "$weights" | awk -F'\t' 'NF == 3 { print $3 }' | sort -g |
      awk '{ v[NR] = $1 } END { printf "%.3f", (NR % 2) ? v[(NR + 1) / 2] : (v[NR / 2] + v[NR / 2 + 1]) / 2 }')"
    awk -F'\t' -v median="$median" '
      NR == FNR { if ($0 !~ /^#/ && NF == 3) w[$1 FS $2] = $3; next }
      $2 == "" { next }
      { k = $1 FS $2; if (k in w) v = w[k]; else { v = median; miss[$2] = 1 }
        sum[$2] += v; parts[$2] = parts[$2] " " $1 " " v }
      END {
        for (n in sum) printf "%s\t%.3f\t%s\n", n, sum[n], substr(parts[n], 2)
        m = 0; for (n in miss) m++; t = 0; for (n in sum) t++
        printf "pr-shard: dealing %d tests by weight, %d not in the weights file (each %s s)\n", t, m, median > "/dev/stderr"
      }
    ' "$weights" - <<<"$input" |
      sort -t"$tab" -k2,2gr -k1,1 |
      awk -F'\t' -v n="$n" '
        BEGIN { for (s = 0; s < n; s++) load[s] = 0 }
        # parts: "<package> <seconds>" for each package that defines the name. chain is the longest
        # of those packages on shard s once the name is there.
        { m = split($3, part, " "); best = -1
          for (s = 0; s < n; s++) {
            chain = 0
            for (i = 1; i < m; i += 2) { c = pkg[s, part[i]] + part[i + 1]; if (c > chain) chain = c }
            if (best < 0 || chain < least || (chain == least && load[s] < load[best])) { best = s; least = chain }
          }
          load[best] += $2; for (i = 1; i < m; i += 2) pkg[best, part[i]] += part[i + 1]
          printf "%d\t%s\t%s\n", best, $1, $2 }
      '
  else
    awk -v n="$n" '{ printf "%d\t%s\t1\n", (NR - 1) % n, $0 }' <<<"$names"
  fi
}

# alternation: sorted names on stdin as one regex alternation, names with the same text up to their
# first `_` sharing it, `TestA_(x|y)`: all the names together are one argument, and Linux caps that.
alternation() {
  awk '
    function flush() { if (NR > 1) out = out sep (many ? head "(" tails ")" : head tails); if (NR > 1) sep = "|" }
    { i = index($0, "_"); h = substr($0, 1, i); t = substr($0, i + 1) }
    i && NR > 1 && h == head { tails = tails "|" t; many = 1; next }
    { flush(); head = h; tails = t; many = 0 }
    END { if (NR) { NR = 2; flush(); print out } }
  '
}

# shard_args <k> <n> <deal>: the go test flag and regex for shard k, tab-separated; empty when
# a shard before the last was dealt nothing.
shard_args() {
  local k="$1" n="$2" deal="$3" list
  if [ "$k" -eq $((n - 1)) ]; then
    list="$(awk -F'\t' -v k="$k" '$1 != k { print $2 }' <<<"$deal" | sed '/^$/d' | sort | alternation)"
    [ -n "$list" ] && printf -- '-skip\t^(%s)$\n' "$list"
  else
    list="$(awk -F'\t' -v k="$k" '$1 == k { print $2 }' <<<"$deal" | sort | alternation)"
    [ -n "$list" ] && printf -- '-run\t^(%s)$\n' "$list"
  fi
  return 0
}

if [ "${1:-}" = "--plan" ]; then
  n="$2"
  deal="$(plan "$n")"
  awk -F'\t' '{ print "deal\t" $0 }' <<<"$deal" | sed '/^deal\t$/d'
  awk -F'\t' -v n="$n" '{ l[$1] += $3 } END { for (s = 0; s < n; s++) printf "load\t%d\t%.3f\n", s, l[s] }' <<<"$deal"
  for ((s = 0; s < n; s++)); do
    a="$(shard_args "$s" "$n" "$deal")"
    [ -n "$a" ] && printf 'args\t%d\t%s\n' "$s" "$a"
  done
  exit 0
fi

if [ "${1:-}" = "--pair" ]; then
  k="$2"; n=$((2 * $3)); shift 3
  [ "$#" -gt 0 ] || { echo "pr-shard: no packages"; exit 0; }
  read -ra args <<<"${PR_SHARD_TEST_FLAGS:--race -timeout 90m}"
  # Builds the test binaries once for both. A build that fails is the shards' to report.
  go test "${args[@]}" -list '^$' "$@" > /dev/null 2>&1 || true
  log="$(mktemp)"; trap 'rm -f "$log"' EXIT
  PR_SHARD_JSON="${PR_SHARD_JSON:+${PR_SHARD_JSON%.json}-2.json}" \
    "${BASH_SOURCE[0]}" $((2 * k + 1)) "$n" "$@" > "$log" 2>&1 &
  second=$!; rc=0
  "${BASH_SOURCE[0]}" $((2 * k)) "$n" "$@" || rc=$?
  wait "$second" || rc=$?
  cat "$log"
  exit "$rc"
fi

k="$1"; n="$2"; shift 2
[ "$#" -gt 0 ] || { echo "pr-shard: no packages"; exit 0; }
cd "$(git rev-parse --show-toplevel)"
module="$(go list -m)"

deal="$(for p in "$@"; do
  grep -hoE '^func (Test|Example|Fuzz)[A-Za-z0-9_]*\(' "${p#"$module"/}"/*_test.go 2>/dev/null |
    sed -E 's/^func //; s/\($//' | grep -vx 'TestMain' | sed "s|^|$p$tab|" || true
done | plan "$n")"

read -ra args <<<"${PR_SHARD_TEST_FLAGS:--race -timeout 90m}"
flags="${args[*]}"
flag="$(shard_args "$k" "$n" "$deal")"
# Linux refuses one argument over 128 KiB, which reds the shard: say so while there is still room.
[ "${#flag}" -lt 122000 ] || echo "::warning::pr-shard $k/$n: the test-name pattern is ${#flag} bytes; an argument over 131071 cannot run"
if [ -n "$flag" ]; then
  args+=("${flag%%"$tab"*}" "${flag#*"$tab"}")
elif [ "$k" -ne $((n - 1)) ]; then
  echo "pr-shard $k/$n: no tests dealt to this shard"; exit 0
fi
echo "pr-shard $k/$n: expected load $(awk -F'\t' -v k="$k" '$1 == k { s += $3 } END { printf "%.1f", s }' <<<"$deal") s; go test $flags ${flag%%"$tab"*} ... $*"

if [ -z "${PR_SHARD_JSON:-}" ]; then
  go test "${args[@]}" "$@"
  exit
fi

# The JSON run. The live log is the package-level lines (what plain `go test` prints for a
# passing package); a line that is not JSON prints as it is. go test's own exit status decides.
set +e
go test -json "${args[@]}" "$@" | tee "$PR_SHARD_JSON" | jq --unbuffered -Rrj '
  . as $l | (try fromjson catch null) as $e
  | if ($e | type) != "object" then $l + "\n"
    elif $e.Test == null and ($e.Action == "output" or $e.Action == "build-output") and $e.Output != "PASS\n" then $e.Output
    else empty end'
status=("${PIPESTATUS[@]}")
set -e
rc="${status[0]}"

# Every failed test's (and subtest's) own output, in order, then this shard's slowest tests.
jq -Rrsj '
  [split("\n")[] | (try fromjson catch null) | objects] as $ev
  | ($ev | map(select(.Action == "fail" and .Test) | "\(.Package) \(.Test)") | unique) as $failed
  | if ($failed | length) > 0 then
      "\n--- the failed tests output ---\n",
      ($ev[] | select(.Action == "output" and .Test and ("\(.Package) \(.Test)" | IN($failed[]))) | .Output)
    else empty end,
    "\n--- this shard'"'"'s slowest tests (seconds) ---\n",
    ([$ev[] | select(.Test and (.Test | contains("/") | not) and (.Action == "pass" or .Action == "fail"))]
     | sort_by(-.Elapsed) | .[:15][] | "\(.Elapsed)\t\(.Package)\t\(.Test)\n")
' "$PR_SHARD_JSON" || echo "pr-shard: could not summarise $PR_SHARD_JSON (go test exit $rc stands)"

[ "$rc" -eq 0 ] || echo "pr-shard $k/$n: go test FAILED (exit $rc)"
exit "$rc"
