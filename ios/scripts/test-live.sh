#!/usr/bin/env bash
# Run the EvenerKit tests that need a hub, against a disposable one.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/test-live.sh [--filter PATTERN]

Builds a hub from this checkout into ios/build/hub/, runs it with a HOME of
its own (ios/build/hub/home) on 127.0.0.1 with a free port, runs the
EvenerKit tests that are skipped without a hub, then stops the hub and
checks that none of its processes is left.

The hub never sees this Mac's real HOME, state, config or hub token, and it
is stopped after 30 minutes whatever happens. No hub already running on
this Mac is touched.

The update check makes the hub call GitHub, so its test is skipped unless
EVENER_UPDATE_CHECK_E2E=1 is set.

Options:
  --filter PATTERN  Run only tests whose identifier matches (default:
                    "LiveTests|LiveHubTests", which is every live suite).
  -h, --help        Show this help.

Prints failing tests and a verdict. The hub's own log is
ios/build/hub/hub.log; the test log is under ios/build/logs/.

Exit status: 0 when the tests passed and the hub is gone, 1 on a build or
test failure or a hub process left behind, 2 on bad usage.
EOF
}

SCRIPT_NAME="test-live.sh"
ios_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
repo_root="$(cd "$ios_dir/.." && pwd)"
filter="LiveTests|LiveHubTests"

while [ $# -gt 0 ]; do
  case "$1" in
    --filter) filter="${2:?--filter needs a pattern}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "$SCRIPT_NAME: unknown argument: $1 (try --help)" >&2; exit 2 ;;
  esac
done

# The repository's own harness for a hub with a HOME of its own: the list of
# what must be cleared lives there, so it cannot drift from this script.
# shellcheck source=../../scripts/lib/e2e-lib.sh
. "$repo_root/scripts/lib/e2e-lib.sh"

run_dir="$ios_dir/build/hub"
hub_log="$run_dir/hub.log"
mkdir -p "$run_dir"

echo "$SCRIPT_NAME: building the hub and the tests" >&2
# In GitHub Actions, .build holds tests that saved-build.sh restored. They are
# compiled here if there are none or they do not load.
kit="$ios_dir/Packages/EvenerKit"
{ [ -n "${GITHUB_ACTIONS:-}" ] && [ -d "$kit/.build" ] && swift test list --skip-build --package-path "$kit" >/dev/null ||
  exec "$ios_dir/scripts/test-kit.sh" --build-only; } &
kit_build=$!
(cd "$repo_root" && go build -o "$run_dir/evener" ./cmd/evener) || {
  echo "$SCRIPT_NAME: go build ./cmd/evener failed" >&2
  pkill -P "$kit_build" || true
  exit 1
}
echo "$SCRIPT_NAME: building the hub took $SECONDS s" >&2
wait "$kit_build"

# Every process of this hub was started from the run directory, so its path
# in a command line marks the process as this run's own.
hub_processes() {
  pgrep -f "$run_dir/evener" || true
}

hub_pid=""
limit_pid=""
stop_hub() {
  [ -n "$hub_pid" ] || return 0
  kill "$limit_pid" "$hub_pid" 2>/dev/null || true
  wait "$hub_pid" 2>/dev/null || true
  hub_pid=""
  # The hub's children end with it; give them a moment before judging.
  for _ in $(seq 1 50); do
    [ -z "$(hub_processes)" ] && return 0
    sleep 0.1
  done
}
trap stop_hub EXIT INT TERM

: >"$hub_log"
(
  e2e_isolate_home "$run_dir"
  exec "$run_dir/evener" hub -addr 127.0.0.1:0 -evener "$run_dir/evener"
) >"$hub_log" 2>&1 &
hub_pid=$!
# Stops the hub when this script is killed before it can.
perl -e 'sleep 1800; kill "TERM", $ARGV[0]' "$hub_pid" >/dev/null 2>&1 &
limit_pid=$!
e2e_wait_for_port "$hub_log" "$hub_pid" "hub"

token_file="$run_dir/home/.local/state/evener/auth-token"
[ -s "$token_file" ] || {
  echo "$SCRIPT_NAME: the hub wrote no token at $token_file. Its log: $hub_log" >&2
  exit 1
}

status=0
EVENER_LIVE_TESTS=1 \
  EVENER_DISPOSABLE_HUB=1 \
  EVENER_LIVE_HUB_ORIGIN="http://127.0.0.1:$e2e_port" \
  EVENER_LIVE_HUB_TOKEN="$(cat "$token_file")" \
  "$ios_dir/scripts/test-kit.sh" --skip-build --filter "$filter" || status=$?

stop_hub
trap - EXIT INT TERM

left="$(hub_processes)"
if [ -n "$left" ]; then
  echo "LIVE TESTS LEFT A HUB PROCESS RUNNING (pid $(echo "$left" | tr '\n' ' ')). Its log: $hub_log"
  exit 1
fi
if [ "$status" -ne 0 ]; then
  echo "LIVE TESTS FAILED. The hub is stopped. Its log: $hub_log"
  exit 1
fi
echo "LIVE TESTS PASSED. The hub is stopped and no process of it is left. Its log: $hub_log"
