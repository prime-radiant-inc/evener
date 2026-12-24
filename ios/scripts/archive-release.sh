#!/usr/bin/env bash
# Archive the Release app and share extension unsigned, and check the bundles.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/archive-release.sh

Archives the generated project in Release for a generic iPhone, without
signing, and checks the archived app and its share extension. Run it from the
repository root after generating the Swift project. The build tree is
ios/build/DerivedData and the full log is written to ios/build/logs/.
EOF
}

case "${1:-}" in
  "") ;;
  -h|--help) usage; exit 0 ;;
  *) usage >&2; exit 2 ;;
esac

mkdir -p ios/build/logs
log=ios/build/logs/archive-release.log
archive=ios/build/Evener.xcarchive

xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Release \
  -destination generic/platform=iOS -onlyUsePackageVersionsFromResolvedFile \
  -derivedDataPath ios/build/DerivedData -showBuildTimingSummary \
  CODE_SIGNING_ALLOWED=NO archive -archivePath "$archive" >"$log" 2>&1 || {
  grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$log" | sort -u | head -40 || true
  echo "ARCHIVE FAILED. Full log: $log"
  exit 1
}
sed -n '/^Build Timing Summary/,$p' "$log"
ios/scripts/check-distribution-bundles.sh "$archive/Products/Applications/Evener.app"
