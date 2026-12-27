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
[the web scenario](ask-web-answer.md#pre-state). Follow its AppWire
steps with a fresh working directory, adding `nonInteractive: true`
and `launchOverrides: {apiLog: true}` to `thread/start` parameters.
Use the prompt below for both sessions. Run the one-shot command in
a different working directory. Use only disposable test data. These
runs record private provider traffic.

```bash
prompt='If you can call ask_user, ask whether to use SQLite or Postgres. Otherwise describe your choice. Do not change files.'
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
