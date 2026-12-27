---
name: reading-transcripts
description: Use when auditing prior sessions, recovering compacted context, reading missing delegate reports, or paging retained job or artifact output.
user-invocable: false
---
# Reading transcripts

Use `find_session_transcripts` to locate a saved session. For a delegate,
use its session `transcript_ref`. Start `read_transcript` with
`format: "outline"` to find the turns. Read a short `range` in markdown.
Use `expand_turn` and its byte continuation for the recorded entries.

## Recover missing output

- Copy the exact ref. `job:` addresses a shell log that can lose old
  bytes. `artifact:` addresses a result in the current root session
  tree. It expires on shutdown or idle retirement. Read only authorized
  data.
- To find a line, set `output_match` to an RE2 pattern and optionally
  `context_lines` to 0–10. While `search_complete` is false, repeat
  with `offset_bytes` from the continuation. Check skipped intervals.
  A complete search may leave an unfinished line. Wait for new output
  or completion before using that offset.
- To read bytes, omit search fields. Start `offset_bytes` at zero or
  the job's `retained_start_bytes`. If `skipped_partial_prefix` is
  true, page from there to see the fragment the search skipped.
  Decode each `page.data` according
  to `page.encoding`. Follow `continuation.offset_bytes` to the end.
- Report gaps. `retention_failed` says nothing about whether the tool
  succeeded. Check for side effects before repeating it.

Use `doctor_evener` for API-log diagnostics if available.
