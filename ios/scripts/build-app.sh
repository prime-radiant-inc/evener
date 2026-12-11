#!/usr/bin/env bash
# Generate the Xcode project and build the Evener iOS app.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/build-app.sh [options]

Generates ios/Evener.xcodeproj from project.yml, then builds the app.
Prints one line per compiler error and a final verdict. The full xcodebuild
log is written to ios/build/logs/.

Options:
  --simulator NAME|UDID  Build for this simulator (default: "Evener Native Pro").
                         NAME must match a simulator's whole name. If several
                         share it, the booted one is used; if that is not
                         exactly one, the script lists them and stops.
  --device UDID          Build for a physical device instead (signed; needs
                         DEVELOPMENT_TEAM in ios/Config/Local.xcconfig).
  --install              Install the built app on the destination.
  --launch               Install, then launch the app.
  --configuration NAME   Debug (default) or Release.
  -h, --help             Show this help.

Extra arguments after "--" are passed to the app when launching in a
simulator, for example: build-app.sh --launch -- -screen gallery

Exit status: 0 on success, 1 on a build, install, or launch failure, 2 on
bad usage.
EOF
}

ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/simulator-udid.sh
source "$ios_dir/scripts/lib/simulator-udid.sh"
simulator="Evener Native Pro"
device=""
install=false
launch=false
configuration="Debug"
app_args=()

while [ $# -gt 0 ]; do
  case "$1" in
    --simulator) simulator="${2:?--simulator needs a name or UDID}"; shift 2 ;;
    --device) device="${2:?--device needs a UDID}"; shift 2 ;;
    --install) install=true; shift ;;
    --launch) install=true; launch=true; shift ;;
    --configuration) configuration="${2:?--configuration needs a name}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    --) shift; app_args=("$@"); break ;;
    *) echo "build-app.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

command -v xcodegen >/dev/null || {
  echo "build-app.sh: xcodegen is not installed. Install it with: brew install xcodegen" >&2
  exit 1
}

cd "$ios_dir"
mkdir -p build/logs
log="build/logs/build-$(date +%Y%m%d-%H%M%S).log"

xcodegen generate --quiet --spec project.yml >"$log" 2>&1 || {
  echo "build-app.sh: xcodegen failed. Log: $ios_dir/$log" >&2
  tail -20 "$log" >&2
  exit 1
}

if [ -n "$device" ]; then
  destination="platform=iOS,id=$device"
  products="build/DerivedData/Build/Products/$configuration-iphoneos"
  extra=(-allowProvisioningUpdates -allowProvisioningDeviceRegistration)
else
  udid="$(resolve_simulator_udid build-app.sh "$simulator")" || exit 1
  destination="platform=iOS Simulator,id=$udid"
  products="build/DerivedData/Build/Products/$configuration-iphonesimulator"
  extra=()
fi

status=0
xcodebuild \
  -project Evener.xcodeproj \
  -scheme Evener \
  -configuration "$configuration" \
  -destination "$destination" \
  -derivedDataPath build/DerivedData \
  -skipPackagePluginValidation \
  ${extra[@]+"${extra[@]}"} \
  build >>"$log" 2>&1 || status=$?

# One line per distinct compiler or linker error, then the verdict.
grep -E '(error:|: fatal error|ld: |Undefined symbol)' "$log" | sed -E -e $'s/\x1b\\[[0-9;]*m//g' -e "s#$ios_dir/##" | sort -u | head -40 || true

if [ "$status" -ne 0 ]; then
  echo "BUILD FAILED. Full log: $ios_dir/$log"
  exit 1
fi
warnings="$(grep -cE 'warning:' "$log" || true)"
echo "BUILD SUCCEEDED ($warnings warning lines). Log: $ios_dir/$log"

app="$products/Evener.app"
if $install; then
  if [ -n "$device" ]; then
    xcrun devicectl device install app --device "$device" "$app" >>"$log" 2>&1 || {
      echo "INSTALL FAILED on device $device. Log: $ios_dir/$log"
      tail -15 "$log"
      exit 1
    }
  else
    xcrun simctl bootstatus "$udid" -b >>"$log" 2>&1
    xcrun simctl install "$udid" "$app"
  fi
  echo "INSTALLED $app"
fi

if $launch; then
  bundle_id="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$app/Info.plist")"
  if [ -n "$device" ]; then
    xcrun devicectl device process launch --device "$device" --terminate-existing "$bundle_id" >>"$log" 2>&1 || {
      echo "LAUNCH FAILED on device $device (is it unlocked?). Log: $ios_dir/$log"
      tail -15 "$log"
      exit 1
    }
  else
    xcrun simctl terminate "$udid" "$bundle_id" >/dev/null 2>&1 || true
    xcrun simctl launch "$udid" "$bundle_id" ${app_args[@]+"${app_args[@]}"} >/dev/null
  fi
  echo "LAUNCHED $bundle_id"
fi
