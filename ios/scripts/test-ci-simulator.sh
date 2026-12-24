#!/usr/bin/env bash
# Run a CI selection against the generated project on a fresh Duo.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/test-ci-simulator.sh --boot
       ios/scripts/test-ci-simulator.sh RESULT_NAME -only-testing:TARGET[/CLASS[/TEST]] ...

The second form builds the scheme's test targets and runs the selection on a
new iPhone Duo. The first makes that Duo ahead of time and starts it booting,
so a build that has little to compile overlaps the boot. Leave it out for a
build from scratch: a booting simulator takes the cores the compiler needs.

Run from the repository root after generating the Swift project. The build
tree is ios/build/DerivedData; results and full logs go to ios/build/logs/.
Made for hosted runners: the simulator is left to be thrown away with them.
EOF
}

mkdir -p ios/build/logs
device_file=ios/build/ci-simulator
derived=ios/build/DerivedData

create_device() {
  xcrun simctl create "Evener CI $GITHUB_RUN_ID" \
    com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1 >"$device_file"
}

step() { echo "$(date -u +%H:%M:%S) $*"; }

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
  --boot)
    create_device
    xcrun simctl boot "$(cat "$device_file")"
    exit 0
    ;;
esac
if [[ $# -lt 2 || "$2" != -only-testing:* ]]; then
  usage >&2
  exit 2
fi
result="$1"
shift
build_log="ios/build/logs/$result-build.log"
test_log="ios/build/logs/$result-test.log"

[[ -f "$device_file" ]] || create_device
device="$(cat "$device_file")"

step "building the test targets"
# A restored tree brings the run file of the build that made it.
rm -f "$derived"/Build/Products/*.xctestrun
# Without an index or debug information, which nobody opens on a CI runner.
xcodebuild -project ios/Evener.xcodeproj -scheme Evener -configuration Debug \
  -destination "platform=iOS Simulator,id=$device" -onlyUsePackageVersionsFromResolvedFile \
  -derivedDataPath "$derived" -showBuildTimingSummary \
  COMPILER_INDEX_STORE_ENABLE=NO GCC_GENERATE_DEBUGGING_SYMBOLS=NO build-for-testing >"$build_log" 2>&1 || {
  grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$build_log" | sort -u | head -40 || true
  echo "BUILD FAILED. Full log: $build_log"
  exit 1
}
sed -n '/^Build Timing Summary/,$p' "$build_log"

step "waiting for the simulator"
xcrun simctl bootstatus "$device" -b >"ios/build/logs/$result-boot.log"

step "testing"
status=0
xcodebuild -xctestrun "$(ls "$derived"/Build/Products/*.xctestrun)" \
  -destination "platform=iOS Simulator,id=$device" \
  -resultBundlePath "ios/build/logs/$result.xcresult" \
  -parallel-testing-enabled NO "$@" test-without-building >"$test_log" 2>&1 || status=$?
step "done"

results="$(grep -E "^Test Case .* (passed|failed) |(✔|✘) Test .* (passed|failed) after |✘ Test .* recorded an issue |error:" "$test_log" || true)"
echo "$results"
if [[ "$status" -ne 0 ]]; then
  echo "TESTS FAILED. Full log: $test_log"
  exit 1
fi
if [[ -z "$results" ]]; then
  echo "NO TEST RAN. Full log: $test_log"
  exit 1
fi
