#!/usr/bin/env bash
# Builds the iPhone client host.
#
#   build.sh [--source <repository root>] [--out <build directory>]
#
# --source names the tree whose ios/Packages are built, so the
# simulator can build a changed copy of the app; it defaults to this one.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source_root="$(cd "$here/../../.." && pwd)"
out="$here/build"
while [ $# -gt 0 ]; do
  case "$1" in
    --source) source_root="$(cd "$2" && pwd)"; shift 2 ;;
    --out) mkdir -p "$2"; out="$(cd "$2" && pwd)"; shift 2 ;;
    *) echo "usage: build.sh [--source <repository root>] [--out <build directory>]" >&2; exit 2 ;;
  esac
done

export SWIFT_ROOT="${SWIFT_ROOT:-/opt/swift-root}"
"$here/toolchain.sh" >/dev/null
rm -f "$out/built" # what the host there was built from; run.sh compares it
digest="$(python3 "$here/kit/assemble.py" --digest "$here/kit" "$source_root/ios/Packages")"
python3 "$here/kit/assemble.py" "$here/kit" "$source_root/ios/Packages" "$out/package"
nice -n 10 "$SWIFT_ROOT/usr/bin/swift" build --package-path "$out/package" -c "${CONFIGURATION:-release}" \
  -j "${JOBS:-2}" --disable-sandbox "$@"
echo "$digest" > "$out/built"
