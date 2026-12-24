# Writing Memory-Efficient Code

Memory efficiency is part of correctness in Evener. A hub holds many sessions
at once, a daemon holds a long conversation, and both live for hours or days.
A change that adds a few hundred bytes to a resident row or a few MiB to a
per-connection cache multiplies across that lifetime. Treat retention as a
design decision, not a cleanup task.

The rule is: measure the cost, bound it, and prove the bound. Guessing creates
both waste and over-engineering.

## Name the cost you are reducing

"Memory" covers three different quantities, and a fix for one can worsen
another:

- **Retained heap** is what stays reachable after the work finishes: caches,
  resident rows, open handles, session state. It sets the process's steady
  footprint.
- **Peak heap** is the largest live set during an operation. A decoder that
  holds a whole file plus its parsed form can double a spike even when it
  retains nothing.
- **Allocation churn** is bytes allocated per operation. It raises GC work and
  CPU even when the objects die immediately.

State which one a change targets. A cache trim reduces retained heap, a
streaming decoder reduces peak, and a reused buffer reduces churn.

## Bound every structure

### Give caches a byte budget and an exit

An entry count alone is not a memory bound: entries vary by orders of
magnitude. Pair a byte budget with a lifetime rule, and decide what happens
when the budget is full (evict oldest, skip caching, or return an error).
`navigation_cache_bytes` in [hub config](../../cmd/evener-hub/config.go) is a
64 MiB default budget on the navigation delta history, not a maximum number of
entries.

Every cache needs a removal path:

- Key expiry and eviction to the lifecycle that owns the data: session close,
  client detach, document close, watch clear.
- Clear caches when the underlying object is replaced or deleted.
- Bound the keys too. A map of every session ID seen since boot grows even
  when each value is tiny.
- Prefer several small bounded caches over one unbounded map of everything.

### Keep references, not payloads

If a payload already lives on disk, in a journal, or in a transcript, retain
the smallest fact that finds it again. Evener uses this pattern in
`persistedPairLog` ([agent/session.go](../../agent/session.go)), which keeps a
recorded entry's ordinal and re-reads the form at fold publication instead of
holding a second copy, and in `PastRow`/`PastEntry.MetaFor`
([hubcore/past_row.go](../../cmd/evener-hub/internal/hubcore/past_row.go)),
which keeps the fields a list filters and sorts on while loading full metadata
only for the rows a request returns.

A useful design exercise: write down what a resident structure holds per
entry, then multiply it by the largest realistic entry count. If the answer is
unbounded, the structure needs an index, an eviction rule, or a different
representation.

### Match readers to the data's lifetime

Do not read a file or journal to answer a small question:

- Decode headers or metadata before deciding whether the payload matters.
- Stream line-oriented formats with a capped reader instead of `os.ReadFile`.
- Keep offsets and lengths, and read the exact range on demand. The history
  stub keeps `TurnStored` beside a `TurnBodyStub`; `hydrateTurn` restores the
  payload only when a request needs it
  ([agent/history_stub.go](../../agent/history_stub.go),
  [agent/history_stub_mint.go](../../agent/history_stub_mint.go)).
- When the whole answer is needed, read it once and pass it along instead of
  re-decoding it at each layer.
- Fold a journal as it is decoded instead of collecting its events first.
  `jobstore.Store` keeps its folds and none of the events behind them, and a
  caller that needs a few raw events passes a filter
  (`LoadEventsWhere`, `ReadEventsWhere`).
- Ask a store for the records you use. `LoadJob`, `LoadJobsWhere`, and
  `SelectJobs` copy only what they return; `Load` copies every job the session
  ever ran. A finished job's command, description, intent, task, and output path
  stay in the journal, so each one returned also costs a read and a decode.
- Drop payloads during the scan, not after it. A resume decodes the whole
  transcript, and `releaseSupersededEntry`
  ([agent/superseded_entries.go](../../agent/superseded_entries.go)) strips
  each entry as soon as the scan passes the compaction that replaced it. A new
  restore step that reads an older entry's message must extend what it keeps.
- Keep what is left in a form its own size. `transcript.Entries`
  ([agent/transcript/entries.go](../../agent/transcript/entries.go)) holds a
  replaced entry in a tenth of an `Entry`, and `ReadAppended` adds what a restore
  step wrote instead of reading the transcript again.
- Checkpoint a fold whose answer is a small part of a large file. A resume reads
  every delegate transcript for the attention it owes, and
  [agent/attention_checkpoint.go](../../agent/attention_checkpoint.go) keeps the
  few lines that decide it beside the transcript. A checkpoint is derived data:
  verify that it still describes its source, and read the source when in doubt.

### Return the heap when the work ends

Allocation drives the collector, so a process that finishes a burst and then
waits is slow to give the burst's heap back. Hubs and session daemons collect once after a quiet
interval and return what they no longer use
([cmd/evener/quiet_memory.go](../../cmd/evener/quiet_memory.go)). That returns
free memory only. A cache nobody reads still needs its own exit, and long-lived
objects allocated among short-lived ones leave gaps that nothing returns.

## Go-specific traps

### Slices share backing arrays

Assigning or re-slicing a slice copies its header, not its elements. Two
slices can share one array, so a write through either is visible through both.
This includes `append`: appending to a slice with spare capacity writes into
the existing array.

A read-only slice is only read-only if no caller can append into spare
capacity, assign an element, or sort it. `slices.Clip(out)` sets the capacity
to the length, so a caller's append allocates instead of writing into the
builder's spare capacity. It does not copy the elements: an index write or an
in-place sort still mutates the shared array. When the caller needs
independent storage, return `slices.Clone(out)` instead, and clone any
reference-typed elements the caller may mutate.

Other slice rules that matter in evener:

- `append(dst, src...)` reuses `dst`'s capacity. Reusing a buffer is good
  while you own it and bad when a receiver retains it.
- A small subslice of a large buffer keeps the whole buffer alive. Copy the
  bytes you retain (`bytes.Clone`, `slices.Clone`, or `append([]T(nil), ...)`),
  and release the large buffer.
- A slice of pointers retains every pointed-to object. A slice of values
  retains the whole backing array, including unused capacity.
- Maps do not shrink after deletes. A high-water mark can justify rebuilding
  the map or using a different structure.

### String and byte conversions copy

Converting between `string` and `[]byte` ordinarily allocates and copies, even
when the value is never mutated afterward. Keep a hot path in one form:

- Search with `bytes.Contains` instead of `strings.Contains(string(b), ...)`.
- Write with `io.WriteString` or a `[]byte` buffer instead of concatenating
  strings.
- Keep parsed values in the form they will be consumed, and convert once at a
  boundary.

The compiler elides some conversions, so measure before contorting code. The
rule applies to hot paths and large payloads, not to startup logging.

### Deferred decoding beats eager parsing

A `json.RawMessage` or an encoded byte slice lets a reader skip fields it does
not need. This is how a cache can validate a small metadata header without
parsing the whole payload.

Remember that encoding changes size. Go's JSON encoder escapes `<`, `>`, and
`&` as six-byte `\u00XX` sequences, so a legal 2 MiB tool argument can become
12.6 MB on disk. Any bound on encoded data needs a check with the most
expansion-heavy legal input.

A journal's writer never refuses a record, so its readers place no limit on a
line: `transcript.DefaultMaxLineBytes`, `jobstore.DefaultMaxLineBytes` and
`delegatestore.DefaultMaxLineBytes` are unbounded, and the readers grow their
buffer to fit the line. A reader that needs a memory budget for one line, such
as the doctor's bounded scans, passes its own bound and degrades on
`ErrLineTooLong`.

### Concurrency multiplies buffers

A buffer allocated per goroutine, connection, or worker is multiplied by the
number of live owners. A 1 MiB read buffer is 1 MiB per session, and a pool of
16 workers holds 16 MiB. Count the multiplier before approving a design:

- Bound worker pools and their queues.
- Prefer one shared buffer with a lock or an explicit handoff when the work is
  not CPU-bound.
- Bound per-client queues by bytes, not only by message count.
- Release references when a connection, session, or subscription ends; a
  channel that outlives its owner retains everything queued on it.

`runtime.GOMAXPROCS(0)` is the default worker upper bound, and the decode pool
in [agent/transcript/resume_decode.go](../../agent/transcript/resume_decode.go)
shows the pattern: bounded concurrency, a memory budget, and a completion path
that lets every worker exit.

## Web and native clients

The same ownership rules apply in the browser:

- Pair every `URL.createObjectURL` with `URL.revokeObjectURL`, and revoke all
  outstanding URLs when the owning store or pane is torn down
  ([attachmentHydration.ts](../../cmd/evener-hub/frontend/src/stores/attachmentHydration.ts)
  does both).
- Treat a browser cache as disposable. Bound it by bytes, handle quota
  failures, and never require the cache for correctness.
- Release subscription and store references when a pane closes
  (`releaseThread` in
  [threads.ts](../../cmd/evener-hub/frontend/src/stores/threads.ts)); a retained
  model is retained data plus its listeners.
- Measure with the browser's task manager and devtools memory tools, not only
  Go profiles. A growing detached-DOM count is a leak even when the JS heap
  looks flat.

## Measure before and after

### Unit-level allocation checks

Use allocation counts for deterministic regression tests. They are far less
noisy than wall-clock time.

```go
func TestBuildRowAllocs(t *testing.T) {
	buildRow() // warm lazy state
	allocs := testing.AllocsPerRun(20, func() {
		_ = buildRow()
	})
	if allocs > 3 {
		t.Fatalf("buildRow allocated %v times, want at most 3", allocs)
	}
}
```

`testing.AllocsPerRun` pins `GOMAXPROCS` to 1, so do not use `t.Parallel` in
tests that call it. Warm up before measuring. The repo's
[allocsPerProjection](../../internal/apptranscript/turnsfromentries_work_avoided_test.go)
helper is a worked example, including how to read `runtime.MemStats` for
allocated bytes.

For broader comparisons, run a benchmark with allocation reporting:

```bash
go test ./agent/internal/jobstore -run '^$' -bench . -benchmem -count 10
```

Keep benchmark inputs fixed. Report allocation counts and bytes separately
from elapsed time, and never assert on elapsed time in a correctness test.

### Heap and allocation profiles

Use `inuse_space` for retained heap, `alloc_space` for churn, and `-diff_base`
between two profiles or two builds. The exact invocation is in
[performance-profiling.md](performance-profiling.md#memory-profiling).

For a live process, start it with `EVENER_PPROF_ADDR=127.0.0.1:0`, read the
bound port from the newest `pprof listening` log line, and fetch the heap:

```bash
addr=127.0.0.1:41873
curl -s "http://$addr/debug/pprof/heap" -o /tmp/heap.pprof
go tool pprof -sample_index=inuse_space -top -cum /tmp/heap.pprof
go tool pprof -sample_index=alloc_space -top /tmp/heap.pprof
```

Take more than one sample. A hub's total heap moves with connected clients,
background sweeps, and whichever session is active, so a single before/after
number is not evidence. Compare the symbol or subsystem you changed, and say
what else moved. The hub re-execs at startup and picks a fresh pprof port, so
use the newest log line after any restart; the
[environment guide](environment.md) documents the knob.

### Prove the bound

A behavior test can pin the memory property even when it cannot measure
bytes:

- Fill a cache past its bound and assert the eviction or refusal.
- Write a payload, drop it, and assert hydration restores it exactly.
- Assert that a stateless session never stubs, because it has no transcript
  to re-read.
- Assert that a rewritten model copy drops its stored range, so a later
  hydration cannot resurrect the raw bytes.

These tests fail when a future change makes retention worse, without relying
on a flaky memory measurement.

## Review checklist

Before approving a change, ask:

1. What does this retain per session, connection, request, or entry, and what
   is the largest realistic count?
2. Who frees it? Name the lifecycle event. If there is none, it is a leak.
3. What is the byte bound? An entry count is not a byte bound.
4. How many copies exist? Count queue payloads, journal payloads, decoded
   forms, snapshots, and any slice that shares a backing array.
5. What is the concurrency multiplier?
6. Does the read path allocate or decode more than the data it returns?
7. What happens when the bound is hit: eviction, refusal, or silent growth?
8. What is the evidence: benchmark, profile, allocation test, or behavior
   test?
9. Did the change avoid unrelated churn? A clean design does not justify
   rewriting an adjacent structure for a theoretical byte saving.

For measurement commands, profile types, the live pprof endpoint, and the
memory harness, see [performance-profiling.md](performance-profiling.md).
