#!/usr/bin/env bash
# Proves scripts/pr-shard.sh deals a pull request's tests safely and by weight. HERMETIC: it runs
# only the `--plan` mode on fixture names and fixture weights files, never `go test`. Its silent
# failures would be a test no shard runs, a test two shards run, or a weights file that breaks the
# shard instead of falling back to round-robin. pr.yml runs it on every PR; `make check` runs it.
set -euo pipefail
export LC_ALL=C

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
script="$here/scripts/pr-shard.sh"
refresh="$here/scripts/pr-shard-weights-refresh.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
fail=0
ok()  { echo "  ok: $1"; }
bad() { echo "::error::pr-shard selftest: $1"; fail=1; }

n=4
p=example.invalid/a; q=example.invalid/b
# A skewed fixture: four heavy tests whose names sort together (round-robin piles TestA* on
# one shard), many light ones, a name defined in two packages, and one with no weight.
{
  for t in TestAHeavy1 TestAHeavy2 TestAHeavy3 TestAHeavy4; do printf '%s\t%s\n' "$p" "$t"; done
  for i in $(seq -w 1 28); do printf '%s\tTestLight%s\n' "$p" "$i"; done
  printf '%s\tTestShared\n%s\tTestShared\n' "$p" "$q"
  printf '%s\tTestUnweighted\n' "$q"
  printf '%s\tExampleRun\n' "$q"
} > "$tmp/names"
{
  echo "# fixture"
  printf '%s\tTestAHeavy1\t60\n%s\tTestAHeavy2\t50\n%s\tTestAHeavy3\t40\n%s\tTestAHeavy4\t30\n' "$p" "$p" "$p" "$p"
  for i in $(seq -w 1 28); do printf '%s\tTestLight%s\t1.5\n' "$p" "$i"; done
  printf '%s\tTestShared\t10\n%s\tTestShared\t5\n%s\tExampleRun\t0.5\n' "$p" "$q" "$q"
} > "$tmp/weights"
all="$(cut -f2 "$tmp/names" | sort -u)"

# plan <weights file>: the plan of the fixture names; a crash is recorded, not fatal here, so
# every case still reports.
plan() {
  PR_SHARD_WEIGHTS="$1" "$script" --plan "$n" < "$tmp/names" 2>"$tmp/stderr" \
    || echo "--plan with ${1##*/} exited $?: $(cat "$tmp/stderr")" >> "$tmp/crashes"
}

# check_plan <label> <plan output> [<names>]: every name (the fixture's unless given) in exactly one
# shard; each shard's flag matches exactly the shard's own names (-run) or, on the last, every
# other shard's (-skip). The patterns are RUN, over the names and over near misses of each.
check_plan() {
  local label="$1" out="$2" names="${3:-$all}" dealt dup s flag pattern want got runs="" skip="" near
  dealt="$(awk -F'\t' '$1 == "deal" { print $3 }' <<<"$out" | sort)"
  dup="$(uniq -d <<<"$dealt")"
  if [ "$dealt" = "$names" ] && [ -z "$dup" ]; then ok "$label: every name is dealt to exactly one shard"
  else bad "$label: dealt names differ from the input (duplicates: ${dup:-none})"; fi
  near="$({ sed 's/$/x/' <<<"$names"; sed 's/.$//' <<<"$names"; sed 's/^/x/' <<<"$names"; } | sort -u | comm -23 - <(echo "$names"))"
  for ((s = 0; s < n; s++)); do
    if [ "$s" -eq $((n - 1)) ]; then flag="-skip"; else flag="-run"; fi
    want="$(awk -F'\t' -v s="$s" -v skip="$flag" '$1 == "deal" && (skip == "-skip" ? $2 != s : $2 == s) { print $3 }' <<<"$out" | sort)"
    pattern="$(awk -F'\t' -v s="$s" -v f="$flag" '$1 == "args" && $2 == s && $3 == f { print $4 }' <<<"$out")"
    [ -n "$pattern" ] || { [ -z "$want" ] && continue; bad "$label: shard $s has no $flag pattern"; return; }
    got="$(printf '%s\n%s\n' "$names" "$near" | grep -E -- "$pattern" | sort || true)"
    [ "$got" = "$want" ] || { bad "$label: shard $s's $flag matches '$got', want '$want'"; return; }
    if [ "$flag" = "-run" ]; then runs="$(printf '%s\n%s' "$runs" "$got" | sed '/^$/d' | sort)"; else skip="$got"; fi
  done
  ok "$label: each shard runs its own names and the last skips every other shard's"
  # Nothing falls between the shards: what the last one skips is exactly what the others run.
  if [ "$runs" = "$skip" ]; then ok "$label: the last shard skips exactly what the other shards run"
  else bad "$label: the last shard's -skip differs from the other shards' -run"; fi
}

# max_load <plan output>: the heaviest shard under the fixture weights, whatever the plan used.
max_load() {
  awk -F'\t' 'FILENAME == ARGV[1] { if ($0 !~ /^#/) w[$2] += $3; next }
    $1 == "deal" { l[$2] += w[$3] } END { m = 0; for (s in l) if (l[s] > m) m = l[s]; printf "%.1f", m }' \
    "$tmp/weights" - <<<"$1"
}

# 1. Weighted: safe, balanced better than round-robin, the unweighted name still dealt.
weighted="$(plan "$tmp/weights")"
check_plan "weighted" "$weighted"
grep -q "dealing 35 tests by weight, 1 not in the weights file" "$tmp/stderr" \
  && ok "weighted: says it deals by weight and counts the unweighted name" \
  || bad "weighted: stderr lacks the by-weight line ($(cat "$tmp/stderr"))"
shared="$(awk -F'\t' '$1 == "deal" && $3 == "TestShared" { print $4 }' <<<"$weighted")"
[ "$shared" = "15.000" ] && ok "a name in two packages weighs both (15 s)" || bad "TestShared weighs '$shared', want 15.000"

rr="$(plan "$tmp/missing")"
lw="$(max_load "$weighted")"; lr="$(max_load "$rr")"
if awk -v a="$lw" -v b="$lr" 'BEGIN { exit !(a < b) }'; then ok "weighted deal's heaviest shard ${lw} s beats round-robin's ${lr} s"
else bad "weighted deal's heaviest shard ${lw} s does not beat round-robin's ${lr} s"; fi
# The four heavy tests land on four different shards.
heavy="$(awk -F'\t' '$1 == "deal" && $3 ~ /^TestAHeavy/ { print $2 }' <<<"$weighted" | sort -u | wc -l)"
[ "$heavy" -eq 4 ] && ok "the four heaviest tests go to four shards" || bad "the four heaviest tests share shards ($heavy distinct)"

# Each package is spread over every shard, even where that leaves the sums uneven: package a's four
# equal tests go to four shards although one of them already holds package b's long test.
printf '%s\tTestLong\t30\n%s\tTestP1\t10\n%s\tTestP2\t10\n%s\tTestP3\t10\n%s\tTestP4\t10\n' "$q" "$p" "$p" "$p" "$p" > "$tmp/chains"
spread="$(cut -f1,2 "$tmp/chains" | PR_SHARD_WEIGHTS="$tmp/chains" "$script" --plan "$n" 2>/dev/null |
  awk -F'\t' '$1 == "deal" && $3 ~ /^TestP/ { print $2 }' | sort -u | wc -l)"
[ "$spread" -eq 4 ] && ok "a package's tests are spread over every shard" || bad "a package's four equal tests share shards ($spread distinct)"

# 2. Determinism: the same inputs deal the same shards, whatever order the names arrive in.
again="$(sort -r "$tmp/names" | PR_SHARD_WEIGHTS="$tmp/weights" "$script" --plan "$n" 2>/dev/null)"
[ "$again" = "$weighted" ] && ok "the weighted deal is deterministic" || bad "the weighted deal changed between two runs"
again="$(plan "$tmp/missing")"
[ "$again" = "$rr" ] && ok "the round-robin deal is deterministic" || bad "the round-robin deal changed between two runs"

# 3. Missing or malformed weights fall back to round-robin, say so, and still deal everything.
check_plan "missing weights" "$rr"
grep -q "no weights file .*dealing round-robin" "$tmp/stderr" && ok "a missing weights file says it deals round-robin" \
  || bad "a missing weights file does not say round-robin ($(cat "$tmp/stderr"))"
want_rr="$(awk '{ printf "deal\t%d\t%s\t1\n", (NR - 1) % n, $0 }' n="$n" <<<"$all")"
[ "$(grep '^deal' <<<"$rr")" = "$want_rr" ] && ok "the fallback is round-robin by name" || bad "the fallback is not round-robin by name"

malformed() { # label, file content
  printf '%s' "$2" > "$tmp/bad"
  local out; out="$(plan "$tmp/bad")"
  if grep -q "malformed.*dealing round-robin\|no weights.*dealing round-robin" "$tmp/stderr" && [ "$(grep '^deal' <<<"$out")" = "$want_rr" ]; then
    ok "$1 falls back to round-robin"
  else bad "$1 did not fall back to round-robin ($(cat "$tmp/stderr"))"; fi
}
malformed "a two-column row"          "$(printf '%s\tTestAHeavy1\n' "$p")"
malformed "a non-numeric weight"      "$(printf '%s\tTestAHeavy1\tslow\n' "$p")"
malformed "a negative weight"         "$(printf '%s\tTestAHeavy1\t-3\n' "$p")"
malformed "a space-separated row"     "$(printf '%s TestAHeavy1 3\n' "$p")"
malformed "a file of comments only"   "# nothing"
malformed "an empty file"             ""
printf '%s\tTestAHeavy1\t60\n%s\tTestAHeavy2\tx\n' "$p" "$p" > "$tmp/half"
[ "$(plan "$tmp/half" | grep '^deal')" = "$want_rr" ] && ok "one bad row rejects the whole file" || bad "a file with one bad row was half used"

# 4. Edge cases: no names deals nothing; more shards than names leaves the last running the rest.
out="$(PR_SHARD_WEIGHTS="$tmp/weights" "$script" --plan "$n" </dev/null 2>/dev/null)"
[ -z "$(grep '^deal\|^args' <<<"$out" || true)" ] && ok "no names, no deal and no flags" || bad "no names still dealt ($out)"
out="$(printf '%s\tTestOnly\n' "$p" | PR_SHARD_WEIGHTS="$tmp/weights" "$script" --plan "$n" 2>/dev/null)"
want="$(printf 'args\t0\t-run\t^(TestOnly)$\nargs\t3\t-skip\t^(TestOnly)$')"
if [ "$(grep -c '^deal' <<<"$out")" -eq 1 ] && [ "$(grep '^args' <<<"$out")" = "$want" ]; then
  ok "a single name runs on one shard and the last skips it"
else bad "a single name was not dealt once ($out)"; fi

# Names that share a prefix share it in the pattern, and still match only themselves.
grouped="$(printf '%s\n' TestG TestG_ TestG_A TestG_AB TestG_A_x TestG_B TestGH_A TestH_only Test_x | sort -u)"
out="$(sed "s|^|$p\t|" <<<"$grouped" | PR_SHARD_WEIGHTS="$tmp/weights" "$script" --plan "$n" 2>/dev/null)"
check_plan "grouped names" "$out" "$grouped"

# The real tree's names, and the longest pattern of the nightly run's 8 shards: one argument, under the cap.
real="$(cd "$here" && git grep -hoE '^func (Test|Example|Fuzz)[A-Za-z0-9_]*\(' -- '*_test.go' | sed -E 's/^func //; s/\($//' | grep -vx TestMain | sort -u)"
out="$(sed "s|^|$p\t|" <<<"$real" | "$script" --plan "$n" 2>/dev/null)"
check_plan "this tree's names" "$out" "$real"
longest="$(sed "s|^|$p\t|" <<<"$real" | "$script" --plan 8 2>/dev/null | awk -F'\t' '$1 == "args" { if (length($4) > m) m = length($4) } END { print m + 0 }')"
if [ "$longest" -gt 0 ] && [ "$longest" -lt 125000 ]; then ok "the longest pattern is $longest bytes, of the 131071 one argument can hold"
else bad "the longest pattern is $longest bytes; one argument holds 131071"; fi

# --pair, with a go that only records what it is asked to run: runners 0 and 1 of 2 run exactly the
# four shards of --plan 4, and a failure of either shard of a pair is the pair's.
mkdir "$tmp/bin"
cat > "$tmp/bin/go" <<'GO'
#!/usr/bin/env bash
if [ "$1" = list ]; then sed -n 's/^module //p' go.mod; exit; fi
case " $* " in *" -list "*) exit 0 ;; esac
while [ "$#" -gt 1 ]; do case "$1" in -run|-skip) printf '%s\t%s\n' "$1" "$2" >> "$GO_CALLS"; [ "$1 $2" != "$GO_FAILS" ] || exit 1; break ;; esac; shift; done
GO
chmod +x "$tmp/bin/go"
pkg="$(sed -n 's/^module //p' "$here/go.mod")/internal/queuekey"
pair() { # <what fails> <runner>
  ( cd "$here" && PATH="$tmp/bin:$PATH" GO_CALLS="$tmp/calls" GO_FAILS="$1" PR_SHARD_JSON="" PR_SHARD_WEIGHTS="$tmp/missing" "$script" --pair "$2" 2 "$pkg" ) >/dev/null 2>&1
}
want="$(cd "$here" && grep -hoE '^func (Test|Example|Fuzz)[A-Za-z0-9_]*\(' internal/queuekey/*_test.go | sed -E "s|^func |$pkg\t|; s/\($//" |
  grep -v 'TestMain$' | PR_SHARD_WEIGHTS="$tmp/missing" "$script" --plan 4 2>/dev/null | awk -F'\t' '$1 == "args" { print $3 "\t" $4 }')"
: > "$tmp/calls"
if pair "" 0 && pair "" 1 && [ "$(wc -l <<<"$want")" -eq 4 ] && [ "$(sort "$tmp/calls")" = "$(sort <<<"$want")" ]; then
  ok "two pairs run exactly the four shards"
else bad "two pairs ran '$(cat "$tmp/calls")', want '$want'"; fi
missed=""
for s in 0 1 2 3; do pair "$(sed -n "$((s + 1))p" <<<"$want" | tr '\t' ' ')" $((s / 2)) && missed="$missed $s"; done
[ -z "$missed" ] && ok "a failure of either shard fails the pair" || bad "a pair passed although shard$missed failed"

# 5. The refresh script rebuilds the file from go test -json output: measured rows replace,
#    unmeasured rows stay, subtests and non-JSON lines are ignored, and the result deals.
mkdir -p "$tmp/run/pr-shard-json-0"
cp "$tmp/weights" "$tmp/refreshed"
{
  printf '{"Action":"pass","Package":"%s","Test":"TestAHeavy1","Elapsed":2.5}\n' "$p"
  printf '{"Action":"pass","Package":"%s","Test":"TestAHeavy1/sub","Elapsed":99}\n' "$p"
  printf '{"Action":"fail","Package":"%s","Test":"TestUnweighted","Elapsed":7}\n' "$q"
  printf '{"Action":"pass","Package":"%s","Elapsed":30}\n' "$p"
  echo "not json"
} > "$tmp/run/pr-shard-json-0/shard.json"
if PR_SHARD_WEIGHTS="$tmp/refreshed" "$refresh" --from-dir "$tmp/run" >/dev/null; then
  got="$(grep -v '^#' "$tmp/refreshed")"
  if grep -qx "$p	TestAHeavy1	2.50" <<<"$got" && grep -qx "$q	TestUnweighted	7.00" <<<"$got" \
     && grep -qx "$p	TestAHeavy2	50" <<<"$got" && ! grep -q 'sub' <<<"$got" \
     && [ "$(wc -l <<<"$got")" -eq 36 ]; then
    ok "refresh replaces the measured rows and keeps the rest"
  else bad "refresh wrote the wrong rows: $got"; fi
  plan "$tmp/refreshed" >/dev/null && grep -q "by weight, 0 not in" "$tmp/stderr" \
    && ok "the refreshed file deals by weight" || bad "the refreshed file does not deal by weight ($(cat "$tmp/stderr"))"
else bad "refresh failed on a fixture run"; fi
mkdir -p "$tmp/empty"
cp "$tmp/weights" "$tmp/untouched"
if PR_SHARD_WEIGHTS="$tmp/untouched" "$refresh" --from-dir "$tmp/empty" 2>/dev/null; then bad "refresh of no timings succeeded"
elif cmp -s "$tmp/weights" "$tmp/untouched"; then ok "refresh of no timings fails and leaves the file alone"
else bad "refresh of no timings changed the file"; fi

if [ -s "$tmp/crashes" ]; then while read -r line; do bad "$line"; done < "$tmp/crashes"
else ok "--plan never failed"; fi

[ "$fail" = 0 ] && echo "pr-shard selftest: PASS" || { echo "pr-shard selftest: FAIL"; exit 1; }
