# transcript-read-jsonl-debug-hatch: semantic JSONL

**What this covers**: the debug format of `read_transcript`. `format:"jsonl"`
returns bounded semantic transcript-v2 records: a header plus conversation
entries, with neither the system prompt nor provider API records. Markdown
remains the preferred comprehension format.

This is an opt-in/manual product scenario. Default Go tests use deterministic
fixtures and do not require provider credentials or network access.

## Pre-state

- Built evener binary, into this run's own directory — never a fixed
  `/tmp/evener` that a second card running at the same time would
  overwrite mid-run (kata `k2rx`):
  ```bash
  run=$(mktemp -d -t evener-e2e-XXXXXX)
  go build -o "$run/evener" ./cmd/evener
  ```
- Creds exported into the child env:
  ```bash
  set -a; . "$PWD/.env"; set +a
  ```
- A live model (`oai-work/gpt-5.5`).
- State persistence on (default for the CLI).

## Steps

1. Shared project dir (same `--dir` means the same bucket):
   ```bash
   proj=$(mktemp -d -t evener-e2e-jsonl-XXXXX)
   ```

2. **Session A - create one small semantic transcript:**
   ```bash
   "$run/evener" --model oai-work/gpt-5.5 --dir "$proj" \
     "Reply with the literal text OK and stop."
   ```
   Wait for exit 0.

3. **Session B - read it as JSONL:**
   ```bash
   "$run/evener" --model oai-work/gpt-5.5 --dir "$proj" \
     "Find the earlier OK session in this project and retain its transcript_ref as A_REF. Call read_transcript with transcript_ref=A_REF and format=jsonl. Confirm every non-empty line is a JSON object and that the grammar is exactly one header followed only by entries, with no system_prompt field or provider request/response record. Finally, if your goal were to understand what the session did, state which transcript format you would use and why."
   ```

## Expected

- The JSONL call returns `content_type: application/x-ndjson` and valid
  newline-delimited objects whose kinds are only `header` and `entry`.
  `system_prompt` and provider request/response records are absent. `meta.hint`
  identifies the data as semantic and recommends markdown for comprehension.
- For comprehension, session B chooses markdown (or outline first, then a
  focused markdown range), not JSONL.

Falsification:

- JSONL exposes `system_prompt` or any provider request/response
  body.
- The agent chooses JSONL as its comprehension format.

## Cleanup

```bash
rm -rf "$proj" "$run"
```

## Sharp edges

- Transcript JSONL remains bounded and semantic. It is a format-debug lane, not
  byte-for-byte replay of private provider traffic.
