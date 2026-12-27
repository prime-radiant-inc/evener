#!/usr/bin/env bash
# Compares the answers of kit/overlay/EvenerCore/FoundationFastPaths.swift with
# Foundation's own on generated text. Prints the number of checks.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source_root="${SOURCE_ROOT:-$(cd "$here/../../../.." && pwd)}"
swift="${SWIFT_ROOT:-/opt/swift-root}/usr"
export LD_LIBRARY_PATH="$swift/lib/swift/linux"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cd "$work"

library() {
  "$swift/bin/swiftc" -O -parse-as-library -emit-library -static -emit-module -I. -module-name "$1" -o "lib$1.a" "${@:2}"
}
library AppWireTypes "$source_root/ios/Packages/EvenerKit/Sources/AppWireTypes/JSONValue.swift"
library Fast "$here/../kit/overlay/EvenerCore/FoundationFastPaths.swift" "$here/Fast.swift"
"$swift/bin/swiftc" -O -I. -L. -lFast -lAppWireTypes -o check "$here/main.swift"
exec ./check
