#!/usr/bin/env bash
# verify-commit-on-main.sh — exit 0 when COMMIT is reachable from origin's main
# (and, with --tag TAG, when origin's refs/tags/TAG resolves to COMMIT). With
# --resolve-tag TAG, resolve origin's refs/tags/TAG to its commit, verify that
# commit is reachable from origin's main, and print the commit SHA.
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
#   scripts/ops/verify-commit-on-main.sh --resolve-tag TAG
#   scripts/ops/verify-commit-on-main.sh --help
set -euo pipefail

usage() {
  sed -n '2,/^set -euo pipefail$/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//'
}

tag=""
resolve_only=false
while [ $# -gt 0 ]; do
  case "$1" in
    -h | --help)
      usage
      exit 0
      ;;
    --tag)
      if [ "$resolve_only" = "true" ] || [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "verify-commit-on-main: --tag requires a TAG argument and cannot be combined with --resolve-tag" >&2
        usage >&2
        exit 2
      fi
      tag="$2"
      shift 2
      ;;
    --resolve-tag)
      if [ -n "$tag" ] || [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "verify-commit-on-main: --resolve-tag requires a TAG argument and cannot be combined with --tag" >&2
        usage >&2
        exit 2
      fi
      tag="$2"
      resolve_only=true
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

validate_tag_name() {
  if [[ ! "$1" =~ ^v[A-Za-z0-9._+-]+$ ]] || ! git check-ref-format "refs/tags/$1" >/dev/null 2>&1; then
    echo "verify-commit-on-main: invalid release tag name: $1" >&2
    exit 1
  fi
}

fetch_and_peel_tag() {
  local tag_name="$1" remote_oid fetched_oid peeled
  remote_oid="$(git ls-remote --tags --refs origin "refs/tags/$tag_name" | awk -v want="refs/tags/$tag_name" '$2 == want { print $1 }')"
  if [ -z "$remote_oid" ]; then
    echo "verify-commit-on-main: refs/tags/$tag_name does not exist on origin" >&2
    exit 1
  fi
  if [ "$(git rev-parse --is-shallow-repository)" = "true" ]; then
    git fetch --quiet --depth=1 --no-tags origin "refs/tags/$tag_name"
  else
    git fetch --quiet --no-tags origin "refs/tags/$tag_name"
  fi
  fetched_oid="$(git rev-parse FETCH_HEAD)"
  if [ "$fetched_oid" != "$remote_oid" ]; then
    echo "verify-commit-on-main: fetched object for refs/tags/$tag_name changed during verification" >&2
    exit 1
  fi
  peeled="$(git rev-parse --verify "FETCH_HEAD^{commit}" 2>/dev/null || true)"
  if [[ ! "$peeled" =~ ^[0-9a-f]{40}$ ]]; then
    echo "verify-commit-on-main: refs/tags/$tag_name does not resolve to a commit" >&2
    exit 1
  fi
  printf '%s\n' "$peeled"
}

verify_on_main() {
  local target="$1" remote_main_oid main_head
  remote_main_oid="$(git ls-remote --heads --refs origin "refs/heads/main" | awk '$2 == "refs/heads/main" { print $1 }')"
  if [ -z "$remote_main_oid" ]; then
    echo "verify-commit-on-main: refs/heads/main does not exist on origin" >&2
    exit 1
  fi
  git fetch --quiet --no-tags origin "refs/heads/main"
  main_head="$(git rev-parse FETCH_HEAD)"
  if ! git merge-base --is-ancestor "$target" "$main_head" 2>/dev/null && [ "$(git rev-parse --is-shallow-repository)" = "true" ]; then
    git fetch --quiet --no-tags --unshallow origin "refs/heads/main"
    main_head="$(git rev-parse FETCH_HEAD)"
  fi
  if ! git merge-base --is-ancestor "$target" "$main_head" 2>/dev/null; then
    echo "verify-commit-on-main: $target is not on origin/main (checked $main_head)" >&2
    exit 1
  fi
}

if [ "$resolve_only" = "true" ]; then
  if [ $# -ne 0 ]; then
    echo "verify-commit-on-main: --resolve-tag takes no COMMIT argument" >&2
    usage >&2
    exit 2
  fi
  validate_tag_name "$tag"
  commit="$(fetch_and_peel_tag "$tag")"
  verify_on_main "$commit"
  rechecked="$(fetch_and_peel_tag "$tag")"
  if [ "$rechecked" != "$commit" ]; then
    echo "verify-commit-on-main: refs/tags/$tag moved during verification" >&2
    exit 1
  fi
  printf '%s\n' "$commit"
  exit 0
fi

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
  validate_tag_name "$tag"
fi

verify_on_main "$commit"

if [ -n "$tag" ]; then
  tag_commit="$(fetch_and_peel_tag "$tag")"
  if [ "$tag_commit" != "$commit" ]; then
    echo "verify-commit-on-main: refs/tags/$tag on origin resolves to $tag_commit, want $commit" >&2
    exit 1
  fi
fi
