#!/usr/bin/env bash
# Capture the pairing screens in their scripted debug states.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/capture-pairing-screens.sh --simulator NAME|UDID [options]

Captures each pairing screen, opened directly in a scripted state by the
app's debug routes (-screen pairing, pairing-code, pairing-manual,
pairing-scanner, hubs), with ios/scripts/capture-screen.sh. It does not
build: run ios/scripts/build-app.sh --simulator ... --install first.

Files are named <shot>-<appearance>-<size>.png, where size is "default" or
"largest" (the largest accessibility text size).

Options:
  --simulator NAME|UDID  Simulator to capture (required). Resolved as in
                         capture-screen.sh: the whole name, and the booted
                         one when several share it.
  --out DIR              Where to write the PNGs
                         (default: ios/build/screenshots/pairing).
  --prefix TEXT          Put TEXT before each file name, for example "duo-".
  --display ID           Display to capture, for a simulator with several
                         (see capture-screen.sh --help).
  --only SHOT            Capture only this shot. Repeat for several.
  --appearance MODE      light, dark, or both (default: both).
  --text-size SIZE       default, largest, or both (default: both).
  --list                 Print the shot names and exit.
  -h, --help             Show this help.

Exit status: 0 when every capture was written, 1 when any failed, 2 on bad
usage.
EOF
}

# Shot name, then the app arguments that open it.
shots=(
  "first-run|-screen pairing"
  "first-run-explore|-screen pairing -pairingState explore"
  "first-run-paste-refused|-screen pairing -pairingState refused"
  "code-waiting|-screen pairing-code"
  "code-connecting|-screen pairing-code -pairingState connecting"
  "code-unreachable|-screen pairing-code -pairingState unreachable"
  "code-lost|-screen pairing-code -pairingState lost"
  "outcome-expired|-screen pairing -pairingState expired"
  "outcome-denied|-screen pairing -pairingState denied"
  "outcome-full|-screen pairing -pairingState full"
  "outcome-mismatch|-screen pairing -pairingState mismatch"
  "outcome-unopened|-screen pairing -pairingState unopened"
  "outcome-unsaved|-screen pairing -pairingState unsaved"
  "outcome-paired|-screen pairing -pairingState paired"
  "manual-empty|-screen pairing-manual"
  "manual-checking|-screen pairing-manual -pairingState checking"
  "manual-found|-screen pairing-manual -pairingState found"
  "manual-unreachable|-screen pairing-manual -pairingState unreachable"
  "manual-not-a-hub|-screen pairing-manual -pairingState notahub"
  "manual-invalid|-screen pairing-manual -pairingState invalid"
  "scanner-no-camera|-screen pairing-scanner"
  "hubs|-screen hubs"
  "hubs-one|-screen hubs -pairingState one"
  "hubs-renaming|-screen hubs -pairingState renaming"
  "hubs-removing|-screen hubs -pairingState removing"
  "hubs-adding|-screen hubs -pairingState adding"
)

ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
simulator=""
out="$ios_dir/build/screenshots/pairing"
prefix=""
display=()
only=()
appearances=(light dark)
sizes=(default largest)

while [ $# -gt 0 ]; do
  case "$1" in
    --simulator) simulator="${2:?--simulator needs a name or UDID}"; shift 2 ;;
    --out) out="${2:?--out needs a directory}"; shift 2 ;;
    --prefix) prefix="${2:?--prefix needs text}"; shift 2 ;;
    --display) display=(--display "${2:?--display needs an ID}"); shift 2 ;;
    --only) only+=("${2:?--only needs a shot name}"); shift 2 ;;
    --appearance)
      case "${2:?--appearance needs light, dark, or both}" in
        light|dark) appearances=("$2") ;;
        both) appearances=(light dark) ;;
        *) echo "capture-pairing-screens.sh: --appearance must be light, dark, or both, not \"$2\"" >&2; exit 2 ;;
      esac
      shift 2 ;;
    --text-size)
      case "${2:?--text-size needs default, largest, or both}" in
        default|largest) sizes=("$2") ;;
        both) sizes=(default largest) ;;
        *) echo "capture-pairing-screens.sh: --text-size must be default, largest, or both, not \"$2\"" >&2; exit 2 ;;
      esac
      shift 2 ;;
    --list) printf '%s\n' "${shots[@]%%|*}"; exit 0 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "capture-pairing-screens.sh: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

[ -n "$simulator" ] || { echo "capture-pairing-screens.sh: --simulator is required (try --help)" >&2; exit 2; }
for name in ${only[@]+"${only[@]}"}; do
  grep -qxF "$name" < <(printf '%s\n' "${shots[@]%%|*}") || {
    echo "capture-pairing-screens.sh: no shot named \"$name\". See --list." >&2
    exit 2
  }
done

mkdir -p "$out" "$ios_dir/build/logs"
log="$ios_dir/build/logs/capture-pairing-$(date +%Y%m%d-%H%M%S).log"
written=0
failed=0

for shot in "${shots[@]}"; do
  name="${shot%%|*}"
  if [ "${#only[@]}" -gt 0 ] && ! grep -qxF "$name" < <(printf '%s\n' "${only[@]}"); then
    continue
  fi
  read -r -a app_args <<<"${shot#*|}"
  for appearance in "${appearances[@]}"; do
    for size in "${sizes[@]}"; do
      content_size=large
      [ "$size" = largest ] && content_size=accessibility-extra-extra-extra-large
      file="$out/$prefix$name-$appearance-$size.png"
      if "$ios_dir/scripts/capture-screen.sh" --simulator "$simulator" --appearance "$appearance" \
        --text-size "$content_size" ${display[@]+"${display[@]}"} --out "$file" -- "${app_args[@]}" >>"$log" 2>&1; then
        written=$((written + 1))
      else
        failed=$((failed + 1))
        echo "FAILED $file"
      fi
    done
  done
done

if [ "$failed" -gt 0 ]; then
  echo "CAPTURES FAILED: $failed failed, $written written to $out. Log: $log"
  exit 1
fi
echo "CAPTURED $written screenshots to $out. Log: $log"
