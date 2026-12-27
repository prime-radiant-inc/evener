#!/usr/bin/env bash
# fuzz-drive.sh — Plan 12 Phase A driver: generate REAL provider traffic and
# harvest it into the fuzz seed corpus.
#
# It runs a corpus of varied coding tasks through the real `evener` one-shot CLI
# against each configured provider, with the fuzz-corpus recorders on
# (EVENER_FUZZ_RECORD=1) and a shared staging state dir, then runs
# evener fuzz-harvest over that state dir to emit shape-scrubbed, gitleaks-gated
# seeds. Real inputs reach decoder/tool states that random generation never will.
#
# Each task runs in its own throwaway working directory (so the agent's file ops
# can't collide or escape), but all runs share one --state-dir so their
# recordings (canonical per-session API logs, transcripts, jobs, appwire/http frames) accumulate
# for a single harvest pass.
#
# This makes LIVE provider calls — it costs money and can rate-limit. Use the
# cheap models it defaults to, and run it on demand (not in CI). It is the
# corpus-refresh step the continuous loop (Plan 12 Phase E) drives.
#
# Usage:
#   scripts/fuzz/fuzz-drive.sh [options]
#
# Options:
#   --providers "p/m ..."  space/comma list of provider/model to drive
#                          (default: "kimi-anthropic/kimi-for-coding openai/gpt-5.4-mini")
#   --tasks-dir DIR        directory of prompt files, one task per file
#                          (default: fuzz/drive-tasks)
#   --runs N               cap total runs (default: every task x every provider)
#   --max-rounds N         per-run tool-round cap passed to evener (default: 30)
#   --effort LEVEL         reasoning effort passed to evener (default: low)
#   --per-task-timeout DUR wall-clock cap per run, `timeout` syntax (default: 180s)
#   --retries N            transient-failure (rate-limit) retries per run (default: 4)
#   --state-dir DIR        recordings and failed tasks' stderr (default: a fresh mktemp)
#   --no-harvest           drive only; skip the harvest pass
#   --pr                   after harvest, push a branch and open a PR with new
#                          seeds (default: inspect-first — stage on a branch, no
#                          push). The continuous loop passes --pr.
#   -h, --help             this help
#
# Binary overrides (advanced use):
#   EVENER_FUZZ_EVENER_BIN     evener binary       (default: built from ./cmd/evener)
#   EVENER_FUZZ_HARVEST_BIN  harvester binary  (default: go run ./cmd/evener-dev/bin fuzz-harvest)
#   EVENER_FUZZ_GH           gh binary         (default: gh)
#   EVENER_FUZZ_DRIVE_TIMEOUT timeout wrapper   (default: timeout)
#
# No automated test: an old attempt drove this script with a stubbed
# toolchain, which docs/developing-evener/testing.md's ban on faking the
# toolchain in a test rules out. This header is the living contract until
# the tool's port-on-touch moment.
set -uo pipefail

repo_root="$(cd "$(dirname "$0")/../.." && pwd)"

providers="${EVENER_FUZZ_DRIVE_PROVIDERS:-kimi-anthropic/kimi-for-coding openai/gpt-5.4-mini}"
tasks_dir="$repo_root/fuzz/drive-tasks"
runs_cap=0
max_rounds=30
effort="low"
per_task_timeout="180s"
retries=4
state_dir=""
do_harvest=1
do_pr=0

note() { printf '%s\n' "fuzz-drive: $*" >&2; }
die() { note "$*"; exit 2; }

while [ $# -gt 0 ]; do
	case "$1" in
		--providers) providers="$2"; shift 2 ;;
		--tasks-dir) tasks_dir="$2"; shift 2 ;;
		--runs) runs_cap="$2"; shift 2 ;;
		--max-rounds) max_rounds="$2"; shift 2 ;;
		--effort) effort="$2"; shift 2 ;;
		--per-task-timeout) per_task_timeout="$2"; shift 2 ;;
		--retries) retries="$2"; shift 2 ;;
		--state-dir) state_dir="$2"; shift 2 ;;
		--no-harvest) do_harvest=0; shift ;;
		--pr) do_pr=1; shift ;;
		-h|--help) sed -n '2,60p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
		*) die "unknown option: $1 (try --help)" ;;
	esac
done

# Normalize commas to spaces so --providers accepts either separator.
providers="${providers//,/ }"

evener_bin="${EVENER_FUZZ_EVENER_BIN:-}"
harvest_bin="${EVENER_FUZZ_HARVEST_BIN:-}"
gh="${EVENER_FUZZ_GH:-gh}"
# Backoff sleep is a seam so a caller (e.g. a future test) can make retries
# instant instead of paying the real delay.
sleep_cmd="${EVENER_FUZZ_DRIVE_SLEEP:-sleep}"
timeout_cmd="${EVENER_FUZZ_DRIVE_TIMEOUT:-timeout}"

# --- staging dirs ------------------------------------------------------------
if [ -z "$state_dir" ]; then
	state_dir="$(mktemp -d "${TMPDIR:-/tmp}/fuzz-drive-state.XXXXXX")" || die "cannot create state dir"
fi
mkdir -p "$state_dir" || die "cannot create state dir $state_dir"
state_dir="$(cd "$state_dir" && pwd -P)" || die "cannot resolve state dir"

[ -d "$tasks_dir" ] || die "tasks dir not found: $tasks_dir"
tasks=()
while IFS= read -r task_path; do
	tasks+=("$task_path")
done < <(find "$tasks_dir" -maxdepth 1 -type f \( -name '*.txt' -o -name '*.md' \) | sort)
[ "${#tasks[@]}" -gt 0 ] || die "no task files (*.txt/*.md) in $tasks_dir"

# Build evener once if not provided, so every run uses current code.
if [ -z "$evener_bin" ]; then
	evener_bin="$state_dir/evener"
	note "building evener -> $evener_bin"
	( cd "$repo_root" && go build -o "$evener_bin" ./cmd/evener ) || die "go build ./cmd/evener failed"
fi

# --- the drive loop ----------------------------------------------------------
source "$repo_root/scripts/lib/scratch-lib.sh" || exit 1
trap scratch_rm EXIT
total=0 ok=0 failed=0 skipped_provider=""
note "state dir: $state_dir"
note "providers: $providers"
note "tasks:     ${#tasks[@]} in $tasks_dir"

# transient_failure greps a run's stderr for rate-limit / overload / timeout
# signatures that warrant a backoff retry rather than skipping the task.
transient_failure() {
	grep -qiE 'rate.?limit|429|overloaded|too many requests|temporarily|timeout|deadline' "$1"
}

for pm in $providers; do
	# Skip a whole provider whose first run fails for a config/auth reason
	# (unknown instance, missing key) so a misconfigured provider doesn't abort
	# the corpus build for the others.
	provider_ok=-1
	for task_file in "${tasks[@]}"; do
		if [ "$runs_cap" -gt 0 ] && [ "$total" -ge "$runs_cap" ]; then break 2; fi
		total=$((total + 1))
		task="$(cat "$task_file")"
		scratch_dir work fuzz-drive-work
		# Keep the final failure log after the task workspace is reclaimed.
		err="$(mktemp "$state_dir/fuzz-drive.XXXXXX")" || die "cannot create task log"
		# A tiny scaffold gives read/edit/search tasks something to touch.
		# shellcheck disable=SC2154 # work is assigned by scratch_dir
		printf 'placeholder project for fuzz-drive task\n' >"$work/README.md"

		attempt=0 run_ok=0
		while :; do
			( cd "$work" && EVENER_FUZZ_RECORD=1 EVENER_STATE_DIR="$state_dir" \
				"$timeout_cmd" "$per_task_timeout" "$evener_bin" \
					--model "$pm" --max-rounds "$max_rounds" \
					--reasoning-effort "$effort" --verbose "$task" \
					>"$work/run.$attempt.out" 2>"$err" )
			rc=$?
			if [ "$rc" -eq 0 ]; then run_ok=1; break; fi
			if [ "$attempt" -lt "$retries" ] && transient_failure "$err"; then
				backoff=$((2 ** (attempt + 1)))
				note "[$pm] transient failure (rc=$rc), backoff ${backoff}s (attempt $((attempt + 1))/$retries)"
				"$sleep_cmd" "$backoff"
				attempt=$((attempt + 1))
				continue
			fi
			break
		done
		scratch_rm

		if [ "$run_ok" -eq 1 ]; then
			rm -f "$err"
			ok=$((ok + 1)); provider_ok=1
			note "[$pm] ok: $(basename "$task_file")"
		else
			failed=$((failed + 1))
			note "[$pm] FAILED: $(basename "$task_file") (rc=$rc) — see $err"
			if [ "$provider_ok" -eq -1 ]; then
				skipped_provider="$skipped_provider $pm"
				note "[$pm] first run failed and looks non-transient; skipping the rest of this provider"
				break
			fi
		fi
	done
done

note "drive complete: $total run(s), $ok ok, $failed failed"
[ -n "$skipped_provider" ] && note "skipped (config/auth):$skipped_provider"

# Record-size proxy for cost/volume (exact token accounting is in the run logs).
api_lines=0
while IFS= read -r -d '' f; do
	api_lines=$((api_lines + $(wc -l <"$f")))
done < <(find "$state_dir" -type f -path '*/sessions/*.api.jsonl' -print0)
[ "$api_lines" -gt 0 ] && note "recorded $api_lines line(s) in recursive sessions/*.api.jsonl"
for f in appwire-frames.jsonl hub-http.jsonl; do
	[ -f "$state_dir/$f" ] && note "recorded $(wc -l <"$state_dir/$f") line(s) in $f"
done

if [ "$ok" -eq 0 ]; then
	die "no successful runs — nothing recorded; not harvesting"
fi

# --- harvest -----------------------------------------------------------------
if [ "$do_harvest" -eq 0 ]; then
	note "skipping harvest (--no-harvest); recordings in $state_dir"
	exit 0
fi

note "harvesting $state_dir -> seeds under $repo_root"
harvest_log="$state_dir/harvest.log"
if [ -n "$harvest_bin" ]; then
	harvest_cmd=("$harvest_bin")
else
	harvest_cmd=(go run ./cmd/evener-dev/bin fuzz-harvest)
fi
if ! ( cd "$repo_root" && "${harvest_cmd[@]}" \
		--state-dir "$state_dir" --out-root "$repo_root" --log "$harvest_log" ); then
	die "harvest failed (gitleaks gate or error) — see $harvest_log; NOT opening a PR"
fi

# --- new seeds? --------------------------------------------------------------
new_seeds=()
while IFS= read -r seed_path; do
	new_seeds+=("$seed_path")
# -uall lists files inside untracked directories; without it a brand-new fuzz
# target dir collapses to one "?? dir/" line and its seeds are never staged.
done < <(cd "$repo_root" && git status --porcelain -uall | grep -E 'testdata/fuzz/' | awk '{print $NF}')
if [ "${#new_seeds[@]}" -eq 0 ]; then
	note "harvest added no new seeds (corpus already covers this traffic)"
	exit 0
fi
note "harvest staged ${#new_seeds[@]} new/changed seed file(s)"

# --- PR (inspect-first by default) -------------------------------------------
branch="fuzz/drive-corpus-$(cd "$repo_root" && git rev-parse --short HEAD)"
( cd "$repo_root" && git checkout -b "$branch" >/dev/null 2>&1 || git checkout "$branch" >/dev/null 2>&1
	git add -- "${new_seeds[@]}"
	git commit -q -m "test(fuzz): harvest real-traffic seeds from fuzz-drive

${#new_seeds[@]} shape-scrubbed seed(s) from live provider traffic across:
$providers
Gitleaks-gated by evener fuzz-harvest. Generated by scripts/fuzz/fuzz-drive.sh." )

if [ "$do_pr" -eq 0 ]; then
	note "staged ${#new_seeds[@]} seed(s) on branch $branch (inspect-first; pass --pr to push + open a PR)"
	exit 0
fi

if ! command -v "$gh" >/dev/null 2>&1; then
	note "gh unavailable; left ${#new_seeds[@]} seed(s) on local branch $branch (no push, no PR)"
	exit 0
fi
( cd "$repo_root" && git push -u origin "$branch" >/dev/null 2>&1 ) || { note "git push failed; left on $branch"; exit 0; }
url="$("$gh" pr create --base main --head "$branch" --label fuzz-corpus \
	--title "Harvest real-traffic fuzz seeds (fuzz-drive)" \
	--body "Shape-scrubbed, gitleaks-gated seeds harvested from live provider traffic by scripts/fuzz/fuzz-drive.sh." 2>/dev/null)" \
	&& note "opened PR: $url" || note "gh pr create failed; left on branch $branch"
