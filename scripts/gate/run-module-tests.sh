#!/usr/bin/env bash
# run-module-tests.sh — run the non-fuzz Go module test suites with wave scheduling.
#
# The repo is a go.work workspace of independent modules. `go test ./...` does
# not span modules, so the suites must be invoked per module. The regular gate
# intentionally runs only non-fuzz Test/Example entry points; native Fuzz
# targets, rapid/sequence fuzz tests, structured fuzz reachability checks, saved
# fuzz corpus replay, and the fuzz toolkit module are owned by `make fuzz`.
#
# The default wave split gives the root module's timing-sensitive tests the
# machine to themselves, then runs the remaining modules concurrently. Override
# MODULES, WAVE1, WAVE2, or AGENT_PARALLEL when a caller needs a different local
# schedule without changing the coverage boundary.
#
# The frontend gate (vitest/typecheck/lint via `make test-web`) is a third
# stream started before wave 1 and joined at the end, so its ~40s runs across
# the Go waves instead of being added onto them. Measured on an idle 10-core
# box: 64s Go-only -> 70s with the frontend included, i.e. full frontend
# coverage for ~6s rather than ~40s. Set WEB=0 to skip it.
#
# Usage:
#   scripts/run-module-tests.sh <go-test-flags...>
#     scripts/run-module-tests.sh -short -count=1
#     scripts/run-module-tests.sh -race -short -count=1
#     WEB=0 scripts/run-module-tests.sh -short -count=1   # Go modules only
#
# Output: one PASS/FAIL line per module (with wall time) as each finishes; a
# failing module's full output is printed at the end. Exits non-zero on any
# failure.
set -uo pipefail

script_dir="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
. "$script_dir/../lib/private-go-home.sh"
. "$script_dir/../lib/scratch-lib.sh"
# The bounded process runner and process-tree stopper live in a sourceable
# library so their failure modes can be exercised directly rather than
# inspected as script text; see gatebounded_test.go.
. "$script_dir/../lib/gate-bounded.sh"
. "$script_dir/../lib/gate-scratch-root.sh"
. "$script_dir/../lib/gate-root-shards.sh"
# The RAM-backed scratch must hold the gate's peak: test binaries, go build
# work directories and every test's temp files across concurrent streams. A
# full `make test` peaked at ~600MB (2026-09-22); 2GiB leaves room for growth
# and a neighbouring gate.
GATE_SCRATCH_MIN_KB=${GATE_SCRATCH_MIN_KB:-2097152}

# The load-aware budgets, and the effective -p/-parallel flags they become,
# live in scripts/lib/gate-budgets.sh so the wiring can be exercised directly
# instead of matched as script text. That library is part of this script's own
# commit, so failing to source it is a broken checkout and refusing is better
# than running the whole gate unbudgeted — and the source status is checked
# rather than just readability, because a failure while sourcing would otherwise
# leave the budget functions undefined and the flags silently empty. The helper
# it sizes through is guarded inside gate_source_helper: an unreadable helper
# degrades the budgets to their historical fixed values, and a budget left empty
# would be read by the -p guards as "pass no flag" and widened to go's
# GOMAXPROCS.
gate_budgets_lib="$script_dir/../lib/gate-budgets.sh"
# shellcheck source=../lib/gate-budgets.sh
if ! . "$gate_budgets_lib"; then
	printf 'run-module-tests.sh: cannot source %s; refusing to run unbudgeted\n' "$gate_budgets_lib" >&2
	exit 2
fi
gate_source_helper "$script_dir/../lib/load-aware-workers.sh"

MODULES=${MODULES:-". agent llm auth envvars invariant identifier execsupport"}
ROOT_FULL=${ROOT_FULL:-0}

# WEB controls the concurrent frontend gate. It is skipped automatically when
# the frontend directory is absent so this script still works in a checkout
# without it.
WEB=${WEB:-1}
WEB_DIR=${WEB_DIR:-cmd/evener-hub/frontend}
[ -d "$WEB_DIR" ] || WEB=0

if [ -z "${WAVE1+x}" ] && [ -z "${WAVE2+x}" ]; then
	# Wave 1 is the root module alone; wave 2 is everything else, concurrently.
	#
	# Giving root the machine to itself looks like idle capacity, but measured on
	# an idle 10-core box it is the faster arrangement. Moving the five small
	# modules into wave 1 (12.5s of work against root's ~21s window) slowed the
	# *total* gate from 64s to 78s: root's timing-sensitive tests stretched
	# 21s -> 37s under the added contention, which cost more than the overlap
	# saved. Root is latency-sensitive, not throughput-bound — do not "fill" its
	# wave without re-measuring end to end.
	WAVE1=""
	WAVE2=""
	for m in $MODULES; do
		if [ "$m" = "." ]; then
			WAVE1="$WAVE1 $m"
		else
			WAVE2="$WAVE2 $m"
		fi
	done
	WAVE1=${WAVE1# }
	WAVE2=${WAVE2# }
else
	WAVE1=${WAVE1:-}
	WAVE2=${WAVE2:-}
fi

# The frontend stream reports and logs under the fixed name "web", so scheduling
# a Go module of the same name hands one name two owners: two verdict lines
# under it, two streams writing one log file, and a failure whose output the
# other stream overwrites before anyone reads it (kata mjzx). The two are
# genuinely ambiguous, so refuse the run rather than report it twice. Checked
# against the waves, not MODULES, because WAVE1/WAVE2 override MODULES and both
# routes reach the same collision.
for m in $WAVE1 $WAVE2; do
	if [ "$WEB" -ne 0 ] && [ "$m" = "web" ]; then
		echo "run-module-tests.sh: 'web' is the frontend stream's name, not a Go module." >&2
		echo "run-module-tests.sh: run 'make test-web' for the frontend alone, or pass WEB=0 to test a Go module named web." >&2
		exit 2
	fi
done

# Package/test parallelism controls for heavyweight modules. Explicit empty
# values mean "don't pass the flag" so go test uses its defaults; the -race gate
# explicitly keeps AGENT_PARALLEL at 6 to prevent host-wide concurrency from
# oversubscribing the agent test binary on high-core machines.
#
# AGENT_PARALLEL is deliberately modest. The agent suite's real work is ~13s of
# user CPU, so wall time is flat from -parallel 6 up to 32 while kernel time
# doubles in scheduler churn — and at 32 a test's reported elapsed becomes mostly
# runqueue wait (the same suite "weighs" 451s instead of 99s), which makes any
# cost ranking derived from it useless. See cmd/evener-dev/agentshards.go.
# AGENT_SHARDS=0 runs the agent module as a single `go test` invocation instead of
# the sharded split. A local -race run uses it: under -race everything is ~10x
# slower and CPU-bound, and eight race shards on one 4-core runner took ~9.5
# minutes against ~6.7 unsharded. Sharding pays under -race only across
# runners, which is what CI's split race lane does: some runners each take one
# AGENT_SHARD_PART of the shards with AGENT_REST=0, which leaves out the
# module's subpackages, and one runs those alone with AGENT_SHARDS=elsewhere.
# A mistyped toggle is refused, so it cannot quietly drop tests.
AGENT_SHARDS=${AGENT_SHARDS:-1}
AGENT_REST=${AGENT_REST:-1}
case "$AGENT_SHARDS/$AGENT_REST" in
1/[01] | 0/1 | elsewhere/1) ;;
*)
	printf 'run-module-tests.sh: AGENT_SHARDS=%s AGENT_REST=%s is not a run: AGENT_SHARDS must be 1, 0 or elsewhere, and only AGENT_SHARDS=1 allows AGENT_REST=0\n' "$AGENT_SHARDS" "$AGENT_REST" >&2
	exit 2
	;;
esac
# ROOT_SHARDED, <PREFIX>_SHARDS and ROOT_REST: see scripts/lib/gate-root-shards.sh.
# The -race gate keeps the hub and CLI sharded: their tests are mostly serial,
# so one process uses about one core, and on a 4-core runner sharding took the
# race root wave from ~690-790s to ~430s. Refuse a mistyped toggle up front.
root_shard_excluded_packages >/dev/null || exit 2
root_rest_enabled || [ "$?" -eq 1 ] || exit 2
# The agent module's test count has grown past the point where 4 shards
# (the agentshards default) keep each shard's -run pattern under the OS
# argument-list limit. The shard runner now writes the -run regex to a file
# and hands the path via EVENER_SHARD_RUN_FILE (read by the test binary's
# TestMain), so the pattern never touches the execve argument list. 8 shards
# keep cost-balanced packing from putting too many cheap tests in one shard.
export AGENT_SHARD_COUNT=${AGENT_SHARD_COUNT:-8}

# These defaults are load-aware (scripts/lib/load-aware-workers.sh), not fixed.
# On an idle machine they are the historical budgets, 6/6/4 plus go's own
# default -p, so the wave design above is unchanged. As the 1-minute load
# average rises they shrink toward one, because this script is only one of
# several gate runs a busy host may be executing at once: agent worktree
# sessions, CI, and a hand-run `make test` all reach here, and a fixed budget
# let each of them claim the whole machine. An explicit environment override
# still wins, so test-race's AGENT_PARALLEL=6 is honored as written.
#
# The agent-shards runner does the agent module's real work and reads its own
# parallelism from the environment; AGENT_PARALLEL never reaches it. Without
# these the dominant agent workload stayed at a fixed width under load. The
# caps are the runner's own defaults, and a set value still wins.
gate_init_budgets
# Modules with no explicit -p are deliberately left alone. Go's default -p is
# GOMAXPROCS, which is cgroup-quota aware; an explicit -p derived from the
# host's online CPUs would oversubscribe a CPU-limited container and override a
# user-lowered GOMAXPROCS. The three budgets above only ever tighten values
# this script already passed.

# Root discovery is normally quick, but it can block forever when the configured
# Go caches live on a stalled volume. Keep that failure bounded without changing
# cache configuration: the operator gets the configured cache paths and an exact
# repair/retry command instead. This must be a positive integer in seconds.
ROOT_PACKAGE_LIST_TIMEOUT=${EVENER_ROOT_PACKAGE_LIST_TIMEOUT:-30}
if [[ ! "$ROOT_PACKAGE_LIST_TIMEOUT" =~ ^[1-9][0-9]*$ ]]; then
	printf 'run-module-tests.sh: EVENER_ROOT_PACKAGE_LIST_TIMEOUT must be a positive integer in seconds (got %q)\n' "$ROOT_PACKAGE_LIST_TIMEOUT" >&2
	exit 2
fi

# Deriving the enumeration flags runs `go run`, which compiles evener-dev before
# it prints anything. That is heavier than the `go list` those flags feed, so it
# gets its own, larger bound: enough for a cold build cache on a busy host, but
# still finite, so a stalled cache fails with the diagnostic instead of hanging
# the gate before its own timeout can speak. The agent wave's prebuild of the
# shard runner compiles the same package, so it shares this bound rather than
# carrying a second copy.
LIST_BUILD_FLAGS_TIMEOUT=${EVENER_LIST_BUILD_FLAGS_TIMEOUT:-300}
if [[ ! "$LIST_BUILD_FLAGS_TIMEOUT" =~ ^[1-9][0-9]*$ ]]; then
	printf 'run-module-tests.sh: EVENER_LIST_BUILD_FLAGS_TIMEOUT must be a positive integer in seconds (got %q)\n' "$LIST_BUILD_FLAGS_TIMEOUT" >&2
	exit 2
fi

# The gate's test-selection surface lives in one shared file so the coverage
# ratchet can measure exactly what this gate proves; see gate-surface-lib.sh.
. "$(dirname "${BASH_SOURCE[0]}")/../lib/gate-surface-lib.sh"
# The timing ratchet's row contract, shared with test-timing-budget.sh: when
# EVENER_GATE_TIMING_TSV is set this gate writes those rows from the tests it
# already runs, so the ratchet no longer needs a second full pass (issue #144).
. "$(dirname "${BASH_SOURCE[0]}")/../lib/timing-tsv-lib.sh"
fuzz_test_skip="$GATE_FUZZ_TEST_SKIP"

root_skip="$fuzz_test_skip"
if [ "${EVENER_GATE_KEEP_HUB_INTEGRATION:-0}" != "1" ]; then
	root_skip="$(gate_shard_skip "$root_skip" "$GATE_HUB_INTEGRATION_RUN")"
fi

# The caller's argv, preserved as an array and expanded quoted everywhere it
# reaches a command: evener-dev decides which flags the enumeration also needs, a
# value with a space must reach go test whole, and no value may be pathname-
# expanded. It is never flattened back to a string.
#
# The argv and the effective GOFLAGS are validated by evener-dev's shared,
# value-aware parser (check-gate-flags) once logdir exists, below: this gate
# appends its own -run/-skip and package list after the caller's flags, and a -C
# in either the argv or GOFLAGS would move the enumeration and the tests out of
# the module directory the gate anchored. Doing that in shell would be a second
# parser that gets `-run -args` and Go's GOFLAGS quoting wrong.
gate_args=("$@")
repo_root="$(CDPATH='' cd -- "$script_dir/../.." && pwd)"

# module_test_flags_array sets the global test_flags array for module m: the
# caller's argv, or, for the root module under ROOT_FULL, the argv with short
# mode removed. Both are arrays, not strings, so a value with a space cannot be
# split when go test is invoked. The short removal is done by evener-dev's
# value-aware parser (root_test_flags, computed below), so a value that spells
# -short is kept and -short=true/-test.short are removed.
module_test_flags_array() {
	local m="$1"
	if [ "$m" != "." ] || [ "$ROOT_FULL" -eq 0 ]; then
		test_flags=(${gate_args[@]+"${gate_args[@]}"})
		return
	fi
	test_flags=(${root_test_flags[@]+"${root_test_flags[@]}"})
}

logdir=""
keep_failed_logs=0
# A signal can arrive while a stream is running through /usr/bin/time and a
# shell subshell, so the job PID alone is not enough to stop the actual test
# process. Keep every stream job here and snapshot its descendants on exit.
# This stays false until all streams have been joined, so unexpected exits keep
# their logs even when no stream has reported a test failure.
normal_completion=0
active_pids=()

forget_pid() {
	local pid="$1" i
	if [ "${#active_pids[@]}" -gt 0 ]; then
		for i in "${!active_pids[@]}"; do
			[ "${active_pids[$i]}" = "$pid" ] && active_pids[$i]=""
		done
	fi
}

stop_children() {
	local pid descendant
	local -a descendants=()
	if [ "${#active_pids[@]}" -gt 0 ]; then
		for pid in "${active_pids[@]}"; do
			[ -n "$pid" ] || continue
			for descendant in $(process_descendants "$pid"); do
				descendants+=("$descendant")
			done
		done
	fi
	if [ "${#descendants[@]}" -gt 0 ]; then
		for pid in "${descendants[@]}"; do
			[ -n "$pid" ] && kill -TERM "$pid" 2>/dev/null || :
		done
	fi
	if [ "${#active_pids[@]}" -gt 0 ]; then
		for pid in "${active_pids[@]}"; do
			[ -n "$pid" ] && kill -TERM "$pid" 2>/dev/null || :
		done
		for pid in "${active_pids[@]}"; do
			[ -n "$pid" ] && wait "$pid" 2>/dev/null || :
		done
	fi
	active_pids=()
}

cleanup() {
	stop_children
	[ "$normal_completion" -eq 1 ] || keep_failed_logs=1
	if [ "$keep_failed_logs" -eq 0 ]; then
		scratch_rm
	fi
}

trap cleanup EXIT

interrupted() {
	local status="$1" signal="$2"
	keep_failed_logs=1
	stop_children
	printf 'run-module-tests.sh: interrupted by %s\n' "$signal" >&2
	[ -n "$logdir" ] && printf 'full logs: %s\n' "$logdir" >&2
	exit "$status"
}

trap 'interrupted 129 SIGHUP' HUP
trap 'interrupted 130 SIGINT' INT
trap 'interrupted 143 SIGTERM' TERM

# Mint the scratch, and so every stream's TMPDIR, in RAM when the host offers
# it; see gate-scratch-root.sh for the fsync cost this avoids.
TMPDIR="$(gate_scratch_root /dev/shm "$GATE_SCRATCH_MIN_KB")" || exit 2
export TMPDIR
# Go builds and runs test binaries in GOTMPDIR instead of TMPDIR when one is
# set (in the environment or with go env -w), so check that it can execute too.
gate_gotmpdir="$(go env GOTMPDIR 2>/dev/null)"
if [ -n "$gate_gotmpdir" ]; then
	gate_require_exec "$gate_gotmpdir" GOTMPDIR || exit 2
fi
scratch_dir logdir evener-module-tests
fail=0
failed_modules=()

logpath() { printf '%s/%s.log' "$logdir" "$(printf '%s' "$1" | tr '/.' '__')"; }
# Beside the log, not in a directory of its own: every level above the tests'
# directories is one more that path resolution checks.
tmppath() { printf '%s/tmp-%s' "$logdir" "$(printf '%s' "$1" | tr '/.' '__')"; }

# --- The gate's single measured run (issue #144) -------------------------
#
# EVENER_GATE_TIMING_TSV names a file to write the timing ratchet's rows into.
# When it is set, this gate captures the durations from the SAME tests it runs
# (the ratchet's own producer used to be a complete second pass, doubling the
# gate): plain modules run `go test -json` and their human log is rendered back
# out of the stream, a sharded package is captured as durable `-test.v` logs
# the caller turns into rows offline, and the frontend stream writes vitest's
# JSON reporter. Rows land under $timing_rows_dir and are assembled into the
# target at the end, before a green run's scratch cleanup. Unset, every path
# below is byte-for-byte the run it was.
timing_enabled=0
timing_rows_dir="$logdir/json"
if [ -n "${EVENER_GATE_TIMING_TSV:-}" ]; then
	timing_enabled=1
	mkdir -p "$timing_rows_dir"
fi
timing_slug() { printf '%s' "$1" | tr '/.' '__'; }

# --- The phase summary ----------------------------------------------------
#
# A green run's module logs are deleted, so CI keeps only this script's own
# output. Each timed phase prints `TIME  <label> <seconds>s` into the stream it
# runs in (a module's log, or $gate_phase_log for the gate's own steps), the
# shard runners print the same lines for theirs, and the summary at the end
# collects them, so a green run still records where its wall time went.
gate_phase_log="$logdir/gate.phases"
: >"$gate_phase_log"

# phase_clock prints the wall clock in seconds: fractional under bash 5's
# EPOCHREALTIME, whole seconds otherwise.
phase_clock() {
	if [ -n "${EPOCHREALTIME:-}" ]; then
		printf '%s\n' "${EPOCHREALTIME/,/.}"
	else
		date +%s
	fi
}

# print_phase LABEL START — print the TIME line for a phase begun at START.
print_phase() {
	printf 'TIME  %s %ss\n' "$1" "$(awk -v s="$2" -v e="$(phase_clock)" 'BEGIN { printf "%.2f", e - s }')"
}

# timed_phase LABEL CMD... — run CMD, print its TIME line, keep its status.
timed_phase() {
	local label="$1" start rc=0
	shift
	start="$(phase_clock)"
	"$@" || rc=$?
	print_phase "$label" "$start"
	return "$rc"
}

# shard_package LABEL — the import path a sharded package's timing rows name.
# The runner needs it because it emits the package's own wall-time row; it is
# the same root-module prefix gate-root-shards.sh composes for its own table.
shard_package() {
	case "$1" in
		hub) printf 'primeradiant.com/evener/cmd/evener-hub' ;;
		cli) printf 'primeradiant.com/evener/cmd/evener' ;;
		index) printf 'primeradiant.com/evener/internal/transcriptindex' ;;
		agent) printf 'primeradiant.com/evener/agent' ;;
		*) printf 'primeradiant.com/evener/%s' "$1" ;;
	esac
}

# run_go_test_capture LABEL PKGLIST -- <go test args...>
# — run the module's go test. Timing off: exactly `go test` as before. Timing
# on: capture the -json stream and the ratchet's rows, and render the human log
# back out of the stream so the failure dump and the `ok ` no-op check read
# what a plain run's log reads (issue #144: the JSON must not erase the
# diagnostics). $2 is the package inventory the completeness check reads.
run_go_test_capture() {
	local label="$1" pkglist="$2"; shift 2
	if [ "$timing_enabled" -eq 0 ]; then
		/usr/bin/time -p go test "$@"
		return $?
	fi
	local slug jsonl stderrlog rows rc
	slug="$(timing_slug "$label")"
	jsonl="$timing_rows_dir/$slug.jsonl"
	stderrlog="$timing_rows_dir/$slug.stderr"
	rows="$timing_rows_dir/$slug.rows"
	# test-cpu-exec runs each test binary and adds its CPU time to the
	# package's stream, which is the number the ratchet budgets.
	/usr/bin/time -p go test -json -exec "$(timing_go_test_exec)" "$@" >"$jsonl" 2>"$stderrlog"
	rc=$?
	# The human log first (it is what the failure dump and the zero-test check
	# read), then the go command's own stderr (the `real` line and any build
	# error) after it, exactly where /usr/bin/time leaves it today.
	if ! "$EVENER_DEV_BIN" dev timing-render --json "$jsonl"; then
		printf 'run-module-tests.sh: could not render the log for %s (see %s)\n' "$label" "$jsonl" >&2
		# Keep the test's own nonzero status when it has one: a red module must
		# still read as the test's failure, not as a rendering accident.
		[ "$rc" -ne 0 ] && return "$rc"
		return 1
	fi
	cat "$stderrlog" || :
	if ! go_test_json_to_tsv "$jsonl" "$pkglist" >"$rows"; then
		printf 'run-module-tests.sh: timing rows for %s could not be parsed (see %s)\n' "$label" "$jsonl" >&2
		return 1
	fi
	return "$rc"
}

# capture_shard_rows LABEL — turn the durable `-test.v` shard logs a sharded
# package's runner wrote into the ratchet's rows for it. Per-test rows come
# from the shard streams (test2json reads each test's printed duration); the
# package's own SUM is the shard phase the runner measured, because summing
# overlapping shards would count contention as work (issue #172).
capture_shard_rows() {
	local label="$1"
	[ "$timing_enabled" -eq 1 ] || return 0
	local dir="$timing_rows_dir/shards/$label"
	local slug pkg pkglist jsonl rows f
	slug="$(timing_slug "$label")"
	pkg="$(shard_package "$label")"
	pkglist="$timing_rows_dir/$slug.packages"
	jsonl="$timing_rows_dir/$slug.jsonl"
	rows="$timing_rows_dir/$slug.rows"
	printf '%s\n' "$pkg" >"$pkglist"
	: >"$jsonl"
	for f in "$dir/$label"-shard*.v; do
		[ -f "$f" ] || continue
		go tool test2json -t -p "$pkg" <"$f" >>"$jsonl" || return 1
	done
	# awk, not `grep -v`: under `set -o pipefail` a grep that selects no line
	# exits 1 and would read as a parse failure.
	if ! go_test_json_to_tsv "$jsonl" "$pkglist" | awk '!/^SUM/' >"$rows"; then
		printf 'run-module-tests.sh: timing rows for %s could not be parsed (see %s)\n' "$label" "$jsonl" >&2
		return 1
	fi
	if [ -f "$dir/$label.package.tsv" ]; then
		cat "$dir/$label.package.tsv" >>"$rows"
	else
		printf 'run-module-tests.sh: no package timing row for %s (see %s)\n' "$label" "$dir" >&2
		return 1
	fi
}

# run_bounded_timeout_diagnostic <what> <bound> <module> <log-file> — the
# cache-stall diagnostic run_bounded (scripts/lib/gate-bounded.sh) calls on a
# timeout. It names the module the step ran in and a retry command anchored at
# the repository root, so a timeout in the flag derivation or in any module's
# enumeration reads the same way.
run_bounded_timeout_diagnostic() {
	local what="$1" bound="$2" module="$3" log_file="$4" worktree gocache gomodcache retry
	worktree="$(pwd -P)"
	gocache="$(go env GOCACHE 2>/dev/null || printf '<unavailable>')"
	gomodcache="$(go env GOMODCACHE 2>/dev/null || printf '<unavailable>')"
	retry="$repo_root/scripts/gate/run-module-tests.sh"
	printf 'run-module-tests.sh: %s timed out after %ss.\n' "$what" "$bound" >&2
	printf 'run-module-tests.sh: worktree: %s (module %s)\n' "$worktree" "$module" >&2
	printf 'run-module-tests.sh: effective GOCACHE: %s\n' "$gocache" >&2
	printf 'run-module-tests.sh: effective GOMODCACHE: %s\n' "$gomodcache" >&2
	printf 'run-module-tests.sh: retained log: %s\n' "$log_file" >&2
	printf 'run-module-tests.sh: GOCACHE and GOMODCACHE are shared by every lane on this host; run the clean below only while no sibling lane is building or testing, or it evicts cache entries their processes are reading.\n' >&2
	printf 'run-module-tests.sh: repair the configured caches and retry:\n' >&2
	printf '  GOCACHE=%q GOMODCACHE=%q go clean -cache -modcache && GOCACHE=%q GOMODCACHE=%q %q -short -count=1\n' \
		"$gocache" "$gomodcache" "$gocache" "$gomodcache" "$retry" >&2
}

# run_list_build_flags runs the repository-local helper by its checkout-relative
# path from the repository root, so it always resolves from this checkout rather
# than an import path that a GOWORK=off or unrelated workspace could redirect.
# GOFLAGS is cleared for this one invocation: the helper only reads its
# arguments, so the build here must not let a relative GOFLAGS path
# (-modfile=alt.mod, -overlay=overlay.json) resolve against the repository root
# and disagree with the module directory the enumeration and tests run in.
run_list_build_flags() {
	( cd "$repo_root" && GOFLAGS='' go run ./cmd/evener-dev/gatebin dev list-build-flags -- ${gate_args[@]+"${gate_args[@]}"} )
}

# run_check_gate_flags runs the shared Go validator from the repository root: it
# parses the caller's argv and the effective GOFLAGS with the value-aware walker
# and Go's own GOFLAGS quoting, and fails on a terminator (-args, --) or a -C
# this gate cannot honour. GOFLAGS is cleared for this one build (the value is
# passed as an argument), so the same relative-path concern cannot apply here.
run_check_gate_flags() {
	local goflags="$1"
	( cd "$repo_root" && GOFLAGS='' go run ./cmd/evener-dev/gatebin dev check-gate-flags --goflags "$goflags" -- ${gate_args[@]+"${gate_args[@]}"} )
}

# run_root_test_flags runs the value-aware short-mode stripper from the
# repository root, for the root module under ROOT_FULL.
run_root_test_flags() {
	( cd "$repo_root" && GOFLAGS='' go run ./cmd/evener-dev/gatebin dev root-test-flags -- ${gate_args[@]+"${gate_args[@]}"} )
}

# derive_list_flags sets list_flags to the caller's flags that the `go list`
# enumeration also needs, one per line from evener-dev in name=value form, so a
# value with a space cannot be split and an empty value cannot vanish. It runs
# only on the enumeration paths (root and sharded agent), under its own bound:
# this `go run` compiles evener-dev first, and a stalled GOCACHE/GOMODCACHE must
# not hang the gate before its own timeout diagnostic can speak.
derive_list_flags() {
	local module="$1" out_file list_flag
	out_file="$logdir/$(printf '%s' "$module" | tr '/.' '__').list-build-flags"
	if ! run_bounded "$LIST_BUILD_FLAGS_TIMEOUT" 'evener-dev list-build-flags' "$module" "$out_file" run_list_build_flags; then
		printf 'run-module-tests.sh: could not derive the package-selection flags for go list\n' >&2
		return 1
	fi
	list_flags=()
	while IFS= read -r list_flag; do
		[ -n "$list_flag" ] && list_flags+=("$list_flag")
	done <"$out_file"
	return 0
}

# run_agent_subpackages MODULE EXTRA — go test the agent module's packages other
# than its sharded top-level one, with run_module's test_flags. EXTRA is the
# gate's own -p/-parallel words, split deliberately.
run_agent_subpackages() {
	local m="$1" extra="$2" pkg agent_list
	local -a subpkgs=()
	timed_phase agent:list-flags derive_list_flags "$m" || return $?
	agent_list="$logdir/agent.packages"
	# Same bound and exit-status check as the root enumeration: a failed or
	# hung go list must not pass as "no subpackages" over an already-green
	# shard run.
	timed_phase agent:enumeration run_enumeration "$m" "$agent_list" || return $?
	while IFS= read -r pkg; do
		[ -n "$pkg" ] || continue
		[ "$pkg" = "primeradiant.com/evener/agent" ] || subpkgs+=("$pkg")
	done <"$agent_list"
	if [ "${#subpkgs[@]}" -eq 0 ]; then
		[ "$AGENT_SHARDS" = 1 ] && return 0
		printf 'run-module-tests.sh: go list ./... returned no agent subpackages to test\n' >&2
		return 1
	fi
	if [ "$timing_enabled" -eq 1 ]; then
		printf '%s\n' "${subpkgs[@]}" >"$timing_rows_dir/agent-subpkgs.packages"
	fi
	# shellcheck disable=SC2086
	timed_phase agent:subpkgs run_go_test_capture agent-subpkgs "$timing_rows_dir/agent-subpkgs.packages" ${test_flags[@]+"${test_flags[@]}"} $extra -run "$GATE_TEST_RUN" -skip "$fuzz_test_skip" "${subpkgs[@]}"
}

run_module() {
	local m="$1" extra="$2"
	local -a test_flags
	module_test_flags_array "$m"
	# extra is the gate's own -p/-parallel words; it carries no caller value and
	# no space, so it is word-split deliberately. test_flags is the caller's argv
	# and is always expanded quoted.
	# shellcheck disable=SC2086
	if [ "$m" = "." ]; then
		local -a packages=()
		local pkg package_list
		package_list="$logdir/root.packages"
		timed_phase root:list-flags derive_list_flags "$m" || return $?
		timed_phase root:enumeration run_enumeration "$m" "$package_list" || return $?
		local label prefix
		# A sharded package runs beside this go test instead (see below), or in
		# another job entirely.
		while IFS= read -r pkg; do
			case "$pkg" in
				primeradiant.com/evener/cmd/evener-fuzzcov|primeradiant.com/evener/cmd/evener-fuzz-harvest)
					continue
					;;
			esac
			packages+=("$pkg")
		done < <(root_rest_packages <"$package_list")
		if root_rest_enabled && [ "${#packages[@]}" -eq 0 ]; then
			printf 'run-module-tests.sh: go list ./... returned no test packages\n' >&2
			return 1
		fi
		# cmd/evener-hub's ~2100 and cmd/evener's ~340 tests are mostly serial,
		# and each ran at about one core for close to a minute at the head of
		# this wave. transcriptindex uses the same runner for its race-only
		# two-part split. evener dev <label>-shards splits each across processes while
		# the rest of the module runs. Each gets the same flags and the same
		# -skip (plus a caller's own <LABEL>_SHARD_SKIP); its -run is the gate's
		# Test/Example surface, which the runner applies itself. Each is timed
		# like the go test below, so the module's reported wall time (the last
		# "real" line) covers whichever stream finished last.
		local -a shard_pids=() shard_labels=() shard_env=()
		local skip_var status=0 root_status=0
		while read -r label prefix; do
			skip_var="${prefix}_SHARD_SKIP"
			shard_env=("$skip_var=$(gate_shard_skip "$root_skip" "${!skip_var:-}")")
			if [ "$timing_enabled" -eq 1 ]; then
				shard_env+=("EVENER_SHARD_JSON_DIR=$timing_rows_dir/shards/$label" "EVENER_SHARD_JSON_PACKAGE=$(shard_package "$label")")
			fi
			env "${shard_env[@]}" /usr/bin/time -p go run ./cmd/evener-dev/gatebin dev "$label-shards" ${test_flags[@]+"${test_flags[@]}"} </dev/null &
			shard_pids+=("$!")
			shard_labels+=("$label")
		done < <(root_shard_runners)
		# ROOT_FULL removes short mode through module_test_flags_array while
		# retaining the regular Test/Example name filter. Fuzz targets and the
		# rapid sequence and schema tests stay under the explicit make fuzz gate.
		if root_rest_enabled; then
			if [ "$timing_enabled" -eq 1 ]; then
				printf '%s\n' "${packages[@]}" >"$timing_rows_dir/root.packages"
			fi
			run_go_test_capture root "$timing_rows_dir/root.packages" ${test_flags[@]+"${test_flags[@]}"} $extra -run "$GATE_TEST_RUN" -skip "$root_skip" "${packages[@]}" || root_status=$?
		fi
		local pid rc
		for pid in ${shard_pids[@]+"${shard_pids[@]}"}; do
			rc=0
			wait "$pid" || rc=$?
			# Report the first failing shard runner's status.
			[ "$status" -ne 0 ] || status=$rc
		done
		# The shard runners wrote their durable logs; turn them into rows now
		# that they have all finished.
		if [ "$timing_enabled" -eq 1 ] && [ "$status" -eq 0 ]; then
			local sl
			for sl in ${shard_labels[@]+"${shard_labels[@]}"}; do
				capture_shard_rows "$sl" || status=1
			done
		fi
		[ "$root_status" -ne 0 ] && return "$root_status"
		return "$status"
	fi
	if [ "$m" = "agent" ] && [ "$AGENT_SHARDS" = elsewhere ]; then
		run_agent_subpackages "$m" "$extra"
		return $?
	fi
	if [ "$m" = "agent" ] && [ "$AGENT_SHARDS" = 1 ]; then
		# The agent module's wall time is dominated by its top-level package, one
		# binary holding ~3550 tests whose git-driving and CPU-bound halves want
		# opposite -parallel settings. evener dev agent-shards runs those halves as
		# two concurrently-scheduled invocations of one prebuilt binary (~32s ->
		# ~26s). Its subpackages are small and already concurrent internally, but
		# they run AFTER the shards finish, not alongside them (~22s shards then
		# ~8s subpackages, sequential). Overlapping the two phases was measured
		# and made things worse: the agent module shares WAVE2 with six other
		# modules, so the added contention stretched the shard phase by more
		# than the overlap saved (see kata fgqh).
		local shardStatus=0
		# The shards used to run through `go run ./cmd/evener-dev/gatebin`, whose
		# compile of cmd/evener-dev is a tree the go list enumeration never
		# warmed: on a stalled cache that compile was the one discovery-adjacent
		# step still unbounded. Build the runner first under run_bounded, then run
		# the built binary unbounded -- a fixed bound on the test suite itself
		# could manufacture a flake on a loaded runner.
		local agent_shards_bin="$logdir/agent-shards.bin"
		if ! timed_phase agent:runner-build run_bounded_build "$LIST_BUILD_FLAGS_TIMEOUT" 'evener-dev agent-shards build' "$m" \
			"$logdir/agent-shards-build" "$agent_shards_bin" "$repo_root" ./cmd/evener-dev/gatebin; then
			printf 'run-module-tests.sh: could not build the agent-shards runner\n' >&2
			return 1
		fi
		# The built binary inherits the environment `go run` handed its child, so
		# the runner's 129/130/143 signal exits reach the gate here (only
		# zero-vs-nonzero is read below, so nothing depends on them).
		# The shards get the gate's fuzz-owned skip like every other module;
		# coverage-floor.sh already measures agent without those tests.
		local -a agent_env=("AGENT_SHARD_SKIP=$(gate_shard_skip "$fuzz_test_skip" "${AGENT_SHARD_SKIP:-}")")
		if [ "$timing_enabled" -eq 1 ]; then
			agent_env+=("EVENER_SHARD_JSON_DIR=$timing_rows_dir/shards/agent" "EVENER_SHARD_JSON_PACKAGE=$(shard_package agent)")
		fi
		local runner_start
		runner_start="$(phase_clock)"
		(cd .. && env "${agent_env[@]}" "$agent_shards_bin" dev agent-shards ${test_flags[@]+"${test_flags[@]}"}) || shardStatus=$?
		print_phase agent:runner "$runner_start"
		if [ "$timing_enabled" -eq 1 ] && [ "$shardStatus" -eq 0 ]; then
			capture_shard_rows agent || shardStatus=1
		fi
		[ "$AGENT_REST" -eq 1 ] || return "$shardStatus"
		run_agent_subpackages "$m" "$extra" || shardStatus=$?
		return "$shardStatus"
	fi
	if [ "$timing_enabled" -eq 1 ]; then
		# The inventory must use the caller's package-selection flags, exactly as
		# the root and sharded-agent paths do: -tags, -race or -overlay can add or
		# drop whole packages from ./..., and a flagless `go list` would then name
		# a package this run never built. The completeness oracle reads that as a
		# dropped package and fails an otherwise green module (issue #144 review).
		local pkg_file
		pkg_file="$logdir/$(timing_slug "$m").packages"
		derive_list_flags "$m" || return $?
		run_enumeration "$m" "$pkg_file" || return $?
		cp "$pkg_file" "$timing_rows_dir/$(timing_slug "$m").packages" || return 1
	fi
	run_go_test_capture "$m" "$timing_rows_dir/$(timing_slug "$m").packages" ${test_flags[@]+"${test_flags[@]}"} $extra -run "$GATE_TEST_RUN" -skip "$fuzz_test_skip" ./...
}

# run_wave <module...> — run the modules concurrently, wait, and report each
# one's result; records failures in the global $fail.
run_wave() {
	[ "$#" -eq 0 ] && return 0
	local -a names=() pids=()
	local m log extra tmp
	for m in "$@"; do
		log="$(logpath "$m")"
		extra="$(gate_module_flags "$m")"
		tmp="$(tmppath "$m")"
		( mkdir -p "$tmp" && export TMPDIR="$tmp" && evener_prepare_private_go_home "$tmp" && cd "$m" && run_module "$m" "$extra" ) >"$log" 2>&1 &
		pids+=("$!"); names+=("$m"); active_pids+=("$!")
	done
	local i status
	for i in "${!pids[@]}"; do
		m="${names[$i]}"; log="$(logpath "$m")"
		if wait "${pids[$i]}"; then
			status=0
		else
			status=$?
		fi
		forget_pid "${pids[$i]}"
		if [ "$status" -eq 0 ]; then
			printf 'PASS  %-8s %s\n' "$m" "$(awk '/^real /{print $2"s"}' "$log" | tail -1)"
		else
			printf 'FAIL  %-8s\n' "$m"; fail=1; failed_modules+=("$m")
		fi
	done
}

finish_stream() {
	local name="$1" pid="$2" log status
	log="$(logpath "$name")"
	if wait "$pid"; then
		status=0
	else
		status=$?
	fi
	forget_pid "$pid"
	if [ "$status" -eq 0 ]; then
		printf 'PASS  %-8s %s\n' "$name" "$(awk '/^real /{print $2"s"}' "$log" | tail -1)"
	else
		printf 'FAIL  %-8s\n' "$name"
		fail=1
		failed_modules+=("$name")
	fi
}

# Validate the caller's argv and the effective GOFLAGS before anything runs --
# including the frontend stream below -- with evener-dev's shared Go parser
# rather than a second one in shell. A rejected or timed-out validation must not
# leave a started stream for cleanup to stop.
effective_goflags="$(go env GOFLAGS 2>/dev/null || printf '%s' "${GOFLAGS:-}")"
gate_flags_start="$(phase_clock)"
if ! run_bounded "$LIST_BUILD_FLAGS_TIMEOUT" 'evener-dev check-gate-flags' 'gate' "$logdir/gate-flags" run_check_gate_flags "$effective_goflags"; then
	printf 'run-module-tests.sh: refusing to run: the caller flags or GOFLAGS are not usable by this gate\n' >&2
	exit 2
fi
print_phase gate:check-flags "$gate_flags_start" >>"$gate_phase_log"

# ROOT_FULL drops short mode for the root module through the same value-aware
# parser, computed once here: a value that spells -short survives, and every
# short spelling (-short, -short=true, -test.short) is removed.
root_test_flags=()
if [ "$ROOT_FULL" -eq 1 ]; then
	root_flags_log="$logdir/root-test-flags"
	if ! run_bounded "$LIST_BUILD_FLAGS_TIMEOUT" 'evener-dev root-test-flags' 'gate' "$root_flags_log" run_root_test_flags; then
		printf 'run-module-tests.sh: could not derive the root module flags\n' >&2
		exit 2
	fi
	while IFS= read -r root_flag; do
		root_test_flags+=("$root_flag")
	done <"$root_flags_log"
fi

# Build evener-dev once when durations are captured: its timing-parse turns the
# JSON streams into rows and timing-render puts the human log back, so the two
# helpers share one bounded build rather than a `go run` compile per module.
if [ "$timing_enabled" -eq 1 ]; then
	EVENER_DEV_BIN="$logdir/evener-dev"
	if ! run_bounded_build "$LIST_BUILD_FLAGS_TIMEOUT" 'evener-dev timing-parse build' 'gate' "$logdir/evener-dev-build" "$EVENER_DEV_BIN" "$repo_root" ./cmd/evener-dev/gatebin; then
		printf 'run-module-tests.sh: could not build evener-dev for the timing capture\n' >&2
		exit 1
	fi
	export EVENER_DEV_BIN
fi

# Start the frontend gate first so it runs across both Go waves. It is joined
# after wave 2, so its cost is hidden unless it outlives the Go work.
web_pid=""
web_json_report=""
if [ "$WEB" -ne 0 ]; then
	web_tmp="$(tmppath web)"
	# The frontend's durations come from the same vitest run the web gate
	# already pays for: EVENER_WEB_VITEST_JSON asks it to write vitest's JSON
	# reporter alongside the default reporter's human log (issue #144).
	web_env=("TMPDIR=$web_tmp" "XDG_CONFIG_HOME=$web_tmp/xdg-config" "XDG_CACHE_HOME=$web_tmp/xdg-cache" "XDG_STATE_HOME=$web_tmp/xdg-state")
	if [ "$timing_enabled" -eq 1 ]; then
		web_json_report="$timing_rows_dir/vitest-report.json"
		web_env+=("EVENER_WEB_VITEST_JSON=$web_json_report")
	fi
	( mkdir -p "$web_tmp" && env "${web_env[@]}" /usr/bin/time -p "${MAKE:-make}" test-web ) >"$(logpath web)" 2>&1 &
	web_pid="$!"
	active_pids+=("$web_pid")
fi

wave_start="$(phase_clock)"
run_wave $WAVE1
[ -z "$WAVE1" ] || print_phase gate:wave1 "$wave_start" >>"$gate_phase_log"

wave_start="$(phase_clock)"
run_wave $WAVE2
[ -z "$WAVE2" ] || print_phase gate:wave2 "$wave_start" >>"$gate_phase_log"

[ -n "$web_pid" ] && finish_stream web "$web_pid"

# The phase summary, green or red: the gate's own steps, then each module's.
for m in $WAVE1 $WAVE2; do
	log="$(logpath "$m")"
	[ -f "$log" ] && grep -h '^TIME  ' "$log" >>"$gate_phase_log"
done
if [ -s "$gate_phase_log" ]; then
	echo "--- phase timing ---"
	cat "$gate_phase_log"
fi

# The frontend's rows come from the JSON report vitest wrote during that same
# stream; a missing report means the frontend was not measured, which fails
# loud rather than leaving the "web" row unchecked.
if [ "$timing_enabled" -eq 1 ] && [ -n "$web_pid" ]; then
	if [ -f "$web_json_report" ]; then
		vitest_json_to_tsv "$web_json_report" >"$timing_rows_dir/web.rows" || fail=1
	else
		printf 'run-module-tests.sh: no vitest report at %s; the frontend was not measured\n' "$web_json_report" >&2
		fail=1
	fi
fi

# A -run pattern that matches no test name is not an error to `go test`: every
# package reports "[no tests to run]" and exits 0, so every module reports PASS
# and the gate proves nothing. Go's own per-package status lines are the only
# evidence available here - a package that executed tests prints "ok <pkg>
# <time>" with no "[no tests to run]"/"[no test files]" note, and a shard
# runner's shard that executed tests prints "PASS  <label>:<n> <time> (<count>
# tests)" (the race gate's hub lane runs only shards). If not one scheduled
# module has such a line, the run was a silent no-op. Checked only
# when nothing else failed (a failure already tells the reader to look) and only
# when Go work was actually scheduled (an explicitly web-only run has no Go
# tests to account for).
zero_test_run=0
if [ "$fail" -eq 0 ] && [ -n "$WAVE1$WAVE2" ]; then
	zero_test_run=1
	for m in $WAVE1 $WAVE2; do
		log="$(logpath "$m")"
		[ -f "$log" ] || continue
		if grep -qv -e '\[no tests to run\]' -e '\[no test files\]' < <(grep -E '^ok[[:space:]]' "$log") ||
			grep -qE '^PASS +[a-z]+:[0-9]+ .*\([1-9][0-9]* tests\)' "$log"; then
			zero_test_run=0
			break
		fi
	done
fi

if [ "$fail" -ne 0 ]; then
	echo
	echo "=== failing module output ==="
	# Dump by verdict, not by matching failure markers in the log. A module can
	# fail with no `go test` marker anywhere in its output — a build error, a
	# missing directory, a killed process — and marker matching dropped exactly
	# those, leaving the verdicts with the most to explain with nothing at all
	# behind them (kata mjzx). The web gate's output is vitest/tsc/biome rather
	# than `go test`, and reads the same way here.
	for m in "${failed_modules[@]}"; do
		log="$(logpath "$m")"
		echo "----- $m -----"
		if [ -f "$log" ]; then
			cat "$log"
		else
			echo "(no output captured: $log is missing)"
		fi
	done
	echo
	echo "full logs: $logdir"
	keep_failed_logs=1
fi

if [ "$zero_test_run" -ne 0 ]; then
	echo
	echo "run-module-tests.sh: the Go waves ran zero tests, so this run proves nothing."
	echo "run-module-tests.sh: no scheduled module reported a package that executed any test."
	echo "full logs: $logdir"
	keep_failed_logs=1
	fail=1
fi

# Assemble the ratchet's rows, now that every producer has finished, and write
# them where the caller asked. Only a green run writes the file — a partial
# measurement must not read as a complete one. No rows at all is a broken
# capture, not an empty measurement, so it fails loud either way.
if [ "$timing_enabled" -eq 1 ]; then
	row_files=()
	while IFS= read -r row_file; do
		[ -n "$row_file" ] && row_files+=("$row_file")
	done < <(ls "$timing_rows_dir"/*.rows 2>/dev/null | sort)
	# Publish atomically: write beside the destination and rename it into place.
	# A later --measured replay reads the destination, so a partial file there
	# would read as a complete but truncated measurement; the rename keeps the
	# file absent or whole. mktemp creates the temp file exclusively, so a
	# symlink planted at a predictable sibling path is neither followed nor
	# written through. The rename is rename(2) through python3 rather than `mv`:
	# rename(2) treats the destination as an exact filename and refuses a
	# directory atomically, while `mv` moves the temp file inside one and
	# reports success — no check-then-move can close that window. An export that
	# fails keeps the scratch holding the rows: they are the expensive part, and
	# cleanup would otherwise delete them and force another full run.
	if [ "$fail" -ne 0 ]; then
		:
	elif [ "${#row_files[@]}" -eq 0 ]; then
		printf 'run-module-tests.sh: the timing capture produced no rows; not writing %s\n' "$EVENER_GATE_TIMING_TSV" >&2
		fail=1
	elif ! timing_tmp="$(mktemp "${EVENER_GATE_TIMING_TSV}.tmp-XXXXXX")"; then
		keep_failed_logs=1
		printf 'run-module-tests.sh: could not create a temporary file beside %s\n' "$EVENER_GATE_TIMING_TSV" >&2
		printf 'run-module-tests.sh: the captured rows are retained in %s\n' "$logdir" >&2
		fail=1
	elif ! cat "${row_files[@]}" >"$timing_tmp"; then
		rm -f "$timing_tmp"
		keep_failed_logs=1
		printf 'run-module-tests.sh: could not write the timing rows to %s\n' "$EVENER_GATE_TIMING_TSV" >&2
		printf 'run-module-tests.sh: the captured rows are retained in %s\n' "$logdir" >&2
		fail=1
	elif ! python3 -c 'import os, sys; os.rename(sys.argv[1], sys.argv[2])' "$timing_tmp" "$EVENER_GATE_TIMING_TSV"; then
		rm -f "$timing_tmp"
		keep_failed_logs=1
		printf 'run-module-tests.sh: could not publish the timing rows to %s\n' "$EVENER_GATE_TIMING_TSV" >&2
		printf 'run-module-tests.sh: the captured rows are retained in %s\n' "$logdir" >&2
		fail=1
	fi
fi

normal_completion=1
exit "$fail"
