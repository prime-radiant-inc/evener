# Write previews and complete file downloads implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Inspect the historical write inline, inspect the live file beside it, and download the actual file from its owner.

**Architecture:** Keep the transcript on recorded arguments and the pane on its established FileReference and document reader. Keep previews capped at 512 KiB. Expose full remote bytes only through an explicit download of bounded file ranges from the owning hub.

**Tech Stack:** React, TypeScript, existing Evener widgets and AppWire, Go `net/http` and confined file reads.

[Current document read and download contract](../../internals/evener-hub-web-routing.md#session-document-reads)

## Global constraints

No new widgets, dependencies or arbitrary-path serving. No native UI redesign. Tests must assert behavior, not translated copy. DeepSeek 4.1 Flash implements; the coordinator reads the diffs and independently exercises the result.

## Review focus

1. Recorded empty or missing source, a failed write, and a write longer than the inline budget must remain distinguishable.
2. A scratch file must open under its retained root, even if a workspace file has the same name.
3. The phone hides the scaffold header; raw and download must remain reachable. An independent document must not inherit another document's mode.
4. Check the bytes of a multichunk remote download, a resumed range, `HEAD`, and an empty file. The controller must not read a same-named local file.
5. A host going away, a changed file, or a short/malformed chunk cannot silently produce a complete attachment. A preview must still request only the head.

---

### Task 1: Transcript write and Open beside

- [ ] Extend `cmd/evener-hub/frontend/src/panes/session/transcript/tools/editTools.test.tsx`, `fileOpenBeside.test.tsx`, and the relevant `ToolCallItem` tests. Prove body/source, fallbacks and the real scratch-bound pane destination. Watch the new behavior fail on main.
- [ ] In the write descriptor and `tools/bodies.tsx`, use recorded `argumentsJSON.content` as literal code; retain the receipt fallback without changing other tools. Resolve the file once with `bindServedPath(path, cwd, servedRoots)` and pass that reference to `openDocBeside`.
- [ ] Run the changed Vitest suites plus the neighboring memory/read tests, format, and commit only the transcript unit.

### Task 2: Responsive document actions

- [ ] Extend `cmd/evener-hub/frontend/src/panes/doc/DocPane.test.tsx`: switch a real Markdown body both ways, preserve the read, and capture the attachment target/filename for local and host-qualified references. Cover non-Markdown and document changes. Run red first.
- [ ] In `DocPane.tsx` and `docpane.module.css`, use the existing segmented control and Download button above the document content. Keep the established `docDownloadURL(origin, session, reference.readTarget)` for both hosts. Keep reload, zoom, notices, and native share intact.
- [ ] Run the doc-pane suites and verify the actions fit a phone and a narrow docked pane. Format and commit only the pane unit.

### Task 3: Full remote download

- [ ] Extend `cmd/evener-hub/doc_download_test.go` and the owner/remote route integration fixtures. First demonstrate that a host-qualified `format=download` refuses the real remote file while its raw preview succeeds. Pin the partial transfer, HTTP metadata, and owner-isolation cases from Review focus.
- [ ] Add a typed `evener/session/documentDownloadChunk` owner method in `appwire/{types_protocol,types_turn,protocol}.go`, register it in `cmd/evener-hub/app_rpc.go`, and expose it through `cmd/evener-hub/internal/appsource/remote_hub_source.go`. Each request names a local session, served path, offset and bounded length; each reply identifies its data offset, file size/version and bytes. There is no cursor to leak and no unbounded RPC payload. Resolve and open through the existing regular-file path used by document serving.
- [ ] In the controller's `doc_serve.go` / `doc_proxy.go` path, route `format=download` to that owner. Stream bounded chunks using the request context, validating offsets, size/version and byte counts; stop on mutation, cancellation, or owner errors. Reuse attachment headers and Go's range handling instead of a second parser. Keep the existing `format=raw` path unchanged.
- [ ] Run focused owner/remote/HTTP integration tests, AppWire schema checks and regeneration as required. Update the remote sessions/product contract and commit the transfer unit.

### Task 4: Independent acceptance

- [ ] Review all production diffs and test assertions; integrate in an isolated worktree. Re-run targeted Go, Vitest, typecheck and formatting checks against the combined tree.
- [ ] Exercise desktop and narrow screen actions; prove the actual downloaded bytes match the owning file past the preview limit. Record checks and any outstanding limitations.
