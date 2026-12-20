#!/usr/bin/env bash
# Run the EvenerKit unit tests on macOS.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/test-kit.sh [--filter PATTERN] [--build-only]

Runs `swift test` for ios/Packages/EvenerKit on this Mac, one test at a
time. Prints compiler errors, failing tests, each test target's run summary,
and a one-line verdict. The full log is written to ios/build/logs/.

Options:
  --filter PATTERN  Run only tests whose identifier matches, for example
                    AppWireTests or HubPairingTests/invitation.
  --build-only      Compile the package and its tests without running them.
  -h, --help        Show this help.

Live tests that need a hub are skipped unless EVENER_LIVE_TESTS=1 is set.

Exit status: 0 when everything passed, 1 on a build or test failure, 2 on
bad usage.
EOF
}

ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
filter=()
build_only=false

while [ $# -gt 0 ]; do
  case "$1" in
    --filter) filter=(--filter "${2:?--filter needs a pattern}"); shift 2 ;;
    --build-only) build_only=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "test-kit.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

cd "$ios_dir"
mkdir -p build/logs
log="build/logs/test-kit-$(date +%Y%m%d-%H%M%S).log"

status=0
if $build_only; then
  swift build --package-path Packages/EvenerKit --build-tests >"$log" 2>&1 || status=$?
else
  # One test at a time: a suite's time limit then covers the test it guards,
  # and not that test's wait behind the rest of the run.
  swift test --package-path Packages/EvenerKit --no-parallel ${filter[@]+"${filter[@]}"} >"$log" 2>&1 || status=$?
fi

grep -E '(error:|✘|failed|recorded an issue)' "$log" | sed -E -e $'s/\x1b\\[[0-9;]*m//g' -e "s#$ios_dir/##" | sort -u | head -60 || true
grep -E '(Test run with|Executed [1-9][0-9]* tests)' "$log" || true

if [ "$status" -ne 0 ]; then
  echo "TESTS FAILED. Full log: $ios_dir/$log"
  exit 1
fi
echo "OK. Log: $ios_dir/$log"
