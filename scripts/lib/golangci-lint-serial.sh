#!/usr/bin/env bash
# Run `golangci-lint run "$@"`, normally one at a time per user.
#
# golangci-lint's --allow-serial-runners waits, without a deadline, for a lock
# file in its TMPDIR. Sessions can have different TMPDIRs, so this gives the
# linter alone a per-user one. GOTMPDIR keeps the go command's scratch where it
# was. The kernel drops the lock when its holder dies, however it dies.
#
# A wrapper lock bounds the wait (EVENER_GOLANGCI_LINT_LOCK_TIMEOUT_SEC,
# default 900s) so a wedged holder cannot stall callers indefinitely. If the
# timeout expires, this exits non-zero without removing the active holder's lock.
#
# golangci-lint waits silently, so every run first says that it may, on
# descriptor 9 (the caller's stderr under run_quiet_lint) or else on stderr. A
# killed run leaves its file behind unlocked, so the file proves nothing.
set -euo pipefail

lock_dir="${XDG_CACHE_HOME:-${HOME:?HOME must be set}/.cache}/evener/golangci-lint-lock"
bounded_dir="$lock_dir/bounded"
mkdir -p "$bounded_dir"
{ true >&9; } 2>/dev/null || exec 9>&2
timeout_sec="${EVENER_GOLANGCI_LINT_LOCK_TIMEOUT_SEC:-900}"
case "$timeout_sec" in
	''|*[!0-9]*)
		echo "golangci-lint: EVENER_GOLANGCI_LINT_LOCK_TIMEOUT_SEC must be a non-negative integer, got '$timeout_sec'" >&9
		exit 2
		;;
esac
lock="$lock_dir/golangci-lint.lock"
if [ -e "$lock" ] || [ -e "$bounded_dir/golangci-lint.lock" ]; then
	echo "golangci-lint: $bounded_dir/golangci-lint.lock exists; waiting for the run that made it, if that is still going" >&9
else
	echo "golangci-lint: starting; if another run takes $bounded_dir/golangci-lint.lock first, this waits for it" >&9
fi
serial_lock="$lock_dir/golangci-lint-serial.lock"
if [ "$(uname -s)" = "Linux" ] && command -v flock >/dev/null 2>&1; then
	exec 8>>"$serial_lock"
	if ! flock -w "$timeout_sec" 8; then
		echo "golangci-lint: timed out after ${timeout_sec}s waiting for $serial_lock" >&9
		exit 1
	fi
	export GOTMPDIR="${GOTMPDIR:-${TMPDIR:-/tmp}}"
	TMPDIR="$bounded_dir" exec golangci-lint run --allow-serial-runners "$@" 9>&-
fi

# Portable fallback where flock(1) is unavailable (e.g. stock macOS).
serial_lock_dir="$lock_dir/golangci-lint-serial.lock.d"
deadline=$((SECONDS + timeout_sec))
while :; do
	if mkdir "$serial_lock_dir" 2>/dev/null; then
		echo "$$" >"$serial_lock_dir/pid"
		break
	fi
	if [ -f "$serial_lock_dir/pid" ]; then
		holder_pid="$(cat "$serial_lock_dir/pid" 2>/dev/null || true)"
		if [ -n "$holder_pid" ] && ! kill -0 "$holder_pid" 2>/dev/null; then
			rm -f "$serial_lock_dir/pid"
			rmdir "$serial_lock_dir" 2>/dev/null || true
			continue
		fi
	fi
	if [ "$SECONDS" -ge "$deadline" ]; then
		echo "golangci-lint: timed out after ${timeout_sec}s waiting for $serial_lock_dir" >&9
		exit 1
	fi
	sleep 0.2
done
cleanup_lock() {
	rm -f "$serial_lock_dir/pid"
	rmdir "$serial_lock_dir" 2>/dev/null || true
}
trap cleanup_lock EXIT INT TERM HUP
export GOTMPDIR="${GOTMPDIR:-${TMPDIR:-/tmp}}"
status=0
TMPDIR="$bounded_dir" golangci-lint run --allow-serial-runners "$@" 9>&- || status=$?
exit "$status"
