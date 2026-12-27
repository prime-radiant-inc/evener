#!/usr/bin/env bash
# rapid-replay.sh MODULE... — replays every registered rapid (seqfuzz/schemafuzz)
# surface of the named modules against the fixed coverage seed bank: one run per
# target per seed in 1 2 3 5 8, with bounded checks and the failfile disabled, so
# the replay is deterministic. This is fuzz COVERAGE replay, not a search; it
# runs as one step of `make fuzz`.
#
# Each package's test binary is built once and run from the package's directory
# with the flags `go test` gives it: linking it again for every run costs more
# than the runs.
set -eu

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
cd "$repo_root"
. scripts/lib/scratch-lib.sh
trap scratch_rm EXIT
scratch_dir work evener-rapid-replay

[ "$#" -gt 0 ] || { echo "rapid-replay: name the modules to replay" >&2; exit 2; }

go_work="$repo_root/go.work"
targets="$(scripts/fuzz/run-fuzz.sh --list)"

for wanted in "$@"; do
	while IFS=: read -r tag module pkg name _; do
		[ "$tag" = rapid ] && [ "$module" = "$wanted" ] || continue
		# shellcheck disable=SC2154 # work is assigned by scratch_dir
		binary="$work/$(printf '%s' "$module/$pkg" | tr -c '[:alnum:]' _).test"
		if [ ! -e "$binary" ]; then
			(cd "$module" && GOENV=off GOFLAGS='' GOWORK="$go_work" go test -c -tags evenerfuzz -o "$binary" "$pkg")
		fi
		for seed in 1 2 3 5 8; do
			echo "=== rapid replay $module:$name seed $seed ==="
			(cd "$module/$pkg" && GOENV=off GOFLAGS='' GOWORK="$go_work" env -u RAPID_FAILFILE EVENER_FUZZ_TESTS=1 RAPID_SEED="$seed" RAPID_CHECKS=100 RAPID_STEPS=30 RAPID_NOFAILFILE=true RAPID_LOG=false RAPID_V=false RAPID_DEBUG=false RAPID_DEBUGVIS=false RAPID_SHRINKTIME=30s "$binary" -test.run "^${name}\$" -test.count=1 -test.timeout=10m -test.paniconexit0)
		done
	done <<<"$targets"
done
