#!/usr/bin/env bash
# Print the Go build cache directory for the Make-invoked Go-backed lint lanes.
# The cache sits beside the configured GOCACHE when that sibling is writable
# or creatable, so it stays on whatever volume setup-gocache.sh points Go at
# but outside the directory `go clean -cache` empties; a concurrent clean of
# the shared ambient cache must not delete entries a running lint loader is
# reading. Symlinks are resolved so a GOCACHE symlinked onto another volume
# keeps its sibling there. When the sibling is not writable or creatable (a
# sandbox overlay serves only the GOCACHE root, leaving its parent read-only),
# fall back to a writable lint cache under ${TMPDIR:-/tmp}, which is the
# session scratch in the sandbox and is reclaimed with the other session
# caches. The path is printed only; Go creates it on first use.
set -euo pipefail

cache="$(go env GOCACHE)"
case "$cache" in
"" | off)
	printf '%s\n' "$cache"
	exit 0
	;;
esac
if [ -d "$cache" ]; then
	cache="$(cd "$cache" && pwd -P)"
fi
sibling="${cache%/}-lint"
if [ -e "$sibling" ] || [ -L "$sibling" ]; then
	if [ -d "$sibling" ] && [ -w "$sibling" ] && [ -x "$sibling" ]; then
		printf '%s\n' "$sibling"
		exit 0
	fi
else
	parent="$(dirname "$sibling")"
	if [ -d "$parent" ] && [ -w "$parent" ] && [ -x "$parent" ]; then
		printf '%s\n' "$sibling"
		exit 0
	fi
fi
scratch="${TMPDIR:-/tmp}"
printf '%s/lint-gocache\n' "${scratch%/}"
