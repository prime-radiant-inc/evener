#!/usr/bin/env bash
# verify-commit-on-main.sh — exit 0 when COMMIT is reachable from origin's main.
#
# Release jobs that sign or upload with Apple credentials run this before they
# touch the credentials, so a release tag pushed on a commit that never landed
# on main fails before anything is signed. Run it inside a checkout whose
# origin remote is the repository; a shallow checkout is deepened before a
# commit is reported as off main, so truncated history never reads as a
# missing ancestor.
#
# Usage:
#   scripts/ops/verify-commit-on-main.sh COMMIT
#   scripts/ops/verify-commit-on-main.sh --help
set -euo pipefail

usage() {
  sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'
}

case "${1:-}" in
  -h | --help)
    usage
    exit 0
    ;;
  "")
    echo "verify-commit-on-main: missing COMMIT argument" >&2
    usage >&2
    exit 2
    ;;
esac
commit="$1"

on_main() {
  git merge-base --is-ancestor "$commit" FETCH_HEAD 2>/dev/null
}

git fetch --quiet --no-tags origin main
if on_main; then
  exit 0
fi
if [ "$(git rev-parse --is-shallow-repository)" = "true" ]; then
  git fetch --quiet --no-tags --unshallow origin main
  if on_main; then
    exit 0
  fi
fi
echo "verify-commit-on-main: $commit is not on origin/main (checked $(git rev-parse FETCH_HEAD))" >&2
exit 1
