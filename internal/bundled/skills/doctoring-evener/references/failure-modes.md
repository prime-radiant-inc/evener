# Diagnose a saved session

Start with the session selector and the symptom. Use `doctor_evener` for
each check. A saved record can establish what happened before a disconnect.
It cannot show what a process is doing now.

## Watch deliveries

| Symptom | What to check with `watches` |
| --- | --- |
| A watch reacts to its own messages | Use `self_loops: true`. A positive `runaway_drops` count confirms the depth limit stopped a send. A prior self-influenced delivery alone is normal. |
| More pending lines than settled deliveries | Inspect `still_pending` and `distinct_deliveries`. Several updates can coalesce into a single delivery. |
| A message never arrived | Inspect `deliveries` for the terminal outcome and reason. Compare `delivered`, `dropped`, and `evicted`. Exclude `end_notice: true` rows when checking for a match. Even a delivered end notice counts toward `end_notices` only in this comparison. |
| A shell watch never matched | Check its condition, the target's timing and output, and `target_job_missing`. Use `jobs` with `job_id` for the full record. |
| The wrong session appears to own the watch | Check `owner_session_id` for the session whose manager holds the watch. `receiver_session_id` and `receiver_delegate_id` identify its delivery destination when recorded. |

See `references/data-model.md` for the depth calculation, hourly warning,
and differences between pending frames, deliveries, and end notices.

## Check whether a tool ran

Use `transcript` with `count: "delegate_send"` or the tool name in question.
`calls` counts direct requests. `nested_code_calls` counts retained
requests inside `run_code` and can be absent at zero. A pre-tool hook can
block a recorded request. `mentions_assistant_text` counts prose alone.

Read the turns without `count`.

- For a direct request, compare its arguments with the result's `name`,
  `content_preview`, and `is_error` when present. Look for a refusal.
  Doctor omits the call IDs from `tool_calls` and `tool_results`. Report
  any ambiguity when several requests look alike.
- For a nested request, check `code_calls[].tool_names`. A positive
  `omitted_calls` means a zero count cannot rule out a request.
  The result of `run_code` covers the whole cell. Even a successful cell
  can contain a failed request. Report a nested outcome only if saved
  output or an independently verified effect establishes it.

If a result seems to be missing, check the configured result tool and the
actual turn. A result can use a name other than `communicate`. A saved
steering turn has kind `STEERING`.

## Linkage shapes

### "Where did the sub-session go" / cross-bucket confusion
- **Symptom:** a parent, its delegate, and its observer can't be found in one
  place; `find` across one bucket misses them.
- **What it is:** parent, delegate, and observer sessions can live in **different
  project buckets** (their projects' resolved identities differ).
- **Confirm:** `doctor_evener` `tree <sel>` with `observers: true` links them — delegate edges
  from the root `delegatestore.Fold` (each stable descriptor resolves its child
  transcript ref, so a cross-bucket child links), observer edges from
  `schema.SessionMeta.ObservedBy`.
- **Mechanics:** bucket = the project identity `Project.ID` (readable name +
  10-character base62 suffix, `identifier.ResolveProject`). A child's stable
  descriptor `TranscriptRef` carries `proj:<project-id>:<sid>`, which the
  tree resolves directly.

---

## Check the runtime

| Symptom | Possible cause | Confirm with |
| --- | --- | --- |
| A coordinator stops reacting | A turn or a watch delivery may be waiting. | Read `transcript` with `range: "last:10"` and inspect `watches` for pending work. If both are quiet, check live session status before diagnosing a stall. |
| Input appears lost | A stop may have parked a queued or steering message. | Inspect `mutations` for the client mutation ID and held flags. A missing receipt leaves delivery uncertain. |
| `runtime_lost` or `supervision_lost` | A runtime stopped or lost supervision. | Check `jobs` and `tree`. Verify current process state separately. |
| `legacy_delegate_state` or `legacy_delegate_watch_state` | The saved session includes a retired delegate job or watch. | Inspect the IDs in `jobs`. Keep the backup. A successful restart does not restore those delegates. |
| A hook blocked or failed a tool | `hook_blocked` / `hook_failed` (`docs/hooks.md`) | not yet a `doctor_evener` view — read the transcript turn; emit category `hook_blocked`/`hook_failed` |
| A provider error stalled a call | `provider_error` (`docs/internals/llm-provider-config-and-launch.md`) | `doctor_evener` `apilog <sel>` with `errors: true` reads canonical attempt outcomes. Correlate `attempt_group_id` with semantic turn provenance when a model-produced assistant turn exists. A terminal provider failure may exist only in the API log: no assistant turn is appended, so there is no assistant-turn join to require or infer. |

Where a shape has no first-class `doctor_evener` confirm path yet, that gap is a
candidate for the next subcommand or runbook — note it in the Finding rather than
pretending the tool covers it.
