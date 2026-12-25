#!/bin/sh
# Starts the Expo client host on stdin/stdout (see ../PROTOCOL.md), which builds the
# bundle first when its sources have changed.
#   run.sh [--dist <dir>]     DST_REBUILD=1 forces a build; EVENER_SRC bundles another checkout's product code
set -e
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
dist=${DST_EXPO_DIST:-$here/dist}
if [ "$1" = "--dist" ]; then
	dist=$2
fi
# The app reads the process's zone and locale, so both are fixed. A large new space and no helper threads suit many
# short launches on a machine that runs one host per core; most hosts stay near 500 MB, and the cap on old space leaves room for the few runs that need more.
exec env TZ=UTC LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8 node \
	--max-old-space-size=700 --max-semi-space-size=64 --min-semi-space-size=64 --single-threaded-gc \
	--no-flush-bytecode --disable-warning=ExperimentalWarning \
	"$here/host.mjs" --dist "$dist"
