# Check a scripted result

Use the result tool advertised by this session. The default name is
`communicate`. After `--result-tool-name respond`, call `respond`.
Use `content` for the visible reply and put the caller's data in
`output`. Check the advertised fields and required values on each
run, especially after a resume.

When a caller requires a structured result, send it on the final
call. For example, if the schema requires `data.summary` and lists
`review` as a decision, you can report a finding this way.

```json
{"content":"I found a missing check.","next":"send_and_end_turn","output":{"decision":"review","data":{"summary":"The script ignored the exit status."}}}
```

For progress, use `next="send_and_continue"` and omit `output`.
To wait for work that can wake you, use
`next="log_quietly_and_end_turn"` with a brief note in `content`
and omit `output`. A progress message or wait leaves the result due.

## Diagnose a script

- **Missing field on stdout.** A top-level custom field can validate
  and then disappear. Put it under `data` in the schema and in the
  result. Check the exit status first. Parse stdout separately from
  stderr and verify the returned fields.
- **Missing decision.** Check `EVENER_ALLOWED_DECISIONS` in the
  launching process. The output schema needs an object with a
  `properties` map. Inline definitions. Even a local `#/$defs/…`
  reference can fail inside the tool schema and leave the tool
  with its default fields. Check
  the advertised enum and verify the returned choice before routing.
- **Rejected or missing tool.** Avoid built-in names such as
  `run_code` even when disabled. Try `respond` on a new run. A resumed
  session keeps its saved name. Reapply the desired schema and decision list at launch.

Test with disposable input before attaching a result to a job that
writes files or starts other work. A decision never authorizes an action.
