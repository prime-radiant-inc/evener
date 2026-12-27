# Runbook: truncation-waste

Did the session keep requesting more output than it could read?

## HEALTHY

Fewer than three recorded tool results contain a truncation marker.
An initial broad search followed by a narrower query can be useful.

## INSPECT

Call `doctor_evener` with `command: "transcript"`, the target
`selector`, and `health: true`. To reproduce the check in a shell,
set `ref` to that selector and run

```sh
evener doctor transcript "$ref" --health --json
```

## CLASSIFY

```yaml
audit:
  - title: "Repeated truncated tool output"
    severity: medium
    category: truncation
    metric: truncation_warnings
    op: ">="
    value: 3
```

- Check `truncation_warnings`. Inspect the results with `transcript`
  and a narrow `range`. Use `full_text: true` if the preview hides
  the marker. Full text only reveals what the transcript retained.
- Compare the calls before and after each warning. Look for a smaller
  search scope, a bounded read, or paging. Check which part of the
  output the tool kept before concluding that evidence was lost.
- Confirm that the result itself was truncated. Doctor counts each
  result containing a current or legacy marker once. A result quoting
  a warning can also match.
