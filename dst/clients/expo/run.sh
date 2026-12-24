#!/bin/sh
# Starts the Expo client host on stdin/stdout (see ../PROTOCOL.md), building the bundle first if it is missing.
#   run.sh [--dist <dir>]     DST_REBUILD=1 forces a build; EVENER_SRC bundles another checkout's product code
set -e
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
dist=${DST_EXPO_DIST:-$here/dist}
if [ "$1" = "--dist" ]; then
	dist=$2
fi
if [ -n "$DST_REBUILD" ] || [ ! -f "$dist/app.json" ]; then
	node "$here/build.mjs" --out "$dist" 1>&2
fi
# The app reads the process's zone and locale, so both are fixed. A large new space and no helper threads suit many
# short launches on a machine that runs one host per core; the cap on old space keeps a host near 500 MB.
exec env TZ=UTC LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8 node \
	--max-old-space-size=300 --max-semi-space-size=64 --min-semi-space-size=64 --single-threaded-gc \
	--no-flush-bytecode --disable-warning=ExperimentalWarning \
	"$here/host.mjs" --dist "$dist"
