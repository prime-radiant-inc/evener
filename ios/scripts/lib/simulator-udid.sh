# shellcheck shell=bash
# Sourced by the ios/scripts that take --simulator NAME|UDID.
#
# resolve_simulator_udid SCRIPT SIMULATOR
#   Prints the UDID of the available simulator whose name or UDID is exactly
#   SIMULATOR. Names are matched whole: "Evener Native Pro" never selects
#   "Evener Native Pro 4". When several simulators share the name (simctl
#   allows that across runtimes), the booted one wins if exactly one is
#   booted; otherwise the function fails and lists every candidate. On
#   failure it prints a message prefixed with SCRIPT to stderr and returns 1.

resolve_simulator_udid() {
  local script="$1" simulator="$2" matches count booted

  # One tab-separated line per match: UDID, state, name, runtime.
  matches="$(xcrun simctl list devices -j | jq -r --arg s "$simulator" '
    .devices | to_entries[] | .key as $runtime | .value[]
    | select(.isAvailable and (.name == $s or .udid == $s))
    | [.udid, .state, .name, ($runtime | sub("^com\\.apple\\.CoreSimulator\\.SimRuntime\\."; ""))]
    | @tsv')" || {
    echo "$script: could not read the simulator list. Try: xcrun simctl list devices" >&2
    return 1
  }

  if [ -z "$matches" ]; then
    echo "$script: no simulator matches \"$simulator\". See: xcrun simctl list devices" >&2
    return 1
  fi

  count="$(printf '%s\n' "$matches" | wc -l | tr -d ' ')"
  if [ "$count" -eq 1 ]; then
    printf '%s\n' "$matches" | cut -f1
    return 0
  fi

  booted="$(printf '%s\n' "$matches" | awk -F'\t' '$2 == "Booted"')"
  if [ -n "$booted" ] && [ "$(printf '%s\n' "$booted" | wc -l | tr -d ' ')" -eq 1 ]; then
    printf '%s\n' "$booted" | cut -f1
    return 0
  fi

  {
    echo "$script: $count simulators are named \"$simulator\" and not exactly one of them is booted, so the choice is ambiguous. Pass one UDID with --simulator:"
    printf '%s\n' "$matches" | awk -F'\t' '{ printf "  %s  %s  %s\n", $1, $2, $4 }'
  } >&2
  return 1
}
