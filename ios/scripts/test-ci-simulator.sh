#!/usr/bin/env bash
# Run a CI selection against the generated project on a fresh Duo.
set -euo pipefail

usage() {
  echo 'Usage: ios/scripts/test-ci-simulator.sh RESULT_NAME -only-testing:TARGET[/CLASS[/TEST]] ...'
  echo 'Run from the repository root after generating the Swift project. Results go to ios/build/logs/.'
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
esac
if [[ $# -lt 2 || "$2" != -only-testing:* ]]; then
  usage >&2
  exit 2
fi
result="$1"
shift

mkdir -p ios/build/logs
device="$(xcrun simctl create "Evener $result $GITHUB_RUN_ID" com.apple.CoreSimulator.SimDeviceType.iPhone-Duo com.apple.CoreSimulator.SimRuntime.iOS-27-1)"
trap 'xcrun simctl delete "$device"' EXIT
xcrun simctl bootstatus "$device" -b
xcodebuild -quiet -project ios/Evener.xcodeproj -scheme Evener -configuration Debug \
  -destination "platform=iOS Simulator,id=$device" -onlyUsePackageVersionsFromResolvedFile \
  -resultBundlePath "ios/build/logs/$result.xcresult" \
  -parallel-testing-enabled NO "$@" test
