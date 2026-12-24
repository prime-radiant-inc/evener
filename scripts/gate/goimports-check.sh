#!/usr/bin/env bash
# Name the Go files whose imports goimports would change, and fail if any.
#
# Usage, from the repository root:
#   goimports-check.sh all       every tracked Go file
#   goimports-check.sh changed   Go files that differ from the merge base with
#                                origin/main, uncommitted and untracked included
#
# golangci-lint can run goimports too, but it starts a `go env` process for
# each file. On macOS every start forks golangci-lint's multi-gigabyte process,
# and the page faults that follow took most of the lint's CPU. The goimports
# command asks once however many files it is given.
set -euo pipefail

case "${1:-}" in
all) files=$(git -c core.quotePath=false ls-files) ;;
changed) files=$(scripts/lib/changed-files.sh) ;;
*)
	sed -n '2,/^set /{/^#/s/^# \{0,1\}//p;}' "$0" >&2
	exit 2
	;;
esac

# Git lists files that are deleted in the working tree.
go_files=()
while IFS= read -r file; do
	if [[ $file == *.go && -f $file ]]; then go_files+=("$file"); fi
done <<<"$files"
[ "${#go_files[@]}" -gt 0 ] || exit 0

# goimports exits 0 when it lists a file. `go run` takes the version in go.mod.
listed=$(printf '%s\0' "${go_files[@]}" | xargs -0 go run golang.org/x/tools/cmd/goimports -l)
if [ -n "$listed" ]; then
	printf '%s\n' "$listed"
	exit 1
fi
