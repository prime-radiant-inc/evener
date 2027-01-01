# ACP tool calls

Use this guide when an external harness lists a tool but cannot call
it, or when a change fails to reach the thread. For configuration,
see [ACP child sessions](acp-children.md) and [harness modes](../product/acp-harnesses.md#give-the-harness-eveners-mcp-tools).
For a lost reply, start with [the recovery table](../../internal/bundled/skills/operating-evener/references/external-harnesses.md#recover-from-a-lost-reply-in-traditional-mode).

## Trace the grant

1. Compare [registry policy](../../internal/acpprofile/profile.go)
   with the saved root. The loader decodes `mcp` and each profile
   table separately. It checks unknown registry keys outside that
   namespace. A policy alone never registers a harness. A
   [managed profile](../../internal/acpprofile/managed.go) keeps its
   private connector directory and launch checks.
2. [The worker](../../cmd/evener/serve_acp.go) records
   `MCPToolsEnabled`, `MCPMode` for Full, and `MCPChildrenEnabled`
   for delegation. On resume, a Traditional root with tools can
   still use them if the profile now selects Full. It keeps the
   Traditional tools. Removing Full lets a Full root resume with
   calls to its tools-only host revoked. Delegation still uses
   the intersection of the saved and current lists. Losing the
   last allowed child blocks starts and follow-ups. Existing child
   reports and stop controls can still work.
3. On setup or supported resume the worker supplies a single
   `evener` server for these grants. The harness starts the absolute
   Evener executable with `acp-mcp-helper` over stdio. The descriptor
   sets only `EVENER_MCP_ADDR` and `EVENER_MCP_GRANT`. Keep both
   out of logs. The grant belongs to this live binding and expires
   with its private socket. A failed setup closes the service.
4. The [helper](../../internal/reviewmcp/stdio.go) serves the tool
   list it obtained at startup. The [relay](../../internal/reviewmcp/relay.go)
   uses HTTP over a private Unix socket to the issuing worker.
   `GET /tools` has a 30-second timeout. A failed lookup can leave
   an empty list. `POST /call` carries one call and its metadata.
   Both requests carry the grant. Neither goes through the hub.
5. [Dispatch](../../cmd/evener/serve_acp_surfaces.go) checks admission
   even when a name appeared in `tools/list`. The helper can answer
   initialization and list requests before the binding commits.
   A tool call must wait. Full dispatch uses the tools-only host.
   The ten Traditional handlers below use the stores directly.

| JSON-RPC error | Check |
| --- | --- |
| `-32010` | Missing or wrong grant, setup still in progress, or no current access to this set of tools |
| `-32011` | Tool outside the implemented set |
| `-32012` | No live parent prompt for a mutation |

A validation or storage failure can reach the caller as a tool result
with `isError`. If the worker never answers, inspect state before retrying.
The relay has no request ID for deduplicating Traditional writes.

## Follow the state change

### Whiteboards and links

The harness reads the human note from the client mutation journal.
When the journal has no note, `acpHumanNote` uses the metadata copy.
A read error reaches `notes_read` as a tool error. The reply also
includes the agent note and link list.

Keep agent-note and link changes under
[`Store.UpdateMeta`](../../internal/acpbridge/store.go) with turn
settlement and title updates. It compares a shallow copy before
saving. [`ApplySessionURLAdd`](../../agent/session_notes_mutations.go)
replaces the URL slice so a label edit cannot change both sides of that
comparison.
`urls_add` validates against the working directory and session
artifacts. A new canonical URL gets a fresh ID and `addedBy` of
`agent`. Adding the same URL again replaces its label and preserves
its ID, author, and time. Test a label over 280 characters, a 51st
distinct link, and removal of an unknown ID.

For human edits, `notes/human/set` and `urls/remove` use the
worker's headless client mutation store. A changed human note can
reach the harness as steering. Check `mutations/<sessionID>.json`
with `evener doctor mutations SESSION` and the [same state root](../cli.md#doctor-session-selectors).
For `evener/mutation/status` the
[worker](../../cmd/evener/serve_acp_worker.go), its fault fallback,
and the [archive reader](../../cmd/evener-hub/app_mutation_status.go)
merge native receipts with older `acp.json` receipts. These receipts
cannot tell you whether the harness's MCP call took effect.

### Tasks

`task_list` reads the same store as `evener/tasks/list`. A missing,
null, or empty array for both `add` and `update` means a view. Either
nonempty array requires a live prompt. A value of the wrong type
also trips that check. The schema omits `reasoning_effort`. Test an
unknown task ID, a second task in progress, and an empty update object.

`MutateAndPublish` orders the change and its event by epoch and
revision. The reply includes the started and settled state. A start
can queue a current-task reminder. Exhausting the list can queue a
completion reminder. A warning about advancing to the next task or
delivering steering leaves the committed update intact.

### Memory

[Scope resolution](../../agent/session_memory.go) uses the host's
default state root and the saved `Config.MemoryProjectID`. Personal
pages live in `memory/`. Project pages need a bound project and
live in `projects/<id>/memory/`. Changing the session directory
alone does not isolate personal memory.

`memory_read` lists pages and renders `MEMORY.md` without migrating
the scope. The generated index cannot be changed by any of the three
mutation tools. The schema omits `vision_prompt` and `pages`. A read
refuses media recognized by the image and document parsers.

A write needs `scope`, `file_path`, `when`, and `body`. Writes and
edits [stamp](../../agent/internal/memoryview/runtime.go) eligible Markdown
pages with `updated` and `by`. Other files and some frontmatter,
including flow mappings, can lack these fields.

Inspect [the audit journal](../../cmd/evener/serve_acp_mcp_memory_audit.go)
at `<sessionDir>/mcp-memory-audit.jsonl`. It lives and expires with
the session. Before writing, editing, or deleting a page, the worker
appends and syncs an `attempt` with the time, session ID, operation,
scope, and path. Creation also syncs the parent directory where
supported. An audit failure here prevents the operation.

A best-effort `result` carries the operation, path, and outcome
(`ok` or `failed`). It omits scope and a unique attempt ID.
Concurrent work on the same path can make pairing ambiguous.
Inspect the page itself. A harness can omit tool activity from
the transcript.

## Check a restored thread

After `ReplaceAppIdentity`, the worker calls `SeedAppResumeState`
before serving reads. A restored root needs notes, links, a task
summary, and the task publication cursor. A fresh root needs the
cursor too. Without it the server can drop task updates. No synthetic
session-start event fills these fields.

[Live capabilities](../../server/appwire_thread_projection.go) expose
`SharedNotes` when both human actions are wired and the thread is
open. The [server](../../server/server.go) advertises tasks for an
opted-in root. A worker serving history after a failed harness resume
can still handle local edits. Distinguish that state from a closed
thread. Check the [archive](../../cmd/evener-hub/acp_archive.go),
[past-root fingerprint](../../cmd/evener-hub/internal/hubcore/past_root_fingerprint.go),
and [relay](../../cmd/evener-hub/app_relay_types.go) if an archived
or remote view loses the saved capability.

## Regression checks

Run the scripted worker tests from the repository root.

```sh
go test -run '^Test(ServeACPMCP|ACPMCP|MCPMemoryAudit|MCPMode|MCPOverlay|MCPChildren|SetMCPMode)' \
  -skip '^TestServeACPMCPLive(HarnessToolCall|DelegatedTurn)$' \
  ./internal/acpprofile ./cmd/evener
```

Check wrong and expired grants, idle writes, a revoked resume, and a
failure to append the audit attempt. Compare the first thread read
with the saved state. Test an actual tool call through the helper
before claiming connector support. A connection check alone cannot
prove that the vendor forwards session servers or accepts a tool call.
