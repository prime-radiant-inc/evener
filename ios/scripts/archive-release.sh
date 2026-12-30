#!/usr/bin/env bash
# Archive the Release app and share extension unsigned, and check the bundles.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/archive-release.sh

Archives the generated project in Release for a generic iPhone, without
signing, and checks the archived app and its share extension. Prints how long
the build took. Run it from the repository root after generating the Swift
project. The full log is written to ios/build/logs/.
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

# A compile whose inputs and flags are all in the compile cache is taken from
# there (ios/scripts/saved-build.sh).
xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Release \
  -destination generic/platform=iOS -onlyUsePackageVersionsFromResolvedFile \
  -derivedDataPath ios/build/DerivedData \
  COMPILATION_CACHE_ENABLE_CACHING=YES COMPILATION_CACHE_CAS_PATH="$PWD/ios/build/CompilationCache" \
  CODE_SIGNING_ALLOWED=NO archive -archivePath "$archive" >"$log" 2>&1 || {
  grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$log" | sort -u | head -40 || true
  echo "ARCHIVE FAILED. Full log: $log"
  exit 1
}
echo "Building the archive took $SECONDS s"
ios/scripts/check-distribution-bundles.sh "$archive/Products/Applications/Evener.app"
