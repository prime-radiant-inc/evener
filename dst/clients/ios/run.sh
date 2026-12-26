#!/bin/sh
# Runs the iPhone client host. It speaks dst/clients/PROTOCOL.md on stdin and
# stdout until stdin closes.
set -eu

here="$(cd "$(dirname "$0")" && pwd)"
build="${EVENER_IOS_HOST_BUILD:-$here/build}"
# A host of other sources would quietly test another app. EVENER_SRC names
# sources that were changed on purpose, so for those there is no exception.
now="$(python3 "$here/kit/assemble.py" --digest "$here/kit" "${EVENER_SRC:-$here/../../..}/ios/Packages")"
if [ "$(cat "$build/built" 2>/dev/null)" != "$now" ] && { [ -z "${EVENER_IOS_HOST_ANY:-}" ] || [ -n "${EVENER_SRC:-}" ]; }; then
  echo "ios host: $build was not built from these sources; run dst/clients/ios/build.sh, or set EVENER_IOS_HOST_ANY=1 to use it all the same" >&2
  exit 1
fi
export LD_LIBRARY_PATH="${SWIFT_ROOT:-/opt/swift-root}/usr/lib/swift/linux"
# What the host says about itself: the sources that this build was made of.
DST_CLIENT_CODE="$(cat "$build/built" 2>/dev/null || true)"
export DST_CLIENT_CODE
export SWIFT_DETERMINISTIC_HASHING=1 TZ=UTC LANG=C LC_ALL=C
exec "$build/package/.build/${CONFIGURATION:-release}/EvenerIOSHost"
