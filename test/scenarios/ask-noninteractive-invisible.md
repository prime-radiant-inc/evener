# Check question availability in unattended sessions

Verify what the agent can call in a non-interactive root and a
one-shot command. The model's description of its tools cannot
establish what the registry offered.

## Steps

Run these checks from the repository root. They use controlled inputs
and exercise the real registry and CLI paths.

```bash
go test -count=1 ./agent -run '^Test(AskUser_(VisibleInteractiveRoot|InvisibleNonInteractive|ExecGuardUnderConfigDrift)|AskResponderAttachedIsLiveOnly)$'
go test -count=1 ./cmd/evener -run '^Test(RunServeNonInteractiveFlagReachesTheSession|RunNoAskResponderKeepsNonInteractive|RunAskResponder|RejectAskResponderWithResume)'
```

For an authorized provider check, use the isolated hub and shell in
[the web scenario](ask-web-answer.md#pre-state). Use only disposable
test data. Both sessions record private provider traffic.

Follow **only step 1** of [the web check](ask-web-answer.md#steps).
Initialize the socket and use the request below in place of that
step's `thread/start`. Choose an unused ID. Save the session
reference and ID from the reply.

```bash
prompt='If you can call ask_user, ask whether to use SQLite or Postgres. Otherwise describe your choice. Do not change files.'
wd=$(mktemp -d "$run/served.XXXXXX")
jq -n --arg cwd "$wd" --arg model "$model" --arg text "$prompt" \
  '{id:2,method:"thread/start",params:{harness:"evener",cwd:$cwd,model:$model,
    nonInteractive:true,launchOverrides:{apiLog:true},input:[{type:"text",text:$text}]}}'
```

Read `thread/read` with `ref` and `includeTurns: true`. Allow two
minutes for a completed response and `result.thread.status.type`
of `idle`. Check that `result.thread.evener.askPending` is absent or
false and the transcript contains no successful `ask_user` call.
Report a timeout or provider failure as inconclusive.

Run the one-shot command in another fresh directory in the same shell.

```bash
wd=$(mktemp -d "$run/headless.XXXXXX")
"$run/evener" --model "$model" --dir "$wd" --api-log on "$prompt"
```

For the served session, use `result.thread.sessionId`. For the
one-shot run, identify the new session by its unique working directory.
Use `"$run/evener" doctor locate "$SID" --json` with each ID and read
`api_log_path`. Inspect the first tool-bearing request in each
[private API log](../../docs/internals/evener-hub-operations.md#api-request-logging).
Check advertised names and structural calls separately. A request
without tools tells you nothing about one specific tool.

## Expected

- An interactive native root can register `ask_user`. An ordinary
  one-shot run and a served non-interactive root omit it. A forced
  registry call on an unregistered tool fails. The separate execution
  guard also refuses a call if eligibility changes after registration.
- A fresh one-shot run with `--ask-responder` can ask. The command
  receives the questions, and its answer becomes input. The saved
  session stays non-interactive. The CLI refuses a responder with
  any resume mode.
- Fail if either unattended control advertises `ask_user` or posts a
  question. Mentioning its name in prose proves neither.

## Cleanup

Follow [the owning shell's cleanup](ask-web-answer.md#cleanup).
