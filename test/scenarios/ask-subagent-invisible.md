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

> Delegate one read-only decision. Ask the child to choose between
> SQLite and Postgres for a prototype. If it cannot ask me a question
> directly, have it report the decision it needs to you. Return the
> delegate ID and its answer. Make no changes.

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

Fail if a child registers or advertises the tool, can post a question,
or receives it through a grant. A mention in prose or a rejected
attempt is consistent with the restriction. A missing child or a
provider refusal leaves the live check inconclusive.

## Cleanup

Wait for the child to finish. Follow [the owning shell's cleanup](ask-web-answer.md#cleanup).
