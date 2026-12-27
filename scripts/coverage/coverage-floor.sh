#!/usr/bin/env bash
# coverage-floor.sh — the repo's one coverage report: how much of each area of
# the product its deterministic tests exercise, one row per area.
#
# Usage:
#   scripts/coverage/coverage-floor.sh                     # measure + print
#   scripts/coverage/coverage-floor.sh --area "agent web"  # only these areas
#   scripts/coverage/coverage-floor.sh --check             # non-zero when a row is below its floor
#   scripts/coverage/coverage-floor.sh --bless             # raise floors to current %
#   scripts/coverage/coverage-floor.sh --tolerance 0.5     # wobble band (default 0.5pp)
#   scripts/coverage/coverage-floor.sh --timeout 30m       # go test -timeout per package (default 30m)
#   scripts/coverage/coverage-floor.sh --measure DIR --modules "agent"
#                                                          # run these modules' tests, keep the results in DIR
#   scripts/coverage/coverage-floor.sh --report DIR        # print the rows from DIR, running no tests
#   scripts/coverage/coverage-floor.sh --status-line FILE  # also write the numbers as one line to FILE
#   scripts/coverage/coverage-floor.sh --unmeasured-count FILE
#                                                          # also write the count of unmeasured areas to FILE
#   scripts/coverage/coverage-floor.sh --modules "agent llm" --areas-file FILE
#                                                          # another set of modules and areas
#
# --measure and --report split one report over several machines: each measures
# some modules, and the directory their results are gathered in is reported once.
# A module whose results never arrived counts as an incomplete run.
#
# Areas. scripts/coverage/coverage-areas.txt says which area each Go package
# counts in, and which packages (dev tools, test helpers) count in none. The
# frontend's report splits by path into web, one row per directory under src,
# and client, the shared TypeScript package. ios-kit is the Swift in EvenerKit
# without the generated wire types; its tests run on a Mac only.
#
# Columns. "tests" is the headline: statement coverage (line coverage for web,
# client and ios-kit) by the ordinary test track, the gate's Test/Example surface.
# "+fuzz" adds the committed seed corpora replayed under -tags evenerfuzz.
# Counting is by position through `evener-dev dev covstmt`, so a statement
# several runs reach counts once.
#
# Credit crosses modules. Each module's run instruments its own packages and
# every workspace package its tests link, so a root test that reaches agent code
# covers it. An area therefore needs every module that can reach it: --area
# agent runs the root module too.
#
# A row prints a percentage only when every test it depends on finished and
# passed. When a package failed, timed out, did not build or wrote no coverage,
# the areas its module reaches print "not measured" and the run exits nonzero: a
# number that silently leaves out part of the suite reads as a real drop, or
# hides one.
#
# Floors live in scripts/coverage/coverage-floors.txt ("<area> <pct>" per line,
# the "tests" column), raised upward only. A partial --bless preserves every
# other row's floor, and the comment header is carried through so a hand-written
# note survives.
set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
floors_file="${EVENER_COVFLOORS:-$repo_root/scripts/coverage/coverage-floors.txt}"
areas_file="$repo_root/scripts/coverage/coverage-areas.txt"
modules=""
only=""
tolerance="0.5"
timeout="30m"
check=false
bless=false
measure_dir=""
report_dir=""
status_line=""
unmeasured_file=""
while [ $# -gt 0 ]; do
	case "$1" in
		--area) only="$2"; shift 2 ;;
		--modules) modules="$2"; shift 2 ;;
		--areas-file) areas_file="$2"; shift 2 ;;
		--tolerance) tolerance="$2"; shift 2 ;;
		--timeout) timeout="$2"; shift 2 ;;
		--measure) measure_dir="$2"; shift 2 ;;
		--report) report_dir="$2"; shift 2 ;;
		--status-line) status_line="$2"; shift 2 ;;
		--unmeasured-count) unmeasured_file="$2"; shift 2 ;;
		--check) check=true; shift ;;
		--bless) bless=true; shift ;;
		-h|--help) awk 'NR==1{next} /^#/{sub(/^# ?/,""); print; next} {exit}' "${BASH_SOURCE[0]}"; exit 0 ;;
		*) echo "unknown flag: $1" >&2; exit 2 ;;
	esac
done
if [ -n "$measure_dir" ] && [ -n "$report_dir" ]; then
	echo "--measure and --report are mutually exclusive" >&2
	exit 2
fi

# The Swift package's tests run on a Mac only. Elsewhere a run of everything
# leaves the row out, so its exit code still speaks for the rows it can measure;
# --report prints the row from what a Mac measured.
ios_kit="ios-kit"
if [ "$(uname)" != Darwin ] && [ -z "$only$modules$report_dir" ]; then
	ios_kit=""
fi
# "web" is the frontend, which also covers the shared client, and "ios-kit" the
# Swift package.
modules="${modules:-. agent llm auth envvars invariant identifier execsupport web $ios_kit}"

go_areas="$(awk '{sub(/#.*/, "")} NF && $1 != "-" && !seen[$1]++ {print $1}' "$areas_file")"
all_areas="$go_areas web client $ios_kit"
for area in $only; do
	case " $(echo $all_areas) " in
		*" $area "*) ;;
		*) echo "unknown area: $area (known: $(echo $all_areas))" >&2; exit 2 ;;
	esac
done
# wanted AREA — whether this run reports AREA.
wanted() { [ -z "$only" ] || case " $only " in *" $1 "*) true ;; *) false ;; esac; }

. "$(dirname "${BASH_SOURCE[0]}")/../lib/gate-surface-lib.sh"
# How this run reclaims the leftovers of its own earlier runs; no janitor does.
. "$(dirname "${BASH_SOURCE[0]}")/../lib/covscratch-lib.sh"

covstmt() { ( cd "$repo_root" && go run ./cmd/evener-dev/bin dev covstmt "$@" ); }

floor_for() { awk -v m="$1" '$1==m {print $2}' "$floors_file" 2>/dev/null; }
measured_for() { awk -v m="$1" '$1==m {print $2}' "$measured_file" 2>/dev/null; }
# The parentheses are load-bearing: without them awk parses `t>0` inside printf's
# argument list as a redirection to a file named "0".
pct_of() { awk -v c="$1" -v t="$2" 'BEGIN{printf "%.1f", (t > 0 ? 100 * c / t : 0)}'; }

# by_area — replace the import path that starts each stdin line with its area:
# the longest path prefix coverage-areas.txt lists. A package under no prefix
# goes to an area named "?", which report_go refuses.
by_area() {
	awk 'NR==FNR { sub(/#.*/, ""); if (NF) area[$2]=$1; next }
		{ p=$1; while (!(p in area) && sub(/\/[^\/]*$/, "", p)); $1=(p in area) ? area[p] : "?"; print }' "$areas_file" -
}

# not_measured ROW WHY — report a row that has no number. It fails the run
# whether or not the row has a floor: a caller that reads only the exit code
# must not take a table with a hole in it for a complete one.
not_measured() {
	printf '%-22s %s\n' "$1" "not measured: $2"
	fail=1
}

# print_row ROW COVERED TOTAL UNION% — print one measured row, record it for
# --bless, and hold it to its floor under --check.
print_row() {
	local pct floor
	pct="$(pct_of "$2" "$3")"
	floor="$(floor_for "$1")"
	echo "$1 $pct" >>"$measured_file"
	printf '%-22s %10d %10d %7s%% %8s %7s\n' "$1" "$2" "$3" "$pct" "$4" "${floor:-—}"
	if $check && [ -n "$floor" ] && awk -v p="$pct" -v f="$floor" -v tol="$tolerance" 'BEGIN{exit !(p < f - tol)}'; then
		echo "    REGRESSION: $1 coverage ${pct}% < floor ${floor}% (tolerance ${tolerance}pp)" >&2
		fail=1
	fi
}

# module_file MODULE — the path stem of MODULE's files in the scratch directory.
module_file() {
	local name="$1"
	[ "$name" = "." ] && name="root"
	printf '%s/%s' "$work_dir" "$(printf '%s' "$name" | tr / _)"
}

# list_packages MODULE — write MODULE's own packages to .packages, and those
# plus every workspace package its tests link to .instrumented.
list_packages() {
	local base
	base="$(module_file "$1")"
	( cd "$repo_root/$1" && go list ./... ) >"$base.packages" 2>"$base.list.log" &&
		( cd "$repo_root/$1" && go list -deps -test -f '{{with .Module}}{{if .Main}}{{$.ImportPath}}{{end}}{{end}}' ./... ) \
			>"$base.deps" 2>>"$base.list.log" &&
		{ cat "$base.packages"; grep -v '\.test\(\]\)\{0,1\}$' "$base.deps"; } | sort -u >"$base.instrumented"
}

# incomplete MODULE WHY — record why MODULE's run gives no number, for the rows
# that needed it.
incomplete() {
	local base
	base="$(module_file "$1")"
	echo "$2" >"$base.incomplete"
	echo "$(basename "$base"): $2 (logs: $base.*log)" >&2
	fail=1
}

# run_track MODULE NAME GO_TEST_ARGS... — run one coverage track over MODULE's
# packages. It leaves MODULE's .NAME.cov only when the profile is complete, so
# the file's presence is what a row relies on. Otherwise it records which
# packages are missing and returns nonzero.
#
# go test's exit code alone does not prove the profile is complete: a test
# binary that exits 0 early (a TestMain that calls os.Exit(0)) is reported "ok"
# although it wrote no coverage. A finished package's line always carries its
# coverage figure, so a listed package without one is missing from the profile.
run_track() {
	local module="$1" name="$2" base log status missing
	base="$(module_file "$module")"
	log="$base.$name.log"
	shift 2
	( cd "$repo_root/$module" && go test -count=1 -timeout "$timeout" -coverpkg="$(paste -sd, - <"$base.instrumented")" \
		-coverprofile="$base.$name.raw" "$@" ./... ) >"$log" 2>&1
	status=$?
	missing="$(awk -F'\t' 'NR==FNR { if (/\tcoverage: /) done[$2]=1; next } !($1 in done)' "$log" "$base.packages" | paste -sd' ' -)"
	if [ "$status" -ne 0 ] || [ -n "$missing" ]; then
		# A dependency that does not build can take every package with it.
		[ "$(wc -w <<<"$missing")" -le 5 ] || missing="$(cut -d' ' -f1-5 <<<"$missing") and others"
		incomplete "$module" "$name track incomplete in ${missing:-go test itself}"
		return 1
	fi
	# Every test binary writes a line for every instrumented block, so the raw
	# profile repeats itself once per package.
	awk '!seen[$0]++' "$base.$name.raw" >"$base.$name.unique" && rm -f "$base.$name.raw" &&
		mv "$base.$name.unique" "$base.$name.cov"
}

# measure_module MODULE — run both tracks. The test track takes the gate's own
# selection, so a daemon or deploy test the gate leaves to its own lane cannot
# take a row down with it. -short everywhere except the root module, mirroring
# run-module-tests.sh under ROOT_FULL=1. The fuzz track replays committed seed
# corpora only: `go test` without -fuzz runs each target's seeds as ordinary
# subtests, which is deterministic and is what make fuzz gates on.
measure_module() {
	local short=()
	[ "$1" = "." ] || short=(-short)
	run_track "$1" test ${short[@]+"${short[@]}"} -run "$GATE_TEST_RUN" \
		-skip "$(gate_shard_skip "$GATE_FUZZ_TEST_SKIP" "$GATE_HUB_INTEGRATION_RUN")" &&
		run_track "$1" fuzz -tags evenerfuzz -run '^Fuzz'
}

# measure_web — run the frontend's vitest coverage and keep its per-file summary.
measure_web() {
	local frontend="$repo_root/cmd/evener-hub/frontend"
	local summary="$frontend/coverage/coverage-summary.json"
	# Delete the previous report before measuring, so a summary present after a
	# passing run is this run's.
	rm -f "$summary"
	( cd "$frontend" && npm run test:coverage ) >"$work_dir/web.log" 2>&1 &&
		cp "$summary" "$work_dir/web.json" || incomplete web "the frontend's coverage run failed"
}

# measure_ios_kit — run the Swift package's tests and keep their JSON report.
measure_ios_kit() {
	"$repo_root/ios/scripts/test-kit.sh" --coverage "$work_dir/ios-kit.json" >"$work_dir/ios-kit.log" 2>&1 ||
		incomplete ios-kit "the Swift package's coverage run failed"
}

# module_complete MODULE — whether MODULE's whole measurement is present.
module_complete() {
	local base
	base="$(module_file "$1")"
	[ ! -f "$base.incomplete" ] || return 1
	case "$1" in
		web|ios-kit) [ -f "$base.json" ] ;;
		*) [ -f "$base.test.cov" ] && [ -f "$base.fuzz.cov" ] ;;
	esac
}

# find_reach — write an "area module" line to $reach for every area a module's
# run can cover.
find_reach() {
	local m base
	: >"$reach"
	for m in $modules; do
		case "$m" in
			web) printf '%s web\n' web client >>"$reach"; continue ;;
			ios-kit) echo "ios-kit ios-kit" >>"$reach"; continue ;;
		esac
		base="$(module_file "$m")"
		if ! list_packages "$m"; then
			echo "coverage-floor: cannot list the packages of module $m (log: $base.list.log)" >&2
			return 1
		fi
		by_area <"$base.instrumented" | sort -u | sed "s|\$| $m|" >>"$reach"
	done
	if grep -q '^?' "$reach"; then
		echo "coverage-floor: a package is under no prefix in $areas_file" >&2
		return 1
	fi
}

# measure — run every module that reaches a wanted area. Results an earlier
# --measure left for a module go first, so a run that fails cannot leave them to
# be reported as its own.
measure() {
	local m area base
	for m in $modules; do
		for area in $all_areas; do
			if wanted "$area" && grep -qxF "$area $m" "$reach"; then
				base="$(module_file "$m")"
				rm -f "$base.test.cov" "$base.fuzz.cov" "$base.json" "$base.incomplete"
				case "$m" in
					web) measure_web ;;
					ios-kit) measure_ios_kit ;;
					*) measure_module "$m" ;;
				esac
				break
			fi
		done
	done
}

# web_counts — print "ROW covered total" lines from the frontend's summary: web,
# one row per directory under src, and client for the package outside it. The
# vitest config names the whole src/ tree in coverage.include, so a file no test
# ever loads counts as 0% instead of vanishing from the report.
web_counts() {
	python3 - "$work_dir/web.json" <<'PY'
import collections, json, sys
rows = collections.defaultdict(lambda: [0, 0])
for path, entry in json.load(open(sys.argv[1])).items():
    if path == "total":
        continue
    _, src, rest = path.partition("/cmd/evener-hub/frontend/src/")
    top, slash, _ = rest.partition("/")
    for row in ["web", "web/" + (top if slash else ".")] if src else ["client"]:
        rows[row][0] += entry["lines"]["covered"]
        rows[row][1] += entry["lines"]["total"]
for row in sorted(rows, key=lambda r: (r == "client", r)):
    print(row, *rows[row])
PY
}

# ios_kit_counts — print the "ios-kit covered total" line from the Swift report,
# which also lists the tests and the package's dependencies. A source target
# with no file in the report means a test binary is missing from it.
ios_kit_counts() {
	python3 - "$work_dir/ios-kit.json" "$repo_root/ios/Packages/EvenerKit/Sources" <<'PY'
import json, pathlib, sys
missing = {f.relative_to(sys.argv[2]).parts[0] for f in pathlib.Path(sys.argv[2]).rglob("*.swift")}
covered = total = 0
for file in json.load(open(sys.argv[1]))["data"][0]["files"]:
    name = file["filename"]
    _, source, path = name.partition("/ios/Packages/EvenerKit/Sources/")
    if source and name.endswith(".swift"):
        missing.discard(path.partition("/")[0])
    if source and "/Generated/" not in path and name.endswith(".swift"):
        covered += file["summary"]["lines"]["covered"]
        total += file["summary"]["lines"]["count"]
if missing:
    sys.exit("no coverage for " + " ".join(sorted(missing)))
print("ios-kit", covered, total)
PY
}

# report — print the wanted areas' rows from the complete measurements.
report() {
	local m area row tc tt uc ut holes test_profiles=() profiles=()
	for m in $modules; do
		case "$m" in web|ios-kit) continue ;; esac
		if module_complete "$m"; then
			test_profiles+=("$(module_file "$m").test.cov")
			profiles+=("$(module_file "$m").test.cov" "$(module_file "$m").fuzz.cov")
		fi
	done
	: >"$work_dir/tests.rows"
	: >"$work_dir/union.rows"
	if [ "${#profiles[@]}" -gt 0 ]; then
		covstmt --packages "${test_profiles[@]}" | by_area >"$work_dir/tests.rows" &&
			covstmt --packages "${profiles[@]}" | by_area >"$work_dir/union.rows" || {
			echo "coverage-floor: cannot count the profiles in $work_dir" >&2
			return 1
		}
	fi
	if module_complete web && ! web_counts >>"$work_dir/tests.rows"; then
		echo "coverage-floor: cannot read $work_dir/web.json" >&2
		return 1
	fi
	if module_complete ios-kit && ! ios_kit_counts >>"$work_dir/tests.rows"; then
		incomplete ios-kit "its report does not cover the whole package"
	fi

	for area in $all_areas; do
		wanted "$area" || continue
		holes=""
		for m in $modules; do
			grep -qxF "$area $m" "$reach" && ! module_complete "$m" || continue
			row="$(module_file "$m")"
			holes="$holes${holes:+; }$(basename "$row"): $(cat "$row.incomplete" 2>/dev/null || echo "no measurement")"
		done
		if [ -n "$holes" ]; then
			not_measured "$area" "$holes"
			continue
		fi
		grep -q "^$area " "$work_dir/tests.rows" || not_measured "$area" "its measurements counted nothing"
		# One line per row, and more than one only for an area with parts.
		while read -r row tc tt; do
			read -r uc ut < <(awk -v a="$row" '$1==a {c+=$2; t+=$3} END {print c+0, t+0}' "$work_dir/union.rows")
			if [ "$ut" -eq 0 ]; then
				print_row "$row" "$tc" "$tt" "—"
			# The evenerfuzz build splits a handful of blocks differently, because
			# invariant.Hold becomes a real call there, so the union counts slightly
			# more statements than the test track. A material difference is another
			# basis, and its percentage would be meaningless.
			elif [ $(( ut - tt )) -gt $(( tt / 100 )) ]; then
				not_measured "$row" "the union counts $ut statements against $tt in the test track"
			else
				print_row "$row" "$tc" "$tt" "$(pct_of "$uc" "$ut")%"
			fi
		done < <(awk -v a="$area" '$1==a || index($1, a "/")==1 { if (!($1 in t)) order[++n]=$1; c[$1]+=$2; t[$1]+=$3 }
			END { for (i=1; i<=n; i++) print order[i], c[order[i]], t[order[i]] }' "$work_dir/tests.rows")
	done
}

fail=0
if [ -n "$measure_dir$report_dir" ]; then
	# The caller owns this directory, so nothing here deletes it.
	work_dir="$(mkdir -p "$measure_dir$report_dir" && CDPATH='' cd -- "$measure_dir$report_dir" && pwd)" || exit 1
else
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
	# A clean run leaves nothing behind; a failed one keeps the profiles and logs,
	# because the failure line printed their path.
	cleanup_work() { [ "$fail" -eq 0 ] && rm -rf "$work_dir"; }
	trap cleanup_work EXIT
	mkdir "$work_dir" || { trap - EXIT; echo "coverage-floor: scratch $work_dir already exists or cannot be created" >&2; exit 1; }
fi
measured_file="$work_dir/measured.txt"
reach="$work_dir/reach"
: >"$measured_file"

reachable=true
find_reach || reachable=false
if $reachable && [ -z "$report_dir" ]; then
	measure
fi
if [ -n "$measure_dir" ]; then
	$reachable || fail=1
	exit $fail
fi
printf '%-22s %10s %10s %8s %8s %7s\n' "area" "covered" "total" "tests" "+fuzz" "floor"
if $reachable; then
	report || fail=1
else
	for area in $all_areas; do
		wanted "$area" && not_measured "$area" "the packages of a module could not be listed"
	done
fi
if [ -z "$only" ]; then
	echo "Not measured by any tool yet: native, ios-ui."
	[ -n "$ios_kit" ] || echo "Not measured here: ios-kit, which needs a Mac."
fi

if [ -n "$status_line$unmeasured_file" ]; then
	line=""
	unmeasured=0
	for area in $all_areas; do
		if wanted "$area"; then
			pct="$(measured_for "$area")"
			[ -n "$pct" ] || unmeasured=$((unmeasured + 1))
			line="$line${line:+, }$area ${pct:-n/a}"
		fi
	done
	# A GitHub commit status description holds 140 characters.
	[ -z "$status_line" ] || printf '%.140s\n' "$line" >"$status_line"
	[ -z "$unmeasured_file" ] || printf '%d\n' "$unmeasured" >"$unmeasured_file"
fi

if $bless; then
	tmp="$(mktemp "${TMPDIR:-/tmp}/evener-floors.XXXXXX")"
	{
		if grep -q '^#' "$floors_file" 2>/dev/null; then
			awk '/^#/{print; next} {exit}' "$floors_file"
		else
			echo "# Coverage floors per area: the \"tests\" column of make coverage."
			echo "# Managed by scripts/coverage/coverage-floor.sh --bless. Raised upward only;"
			echo "# a downward reset (basis change, not a regression) is a hand edit."
		fi
		{ printf '%s\n' $all_areas; awk '!/^#/ && NF {print $1}' "$floors_file" 2>/dev/null; } | sort -u | while read -r m; do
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
