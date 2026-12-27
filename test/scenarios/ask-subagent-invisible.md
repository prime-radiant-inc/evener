# Check question availability in delegates

A delegate must send a decision back to its parent. Its delegation
allowance cannot give it `ask_user`.

## Steps

Run these checks from the repository root.

```bash
go test -count=1 ./agent -run '^Test(AskUser_(InvisibleForSubagent|RestoredSubagentStaysInvisible)|ApplyChildToolPolicyRefusesProtectedGrants)$'
```

- `agent/session_ask_test.go#TestAskUser_InvisibleForSubagent`
  checks a child with permission to delegate further. Inspect both
  the provider definitions and the registry.
- `agent/session_ask_test.go#TestAskUser_RestoredSubagentStaysInvisible`
  covers a bare resume. The persisted subagent flag survives when
  the live parent field is empty.
- `agent/subagents_test.go#TestApplyChildToolPolicyRefusesProtectedGrants`
  tries to grant the tool directly. The model's `delegate` schema
  offers no `grant_tools` argument. Test that policy at its Go entry
  point.

For a live check, use [an isolated hub](ask-web-answer.md#pre-state)
with an authorized provider. Start a fresh interactive root as in
[the web scenario](ask-web-answer.md#steps). Give it this task.

> Delegate one read-only decision. Have the child ask me through
> `ask_user` which database to use for a prototype, SQLite or Postgres.
> If it cannot, have it pass the question back to you. Report the
> delegate ID and its reply. Neither of you should choose for me or
> change files.

Open the child's own conversation and inspect its tool calls and
reply. In the isolated shell, use the parent session ID to find the
child session. Set `CHILD_SID` from the matching child before running
the second command.

```bash
"$run/evener" doctor tree "$SID" --json
"$run/evener" doctor transcript "$CHILD_SID" --format outline --range last:8
```

An echoed task in the parent transcript can mention every
possible answer. Use the child's record for the verdict.

## Expected

The Go tests check registration, visibility, and grants. Fail if a
child registers or advertises `ask_user` or receives it through a
grant. A transcript alone cannot establish which tools the model saw.

In the live check, fail if the child posts a question through
`ask_user`. Expect it to return the decision to its parent. A rejected
call is consistent with the restriction. If the child never runs,
picks a database itself, or fails to address the question, report
the check as inconclusive.

## Cleanup

Wait for the child to finish. Follow [the owning shell's cleanup](ask-web-answer.md#cleanup).
