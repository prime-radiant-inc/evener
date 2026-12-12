#!/usr/bin/env bash
# Copy mermaid's browser build into the app's resources.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/vendor-mermaid.sh [--frontend DIR]

Copies mermaid.min.js and LICENSE from the web client's installed mermaid
package into ios/Packages/EvenerUI/Sources/EvenerDesign/Mermaid/, and records
the version in VERSION beside them. The app loads that file and nothing
else when it draws a diagram, so the version is the one the web client pins
in cmd/evener-hub/frontend/package.json. The script refuses to copy any
other version.

It never installs anything. If the package is missing, install the web
client's dependencies first (from cmd/evener-hub/frontend, and not through a
symlinked node_modules), or point --frontend at a checkout that has them.

Options:
  --frontend DIR  The web client's directory (default:
                  cmd/evener-hub/frontend in this repository).
  -h, --help      Show this help.

Exit status: 0 on success, 1 when the package is missing or its version
differs from the pin, 2 on bad usage.
EOF
}

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
frontend="$repo/cmd/evener-hub/frontend"

while [ $# -gt 0 ]; do
  case "$1" in
    --frontend) frontend="${2:?--frontend needs a directory}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "vendor-mermaid.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

package="$frontend/node_modules/mermaid"
out="$repo/ios/Packages/EvenerUI/Sources/EvenerDesign/Mermaid"

for file in "$package/package.json" "$package/dist/mermaid.min.js" "$package/LICENSE" "$repo/cmd/evener-hub/frontend/package.json"; do
  [ -f "$file" ] || {
    echo "vendor-mermaid.sh: $file does not exist. Install the web client's dependencies, or pass --frontend." >&2
    exit 1
  }
done

pinned="$(sed -n 's/.*"mermaid": *"\([^"]*\)".*/\1/p' "$repo/cmd/evener-hub/frontend/package.json")"
installed="$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' "$package/package.json" | head -1)"
if [ -z "$pinned" ] || [ "$pinned" != "$installed" ]; then
  echo "vendor-mermaid.sh: this checkout's web client pins mermaid '$pinned' but '$installed' is installed in $frontend. Reinstall the web client's dependencies." >&2
  exit 1
fi

mkdir -p "$out"
cp "$package/dist/mermaid.min.js" "$out/mermaid.min.js"
cp "$package/LICENSE" "$out/LICENSE"
echo "$installed" > "$out/VERSION"
echo "Vendored mermaid $installed ($(wc -c < "$out/mermaid.min.js" | tr -d ' ') bytes) into ${out#"$repo"/}"
