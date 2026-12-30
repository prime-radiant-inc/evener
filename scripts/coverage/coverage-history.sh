#!/usr/bin/env bash
# coverage-history.sh — list the numbers of recent coverage workflow runs on
# main, newest first: date, commit and the "coverage" commit status each posted.
#
# Usage:
#   scripts/coverage/coverage-history.sh       # the last 14 runs
#   scripts/coverage/coverage-history.sh 60    # the last 60
#
# Needs the gh CLI, signed in. A run that posted no status prints "no numbers".
set -euo pipefail

case "${1:-}" in
	-h|--help) awk 'NR==1{next} /^#/{sub(/^# ?/,""); print; next} {exit}' "${BASH_SOURCE[0]}"; exit 0 ;;
esac

runs="$(gh run list --workflow coverage.yml --branch main --status completed --limit "${1:-14}" \
	--json createdAt,headSha --jq '.[] | "\(.createdAt[:10]) \(.headSha)"')"
while read -r day sha; do
	[ -n "$sha" ] || continue
	line="$(gh api "repos/{owner}/{repo}/commits/$sha/status" --jq '.statuses[] | select(.context == "coverage") | .description')"
	echo "$day ${sha:0:10} ${line:-no numbers}"
done <<<"$runs"
