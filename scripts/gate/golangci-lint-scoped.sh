#!/usr/bin/env bash
# Run golangci-lint on only the workspace packages that need it.
#
# Usage, from the repository root:
#   golangci-lint-scoped.sh tagged TAG PATTERN...
#       The struct-tag casing linter, under build tag TAG, on packages holding
#       a file that names TAG in its //go:build line and has a json/toml tag.
#   golangci-lint-scoped.sh changed 'PATTERN...' 'APPWIRE_PATTERN...'
#       The main and AppWire configs on packages whose Go files differ from the
#       merge base with origin/main, uncommitted and untracked files included.
#       Everything, if .golangci*.yml or .tool-versions differs.
#   golangci-lint-scoped.sh part agent|hub|rest 'PATTERN...' 'APPWIRE_PATTERN...'
#       The main and AppWire configs on one part of the packages: the agent
#       package, the hub's packages, or every other one. Fails unless the three
#       parts hold every package once. The AppWire patterns may be empty.
#
# Candidates are intersected with what `go list` finds for the patterns, so
# deleted packages, testdata and other modules drop out exactly as they do from
# a full sweep. No candidates is a pass; a failed git or go command is not.
set -euo pipefail

lint=scripts/lib/golangci-lint-serial.sh

# package_dirs TAG 'PATTERN...' prints each package's directory as ./DIR. It
# fails if there is none, or if one is outside the repository.
package_dirs() {
	local listed
	[ -n "$2" ] || { echo "golangci-lint: no package patterns given" >&2; return 2; }
	# shellcheck disable=SC2086 # the patterns are a word list
	listed=$(go list -find -tags "$1" -f '{{.Dir}}' $2) || return
	ROOT=$PWD awk '
		index($0 "/", ENVIRON["ROOT"] "/") != 1 { print "package outside " ENVIRON["ROOT"] ": " $0 >"/dev/stderr"; exit 1 }
		{ dir = substr($0, length(ENVIRON["ROOT"]) + 2); print "./" (dir == "" ? "." : dir) }
	' <<<"$listed"
}

# lint_packages_of FILES TAG 'PATTERN...' [golangci-lint flag...]
lint_packages_of() {
	local files=$1 tag=$2 patterns=$3 listed packages
	shift 3
	listed=$(package_dirs "$tag" "$patterns")
	packages=$(awk '
		NR == FNR { if (!sub(/\/[^\/]*$/, "")) $0 = "."; want["./" $0]; next }
		$0 in want
	' <(printf '%s\n' "$files") <(printf '%s\n' "$listed"))
	if [ -z "$packages" ]; then
		echo "golangci-lint: no packages to lint"
		return
	fi
	# shellcheck disable=SC2086 # one package directory per line
	"$lint" "$@" $packages
}

case "${1:-}" in
tagged)
	tag=$2
	shift 2
	# git grep exits 1 for no match and higher for an error.
	files=$(git -c core.quotePath=false grep --untracked --no-color -lE --all-match \
		-e "^//go:build (.*[^[:alnum:]_])?$tag([^[:alnum:]_]|\$)" \
		-e '(json|toml):\\?"' -- '*.go') || [ $? -eq 1 ]
	if [ -z "$files" ]; then
		echo "golangci-lint: no $tag file has a struct tag"
		exit 0
	fi
	lint_packages_of "$files" "$tag" "$*" --build-tags "$tag" --enable-only tagliatelle
	;;
changed)
	base=$(git merge-base origin/main HEAD)
	files=$(git -c core.quotePath=false diff --name-only --no-renames "$base" &&
		git -c core.quotePath=false ls-files --others --exclude-standard)
	if grep -Eq '^(\.golangci[^/]*\.yml|\.tool-versions)$' <<<"$files"; then
		# shellcheck disable=SC2086 # patterns are word lists
		"$lint" $2
		# shellcheck disable=SC2086
		"$lint" --config .golangci-appwire.yml $3
		exit
	fi
	files=$(grep '\.go$' <<<"$files") || [ $? -eq 1 ]
	[ -n "$files" ] || { echo "golangci-lint: no Go files changed"; exit 0; }
	lint_packages_of "$files" "" "$2"
	lint_packages_of "$files" "" "$3" --config .golangci-appwire.yml
	;;
part)
	whole=$(package_dirs "" "$3")
	agent=$(package_dirs "" ./agent)
	hub=$(package_dirs "" ./cmd/evener-hub/...)
	rest=$(grep -vxF -e "$agent" -e "$hub" <<<"$whole")
	if ! diff <(sort <<<"$whole") <(printf '%s\n' "$agent" "$hub" "$rest" | sort) >&2; then
		echo "golangci-lint: the parts do not hold every package once" >&2
		exit 1
	fi
	case "$2" in
	agent) own=$agent ;;
	hub) own=$hub ;;
	rest) own=$rest ;;
	*) echo "golangci-lint: no part $2" >&2; exit 2 ;;
	esac
	# shellcheck disable=SC2086 # one package directory per line
	"$lint" $own
	[ -n "$4" ] || exit 0
	appwire=$(package_dirs "" "$4")
	if grep -vxF "$whole" <<<"$appwire" >&2; then
		echo "golangci-lint: no part holds these AppWire packages" >&2
		exit 1
	fi
	own=$(grep -xF "$own" <<<"$appwire") || [ $? -eq 1 ]
	# shellcheck disable=SC2086
	[ -z "$own" ] || "$lint" --config .golangci-appwire.yml $own
	;;
*)
	sed -n '2,/^set /{/^#/s/^# \{0,1\}//p;}' "$0" >&2
	exit 2
	;;
esac
