# shellcheck shell=bash
# gate-root-shards.sh — the gate's decisions about the root module's sharded
# packages. Sourced by run-module-tests.sh (and by gaterootshards_test.go);
# sourcing only defines the table and functions.
#
# Root-module packages run as cost-balanced shards beside the root go test,
# one "label PREFIX package-dir" entry each: evener dev <label>-shards runs
# them, and <PREFIX>_SHARD_* configure them. The prefix is spelled out rather
# than derived with ${label^^}, which macOS's stock bash 3.2 cannot parse.
#
# <PREFIX>_SHARDS (HUB_SHARDS, CLI_SHARDS, INDEX_SHARDS) picks where each
# package runs:
#   1 (default)  as shards beside this run's root go test (hub and CLI)
#   0            inside the root go test itself
#   elsewhere    not in this run at all: another job runs it (the CI race
#                lanes run the hub and transcript index on dedicated runners)
# ROOT_REST picks which of the other packages the root go test runs:
#   1 (default)  all of them
#   0            none, so a run can be only the shards
#   repo         only ROOT_REPO_PACKAGE, the repository's own test package,
#                whose tests run the gate's scripts, the installer and the
#                toolchain
#   index        only ROOT_INDEX_PACKAGE (short-mode test lane)
#   internal     the rest of the packages under internal/
#   others       every package none of those three names
# Any other value is refused: a mistyped toggle must not quietly drop a
# package or run it twice.
ROOT_SHARDED=("hub HUB cmd/evener-hub" "cli CLI cmd/evener" "index INDEX internal/transcriptindex")
ROOT_MODULE_PATH=primeradiant.com/evener
ROOT_REPO_PACKAGE=$ROOT_MODULE_PATH/test/repo
ROOT_INDEX_PACKAGE=$ROOT_MODULE_PATH/internal/transcriptindex

# root_shard_mode PREFIX — print shard, inline or elsewhere for that package.
root_shard_mode() {
	local toggle="${1}_SHARDS"
	local default
	case "$1" in
		INDEX) default=0 ;;
		*) default=1 ;;
	esac
	case "${!toggle:-$default}" in
	1) printf 'shard\n' ;;
	0) printf 'inline\n' ;;
	elsewhere) printf 'elsewhere\n' ;;
	*)
		printf 'run-module-tests.sh: %s must be 1, 0 or elsewhere (got %s)\n' "$toggle" "${!toggle}" >&2
		return 2
		;;
	esac
}

# root_shard_excluded_packages — print the import path of every sharded package
# the root go test must leave out: those sharded beside it and those another
# job runs.
root_shard_excluded_packages() {
	local entry label prefix dir mode
	for entry in "${ROOT_SHARDED[@]}"; do
		read -r label prefix dir <<<"$entry"
		mode=$(root_shard_mode "$prefix") || return $?
		[ "$mode" = inline ] || printf '%s/%s\n' "$ROOT_MODULE_PATH" "$dir"
	done
}

# root_shard_runners — print "label PREFIX" for every package this run shards.
root_shard_runners() {
	local entry label prefix dir mode
	for entry in "${ROOT_SHARDED[@]}"; do
		read -r label prefix dir <<<"$entry"
		mode=$(root_shard_mode "$prefix") || return $?
		[ "$mode" != shard ] || printf '%s %s\n' "$label" "$prefix"
	done
}

# root_rest_enabled — whether this run runs a root go test at all.
root_rest_enabled() {
	case "${ROOT_REST:-1}" in
	1 | repo | index | internal | others) return 0 ;;
	0) return 1 ;;
	*)
		printf 'run-module-tests.sh: ROOT_REST must be 1, 0, repo, index, internal or others (got %s)\n' "$ROOT_REST" >&2
		return 2
		;;
	esac
}

# root_rest_packages — of the root module's packages on stdin, print those this
# run's root go test runs.
root_rest_packages() {
	local pkg excluded
	excluded=$(root_shard_excluded_packages) || return $?
	while IFS= read -r pkg; do
		case "${ROOT_REST:-1}" in
		0) continue ;;
		repo) [ "$pkg" = "$ROOT_REPO_PACKAGE" ] || continue ;;
		index) [ "$pkg" = "$ROOT_INDEX_PACKAGE" ] || continue ;;
		internal) [[ $pkg == "$ROOT_MODULE_PATH"/internal/* && $pkg != "$ROOT_INDEX_PACKAGE" ]] || continue ;;
		others) [[ $pkg != "$ROOT_REPO_PACKAGE" && $pkg != "$ROOT_MODULE_PATH"/internal/* ]] || continue ;;
		esac
		[[ $'\n'"$excluded"$'\n' == *$'\n'"$pkg"$'\n'* ]] || printf '%s\n' "$pkg"
	done
}
