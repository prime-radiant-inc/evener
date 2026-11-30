#!/usr/bin/env bash
# verify-xcresult.sh — the single result-bundle check both the installed-app
# journeys and the share-extension unit run use. Every intended test must have
# executed and passed, with zero failures recorded. An unreadable or partial
# result, a skip, a failure or an absent test all fail; the check never passes
# on absence.
set -euo pipefail

xcresult=""
summary_json=""
summary_log=""
tests_json=""
tests_log=""
label="verify-xcresult"
while [ $# -gt 0 ]; do
	case "$1" in
	--xcresult) xcresult="$2"; shift 2 ;;
	--summary-json) summary_json="$2"; shift 2 ;;
	--summary-log) summary_log="$2"; shift 2 ;;
	--tests-json) tests_json="$2"; shift 2 ;;
	--tests-log) tests_log="$2"; shift 2 ;;
	--label) label="$2"; shift 2 ;;
	--) shift; break ;;
	*) echo "$label: unknown argument: $1" >&2; exit 2 ;;
	esac
done
intended=("$@")

for name in xcresult summary_json summary_log tests_json tests_log; do
	[ -n "${!name}" ] || { echo "$label: missing ${name//_/-} argument" >&2; exit 2; }
done

xcrun xcresulttool get test-results summary --path "$xcresult" >"$summary_json" 2>"$summary_log"
xcrun xcresulttool get test-results tests --path "$xcresult" >"$tests_json" 2>"$tests_log"

failures="$(jq -r '.testFailures | length' "$summary_json")"
if [ "$failures" != "0" ]; then
	echo "$label: $failures test failure(s) recorded in the xcresult" >&2
	cat "$summary_json" >&2
	exit 1
fi

# The result bundle names a test case with its method's parentheses
# ("testX()"), so each intended identity matches by the bare method name as a
# prefix. Every matching node that carries a result must have passed; a test
# with no matching node did not execute.
for id in ${intended[@]+"${intended[@]}"}; do
	status="$(jq -r --arg id "$id" '
		[ .. | objects | select((.name? // "") | startswith($id)) | select(has("result")) | .result ] as $r
		| if ($r | length) == 0 then "absent"
		  elif ([ $r[] | select(. != "Passed") ] | length) == 0 then "passed"
		  else ([ $r[] | select(. != "Passed") ][0]) end' "$tests_json")"
	if [ "$status" = "absent" ]; then
		echo "$label: intended test $id did not execute" >&2
		exit 1
	fi
	if [ "$status" != "passed" ]; then
		echo "$label: intended test $id finished as $status" >&2
		exit 1
	fi
done
