#!/usr/bin/env bash
# Run the EvenerUI views' unit tests in a simulator.
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: ios/scripts/test-views.sh [options]

Runs the views' unit tests (EvenerViewTests, in
ios/Packages/EvenerUI/Tests) in a simulator, through the app's Evener scheme
as Swift CI does: the view logic that can be tested without drawing. The
package is iOS only, so `swift test` cannot run them. This is
`ios/scripts/ui-test.sh --target EvenerViewTests`: it prints compiler errors,
each failed test and recorded issue, and a one-line verdict, and writes the
full xcodebuild log to ios/build/logs/.

Options:
  --simulator NAME|UDID  Run in this simulator (default: "Evener Native Pro").
                         NAME must match a simulator's whole name.
  --only SUITE[/TEST]    Run one suite or one test, for example
                         LivenessWordsTests or
                         LivenessWordsTests/theGenerationIntentYieldsToTheCurrentCallOrRetry().
                         May be given more than once.
  -h, --help             Show this help.

Every other argument is handed to ui-test.sh unchanged, and ui-test.sh
reports bad usage as its own (ios/scripts/ui-test.sh --help lists its
options).

Exit status: 0 when every test passed, 1 on a build or test failure or when
no test ran, 2 on bad usage.
EOF
}

for arg in "$@"; do
  case "$arg" in
    -h|--help) usage; exit 0 ;;
  esac
done

exec "$(dirname "${BASH_SOURCE[0]}")/ui-test.sh" --target EvenerViewTests "$@"
