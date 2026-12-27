# Runbook: assistant-fabrication

Did assistant text imitate user input, a runtime message, or a tool call?

## HEALTHY

`assistant_fabrications` is zero. Doctor checks non-machinery text
in recorded `ASSISTANT` turns, skipping recognized code spans, code
blocks, quotes, and list items.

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
  - title: "Assistant fabricated harness or user input envelope"
    severity: high
    category: assistant_fabrication
    suggested_fix: diagnosis
    metric: assistant_fabrications.harness_envelope
    op: ">="
    value: 1
  - title: "Assistant leaked unparsed tool-call markup"
    severity: medium
    category: assistant_fabrication
    suggested_fix: diagnosis
    metric: assistant_fabrications.tool_markup
    op: ">="
    value: 1
```

- Inspect `assistant_fabrications_by_kind`. Read the suspect turns
  with `transcript`, a narrow `range`, and `full_text: true`. Distinguish
  an example from text that a later turn treated as an instruction.
- Check for a corresponding `USER_INPUT` or `STEERING` turn. Use
  `mutations` to look for relevant client receipts. Check subsequent
  tool requests and results for effects such as a memory write or a
  delegate launch. A receipt alone cannot establish those effects.

## Recognize a match

Doctor counts a turn once. `harness_envelope` takes precedence over
`tool_markup`. Examples include a line starting with
`<delegate-notification>`, a standalone `[CONTEXT SUMMARY]`, and
`[answers]` followed by a numbered answer. Raw tool tags such as
`<invoke>` match at the start of eligible lines. DSML tokens can
match within a line. A match identifies text to investigate. It
cannot establish who introduced it or whether a tool ran.
