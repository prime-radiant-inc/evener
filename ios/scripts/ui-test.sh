#!/usr/bin/env bash
# Run the Evener iOS app's UI tests in a simulator.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/ui-test.sh [options]

Generates ios/Evener.xcodeproj from project.yml, builds the app and the UI
tests in ios/UITests, and runs them in a simulator. Prints build and
xcodebuild errors, each XCTest case's result, each failed Swift Testing test,
each failed assertion or recorded issue, and a final verdict. The full
xcodebuild log is written to ios/build/logs/.

The tests drive the app by accessibility identifier and launch it with its
debug arguments (see ios/README.md), always on in-memory stores, so they
never touch the Keychain or a hub. A run without --target or --only runs
every test target of the Evener scheme: the UI tests, the share extension's
tests and the views' unit tests.

Options:
  --simulator NAME|UDID  Run in this simulator (default: "Evener Native Pro").
                         NAME must match a simulator's whole name. If several
                         share it, the booted one is used; if that is not
                         exactly one, the script lists them and stops.
  --target NAME          Run this test target of the Evener scheme, for
                         example EvenerViewTests (default: EvenerUITests, the
                         target --only names belong to). Given without --only,
                         runs the whole target.
  --only CLASS[/METHOD]  Run one test class or one test of the target, for
                         example ShellTests or
                         ShellTests/testEverySheetOpensAndCloses.
                         May be given more than once.
  --shots DIR            Save the screenshots the tests take with shot(_:) as
                         DIR/<name>.png. DIR is created; a relative path is
                         taken from where the script is run.
  -h, --help             Show this help.

Exit status: 0 when every test passed, 1 on a build or test failure or when
no test ran, 2 on bad usage.
EOF
}

ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/simulator-udid.sh
source "$ios_dir/scripts/lib/simulator-udid.sh"
simulator="Evener Native Pro"
target=EvenerUITests
target_given=false
only_names=()
shots=""

# needs_value OPTION DESCRIPTION VALUE: exits 2 unless VALUE is non-empty.
needs_value() {
  if [ -z "$3" ]; then
    echo "ui-test.sh: $1 needs $2 (try --help)" >&2
    exit 2
  fi
}

while [ $# -gt 0 ]; do
  case "$1" in
    --simulator) needs_value "$1" "a name or UDID" "${2-}"; simulator="$2"; shift 2 ;;
    --target) needs_value "$1" "a test target of the Evener scheme" "${2-}"; target="$2"; target_given=true; shift 2 ;;
    --only) needs_value "$1" "CLASS or CLASS/METHOD" "${2-}"; only_names+=("$2"); shift 2 ;;
    --shots) needs_value "$1" "a directory" "${2-}"; shots="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ui-test.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

only=()
for name in ${only_names[@]+"${only_names[@]}"}; do
  only+=("-only-testing:$target/$name")
done
if $target_given && [ ${#only[@]} -eq 0 ]; then
  only=("-only-testing:$target")
fi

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

# Every error line once: compiler, linker, project and xcodebuild errors, app
# crashes and XCTest's failed assertions. Swift Testing's own lines, which
# begin (after spaces or zero-width spaces) with one of its markers, are left
# to the lists below, so an issue that quotes an error is not listed here;
# such a line is kept when another process's "error:" is glued onto it,
# which is how a crash of the test process interleaves with its output.
zwsp="$(printf '\342\200\213')"
grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$log" \
  | awk -v swift_testing="^([[:space:]]|$zwsp)*(◇|✔|✘|↳|⚠)" '$0 !~ swift_testing || /[[:alnum:]]error:/' \
  | sed -E -e $'s/\x1b\\[[0-9;]*m//g' -e "s#$ios_dir/##" | sort -u | head -40 || true
# xcodebuild indents the reason a package could not be resolved under its
# error line. With -onlyUsePackageVersionsFromResolvedFile the usual reason is
# that ios/Package.resolved no longer matches the packages' manifests.
if grep -q 'Could not resolve package dependencies' "$log"; then
  awk '/Could not resolve package dependencies/ { open = 1; next } open && /^[[:space:]]/ { print; next } { open = 0 }' "$log"
  echo "ios/Package.resolved may be out of step with the packages' dependencies; Swift CI resolves from the same file and fails the same way."
fi
# Each XCTest case's result.
grep -E "^Test Case .* (passed|failed) " "$log" | sed -E "s/^Test Case '-\[[A-Za-z0-9_]+\.([A-Za-z0-9_]+) ([A-Za-z0-9_]+)\]' (passed|failed) \(([0-9.]+) seconds\)\.$/\3  \1\/\2  (\4 s)/" || true
# Each Swift Testing test's result (one line per test, parameterized or not)
# and each issue a test recorded. Only the failures and issues are printed.
swift_results="$(grep -oE '(✔|✘) Test .* (passed|failed) after .*' "$log" | grep -vE '^(✔|✘) Test (run with|case passing) ' || true)"
printf '%s\n' "$swift_results" | grep '^✘' || true
grep -oE '✘ Test .* recorded an issue .*' "$log" | sort -u | head -40 || true

passed=$(( $(grep -cE "^Test Case .* passed " "$log" || true) + $(printf '%s\n' "$swift_results" | grep -c '^✔' || true) ))
failed=$(( $(grep -cE "^Test Case .* failed " "$log" || true) + $(printf '%s\n' "$swift_results" | grep -c '^✘' || true) ))

if ! $target_given && [ ${#only_names[@]} -eq 0 ]; then
  verdict="ALL TESTS"
  nothing="the Evener scheme ran no test; check its test targets in ios/project.yml."
elif [ "$target" = EvenerUITests ]; then
  verdict="UI TESTS"
else
  verdict="TESTS IN $target"
fi
if [ ${#only_names[@]} -gt 0 ]; then
  nothing="no test in $target matched the names given; check them against its test files."
elif $target_given; then
  nothing="$target ran no test; check that the Evener scheme in ios/project.yml carries it."
fi
if [ -n "$shots" ]; then
  echo "Screenshots: $shots"
fi
if [ "$status" -ne 0 ]; then
  echo "$verdict FAILED ($passed passed, $failed failed). Full log: $ios_dir/$log"
  echo "Result bundle: $ios_dir/$results"
  exit 1
fi
if [ $(( passed + failed )) -eq 0 ]; then
  echo "$verdict RAN NOTHING: $nothing Full log: $ios_dir/$log"
  exit 1
fi
echo "$verdict PASSED ($passed passed). Log: $ios_dir/$log"
