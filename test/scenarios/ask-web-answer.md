# Answer a structured question in the browser

Verify that a person can change a recommendation, add a note, and
deliver both to the agent. The [session guide](../../docs/product/session-questions.md)
explains what counts as a pending question.

## Pre-state

Use a tool-capable test model and a disposable hub. Live model use
requires explicit opt-in and test credentials. For a deterministic
check without a provider, run these tests from the repository root.

```bash
go test -count=1 ./cmd/evener -run '^TestServeAsk_'
go test -count=1 ./agent ./agent/internal/admission -run '^TestAskUser_(BoundaryEndsTurnAwaiting|ComposesWithCommunicate|MultipleAsksOneRound)$'
```

For the browser check, build the embedded app before changing homes.
Use a fresh Bash shell at the repository root. Keep it open until the
last scenario finishes. To share the hub, run each sibling card's
commands in a Bash subshell `( … )` after startup. It inherits
`run`, `model`, `PORT`, and `TOKEN`. The owner's exit trap removes
the run directory.

```bash
set -euo pipefail
make build
SCRIPT_NAME=ask-web-answer
repo_root=$PWD
. scripts/lib/e2e-lib.sh
e2e_make_run_dir evener-ask .ask-web
readonly owner_run="$run"
trap '(e2e_stop_run "$owner_run" .ask-web "$owner_run/hub.pid")' EXIT
cp ./evener "$run/evener"
e2e_isolate_home "$run"
export EVENER_E2E_RUN="$run"
```

Configure the authorized provider in that private home. Keep the
hub and daemons on the default state layout. Set `model` to the
available model's full identifier.

```bash
: "${model:?set model to the authorized test model}"
"$run/evener" hub -addr 127.0.0.1:0 -evener "$run/evener" >"$run/hub.log" 2>&1 &
HUBPID=$!
printf '%s\n' "$HUBPID" >"$run/hub.pid"
e2e_wait_for_port "$run/hub.log" "$HUBPID" hub
PORT=$e2e_port
HUB="http://127.0.0.1:$PORT"
endpoint=$("$run/evener" hub endpoint --json)
boot_id=$(jq -er --argjson pid "$HUBPID" --arg url "$HUB" \
  'select(.state=="running" and .running.pid==$pid and
          .running.local_url==$url) | .running.boot_id' <<<"$endpoint")
curl -q --noproxy '*' -fsS --max-time 10 "$HUB/api/health" |
  jq -e --arg id "$boot_id" '.boot_id==$id and .web_app_built'
TOKEN=$(cat "$HOME/.local/state/evener/auth-token")
```

## Steps

1. Open the [authenticated AppWire socket](../../docs/developing-evener/agentic-testing.md#driving-appwire-directly-the-browser-free-lever)
   and initialize it. Send the following request after substituting
   the model and working directory with `jq`. Use an unused request
   ID and match responses by ID. Save `result.thread.evener.ref` as
   `ref` and `result.thread.sessionId` as `SID`.

```bash
wd=$(mktemp -d "$run/work.XXXXXX")
prompt='Ask one question with ask_user before doing any work. Use the header Database and ask which database the prototype should use. Offer Postgres (description "Matches production", recommended) and SQLite (description "No server needed"). When I answer, repeat the choice and the constraint in my note. Take no other action.'
jq -n --arg cwd "$wd" --arg model "$model" --arg text "$prompt" \
  '{id:2,method:"thread/start",params:{harness:"evener",cwd:$cwd,model:$model,input:[{type:"text",text:$text}]}}'
```

2. Read the thread with `thread/read` using `ref` and
   `includeTurns: true`. Allow up to two minutes for the model to
   post the question. Check `result.thread.status.type` for
   `awaiting` and `result.thread.evener.askPending` for `true`.
   Verify the successful call, header, options, and recommendation.
   If the model did something else, record the missing precondition.
3. Sign in to this test hub and open the same session. Check the
   port and session reference. Scroll to the end of the transcript.
   Verify the live form, the hidden message box, and the read-only
   question in history. For diagnostics, inspect `[data-ask-response-dock]`,
   `[data-ask-question]`, and `[data-testid="ask-dock-count"]`.
4. With a fresh draft and the full recommendation loaded, expect
   Postgres to be selected and the count to show one answer.
   Type `Prototype only` in the optional note field using real key
   events. Choose SQLite. Check the selection itself. The count can
   stay at one throughout.
5. Select **Send answers** once. Wait for the matching user message
   and a subsequent assistant response. Read the thread again. For
   a second view, use the same isolated shell.

```bash
"$run/evener" doctor transcript "$SID" --format outline --range last:8
```

## Expected

The form closes and the ordinary composer returns. The full user
message carries this answer, including the note.

```text
[answers]
1. [Database] → "SQLite" — note: "Prototype only"
```

The recap can omit the note. Check the full reply and the model's
response separately. A correct user message followed by the wrong
choice in the response points to a different problem from a form
that sent Postgres. Report which step failed.

## Sharp edges

An outbox enqueue can close the form before delivery. An answer can
also arrive before the client receives confirmation. Check the
transcript before retrying. An absent reply leaves the outcome
uncertain. A fast response can finish between two status reads.
Use the actual messages as evidence.

## Cleanup

Close the test tabs and socket. If other cards share this run, leave
the owning shell open until they finish. Exit that shell to run the
cleanup trap. Keep the token and private logs out of reports.
