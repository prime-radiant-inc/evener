#!/usr/bin/env bash
# Run the Evener iOS app's UI tests in a simulator.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/ui-test.sh [options]

Generates ios/Evener.xcodeproj from project.yml, builds the app and the UI
tests in ios/UITests, and runs them in a simulator. Prints one line per
failure and a final verdict. The full xcodebuild log is written to
ios/build/logs/.

The tests drive the app by accessibility identifier and launch it with its
debug arguments (see ios/README.md), always on in-memory stores, so they
never touch the Keychain or a hub.

Options:
  --simulator NAME|UDID  Run in this simulator (default: "Evener Native Pro").
                         NAME must match a simulator's whole name. If several
                         share it, the booted one is used; if that is not
                         exactly one, the script lists them and stops.
  --only CLASS[/METHOD]  Run one test class or one test, for example
                         ShellTests or ShellTests/testEverySheetOpensAndCloses.
                         May be given more than once.
  --shots DIR            Save the screenshots the tests take with shot(_:) as
                         DIR/<name>.png. DIR is created; a relative path is
                         taken from where the script is run.
  -h, --help             Show this help.

Exit status: 0 when every test passed, 1 on a build or test failure, 2 on
bad usage.
EOF
}

ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/simulator-udid.sh
source "$ios_dir/scripts/lib/simulator-udid.sh"
simulator="Evener Native Pro"
only=()
shots=""

while [ $# -gt 0 ]; do
  case "$1" in
    --simulator) simulator="${2:?--simulator needs a name or UDID}"; shift 2 ;;
    --only) only+=("-only-testing:EvenerUITests/${2:?--only needs CLASS or CLASS/METHOD}"); shift 2 ;;
    --shots) shots="${2:?--shots needs a directory}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ui-test.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

command -v xcodegen >/dev/null || {
  echo "ui-test.sh: xcodegen is not installed. Install it with: brew install xcodegen" >&2
  exit 1
}

if [ -n "$shots" ]; then
  mkdir -p "$shots"
  shots="$(cd "$shots" && pwd)"
fi

cd "$ios_dir"
mkdir -p build/logs
log="build/logs/ui-test-$(date +%Y%m%d-%H%M%S).log"

xcodegen generate --quiet --spec project.yml >"$log" 2>&1 || {
  echo "ui-test.sh: xcodegen failed. Log: $ios_dir/$log" >&2
  tail -20 "$log" >&2
  exit 1
}

# Seed the generated project with the committed pins, as Swift CI does. A
# project without them resolves on its own and writes the result into
# Packages/EvenerKit/Package.resolved, a tracked file.
mkdir -p Evener.xcodeproj/project.xcworkspace/xcshareddata/swiftpm
cp Package.resolved Evener.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved

udid="$(resolve_simulator_udid ui-test.sh "$simulator")" || exit 1

# Each run gets its own result bundle; xcodebuild refuses to overwrite one.
results="build/ui-test-results/$(date +%Y%m%d-%H%M%S).xcresult"
mkdir -p build/ui-test-results

# xcodebuild passes a TEST_RUNNER_-prefixed variable to the test runner
# without the prefix, which is how the tests learn where screenshots go.
status=0
TEST_RUNNER_EVENER_SHOTS_DIR="$shots" xcodebuild \
  -project Evener.xcodeproj \
  -scheme Evener \
  -configuration Debug \
  -destination "platform=iOS Simulator,id=$udid" \
  -derivedDataPath build/DerivedData \
  -onlyUsePackageVersionsFromResolvedFile \
  -resultBundlePath "$results" \
  -skipPackagePluginValidation \
  -parallel-testing-enabled NO \
  ${only[@]+"${only[@]}"} \
  test >>"$log" 2>&1 || status=$?

# Compiler errors, then each failed assertion and failed test, once.
grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$log" \
  | sed -E -e $'s/\x1b\\[[0-9;]*m//g' -e "s#$ios_dir/##" | sort -u | head -40 || true
grep -E "^Test Case .* (passed|failed) " "$log" | sed -E "s/^Test Case '-\[EvenerUITests\.([A-Za-z0-9_]+) ([A-Za-z0-9_]+)\]' (passed|failed) \(([0-9.]+) seconds\)\.$/\3  \1\/\2  (\4 s)/" || true

passed="$(grep -cE "^Test Case .* passed " "$log" || true)"
failed="$(grep -cE "^Test Case .* failed " "$log" || true)"

if [ -n "$shots" ]; then
  echo "Screenshots: $shots"
fi
if [ "$status" -ne 0 ]; then
  echo "UI TESTS FAILED ($passed passed, $failed failed). Full log: $ios_dir/$log"
  echo "Result bundle: $ios_dir/$results"
  exit 1
fi
if [ "$passed" -eq 0 ]; then
  echo "UI TESTS RAN NOTHING: no test matched. Full log: $ios_dir/$log"
  exit 1
fi
echo "UI TESTS PASSED ($passed passed). Log: $ios_dir/$log"
