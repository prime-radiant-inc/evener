# OpenAI spend diagnostics

Use `evener doctor apilog` to see which attempts consumed tokens and
whether retries or changes to the prompt explain a spike. Check the
provider's billing records for the actual charge.

## Quick audit

Evener leaves API logging off by default. For a controlled reproduction,
start the session with `--api-log on` only if you can store provider
requests and responses privately. Protect the session's `.api.jsonl`
file. The transcript cannot supply missing provider records.

Set `session` to the session ID or transcript reference. If the run used
a custom state directory, pass the same `--state-dir` to each command.

```sh
evener doctor apilog "$session" --summary
evener doctor apilog "$session" --json
evener doctor apilog "$session" --cache-spikes --threshold 50000 --json
evener doctor apilog "$session" --health
```

1. Check the summary for calls, errors, empty responses, token counts,
   and average latency. Each retry counts as another attempt. Use
   `--health` to count groups with at least three recorded attempts.
2. Check `calls` for large uncached inputs. The threshold includes the
   boundary and defaults to 50,000 tokens. An attempt with no recorded
   input count cannot match. The first request may fill a cold cache.
   For repeated spikes, compare tool output volume, changes to the prompt
   prefix, compaction, and switches of model or endpoint.
3. In the unfiltered JSON, group attempts by `attempt_group_id` and
   check `finish_reason` when present. A settlement records the outcome
   of the outer call. A missing final count (`-` in text) can mean
   `unsettled` at clean EOF or `unknown_outside_range` if the log ends
   partway through a record. Recheck a live session before drawing
   conclusions.

The detail view keeps the latest 100 matching attempts. Check
`matching_calls` and `calls_truncated` before counting rows. The separate
`settlements` list keeps up to 100 recent records regardless of the
attempt filter. Totals cover **all recorded attempts** in the session,
even when the filter matches none. `--summary` shortens text output only.

## Read the token counts

The [Responses adapter](../../llm/providers/responses/response.go)
subtracts cached tokens from the provider's input count once, with a
floor of zero. Suppose the provider reports 80,000 input tokens, 60,000
cached tokens, 1,000 output tokens, and 81,000 total tokens.

| JSON field | Value | Meaning |
|---|---:|---|
| `input_tokens` and `uncached_input_tokens` | 20,000 | The same new input, shown as `in_tok` and `uncached`. This attempt falls below the default spike threshold. |
| `cache_read_tokens` | 60,000 | Input served from the prompt cache. |
| `output_tokens` | 1,000 | Output reported by the provider. |
| `totals.total_tokens` for this attempt alone | 81,000 | The recorded total can include cached input. Summing normalized input and output would give 21,000. |

Doctor sums each available counter independently. A missing counter
leaves a gap in the evidence. JSON totals also include `cache_write_tokens`
and `cache_write_1h_tokens` when the log supplies them.

## Check the cache key and retention separately

For a nonblank session ID, `Session.applyModelRequestMetadata` fills
a blank `prompt_cache_key` with `evener-session-<session-id>` and a blank
`prompt_cache_retention` with `24h`. It preserves explicit values at this
stage.

[`llm.ShapeRequest`](../../llm/registry_shape.go) then checks the
resolved model and endpoint's capabilities for **each** field. It can
drop either field, even an explicit value. For example, a fallback can
keep the key and drop retention. Check the resolved capabilities on
each attempt before inferring what reached the provider. A stable key
alone cannot guarantee a cache hit.

See the [session request tests](../../agent/session_openai_prompt_cache_test.go)
and [doctor command reference](../../cmd/evener-doctor/README.md).
