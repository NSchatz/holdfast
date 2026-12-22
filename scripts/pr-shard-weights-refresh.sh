#!/usr/bin/env bash
# Rebuilds scripts/pr-shard-weights.tsv, the expected seconds per test scripts/pr-shard.sh deals
# by, from the `go test -json` files a run's test shards upload (artifacts pr-shard-json-<k>): a
# pr.yml run, or a ci.yml run, which alone times internal/engine's whole suite.
# Every top-level test the run timed takes its measured seconds; a test the run did not time keeps
# the weight it had, so a scoped run refreshes only its own packages. Commit the result in a PR.
#
# Usage: scripts/pr-shard-weights-refresh.sh <run id>        (downloads with gh)
#        scripts/pr-shard-weights-refresh.sh --from-dir <dir> (any *.json below dir)
# PR_SHARD_WEIGHTS overrides the file it rewrites (scripts/pr-shard-selftest.sh uses it).
set -euo pipefail
export LC_ALL=C

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
weights="${PR_SHARD_WEIGHTS:-$here/scripts/pr-shard-weights.tsv}"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

case "${1:-}" in
  --from-dir) dir="${2:?usage: $0 --from-dir <dir>}" ;;
  ''|-*) echo "usage: $0 <run id> | --from-dir <dir>" >&2; exit 2 ;;
  *) dir="$tmp/run"; gh run download "$1" --pattern 'pr-shard-json-*' --dir "$dir" ;;
esac

# The run's measurements: "<import path>\t<TestName>\t<seconds>", the longest if one repeats.
find "$dir" -type f -name '*.json' -print0 | xargs -0 -r cat |
  jq -Rr '(try fromjson catch null) | objects
    | select(.Test and (.Test | contains("/") | not) and (.Action == "pass" or .Action == "fail") and .Elapsed != null)
    | "\(.Package)\t\(.Test)\t\(.Elapsed)"' |
  awk -F'\t' '{ k = $1 FS $2; if (!(k in w) || $3 + 0 > w[k] + 0) w[k] = $3 } END { for (k in w) printf "%s\t%.2f\n", k, w[k] }' |
  sort > "$tmp/new"
[ -s "$tmp/new" ] || { echo "pr-shard-weights-refresh: no test timings found in $dir; $weights unchanged" >&2; exit 1; }

# The old rows the run did not time, then the new ones.
{ [ -r "$weights" ] && grep -v '^#' "$weights" || true; } | awk -F'\t' 'NF == 3' |
  awk -F'\t' 'NR == FNR { seen[$1 FS $2] = 1; next } !(($1 FS $2) in seen)' "$tmp/new" - > "$tmp/kept"
{
  echo "# Expected seconds per top-level test, for scripts/pr-shard.sh's dealing: <import path>\\t<TestName>\\t<seconds>."
  echo "# Rebuild it from a green ci.yml or pr.yml run with scripts/pr-shard-weights-refresh.sh <run id>."
  sort "$tmp/kept" "$tmp/new"
} > "$tmp/out"
mv "$tmp/out" "$weights"
echo "pr-shard-weights-refresh: $(wc -l < "$tmp/new") timed, $(wc -l < "$tmp/kept") kept -> $weights"
