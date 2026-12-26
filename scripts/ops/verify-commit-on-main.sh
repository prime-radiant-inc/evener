#!/usr/bin/env bash
# verify-commit-on-main.sh — exit 0 when COMMIT is reachable from origin's main
# (and, with --tag TAG, when origin's refs/tags/TAG resolves to COMMIT).
#
# Release workflows run this from a main checkout before entering the
# apple-release Environment or checking out a tagged revision, and signing jobs
# run it again before any step receives Apple credentials. A shallow checkout
# is deepened before a commit is reported as off main, and annotated tags are
# peeled to their underlying commit object.
#
# Usage:
#   scripts/ops/verify-commit-on-main.sh COMMIT
#   scripts/ops/verify-commit-on-main.sh --tag TAG COMMIT
#   scripts/ops/verify-commit-on-main.sh --help
set -euo pipefail

usage() {
  sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
}

tag=""
while [ $# -gt 0 ]; do
  case "$1" in
    -h | --help)
      usage
      exit 0
      ;;
    --tag)
      if [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "verify-commit-on-main: --tag requires a TAG argument" >&2
        usage >&2
        exit 2
      fi
      tag="$2"
      shift 2
      ;;
    --)
      shift
      break
      ;;
    -*)
      echo "verify-commit-on-main: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      break
      ;;
  esac
done

if [ $# -eq 0 ] || [ -z "${1:-}" ]; then
  echo "verify-commit-on-main: missing COMMIT argument" >&2
  usage >&2
  exit 2
fi
if [ $# -gt 1 ]; then
  echo "verify-commit-on-main: unexpected extra arguments" >&2
  usage >&2
  exit 2
fi
commit="$1"

if [[ ! "$commit" =~ ^[0-9a-f]{40}$ ]]; then
  echo "verify-commit-on-main: COMMIT must be a 40-character lowercase hex SHA, got: $commit" >&2
  exit 1
fi

if [ -n "$tag" ]; then
  if [[ ! "$tag" =~ ^v[A-Za-z0-9._+-]+$ ]] || ! git check-ref-format "refs/tags/$tag" >/dev/null 2>&1; then
    echo "verify-commit-on-main: invalid release tag name: $tag" >&2
    exit 1
  fi
fi

on_main() {
  git merge-base --is-ancestor "$commit" "$main_head" 2>/dev/null
}

remote_main_oid="$(git ls-remote --heads --refs origin "refs/heads/main" | awk '$2 == "refs/heads/main" { print $1 }')"
if [ -z "$remote_main_oid" ]; then
  echo "verify-commit-on-main: refs/heads/main does not exist on origin" >&2
  exit 1
fi

git fetch --quiet --no-tags origin "refs/heads/main"
main_head="$(git rev-parse FETCH_HEAD)"
if ! on_main && [ "$(git rev-parse --is-shallow-repository)" = "true" ]; then
  git fetch --quiet --no-tags --unshallow origin "refs/heads/main"
  main_head="$(git rev-parse FETCH_HEAD)"
fi
if ! on_main; then
  echo "verify-commit-on-main: $commit is not on origin/main (checked $main_head)" >&2
  exit 1
fi

if [ -n "$tag" ]; then
  remote_tag_oid="$(git ls-remote --tags --refs origin "refs/tags/$tag" | awk -v want="refs/tags/$tag" '$2 == want { print $1 }')"
  if [ -z "$remote_tag_oid" ]; then
    echo "verify-commit-on-main: refs/tags/$tag does not exist on origin" >&2
    exit 1
  fi
  if [ "$(git rev-parse --is-shallow-repository)" = "true" ]; then
    git fetch --quiet --depth=1 --no-tags origin "refs/tags/$tag"
  else
    git fetch --quiet --no-tags origin "refs/tags/$tag"
  fi
  if [ "$(git rev-parse FETCH_HEAD)" != "$remote_tag_oid" ]; then
    echo "verify-commit-on-main: fetched object for refs/tags/$tag changed during verification" >&2
    exit 1
  fi
  tag_commit="$(git rev-parse --verify "FETCH_HEAD^{commit}" 2>/dev/null || true)"
  if [ "$tag_commit" != "$commit" ]; then
    echo "verify-commit-on-main: refs/tags/$tag on origin resolves to ${tag_commit:-<non-commit>}, want $commit" >&2
    exit 1
  fi
fi
