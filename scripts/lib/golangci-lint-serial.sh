#!/usr/bin/env bash
# Run `golangci-lint run "$@"`, one at a time per user.
#
# golangci-lint's --allow-serial-runners waits, without a deadline, for a lock
# file in its TMPDIR. Sessions can have different TMPDIRs, so this gives the
# linter alone a per-user one. GOTMPDIR keeps the go command's scratch where it
# was. The kernel drops the lock when its holder dies, however it dies.
#
# golangci-lint waits silently, so every run first says that it may, on
# descriptor 9 (the caller's stderr under run_quiet_lint) or else on stderr.
set -euo pipefail

lock_dir="${XDG_CACHE_HOME:-${HOME:?HOME must be set}/.cache}/evener/golangci-lint-lock"
mkdir -p "$lock_dir"
{ true >&9; } 2>/dev/null || exec 9>&2
lock="$lock_dir/golangci-lint.lock"
if [ -e "$lock" ]; then
	echo "golangci-lint: another run has $lock; waiting for it to finish" >&9
else
	echo "golangci-lint: starting; if another run takes $lock first, this waits for it" >&9
fi
export GOTMPDIR="${GOTMPDIR:-${TMPDIR:-/tmp}}"
TMPDIR="$lock_dir" exec golangci-lint run --allow-serial-runners "$@" 9>&-
