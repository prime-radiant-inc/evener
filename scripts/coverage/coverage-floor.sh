#!/usr/bin/env bash
# coverage-floor.sh — the repo's one coverage report: how much of each module
# (and the frontend) is exercised by ANY deterministic test.
#
# Per Go module it measures the UNION of the test track (the gate's Test/
# Example surface) and the fuzz track (committed seed-corpus replay under
# -tags evenerfuzz): each track alone understates, because the gate's
# -run '^(Test|Example)' filter excludes fuzz targets and whole families of
# behavioural checks live in `check*` functions only a tagged "program" target
# calls. The web row is the frontend's vitest line coverage.
#
# The union of the two Go profiles is counted by position via the Go covstmt
# primitive (`evener-dev dev covstmt`), so a block covered by either track counts
# once. Both tracks are measured against the module's OWN packages
# (go list ./...), not `./...` — under go.work that is a filesystem pattern
# matching every nested module too.
#
# A row prints a percentage only when every test it depends on finished and
# passed. A module where any package failed, timed out, did not build or wrote
# no coverage prints "not measured" with those packages named, and the run exits
# nonzero: a number that silently leaves out part of the suite reads as a real
# drop, or hides one.
#
# Usage:
#   scripts/coverage/coverage-floor.sh                     # measure + print
#   scripts/coverage/coverage-floor.sh --check             # ratchet: non-zero on a drop
#   scripts/coverage/coverage-floor.sh --bless             # raise floors to current %
#   scripts/coverage/coverage-floor.sh --modules "agent llm"
#   scripts/coverage/coverage-floor.sh --go-only | --web-only
#   scripts/coverage/coverage-floor.sh --tolerance 0.5     # wobble band (default 0.5pp)
#   scripts/coverage/coverage-floor.sh --timeout 30m       # go test -timeout per package (default 30m)
#
# Floors live in scripts/coverage/coverage-floors.txt ("<module|web> <pct>" per
# line), raised upward only. A partial --bless preserves every other row's
# floor, and the comment header is carried through so a hand-written note
# survives.
set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
floors_file="${EVENER_COVFLOORS:-$repo_root/scripts/coverage/coverage-floors.txt}"
modules=". agent llm auth envvars invariant identifier execsupport fuzz"
tolerance="0.5"
timeout="30m"
check=false
bless=false
go_only=false
web_only=false
while [ $# -gt 0 ]; do
	case "$1" in
		--modules) modules="$2"; shift 2 ;;
		--tolerance) tolerance="$2"; shift 2 ;;
		--timeout) timeout="$2"; shift 2 ;;
		--check) check=true; shift ;;
		--bless) bless=true; shift ;;
		--go-only) go_only=true; shift ;;
		--web-only) web_only=true; shift ;;
		-h|--help) awk 'NR==1{next} /^#/{sub(/^# ?/,""); print; next} {exit}' "${BASH_SOURCE[0]}"; exit 0 ;;
		*) echo "unknown flag: $1" >&2; exit 2 ;;
	esac
done
if $go_only && $web_only; then
	echo "--go-only and --web-only are mutually exclusive" >&2
	exit 2
fi

. "$(dirname "${BASH_SOURCE[0]}")/../lib/gate-surface-lib.sh"
# How this run reclaims the leftovers of its own earlier runs; no janitor does.
. "$(dirname "${BASH_SOURCE[0]}")/../lib/covscratch-lib.sh"

# stmt_counts PROFILES... — print "covered total" per profile, one line each.
# A thin wrapper over the Go covstmt primitive (internal/devtool/covstmt), so
# this script's counting is the counting the repo's Go tests pin — not a
# Python duplicate free to drift from it. One invocation counts every track
# at once; the alternative is one `go run` per profile, three per module.
stmt_counts() {
	( cd "$repo_root" && go run ./cmd/evener-dev/bin dev covstmt "$@" )
}

floor_for() { awk -v m="$1" '$1==m {print $2}' "$floors_file" 2>/dev/null; }
measured_for() { awk -v m="$1" '$1==m {print $2}' "$measured_file" 2>/dev/null; }
# The parentheses are load-bearing: without them awk parses `t>0` inside printf's
# argument list as a redirection to a file named "0".
pct_of() { awk -v c="$1" -v t="$2" 'BEGIN{printf "%.1f", (t > 0 ? 100 * c / t : 0)}'; }

# not_measured ROW WHY — report a row that has no number. It fails the run
# whether or not the row has a floor: a caller that reads only the exit code
# must not take a table with a hole in it for a complete one.
not_measured() {
	printf '%-10s %s\n' "$1" "not measured: $2"
	fail=1
}

# run_track MODULE NAME PROFILE GO_TEST_ARGS... — run one coverage track over
# MODULE's packages, listed one per line in $pkg_file. On anything short of a
# complete profile it reports the row as not measured and returns nonzero.
#
# go test's exit code alone does not prove the profile is complete: a test
# binary that exits 0 early (a TestMain that calls os.Exit(0)) is reported "ok"
# although it wrote no coverage. A finished package's line always carries its
# coverage figure, so a listed package without one is missing from the profile.
run_track() {
	local module="$1" name="$2" profile="$3" log status missing
	shift 3
	log="$profile.log"
	( cd "$repo_root/$module" && go test -count=1 -timeout "$timeout" -coverpkg="$(paste -sd, - <"$pkg_file")" \
		-coverprofile="$profile" "$@" ./... ) >"$log" 2>&1
	status=$?
	missing="$(awk -F'\t' 'NR==FNR { if (/\tcoverage: /) done[$2]=1; next } !($1 in done)' "$log" "$pkg_file" | paste -sd' ' -)"
	[ "$status" -eq 0 ] && [ -z "$missing" ] && return 0
	not_measured "$module" "$name track incomplete in ${missing:-go test itself} (log: $log)"
	return 1
}

# An explicit path under TMPDIR, not `mktemp -t`: macOS's mktemp ignores TMPDIR
# for -t and uses the Darwin per-user temp directory instead, which put every
# run's scratch outside the dev-tooling wave's per-suite isolation — and so
# outside the leftover check that is supposed to catch exactly this.
tmpbase=${TMPDIR:-/tmp}
# Reclaim what earlier runs of THIS script abandoned here, before taking a name
# of our own: a SIGKILLed run never reached its trap, and a failed run kept its
# scratch on purpose. Nothing else sweeps either. See covscratch-lib.sh.
reclaim_own_scratch "$tmpbase" evener-covfloor
# The name is chosen and the trap armed BEFORE the directory exists; see
# covscratch-lib.sh for the signal window this closes. $$ is unique among
# live processes, so concurrent runs cannot collide. A failed mkdir means a
# stale same-pid leftover this run does not own, so the trap is disarmed before
# exiting rather than deleting it.
work_dir="${tmpbase%/}/evener-covfloor.$$"
fail=0
# A clean run leaves nothing behind; a failed one keeps the profiles and logs,
# because the failure line printed their path.
cleanup_work() { [ "$fail" -eq 0 ] && rm -rf "$work_dir"; }
trap cleanup_work EXIT
mkdir "$work_dir" || { trap - EXIT; echo "coverage-floor: scratch $work_dir already exists or cannot be created" >&2; exit 1; }
measured_file="$work_dir/measured.txt"
: >"$measured_file"

printf '%-10s %10s %10s %8s %8s %8s %8s\n' "module" "covered" "total" "union%" "test%" "fuzz%" "floor"
if ! $web_only; then
for m in $modules; do
	[ -f "$repo_root/$m/go.mod" ] || { not_measured "$m" "no module exists at $m"; continue; }
	name="$m"
	[ "$name" = "." ] && name="root"
	base="$work_dir/$(printf '%s' "$name" | tr / _)"

	pkg_file="$base.packages"
	if ! ( cd "$repo_root/$m" && go list ./... ) >"$pkg_file" 2>"$pkg_file.log"; then
		not_measured "$m" "cannot list packages (log: $pkg_file.log)"
		continue
	fi

	# The gate's own selection, so a daemon or deploy test the gate leaves to its
	# own lane cannot take the row down with it. -short everywhere except the
	# root module, mirroring run-module-tests.sh under ROOT_FULL=1.
	short=()
	[ "$m" = "." ] || short=(-short)
	run_track "$m" test "$base.test.cov" ${short[@]+"${short[@]}"} -run "$GATE_TEST_RUN" \
		-skip "$(gate_shard_skip "$GATE_FUZZ_TEST_SKIP" "$GATE_HUB_INTEGRATION_RUN")" || continue
	# The fuzz track replays committed seed corpora only: `go test` without
	# -fuzz runs each target's seeds as ordinary subtests, which is deterministic
	# and is what make fuzz gates on.
	run_track "$m" fuzz "$base.fuzz.cov" -tags evenerfuzz -run '^Fuzz' || continue

	read -r tc tt fc ft < <(stmt_counts "$base.test.cov" "$base.fuzz.cov" | tr '\n' ' ')
	read -r uc ut < <(stmt_counts --union "$base.test.cov" "$base.fuzz.cov")
	[ "${ut:-0}" -gt 0 ] || { not_measured "$m" "its profiles counted no statements"; continue; }

	# A union denominator above both tracks means some block was counted twice
	# because the two builds split it differently. A handful is expected and
	# harmless: under -tags evenerfuzz invariant.Hold becomes a real call, which
	# re-splits the blocks around it (8 statements in 33141 for the root module).
	# A MATERIAL divergence is a different basis, and its percentage would be
	# meaningless, so that still fails rather than being quietly reported.
	larger="$tt"
	[ "$ft" -gt "$larger" ] && larger="$ft"
	excess=$(( ut - larger ))
	variance=""
	if [ "$excess" -gt 0 ]; then
		if [ "$excess" -gt $(( larger / 100 )) ]; then
			not_measured "$m" "boundary mismatch: union counts $ut statements vs $tt test / $ft fuzz"
			continue
		fi
		variance="  (+$excess boundary-variant)"
	fi

	pct="$(pct_of "$uc" "$ut")"
	echo "$m $pct" >>"$measured_file"
	floor="$(floor_for "$m")"
	printf '%-10s %10d %10d %7s%% %7s%% %7s%% %7s%s\n' \
		"$m" "$uc" "$ut" "$pct" "$(pct_of "$tc" "$tt")" "$(pct_of "$fc" "$ft")" "${floor:-—}" "$variance"

	if $check && [ -n "$floor" ]; then
		if [ "$(awk -v p="$pct" -v f="$floor" -v tol="$tolerance" 'BEGIN{print (p < f - tol) ? 1 : 0}')" = "1" ]; then
			echo "    REGRESSION: $m union coverage ${pct}% < floor ${floor}% (tolerance ${tolerance}pp)" >&2
			fail=1
		fi
	fi
done
fi

# The web row: the frontend's vitest line coverage, one total figure. The
# vitest config names the whole src/ tree in coverage.include, so a file no
# test ever loads counts as 0% instead of vanishing from the report.
if ! $go_only; then
	frontend="$repo_root/cmd/evener-hub/frontend"
	summary="$frontend/coverage/coverage-summary.json"
	# Delete the previous report before measuring, so a summary present after a
	# passing run is this run's.
	rm -f "$summary"
	if [ ! -d "$frontend" ]; then
		not_measured "web" "no frontend exists at $frontend"
	elif ! ( cd "$frontend" && npm run test:coverage ) >"$work_dir/web.log" 2>&1 || [ ! -f "$summary" ]; then
		not_measured "web" "suite failed (log: $work_dir/web.log)"
	else
		web_pct="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("%.1f" % d["total"]["lines"]["pct"])' "$summary")"
		echo "web $web_pct" >>"$measured_file"
		floor="$(floor_for "web")"
		printf '%-10s %19s %7s%% %17s %7s\n' "web" "—" "$web_pct" "" "${floor:-—}"
		if $check && [ -n "$floor" ]; then
			if [ "$(awk -v p="$web_pct" -v f="$floor" -v tol="$tolerance" 'BEGIN{print (p < f - tol) ? 1 : 0}')" = "1" ]; then
				echo "    REGRESSION: web line coverage ${web_pct}% < floor ${floor}% (tolerance ${tolerance}pp)" >&2
				fail=1
			fi
		fi
	fi
fi

if $bless; then
	tmp="$(mktemp "${TMPDIR:-/tmp}/evener-floors.XXXXXX")"
	{
		if grep -q '^#' "$floors_file" 2>/dev/null; then
			awk '/^#/{print; next} {exit}' "$floors_file"
		else
			echo "# Union (test track + fuzz track) whole-module statement-coverage floors, plus the frontend line-coverage row."
			echo "# Managed by scripts/coverage/coverage-floor.sh --bless. Raised upward only;"
			echo "# a downward reset (basis change, not a regression) is a hand edit."
		fi
		{ printf '%s\n' $modules; printf 'web\n'; awk '!/^#/ && NF {print $1}' "$floors_file" 2>/dev/null; } | sort -u | while read -r m; do
			[ -n "$m" ] || continue
			cur="$(measured_for "$m")"; old="$(floor_for "$m")"; keep="$cur"
			[ -n "$old" ] && keep="$(awk -v a="$old" -v b="${cur:-0}" 'BEGIN{print (a>b)?a:b}')"
			[ -n "$keep" ] && echo "$m $keep"
		done
	} >"$tmp"
	mv "$tmp" "$floors_file"
	echo "blessed floors -> $floors_file"
fi

exit $fail
