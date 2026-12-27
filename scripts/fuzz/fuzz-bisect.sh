#!/usr/bin/env bash
# fuzz-bisect.sh — find the commit that introduced a fuzz crasher (roadmap 8.5,
# continuous infra: regression bisection). Given a saved Go fuzz corpus file
# that reproduces a crash and a known-good ref, it drives `git bisect run` to
# pinpoint the first bad commit, replaying that one corpus entry at each step.
#
# Usage:
#   scripts/fuzz/fuzz-bisect.sh --target MODULE:FUZZNAME --crasher FILE --good REF [--bad REF]
#     --target   the registry entry "module:FuzzName" whose corpus entry crashes
#                (one of `scripts/fuzz/run-fuzz.sh --list`, native targets only).
#     --crasher  path to the Go fuzz corpus file (begins "go test fuzz v1") that
#                reproduces the crash — typically the file the toolchain saved
#                under testdata/fuzz/<FuzzName>/ when it found the crasher.
#     --good     a ref (commit/tag/branch) where the crasher does NOT reproduce.
#     --bad      a ref where it DOES reproduce (default: HEAD).
#
# It first confirms the crash reproduces at --bad and not at --good (bisection
# is meaningless without that bracket), then bisects. A commit where the target
# does not build, or does not yet exist, is skipped rather than misjudged. The
# working tree is restored (git bisect reset) on exit.
#
# Env seams (defaults are production; used by the self-test):
#   EVENER_FUZZ_REPO_ROOT  repo root (default: the parent of this script's dir)
#   EVENER_FUZZ_RUNNER     the registry source (default: scripts/fuzz/run-fuzz.sh)
#   EVENER_FUZZ_GO         the go toolchain     (default: go)
#   EVENER_FUZZ_TAGS       build tags for replay (default: evenerfuzz)
set -uo pipefail

repo_root="${EVENER_FUZZ_REPO_ROOT:-$(cd "$(dirname "$0")/../.." && pwd)}"
runner="${EVENER_FUZZ_RUNNER:-$repo_root/scripts/fuzz/run-fuzz.sh}"
go_bin="${EVENER_FUZZ_GO:-go}"
tags="${EVENER_FUZZ_TAGS:-evenerfuzz}"

target=""
crasher=""
good=""
bad="HEAD"

while [ $# -gt 0 ]; do
	case "$1" in
		--target) target="$2"; shift 2 ;;
		--target=*) target="${1#*=}"; shift ;;
		--crasher) crasher="$2"; shift 2 ;;
		--crasher=*) crasher="${1#*=}"; shift ;;
		--good) good="$2"; shift 2 ;;
		--good=*) good="${1#*=}"; shift ;;
		--bad) bad="$2"; shift 2 ;;
		--bad=*) bad="${1#*=}"; shift ;;
		-h|--help) sed -n '2,26p' "$0"; exit 0 ;;
		*) echo "fuzz-bisect: unexpected argument $1" >&2; exit 2 ;;
	esac
done

[ -n "$target" ]  || { echo "fuzz-bisect: --target is required" >&2; exit 2; }
[ -n "$crasher" ] || { echo "fuzz-bisect: --crasher is required" >&2; exit 2; }
[ -n "$good" ]    || { echo "fuzz-bisect: --good is required" >&2; exit 2; }
[ -f "$crasher" ] || { echo "fuzz-bisect: crasher file not found: $crasher" >&2; exit 2; }
if ! grep -q '^go test fuzz v1' < <(head -n1 "$crasher"); then
	echo "fuzz-bisect: --crasher is not a Go fuzz corpus file (expected a 'go test fuzz v1' header)" >&2
	exit 2
fi

# Resolve the module, package and fuzz target while the registry exists.
module="" pkg="" name=""
while IFS=: read -r tag m p n _rest; do
	[ "$tag" = native ] || continue
	if [ "$m:$n" = "$target" ]; then module="$m"; pkg="$p"; name="$n"; break; fi
done < <(bash "$runner" --list)
[ -n "$name" ] || { echo "fuzz-bisect: no native target '$target' in the registry" >&2; exit 2; }

# Where Go reads the corpus for this target. The replay name is unique per run
# so cleanup cannot remove a corpus entry that was already there.
seed_dir="$repo_root/$module/${pkg#./}/testdata/fuzz/$name"
[ "$pkg" = "." ] && seed_dir="$repo_root/$module/testdata/fuzz/$name"

# Checking out older commits can remove both the scripts and the tracked
# crash input. Keep the replay self-contained before the first checkout.
source "$(dirname "$0")/../lib/scratch-lib.sh" || exit 1
scratch_dir scratch fuzz-bisect
trap scratch_rm EXIT
# shellcheck disable=SC2154 # scratch is assigned by scratch_dir
cp "$crasher" "$scratch/crasher" || exit 1
probe="$scratch/probe.sh"
cat >"$probe" <<'PROBE' || exit 1
#!/usr/bin/env bash
seed_dir=$1 module_dir=$2 name=$3 pkg=$4 go_bin=$5 tags=$6
scratch=${0%/*}
probe_name="__bisect_probe_${scratch##*.}"
cd "$module_dir" 2>/dev/null || exit 125
mkdir -p "$seed_dir" 2>/dev/null || exit 125
cp "$scratch/crasher" "$seed_dir/$probe_name" 2>/dev/null || exit 125
out=$("$go_bin" test -tags "$tags" -run "^${name}\$/${probe_name}\$" -count=1 "$pkg" 2>&1)
rc=$?
rm -f "$seed_dir/$probe_name"; rmdir "$seed_dir" 2>/dev/null
# Skip absent or unbuildable targets using Go's markers. A panic may
# itself contain words like "unknown" or "cannot find".
if printf '%s' "$out" | grep -qE '\[build failed\]|\[setup failed\]|no tests to run'; then exit 125; fi
if [ -z "$out" ] && [ "$rc" -ne 0 ]; then exit 125; fi
[ "$rc" -eq 0 ] && exit 0 || exit 1
PROBE
probe_cmd=(bash "$probe" "$seed_dir" "$repo_root/$module" "$name" "$pkg" "$go_bin" "$tags")

orig_ref="$(git -C "$repo_root" rev-parse --abbrev-ref HEAD 2>/dev/null)"
[ "$orig_ref" = HEAD ] && orig_ref="$(git -C "$repo_root" rev-parse HEAD)"
restore() {
	git -C "$repo_root" bisect reset >/dev/null 2>&1 || true
	git -C "$repo_root" checkout -q "$orig_ref" 2>/dev/null || true
	scratch_rm
}
trap restore EXIT

# Pin the endpoints to concrete commits NOW: the bracket checks below move HEAD,
# so a symbolic --bad/--good (e.g. the default HEAD) must be resolved first or it
# would drift to wherever the last checkout landed.
bad="$(git -C "$repo_root" rev-parse "$bad")"   || { echo "fuzz-bisect: bad ref not found" >&2; exit 2; }
good="$(git -C "$repo_root" rev-parse "$good")" || { echo "fuzz-bisect: good ref not found" >&2; exit 2; }

# Classify a checkout with the SAME self-contained probe git bisect will use.
status_word() { case "$1" in 0) echo good ;; 1) echo bad ;; *) echo skip ;; esac; }

echo "fuzz-bisect: confirming the bracket for $target …"
git -C "$repo_root" checkout -q "$bad"  || { echo "fuzz-bisect: cannot check out --bad ($bad)" >&2; exit 2; }
"${probe_cmd[@]}"; b=$?
git -C "$repo_root" checkout -q "$good" || { echo "fuzz-bisect: cannot check out --good ($good)" >&2; exit 2; }
"${probe_cmd[@]}"; g=$?
echo "    $bad → $(status_word "$b") ;  $good → $(status_word "$g")"
if [ "$b" -ne 1 ]; then
	echo "fuzz-bisect: crasher does NOT reproduce at --bad ($bad) [$(status_word "$b")]; nothing to bisect." >&2
	exit 1
fi
if [ "$g" -ne 0 ]; then
	echo "fuzz-bisect: crasher already present, or unbuildable, at --good ($good) [$(status_word "$g")]; widen --good." >&2
	exit 1
fi

echo "fuzz-bisect: bisecting $good..$bad …"
git -C "$repo_root" bisect start "$bad" "$good" >/dev/null || exit 1
bisect_out="$(LC_ALL=C git -C "$repo_root" bisect run "${probe_cmd[@]}" 2>&1)"
bisect_status=$?

# git ≥2.55 quotes the bisect terms ("is the first 'bad' commit", git.git
# 0c0f93e7fa); older gits print "is the first bad commit". Match both.
culprit="$(printf '%s\n' "$bisect_out" | grep -iE "is the first '?bad'? commit" | head -n1)"
echo "==============================================================="
if [ "$bisect_status" -eq 0 ] && [ -n "$culprit" ]; then
	echo "fuzz-bisect: introduced by:"
	printf '%s\n' "$bisect_out" | sed -E -n "/is the first '?bad'? commit/,/^$/p" | sed 's/^/    /'
else
	echo "fuzz-bisect: bisection did not converge cleanly; raw output:"
	printf '%s\n' "$bisect_out" | sed 's/^/    /'
	exit 1
fi
echo "==============================================================="
