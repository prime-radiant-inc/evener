#!/usr/bin/env bash
#
# gitleaks-scan.sh — repo-wide, unpushed or corpus-scoped secret scan with gitleaks.
#
# Usage:
#   scripts/gitleaks-scan.sh repo      # whole working tree (make secret-scan)
#   scripts/gitleaks-scan.sh changed   # only what a push could publish (make lint-changed)
#   scripts/gitleaks-scan.sh corpus    # only the fuzz seed corpora (make fuzz-corpus-scan)
#
# All use the committed .gitleaks.toml ruleset — the same engine the harvester's
# write-time barrier shells out to, so the writer and the repo gate cannot drift.
#
# If gitleaks is not installed the scan is SKIPPED with a warning and a zero exit
# for local runs. Set EVENER_GITLEAKS_REQUIRED=1 for gates that require the tool.
# Install:
#   https://github.com/gitleaks/gitleaks#installing
set -euo pipefail

mode="${1:-repo}"
root="$(git rev-parse --show-toplevel)"
cfg="${root}/.gitleaks.toml"

if ! command -v gitleaks >/dev/null 2>&1; then
  if [ "${EVENER_GITLEAKS_REQUIRED:-}" = 1 ]; then
    echo "error: gitleaks is required but not installed; cannot run ${mode} secret scan (install: https://github.com/gitleaks/gitleaks)" >&2
    exit 1
  fi
  echo "warning: gitleaks not installed; skipping ${mode} secret scan (install: https://github.com/gitleaks/gitleaks)" >&2
  exit 0
fi

# Every scan runs FROM the repo root over a path RELATIVE to it, because the
# ruleset's path allowlist is matched against the path gitleaks builds from
# --source. An absolute source makes every path start with the checkout's own
# location, and one of those allowlist entries excludes `.claude/worktrees/`
# (the linked worktrees a main checkout would otherwise walk into). Scanning a
# worktree by its absolute path therefore matched that entry for every file in
# it and scanned ~0 bytes — the gate passed by looking at nothing (#1513).
# Relative paths carry no checkout location, so a worktree scans itself and a
# main checkout still skips the worktrees underneath it.
scan_dir() {
  # gitleaks exits non-zero on a finding; --redact keeps any match out of the log.
  (cd "${root}" && gitleaks detect --no-git --redact --config "${cfg}" --source "$1")
}

# scan_changed scans every line added since the merge base with origin/main: by
# each commit, so a secret that a later commit removes is still found, and by
# the working tree, untracked files included. The working tree is given to
# gitleaks as a commit on the merge base that no ref names, built in a copy of
# the index, so the branch and the real index stay as they are. Diff paths are
# relative to the repo root, as scan_dir's are. Only the repository's own git
# configuration applies, because a user's can change the log gitleaks parses.
# --verbose names the commit and file of a finding; --redact still hides it.
scan_changed() {
  local base index tree snapshot
  cd "${root}"
  base="$(git merge-base origin/main HEAD)"
  index="$(mktemp "${TMPDIR:-/tmp}/evener-gitleaks-index.XXXXXX")"
  # shellcheck disable=SC2064 # expand now: index is local
  trap "rm -f '${index}'" EXIT
  cp "$(git rev-parse --git-path index)" "${index}"
  GIT_INDEX_FILE="${index}" git add -A
  tree="$(GIT_INDEX_FILE="${index}" git write-tree)"
  snapshot="$(git -c user.name=evener -c user.email=evener@localhost \
    commit-tree -p "${base}" -m "working tree" "${tree}")"
  GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
    gitleaks git --redact --verbose --config "${cfg}" --log-opts="HEAD ${snapshot} ^${base}" .
}

case "${mode}" in
  repo)
    scan_dir "."
    ;;
  changed)
    scan_changed
    ;;
  corpus)
    status=0
    while IFS= read -r dir; do
      scan_dir "${dir}" || status=1
    done < <(cd "${root}" && find . -type d \
      \( -path '*/testdata/fuzz' -o -path '*/fuzz/corpus' \) )
    exit "${status}"
    ;;
  *)
    echo "usage: $0 {repo|changed|corpus}" >&2
    exit 2
    ;;
esac
