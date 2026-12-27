# Retaining tool output

A tool may have read a changing file or run a costly command. Preserve
the exact result the model would have received before the registry
shortened it. That lets an agent recover omitted bytes without repeating
the operation. See [how to page or search a result](../../../docs/tools/transcripts.md#truncated-result-artifact-evidence).

## Choose the right source

| Source | What it preserves | Lifetime |
| --- | --- | --- |
| Session transcript | Recorded turns, including the saved tool result and any receipt in it | Saved session |
| Shell `job:` ref | Retained bytes of one shell job, up to 8 MiB | While its journal and output survive |
| `artifact:` ref | All the bytes accepted by this store for one result | Current root session tree |

A transcript entry can outlive the artifact it names. A delegate's
`artifacts_dir` is a separate directory for files. Never use it to
resolve these refs. A ref reveals neither a path nor tool arguments.

## Preserve the right bytes

1. [The registry](../tool/registry.go) applies character and line
   limits in `truncateResult`. `RecoverableOutput` holds the input to
   that step. `Output` carries the bounded reply. A `TextResult` can
   override the event's `FullOutput` without changing the text to
   recover. A difference between the two strings alone does not
   trigger capture.
2. In [tool dispatch](../../session_tools.go),
   [`retainToolArtifact`](../../session_tool_artifacts.go) checks
   `Truncated`. On success it appends the ref and a read instruction
   to `Output`. The end event can carry `output_ref` even when the
   event's text is an excerpt. A failed write appends `retention_failed`
   and leaves the tool's success or error status intact.
3. Preserve the exceptions. A tool that already handled retention
   can supply `PreRetainedArtifactRef` with `ArtifactRetentionHandled`.
   A `StateResult` that requires complete delivery fails if the registry
   would truncate it. A tool's own page boundary or match limit can
   omit data before the registry sees it.
4. Check [live history](../../tool_output_fold.go) separately. Without
   an explicit output limit, a successful text `grep` result over
   6 KiB can acquire a ref even if it fit the registry limit. Evener
   can show a larger preview for one turn and keep a shorter digest
   in model history. This step leaves the saved result alone.

[Tool selection](../../subagents.go) uses `ensureRecoveryReader` to
keep `read_transcript` with registered tools that have a positive
character or line limit. Preserve the parent's tool restrictions when
narrowing a delegate's tools. Exercise built-in and plugin allowlists.

## Bound the store

The root tries the process temporary directory and then the user cache
directory. If both attempts fail, the session starts, emits
`artifact_store_unavailable` after session start, and runs without full
output retention. Descendants inherit that state or share the root's
store. A child cannot create a replacement for a missing inherited
store.

[Store.Put](store.go) serializes admission and writes under a lock.
The defaults allow up to 4,096 refs and 512 MiB of payload per tree.
Exceeding either limit rejects the new write. Previously issued refs
remain in the map. Each ID encodes 16 random bytes as 32 lowercase hex
digits. `Open` checks the syntax and looks up the exact ref in this
store's map. Keep refs private. The retained text may include secrets.

On Unix the directory has mode `0700` and the files `0600`. The host
opens the file for the reader. A tool needs no sandbox exception for
the directory. [Root shutdown](../../session_close.go) closes descendants
before closing the owned store. `Close` invalidates the map and attempts
to remove the directory. It can return a cleanup error.

At store creation, [Unix cleanup](reclaim_unix.go) checks directories
named `evener-artifacts-pid-<pid>-<suffix>` under that base. Only
directories owned by the same user with a dead owner process qualify
for removal. An unmarked directory or a reused live PID can leave
files behind. [Other platforms](reclaim_other.go) skip this cleanup.
[Idle retirement](../../../docs/internals/daemon-idle-retirement.md)
also closes the store. A new runtime can resume the saved session under
the same ID. It cannot reopen earlier refs.

## Verify a change

Run these checks from the repository root.

```sh
go test -race ./agent/internal/artifactstore
go test ./agent/internal/tool
go test ./agent -run 'Test.*(RetainToolArtifact|ArtifactStore|ReadTranscriptArtifact|ReadTranscriptRetained|ReadRetainedPage|SearchRetained|RecoverableGrepReceiptReplayEndToEnd)'
```

- Return different event and model text. Force head, tail, and line
  limits. Reassemble pages and compare with the original model bytes.
  Split a UTF-8 character across pages. Check binary data and EOF.
- Use a real workspace search with enough matches to cut the inline
  reply. Repeat the pattern against the artifact. Verify the omitted
  hits without running the tool again. Cross both the 100-match and
  serialized size limits. Check context, oversized lines, and exact
  continuation offsets against the input.
- Exercise a failed write, exhausted budget, absent store, and expired
  ref. Run concurrent puts and reads under the race detector. Close a
  child, then its root, and check an independent tree throughout.
