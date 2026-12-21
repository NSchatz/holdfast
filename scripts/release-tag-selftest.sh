#!/usr/bin/env bash
# Proves scripts/release-tag.sh (`make release`) REFUSES what it says it refuses, and on a
# good version gets as far as naming the tag it would push - never further. HERMETIC: the
# origin is a throwaway bare repository, `gh` is a fake on PATH that answers the dry-run
# query with whatever the case needs, and every case runs with HOLDFAST_RELEASE_NO_PUSH=1,
# so nothing is tagged on, or pushed to, anything real. pr.yml runs it in its changed job.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
script="$here/scripts/release-tag.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
fail=0
ok()  { echo "  ok: $1"; }
bad() { echo "::error::release-tag selftest: $1"; fail=1; }

export GIT_AUTHOR_NAME=selftest GIT_AUTHOR_EMAIL=selftest@example.invalid
export GIT_COMMITTER_NAME=selftest GIT_COMMITTER_EMAIL=selftest@example.invalid
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

git init -q --bare -b main "$tmp/origin.git"
git init -q -b main "$tmp/work"
git -C "$tmp/work" commit -q --allow-empty -m one
git -C "$tmp/work" remote add origin "$tmp/origin.git"
git -C "$tmp/work" push -q origin main
git -C "$tmp/work" tag -a v0.1.0 -m v0.1.0
git -C "$tmp/work" push -q origin v0.1.0
git -C "$tmp/work" tag -d v0.1.0 >/dev/null   # on origin only

mkdir "$tmp/bin"
cat >"$tmp/bin/gh" <<'GH'
#!/usr/bin/env bash
# The dry-run query: print what the case set, as gh would after its --jq.
printf '%s' "${FAKE_DRY_RUN_URL:-}"
GH
chmod +x "$tmp/bin/gh"

# run <expected exit> <expected text> <version> [env...]
run() {
  local want="$1" text="$2" version="$3"; shift 3
  local out rc=0
  out="$(cd "$tmp/work" && env PATH="$tmp/bin:$PATH" HOLDFAST_RELEASE_NO_PUSH=1 "$@" "$script" $version 2>&1)" || rc=$?
  if [ "$rc" != "$want" ]; then bad "'$version': exit $rc, want $want ($out)"; return; fi
  if ! grep -qF -- "$text" <<<"$out"; then bad "'$version': output lacks '$text' ($out)"; return; fi
  ok "'${version:-<none>}' exits $want: $text"
}

run 2 "usage: make release"          ""
run 2 "the major version must be zero" "v1.0.0"
run 2 "the major version must be zero" "0.2.0"
run 2 "the major version must be zero" "v0.2"
run 2 "already tagged"                "v0.1.0" FAKE_DRY_RUN_URL=https://example.invalid/run/1
run 2 "no green release dry run"      "v0.2.0"
run 0 "would run: git tag -a v0.2.0"  "v0.2.0" FAKE_DRY_RUN_URL=https://example.invalid/run/1
run 0 "would run: git tag -a v0.3.0-rc1" "v0.3.0-rc1" FAKE_DRY_RUN_URL=https://example.invalid/run/1

if [ -n "$(git -C "$tmp/origin.git" tag -l 'v0.2*' 'v0.3*')" ]; then bad "a case tagged origin"; else ok "no case tagged origin"; fi

[ "$fail" = 0 ] && echo "release-tag selftest: PASS" || { echo "release-tag selftest: FAIL"; exit 1; }
