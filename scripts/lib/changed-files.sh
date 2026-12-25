#!/usr/bin/env bash
# Print every path that differs from the merge base with origin/main, one per
# line from the repository root: committed, uncommitted, untracked and deleted.
set -euo pipefail

base=$(git merge-base origin/main HEAD)
git -c core.quotePath=false diff --name-only --no-renames "$base"
git -c core.quotePath=false ls-files --others --exclude-standard
