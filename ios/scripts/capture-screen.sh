#!/usr/bin/env bash
# Launch the built Evener iOS app in a simulator and save a screenshot.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/capture-screen.sh --out PATH [options] [-- APP_ARGS...]

Relaunches the app already installed by build-app.sh, sets the simulator's
appearance and text size, waits for the screen to settle, and writes a PNG.
It does not build: run ios/scripts/build-app.sh --install first.

Options:
  --out PATH             Where to write the PNG (required). Parent
                         directories are created.
  --simulator NAME|UDID  Simulator to use (default: "Evener Native Pro").
                         NAME must match a simulator's whole name. If several
                         share it, the booted one is used; if that is not
                         exactly one, the script lists them and stops.
  --appearance MODE      light (default) or dark.
  --text-size SIZE       A simctl content size (default: large), for example
                         extra-extra-extra-large or
                         accessibility-extra-extra-extra-large.
  --settle SECONDS       How long to wait after launch (default: 2).
  --no-launch            Capture the app as it is now, without relaunching.
                         Use after changing a Duo posture or rotating.
  --display ID           Which display to capture, for a simulator with more
                         than one. On "Evener Native Duo", 1 is the cover
                         screen and 3 is the inner screen; capture the one
                         the current posture lights.
  -h, --help             Show this help.

Arguments after "--" are passed to the app, for example:
  capture-screen.sh --out build/screenshots/gallery.png -- -screen gallery

The appearance and text size stay as set when the script exits; every run
sets both, so each capture states what it shows.

Exit status: 0 on success, 1 when the simulator, the app, or the capture
fails, 2 on bad usage.
EOF
}

ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/simulator-udid.sh
source "$ios_dir/scripts/lib/simulator-udid.sh"
simulator="Evener Native Pro"
appearance="light"
text_size="large"
settle="2"
out=""
launch=true
display=()
app_args=()

while [ $# -gt 0 ]; do
  case "$1" in
    --out) out="${2:?--out needs a path}"; shift 2 ;;
    --simulator) simulator="${2:?--simulator needs a name or UDID}"; shift 2 ;;
    --appearance) appearance="${2:?--appearance needs light or dark}"; shift 2 ;;
    --text-size) text_size="${2:?--text-size needs a content size}"; shift 2 ;;
    --settle) settle="${2:?--settle needs seconds}"; shift 2 ;;
    --no-launch) launch=false; shift ;;
    --display) display=("--display=${2:?--display needs an id}"); shift 2 ;;
    -h|--help) usage; exit 0 ;;
    --) shift; app_args=("$@"); break ;;
    *) echo "capture-screen.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

[ -n "$out" ] || { echo "capture-screen.sh: --out PATH is required (try --help)" >&2; exit 2; }
case "$appearance" in
  light|dark) ;;
  *) echo "capture-screen.sh: --appearance must be light or dark, not \"$appearance\"" >&2; exit 2 ;;
esac

udid="$(resolve_simulator_udid capture-screen.sh "$simulator")" || exit 1

app="$ios_dir/build/DerivedData/Build/Products/Debug-iphonesimulator/Evener.app"
[ -d "$app" ] || {
  echo "capture-screen.sh: no built app at $app. Run ios/scripts/build-app.sh --install first." >&2
  exit 1
}
bundle_id="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$app/Info.plist")"

xcrun simctl ui "$udid" appearance "$appearance" >/dev/null
xcrun simctl ui "$udid" content_size "$text_size" >/dev/null || {
  echo "capture-screen.sh: simctl rejected the text size \"$text_size\". See: xcrun simctl ui help" >&2
  exit 1
}

if $launch; then
  xcrun simctl terminate "$udid" "$bundle_id" >/dev/null 2>&1 || true
  xcrun simctl launch "$udid" "$bundle_id" ${app_args[@]+"${app_args[@]}"} >/dev/null || {
    echo "capture-screen.sh: could not launch $bundle_id in \"$simulator\". Is it installed? Run ios/scripts/build-app.sh --install." >&2
    exit 1
  }
fi
sleep "$settle"

mkdir -p "$(dirname "$out")"
# simctl names the displays to choose from when a simulator has several, so
# its own words are the useful part of a failure.
capture_log="$(xcrun simctl io "$udid" screenshot ${display[@]+"${display[@]}"} "$out" 2>&1)" || {
  echo "capture-screen.sh: simctl could not write a screenshot to $out:" >&2
  echo "$capture_log" | grep -v '^Detected file type' >&2
  echo "capture-screen.sh: if it lists displays, pass one with --display ID." >&2
  exit 1
}
echo "CAPTURED $out ($simulator, $appearance, $text_size)"
