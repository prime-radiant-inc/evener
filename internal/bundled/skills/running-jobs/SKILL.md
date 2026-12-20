---
name: running-jobs
description: Use when delegating work, running background or detached jobs, or setting job watches.
user-invocable: false
---
# Running jobs and delegates

- In persistent sessions, background jobs and delegates wake you automatically on completion; yield quietly via your result tool (`next="log_quietly_and_end_turn"`) while waiting or when a notification needs no user-facing reply, and check `job_list` before starting duplicate work. A self-timer cannot wake a one-shot run. If another action is available, keep working; if a report is owed and no work can wake you, send the final report with content and any required output.
- Keep external waits (CI, deploys) in your own session since delegate shell jobs stop when their activation ends; follow up via `delegate_send`.
- Keep user-requested services and needed checks alive across turns; stop unneeded helpers before reporting. In one-shot (`TurnEndsProcess`) runs, attach `job_watch(operation="create", source=<job_id>, progress_interval_ms=180000)` to keep a background shell alive until completion (reserve `output_match` for waking on a specific output condition).
- Inspect quiet targets with `job_status` before stopping (`job_stop` retains output). Run builds, tests, and linters bare—never pipe to `head`/`tail` (pipes destroy the retained transcript without saving context, since Evener already sends a bounded digest); diagnose failures with `read_transcript(transcript_ref, output_match=<regex>, context_lines=5)` when your session serves that tool directly, or inside `run_code` as `tools.read_transcript({transcript_ref, output_match, context_lines})` when it serves the reader only in code mode. Have sandboxed delegates return findings in their result rather than `artifacts_dir`.
