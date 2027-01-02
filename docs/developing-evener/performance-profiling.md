# Performance profiling

Start with the local benchmark for a regression, round timings for a slow
turn, or a heap profile for growth across turns. Keep traces, profiles,
and logs private. They can reveal command lines, prompts, and local paths.

## Synthetic benchmark

From the repository root, run the same command on each revision under a
similar load. It needs no provider account.

```sh
go test ./agent -run '^$' -bench '^BenchmarkRoundOverhead$' -benchtime=10x -count=1
```

[`BenchmarkRoundOverhead`](../../agent/blackbox_agent_test.go) starts a
fresh session per iteration. A scripted provider requests two shell
calls and then `communicate`. The `us/round-overhead` metric subtracts
10 ms of simulated latency per round from the elapsed time and divides
by the number of rounds. It includes session setup, tool execution,
scheduling delays, and shutdown. The standard `ns/op` covers the whole
iteration, including simulated latency.

## Round timings

Use `--verbose` on a CLI run to send newline-delimited JSON events to
stderr. Other diagnostics can share that stream. Look for `ROUND_TIMINGS`
and compare the same `round` across runs. Early failures can skip the
event, and `evener serve --verbose` can drop events if stderr falls behind.

[`events.RoundTimings`](../../agent/events/round_timings.go) reports
elapsed time in nanoseconds. Divide by 1,000,000 for milliseconds.

| Field | Work to inspect |
|---|---|
| `system_prompt_ns` | Preparing the system prompt |
| `tool_defs_ns` | Taking the cached tool definitions for this request |
| `context_mgmt_ns` | Checking context pressure and compacting history |
| `history_expand_ns` | Copying and expanding the session history |
| `request_build_ns` | Shaping messages, budgeting tokens, planning continuation, and admitting skills |
| `llm_call_ns` | Calling the model |
| `tool_exec_ns` | Running the tool batch |
| `persistence_ns` | Persisting tool results |
| `after_action_ns` | Running the strategy's post-action work |
| `loop_overhead_ns` | Time left after subtracting the measured phases from the round |
| `total_round_ns` | The round through the point where Evener takes the measurement |

A model call can involve several attempts, and tools can overlap. Use
the measured phases to locate delays. Subtracting the sum of attempt
and tool durations from wall time can count the same interval twice.

For a session with `--api-log on`, run `evener doctor apilog "$session"`
with the session ID or transcript reference. Compare `latency_ms` in
`--json` output by attempt group. Check `calls_truncated` before using
the rows. [OpenAI spend diagnostics](../internals/openai-spend-diagnostics.md)
explains the limits and token counts. For a session without an API log,
use `evener doctor transcript "$session" --health` to check tool counts
and errors. The transcript cannot recover provider timing.

## CLI profiling flags

To profile an authorized task, add `--cpu-profile "$out/cpu.prof"` or
`--trace "$out/trace.out"` to the one-shot or `serve` command. First set
`out=$(mktemp -d)`. Let the process exit normally to finish the file.
Use the matching tool for each capture.

```sh
go tool pprof -top "$out/cpu.prof"
go tool trace -http=127.0.0.1:0 "$out/trace.out"
```

CPU samples show where the process spent CPU time. Use the execution
trace to investigate blocking and scheduling.

## Live profiling of `evener serve` and `evener hub`

Set `EVENER_PPROF_ADDR` **before** starting the process. Leave it unset
to disable profiling. Go's pprof handlers run on a separate listener
without hub authentication. Use a trusted host and keep the listener
private.

```sh
EVENER_PPROF_ADDR=127.0.0.1:0 evener hub
```

[`StartLivePprof`](../../cmdutil/pprof.go) accepts `localhost` or a
loopback IP and a valid port. Invalid addresses stop startup. A bind
failure logs a warning and leaves the process running without profiles.
Local daemons that inherit a fixed port from the hub can collide with
it. Port `0` lets the OS choose a free port for each process.

Take the URL from the **target process's** startup log. The hub and
each daemon have different heaps. In a second shell, replace the sample
port below and take a heap profile or a 30-second CPU profile.

```sh
base=http://127.0.0.1:41873/debug/pprof
go tool pprof -top "$base/heap"
go tool pprof -top "$base/profile?seconds=30"
```

The index at `$base/` lists other profiles. Stop the process when the
test ends. Restart without `EVENER_PPROF_ADDR` to close profiling access.

## Memory profiling

[`TestMemHarness`](../../cmd/evener/memharness_test.go) drives a real
in-process `evener serve` over AppWire with a scripted provider. It
skips the test unless you supply `-memharness-out`. Use a fresh directory
for each run because the harness appends to `report.txt` and replaces
profiles with matching names.

```sh
out=$(mktemp -d)
go test ./cmd/evener -run '^TestMemHarness$' -count=1 -timeout 10m \
  -memharness-out="$out" -memharness-turns=2 -memharness-rounds=1 -memharness-every=1
cat "$out/report.txt"
go tool pprof -sample_index=inuse_space -top -cum \
  -diff_base "$out/heap-t001.pprof" "$out/heap-t002.pprof"
```

Compare `inuse_space` for retained memory and `alloc_space` for allocation
volume. Each sample records live heap and memory the runtime has yet to
return to the OS before and after garbage collection. It also reports
cumulative allocations, transcript size, and model calls. Compare the
`daemon` line for peak RSS and CPU across builds. The harness collects
those figures after shutdown, before it decodes the transcript and job
output for verification. That verification can exceed the daemon's peak.

Choose one change at a time for longer runs.

- The defaults drive 200 turns of five tool rounds each and sample every
  25 turns. Set a longer test timeout for that workload. Keep the sample
  interval positive.
- Add `-memharness-delegates` to replace the first tool round of each turn
  with a delegate. Add `-memharness-idle=45s` for a final idle sample.
- Use `-memharness-provenance=legacy` to exercise records with provider
  and model but no protocol. The default records the protocol too.
- To measure resume, use `-memharness-state` with a **private copy** of a
  stopped session's state directory, `-memharness-resume` with its ID,
  and `-memharness-turns=0`. The state directory contains `sessions/`.
  Resume can modify that state. Use a session with the default
  `communicate` result tool. Run only against trusted test data.

The harness correlates inputs with receipts and checks for outstanding
work from this run before sampling. After shutdown it checks the recorded
turns, tool rounds, shell output, and provider provenance. Investigate
any verification failure before comparing profiles.
