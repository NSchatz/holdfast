#!/usr/bin/env bash
# The one release path's trigger (docs/release.md, steps 6 and 7), as `make release
# RELEASE_VERSION=v0.MINOR.PATCH`. It tags origin's main with an annotated tag and pushes
# that tag, which is what starts release.yml - and only after refusing everything the
# runbook says a release must not be:
#   - a version that is not v0.MINOR.PATCH (optionally -suffix): release.yml would refuse
#     it anyway, but only after the gate has run;
#   - a version already tagged, here or on origin;
#   - a commit with no GREEN release dry run (release.yml dispatched on main at exactly
#     that commit): every release so far had one, and it is what proves the full gate and
#     both smokes pass before anything leaves the machine.
# Pushing the tag is irreversible (docs/release.md, step 7). HOLDFAST_RELEASE_NO_PUSH=1
# stops after the checks and prints what it would run; the selftest uses it.
set -euo pipefail

version="${1:-}"
if [ -z "$version" ]; then
  echo "usage: make release RELEASE_VERSION=v0.MINOR.PATCH" >&2; exit 2
fi
if ! grep -Eq '^v0\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$' <<<"$version"; then
  echo "release: '$version' is not v0.MINOR.PATCH[-suffix]; the major version must be zero (docs/release.md, step 6)" >&2; exit 2
fi

git fetch -q origin main --tags
sha="$(git rev-parse origin/main)"

if git rev-parse -q --verify "refs/tags/$version" >/dev/null \
   || [ -n "$(git ls-remote --tags origin "refs/tags/$version")" ]; then
  echo "release: $version is already tagged; pick a version nothing has used (docs/release.md, step 4)" >&2; exit 2
fi

dry="$(gh run list --workflow release.yml --event workflow_dispatch --branch main --commit "$sha" \
  --json conclusion,url --jq '[.[] | select(.conclusion == "success")][0].url // empty')"
if [ -z "$dry" ]; then
  echo "release: no green release dry run on main at ${sha:0:7}; dispatch one first: gh workflow run release.yml --ref main" >&2; exit 2
fi
echo "release: $version at ${sha:0:7}, dry run $dry"

if [ "${HOLDFAST_RELEASE_NO_PUSH:-}" = 1 ]; then
  echo "would run: git tag -a $version -m $version $sha && git push origin $version"; exit 0
fi
git tag -a "$version" -m "$version" "$sha"
git push origin "$version"
