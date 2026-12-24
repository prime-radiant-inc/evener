#!/bin/sh
# Runs the iPhone client host. It speaks dst/clients/PROTOCOL.md on stdin and
# stdout until stdin closes.
set -eu

here="$(cd "$(dirname "$0")" && pwd)"
build="${EVENER_IOS_HOST_BUILD:-$here/build}"
export LD_LIBRARY_PATH="${SWIFT_ROOT:-/opt/swift-root}/usr/lib/swift/linux"
export SWIFT_DETERMINISTIC_HASHING=1 TZ=UTC LANG=C LC_ALL=C
exec "$build/package/.build/${CONFIGURATION:-release}/EvenerIOSHost"
