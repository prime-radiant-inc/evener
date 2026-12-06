# Job card redesign Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make every surface that shows a job answer "what did I launch?" and "what is it doing now?" at a glance: the stated intent is the job's identity everywhere, the command pretty-prints and grows unbounded (no nested scroll boxes), and the hover card and transcript row show a bounded latest output tail.

**Architecture:** One optional `job?: JobActivityJob` field rides the existing `evener/jobs/output` response (the same projection `evener/jobs/get` returns, composed by the daemon from the owner-authoritative record the output read already resolves), so the hover card and the transcript's backgrounded shell row read tail + status/settlement metadata from one bounded fetch. The log pane's command becomes the scroll-away preamble of the same scroll surface as the virtualized output. The sidebar Jobs row drops the raw command and ID link and shows a 2-line intent + status/time.

**Tech Stack:** Go (appwire wire shapes + agent daemon), TypeScript/React (hub frontend), CSS modules, vitest + jsdom (web tests), Playwright E2E, Biome (lint/format from `cmd/evener-hub/frontend`).

**Spec:** `docs/superpowers/specs/2026-12-06-job-card-redesign-design.md`

## Global Constraints

- No new wire ROUTES; one optional response FIELD on the existing `evener/jobs/output` route (Jesse's 2026-12-06 approval).
- No collapse of content anywhere on the job surfaces (Jesse's 2026-12-06 ruling).
- The latest tail shows for BOTH running and settled jobs (Jesse's 2026-12-06 answer); byte count + open-log affordance only when a tail isn't available (fetch failure/pruned output); the open-log affordance on the trigger stays even when a tail renders.
- The transcript shell job row's disclosure chevron stays; the live tail is auto-visible once the row's disclosure opens (Jesse's 2026-12-06 answer 1b).
- The daemon's `agent/session_tools_shell.go` system-reminder baking into `item.output` stays as-is; the frontend stops rendering `item.output` for backgrounded shell rows and fetches the tail instead.
- The `PaneScaffold .title` single-line truncation stays for the dockview tab; the full intent wraps in the pane body below it.
- The hover bubble stays non-interactive (`pointer-events: none`): open/copy actions live on the trigger, never inside the bubble.
- No new widget or widget prop without asking Jesse first.
- Every production symbol needs a production caller.
- CSS tweaks get no automated width tests; visual review against the running app or the dev gallery is the sanctioned check.
- Linux and Darwin only; skip Windows work.
- Biome from `cmd/evener-hub/frontend` for web files; never from the repo root.
- `make generate` from the repo root regenerates `appwire-client/typescript/types.gen.ts` from the Go appwire; the generated file is committed (lint-generated gate).
- `make test`/`go test ./...` must stay independent of provider credentials, network access, quota, current model behavior, and ambient machine state.

## Review Focus

Five input classes the spec implies but no task's tests exercise — each gets its test added to the owning task:

1. **A job whose owner claim contradicts the validated identifier** (a forwarded copy naming a different owner): the output read's `job` projection withholds launch facts (Type/Command/Task/Description/Intent) and OutputBytes. Test in Task 1: the contradiction case's projection withholds exactly those fields; a surface-level fallback test in Task 4: the hover card falls back to the entity-view row when the output read fails.
2. **A pruned/retained output** (`retainedStartBytes > 0`): a bounded tail read near the retention floor must not mis-slice; the surfaces show "Preview unavailable" when the tail sits inside the pruned region. Test in Task 2: a pruned-region fetch returns null (the caller falls back).
3. **A settled job with a nonzero exit code** (terminal + exit 1): the status strip reads "Command failed after 8m · exit 1" (never "running"); the tail freezes at settlement; the open-log affordance stays. Tests in Task 2 (settle-freeze) and Task 5 (settled wording).
4. **A job with no stated intent** (description/task empty): the fallbacks (compact handle / command's first line) own the identity everywhere. Tests in Task 3 (fallback handle) and Task 4 (fallback).
5. **A torn-tail journal** (an unterminated append that may be this job's record): the output read returns `ErrJobScopeUnresolved` → `Unavailable` (not not-found); the surfaces show "Preview unavailable". Test in Task 2: the scope-unresolved fetch returns null (the caller falls back).

---

### Task 1: Wire — `JobOutputPage` optional `job` field

**Files:**
- Modify: `appwire/types_jobs.go:186-193`
- Regenerate: `appwire-client/typescript/types.gen.ts` (`make generate` from the repo root)
- Modify: `agent/jobs.go:1327-1341` (`jobManager.readOutputPage`)
- Modify: `agent/jobs_panel.go` (`Session.JobOutputPage` and `LoadSessionJobOutputPage`)
- Test: `agent/jobs_panel_owner_authoritative_test.go` (extend) + a new `agent/jobs_panel_output_metadata_test.go`

**Interfaces:**
- Consumes: `jobRecordForProjection(rec, ownerRef)` (existing, `agent/jobs_panel.go`), `appwire.Ref{SourceID: "local", ThreadID: rec.OwnerSessionID}.String()` (the ownerRef composition `JobGet` uses, `agent/jobs_panel.go:860`), `retainedJobOwnerSession(jobID, read)` (existing, `agent/jobs_panel.go:730`).
- Produces: `JobOutputPage.Job *JobActivityJob `json:"job,omitempty"`` — the wire contract every later task consumes.

- [ ] **Step 1: Write the failing test**

In `agent/jobs_panel_output_metadata_test.go`: a live job's `JobOutputPage` response carries `job` with the record's metadata (status, startedAt, exitCode, outputBytes, lastOutputAt, terminal, transcriptRef, ownerRef, background, hasOutput); a retained job's response carries the same; the contradiction case's `job` withholds Type/Command/Task/Description/Intent and carries OutputBytes: 0. Use the existing fixture helpers (`jobs_panel_owner_authoritative_test.go`'s session/journal builders).

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./agent/ -run TestJobOutputPageJobMetadata -count 1`
Expected: FAIL (the field does not exist; the fixture's `JobOutputPage` literal does not compile).

- [ ] **Step 3: Implement the wire field + the daemon composition**

`appwire/types_jobs.go`: add to `JobOutputPage`:
```go
// Job carries the owner-authoritative projection (the same shape
// evener/jobs/get returns), so a reader of the tail also holds the
// status/settlement facts in one call. Optional: older clients and
// page readers ignore it.
Job *JobActivityJob `json:"job,omitempty"`
```
`agent/jobs.go` `readOutputPage`: return the resolved record alongside the page — signature: `(jobstore.OutputWindowSnapshot, *jobstore.JobRecord, bool, error)`; `run != nil` → return `run.rec`; else `rec`.
`agent/jobs_panel.go` `Session.JobOutputPage`: after `s.jobManager.readOutputPage(...)` returns the record, compose `Job: jobRecordForProjection(rec, appwire.Ref{SourceID: "local", ThreadID: rec.OwnerSessionID}.String())` (matching `JobGet`'s projection exactly, `agent/jobs_panel.go:860`).
`agent/jobs_panel.go` `LoadSessionJobOutputPage`: after `loadSessionJobRecord` resolves `read`, compose `Job: jobRecordForProjection(read.record, appwire.Ref{SourceID: "local", ThreadID: retainedJobOwnerSession(jobID, read)}.String())`.
`jobOutputPageResult` stays page-only (unchanged).

- [ ] **Step 4: Run test to verify it passes**

Run: `make generate` from the repo root, then `go test ./agent/ -run TestJobOutputPageJobMetadata -count 1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/types_jobs.go appwire-client/typescript/types.gen.ts agent/jobs.go agent/jobs_panel.go agent/jobs_panel_output_metadata_test.go
git commit -m "feat(wire): jobs/output response carries the job's owner-authoritative projection"
```

### Task 2: Frontend — the bounded latest-job-tail fetch

**Files:**
- Create: `panes/session/transcript/jobTail.ts`
- Test: `panes/session/transcript/jobTail.test.tsx`

**Interfaces:**
- Consumes: `JobActivityJob` (appwire), the existing `evener/jobs/output` RPC via the appwire client (`jobOutput(jobId, parentRef, beforeBytes, maxBytes)` — the same call JobLogReader uses), Task 1's `Job` response field.
- Produces: `fetchLatestJobTail(jobId: string, ownerRef: string): Promise<{ tail: string[]; job?: JobActivityJob } | null>` — a plain async function (the callers decide cadence: the hover card on mount; the transcript row on expand + on the activity-tree refresh while live + expanded); returns `null` on any failure (the caller falls back to the entity-view row / byte count).

- [ ] **Step 1: Write the failing test**

In `jobTail.test.tsx`: with `connectJobOutputPeer` scripting the response (the existing pattern from `JobLog.test.tsx:5`): (a) a live job's response with `job` metadata + tail data → the fetch returns the last ~3 parsed lines + the `job` metadata; (b) a terminal response → the tail freezes (a re-fetch returns the frozen tail; or the function refuses a re-fetch when `job.terminal`); (c) a pruned-region read (retainedStartBytes > 0 near the floor) → null; (d) `ErrJobScopeUnresolved` → null; (e) a settled job's response (terminal + the final tail bytes) → the final tail + metadata.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/jobTail.test.tsx`
Expected: FAIL (module not found).

- [ ] **Step 3: Implement `fetchLatestJobTail`**

In `jobTail.ts`: call `evener/jobs/output` with `maxBytes: 512` and `beforeBytes` omitted (the latest page); parse the returned `data` (the existing `parseAnsiByteRows` from appwire-client, the same parser JobLogReader uses) into lines and slice the last 3; return `{ tail, job }`; return `null` on any error or when the read sits inside the pruned region (the response's `retainedStartBytes` > 0 and the requested window's start is below it); refuse a re-fetch when the response's `job.terminal` is true (freeze at settlement).

- [ ] **Step 4: Run test to verify it passes**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/jobTail.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/session/transcript/jobTail.ts cmd/evener-hub/frontend/src/panes/session/transcript/jobTail.test.tsx
git commit -m "feat(web): bounded latest-job-tail fetch from the existing jobs/output RPC"
```

### Task 3: Sidebar Jobs row

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/activitybar/activityRows.tsx` (JobRow)
- Modify: `cmd/evener-hub/frontend/src/shell/activitybar/activitybar.module.css` (the 2-line intent clamp)
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/activityTime.tsx` (add `quietFor(lastOutputAt, now): string | undefined` beside `taskActivityTime`)
- Test: `cmd/evener-hub/frontend/src/shell/activitybar/activityRows.test.tsx` (extend)

**Interfaces:**
- Consumes: Task 1's `JobActivityJob` metadata (via the entity-view row fallback or the output read's `job` field), `quietFor` (Task 3's own new helper), the compact handle = the job id's final underscore-delimited segment (clip to 16 chars; sourced from `entityIds.ts` / `inline-entity-link-labels.md`), the existing `jobTone`, the existing `onSelect` (opens the log pane; verify during implementation whether `workspaceStore.openPane` reuses/focuses an existing pane for the same ref — if it always spawns a new pane, use the existing pane lookup + `focusPane` instead).
- Produces: the row's new grammar (icon + 2-line intent + status/time chips) every later task's surfaces mirror.

- [ ] **Step 1: Write the failing test**

In `activityRows.test.tsx`: (a) a job with intent renders the icon + 2-line-clamped intent + "running 8m · quiet 12s" chips and NO command / EntityRef ID link; (b) a job with empty intent falls back to the compact handle; (c) a job with no `lastOutputAt` shows no quiet chip; (d) clicking the row opens/focuses the log pane.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/activitybar/activityRows.test.tsx`
Expected: FAIL.

- [ ] **Step 3: Implement**

JobRow: label = the 2-line-clamped intent (fallbacks: compact handle, then the command's first line); chips = the status word (existing `jobStatusDisplay`) + `ActivityTime` + `quietFor` when `lastOutputAt` >1m; drop the raw command and the EntityRef ID link (the intent/handle owns identity; the full ID lives in the log pane's Copy-ID affordance and the tooltip); keep `onSelect` (verify the opens-or-focuses semantics per the Interfaces block). In `activitybar.module.css`: the label's 2-line clamp (`display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden`). In `activityTime.tsx`: `quietFor(lastOutputAt?: string, now: number): string | undefined` → "quiet Xm" when the gap is 1-60m, else undefined (the caller falls back to the ordinary relative chip).

**The description-loss investigation (the spec's [open detail: investigate])**: reproduce the row's description loss after an activity refresh (the initial `evener/thread/jobs/list` read carries `description`; a later refresh drops it). Read the jobs list read path in the hub (`evener/thread/jobs/list` handler → the activity read's row projection) to decide: if the wire genuinely drops it, the row's fallback owns it (record the resolution in the spec); if the frontend drops it (a snapshot rebuild losing the field), fix the frontend. Minimal fix only; file an issue instead if the fix exceeds the row's scope.

- [ ] **Step 4: Run test to verify it passes**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/activitybar/activityRows.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/shell/activitybar/activityRows.tsx cmd/evener-hub/frontend/src/shell/activitybar/activitybar.module.css cmd/evener-hub/frontend/src/panes/session/chrome/activityTime.tsx cmd/evener-hub/frontend/src/shell/activitybar/activityRows.test.tsx
git commit -m "feat(web): sidebar Jobs row leads with the intent and live status/time"
```

### Task 4: Hover card JobCard

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/EntityRef.tsx` (JobCard)
- Modify: `cmd/evener-hub/frontend/src/widgets/shellcommand/shellCommand.ts` (add `excerptShellCommand(raw: string, maxLines: number): ShellCommandLine[]`)
- Test: `cmd/evener-hub/frontend/src/panes/session/transcript/EntityRef.test.tsx` (extend)

**Interfaces:**
- Consumes: Task 1's wire `job` field, Task 2's `fetchLatestJobTail(jobId, ownerRef)`, Task 3's `quietFor`, `excerptShellCommand` (Task 4's own new helper), the existing `ShellCommandBlock`, the existing `wrap: true` CardRows.
- Produces: the JobCard's new body (wrapped intent + status chip + pretty-printed command excerpt + live tail) — Task 7's docs rows describe it.

- [ ] **Step 1: Write the failing test**

In `EntityRef.test.tsx`: (a) the card renders the full-wrapping intent + status/time chip; (b) the card renders the pretty-printed command via `excerptShellCommand` slicing the first 8 formatted lines + a final "⋯ N more lines" line; (c) a running job's card fetches the tail once on mount and renders the last ~3 lines + the open-log affordance on the trigger stays; (d) a settled job's card renders the final tail; (e) a failed fetch falls back to the entity-view row (byte count); (f) a job with empty intent falls back to the compact handle.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/EntityRef.test.tsx`
Expected: FAIL.

- [ ] **Step 3: Implement**

`excerptShellCommand` in `shellCommand.ts`: slice `formatShellCommand(raw)`'s lines to `maxLines`, append a final `{ text: "⋯ N more lines", indent: 0 }` line when truncated. JobCard: replace the raw-command PropertyList row with `ShellCommandBlock` fed by `excerptShellCommand(command, 8)` (no inner scrollbar: the CodeBlock host seam clips; no max-height rules); on mount (a useEffect), `fetchLatestJobTail(view.row.job.jobId, ownerRef)` when the read's `job` field is present (fallback the entity-view row); render the tail (last ~3 lines, mono, `Output tail (N KB)` eyebrow) below the command excerpt; the byte count + open-log affordance on the trigger only when a tail isn't available; the open-log affordance stays when a tail renders; drop the Type/Exit rows when the `job` field's metadata covers them (fallback the entity-view row); the Started/Duration row derives from the `job` field's `startedAt`/`endedAt` (fallback the entity-view row).

- [ ] **Step 4: Run test to verify it passes**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/session/transcript/EntityRef.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/session/transcript/EntityRef.tsx cmd/evener-hub/frontend/src/widgets/shellcommand/shellCommand.ts cmd/evener-hub/frontend/src/panes/session/transcript/EntityRef.test.tsx
git commit -m "feat(web): job hover card pretty-prints the command and shows the latest tail"
```

### Task 5: Transcript backgrounded shell job row

**Files:**
- Modify: `appwire-client/typescript/toolEvidence.ts` (add `backgroundJobIdOf(item: ItemModel): string | undefined`)
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.tsx` (the descriptor: body branches on `backgroundJobIdOf`, adds a `statusLine`, drops the raw `item.output` render for backgrounded rows)
- Test: `appwire-client/typescript/toolEvidence.test.ts` (extend; runs through the frontend vitest via the vite alias) + `cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.test.tsx` (extend)

**Interfaces:**
- Consumes: Task 1's wire `job` field, Task 2's `fetchLatestJobTail`, Task 3's `quietFor`, the existing `formatShellCommand`, the existing disclosure chevron (ToolRow's contract; Jesse's ruling 1b).
- Produces: the backgrounded shell row's expanded body (full pretty-printed command + live tail + Open log; no raw dump) and its statusLine strip — Task 7's docs rows describe them.

- [ ] **Step 1: Write the failing test**

In `toolEvidence.test.ts`: `backgroundJobIdOf` extracts `job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5` from a baked `[running in background as job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5]` footer; returns undefined for a foreground row. In `shellTool.test.tsx`: (a) a backgrounded row's expanded body renders the full pretty-printed command + the live tail (auto-visible once the disclosure opens; no raw `item.output` dump, no system-reminder text); (b) the statusLine renders "running 8m · quiet 12s" while live and "Completed in 12m" / "Command failed after 8m · exit 1" when settled; (c) the Open log affordance stays; (d) the row's disclosure chevron stays (no auto-expand).

- [ ] **Step 2: Run test to verify it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/appwire-client/typescript/toolEvidence.test.ts src/panes/session/transcript/tools/shellTool.test.tsx`
Expected: FAIL.

- [ ] **Step 3: Implement**

`toolEvidence.ts`: `backgroundJobIdOf(item)` — regex `\[running in background as (job_[A-Za-z0-9]+)\]` on `item.output`. `shellTool.tsx`: the descriptor's `body` branches on `backgroundJobIdOf(item) !== undefined`: backgrounded → render the full `formatShellCommand(command)` (unbounded, wraps) + `fetchLatestJobTail`'s tail (~3 lines, auto-visible once the disclosure opens, updating in place while live + expanded, freezing at settlement) + an `Open log` affordance (opens `job:<id>` via the existing `openTranscript` with the owner ref); foreground → the existing body. Add the descriptor's `statusLine`: the strip from the output read's `job` metadata (fallback the entity-view row): "running 8m · quiet 12s" while live (elapsed from `startedAt`, quietness via `quietFor`), "Completed in 12m" / "Command failed after 8m · exit 1" when settled (reuse `jobStatusDisplay` / `DELEGATE_STATUS` vocab).

- [ ] **Step 4: Run test to verify it passes**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/appwire-client/typescript/toolEvidence.test.ts src/panes/session/transcript/tools/shellTool.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/appwire-client/typescript/toolEvidence.ts cmd/evener-hub/frontend/src/appwire-client/typescript/toolEvidence.test.ts cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.tsx cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.test.tsx
git commit -m "feat(web): backgrounded shell rows show the pretty command, live tail, and settled status"
```

### Task 6: Job log pane

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/transcript/transcript.module.css` (`.joblogCommand`: drop the 40% cap + the `--codeblock-overflow-y/-x` rules + the border-bottom moves with the preamble; the command div moves inside the `joblog` scroll host)
- Modify: `cmd/evener-hub/frontend/src/panes/transcript/JobLog.tsx` (the body's top band: the full intent + status/time strip + the Refresh / Copy-ID / Jump-to-latest metadata line)
- Test: `cmd/evener-hub/frontend/src/panes/transcript/JobLog.test.tsx` (extend)

**Interfaces:**
- Consumes: Task 1's wire `job` field (the retained reader's response carries it), Task 3's `quietFor`, the existing `anchorToEnd`, the existing `jobStatusDisplay`, the existing `statedIntentOf`, the existing `jobCommandLabel`, the existing `openTranscript` (Copy-ID copies the job id).
- Produces: the log pane's new structure (full intent + status/time + metadata line + the command as the scroll-away preamble + the output following only while at the end) — Task 7's docs rows describe it.

- [ ] **Step 1: Write the failing test**

In `JobLog.test.tsx`: (a) the command div renders INSIDE the joblog scroll host (a sibling of the VirtualList's rows, before it) so it scrolls away with the output; (b) the intent wraps in full in the body's top band (the PaneScaffold title stays one-line truncated); (c) the metadata line carries Refresh / Copy job ID / Jump to latest; (d) "Jump to latest" scrolls the VirtualList to the bottom; (e) no nested scroll: the command block has no max-height rule and no inner scrollbar (assert the computed style: maxHeight === 'none' and overflowY !== 'auto' on the command's CodeBlock pre).

- [ ] **Step 2: Run test to verify it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/transcript/JobLog.test.tsx`
Expected: FAIL.

- [ ] **Step 3: Implement**

`transcript.module.css`: remove `max-height: 40%`, `--codeblock-flex-shrink: 1`, `--codeblock-overflow: clip`, `--codeblock-overflow-y: auto`, `--codeblock-overflow-x: clip` from `.joblogCommand` (keep the padding; keep the border-bottom as the divider between the preamble and the output); move the `.joblogCommand` div in `JobLog.tsx` inside the `CLASS.joblog` container (before the VirtualList), so the command scrolls away with the output in one scroll surface. `JobLog.tsx`: the body's top band above the `joblog` container: the full-wrapping intent (`statedIntentOf(job)` || `jobCommandLabel(job)` || jobId; wraps in full), the status/time strip (from the reader's snapshot's `job` metadata: elapsed from `startedAt`, `quietFor(lastOutputAt)`, settled words from `jobStatusDisplay`), the metadata line (Refresh (existing `reader.refresh()`), Copy job ID (`CopyButton text={jobId}`), Jump to latest (`IconButton` → `list.current?.scrollToIndex(rows.length - 1, { align: "end" })`)); the `joblog-partial` note and the output error notice stay as-is.

- [ ] **Step 4: Run test to verify it passes**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/transcript/JobLog.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/transcript/transcript.module.css cmd/evener-hub/frontend/src/panes/transcript/JobLog.tsx cmd/evener-hub/frontend/src/panes/transcript/JobLog.test.tsx
git commit -m "feat(web): the job log pane reads like a terminal (command as the scroll-away preamble)"
```

### Task 7: Product docs evergreen

**Files:**
- Modify: `docs/product/subsystems.md` (the jobs pane / entity cards / transcript tool rows' rows: the new contracts)
- Modify: `docs/product/session-activity.md` (the job row's navigation and the sidebar's Jobs tab contract if changed)
- Test: `make docs-check` from the repo root

**Interfaces:**
- Consumes: the shipped surfaces' new contracts from Tasks 3-6.
- Produces: the evergreen product docs rows.

- [ ] **Step 1: Update the docs rows**

Update the owning rows: the jobs pane (the log pane's command-as-preamble, the full intent in the body top band, the metadata line), the entity cards (the job hover card's pretty command + latest tail + the open-log affordance on the trigger), the transcript tool rows (the backgrounded shell row's body + statusLine + the receipt-id extraction), the session rail / activity sidebar (the Jobs row's intent-first grammar). Present-tense behavior; no dated narratives, rollout logs, or PR progress.

- [ ] **Step 2: Run docs-check**

Run: `make docs-check`
Expected: PASS.

- [ ] **Step 3: Commit**

```bash
git add docs/product/subsystems.md docs/product/session-activity.md
git commit -m "docs(product): evergreen the job card surfaces' contracts"
```
