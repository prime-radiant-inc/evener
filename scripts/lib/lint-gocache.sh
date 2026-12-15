#!/usr/bin/env bash
# Print the Go build cache directory for the Make-invoked Go-backed lint lanes.
# The cache sits beside the configured GOCACHE so it stays on whatever volume
# setup-gocache.sh points Go at, but outside the directory `go clean -cache`
# empties; a concurrent clean of the shared ambient cache must not delete
# entries a running lint loader is reading. Symlinks are resolved so a GOCACHE
# symlinked onto another volume keeps its sibling there. The path is printed
# only; Go creates it on first use.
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
printf '%s-lint\n' "${cache%/}"
