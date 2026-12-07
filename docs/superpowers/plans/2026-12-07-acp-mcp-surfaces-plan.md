# ACP MCP surfaces: test-first implementation plan

Implements the converged design at commit `8485f53819` (`docs/superpowers/specs/2026-12-07-acp-mcp-surfaces-design.md`, revision 5, APPROVED by both Neon Max reviewers). A fresh independent Neon Max must APPROVE this exact plan SHA before any production edit.

## Global constraints

* **Hard ceiling: 2,850 added production Go lines** (Jesse's ruling: ship everything). Count every `*.go` except `*_test.go`, including new files, against base `bdb27f3667`. Never subtract deletions, never exclude an inconvenient package, never shift production code into fixtures or generated output. Staging targets below total **2,700**, leaving 150 lines of reserve. Targets can move within the ceiling; before authorizing more code, the controller records current additions, deletions and a revised estimate to finish. Stop early with the measured shortfall if the full feature cannot fit.
* The implementation runs on branch `feat/acp-mcp-tools-v1`, counting base `bdb27f3667`. The design and plan docs ride along into the eventual PR.
* Qualification fixtures and every test live in `*_test.go` and never count.
* All four review gates from the predecessor apply verbatim: plan approval before the first edit; a fresh GLM 5.3 controller with fresh DeepSeek 4.1 writers and controller-verified independent RED reruns; an independent per-task DeepSeek review; a fresh independent Neon Max final review of the integrated tip.

## Review focus

1. A tool call before the binding commits, or a mutation while the parent is idle: refused, with only `initialize`/`tools/list` answering pre-commit (tasks 1-2).
2. A malformed `[mcp.<id>]` block, an unknown overlay key, or a malformed top-level `mcp` value: fails that profile alone; sibling profiles and Settings-managed rows — with their private bin directory and managed-install launch gate intact — load untouched (task 2).
3. A resumed thread shows its persisted whiteboards, links and tasks on the first read without any mutation (task 7); the note and URL editors answer on a history-only failed resume (tasks 6-7).
4. The per-tool retry matrix behaves exactly as documented: idempotent re-apply for `notes_agent_set`, `urls_add`, `memory_write`, `memory_delete`; duplicate tasks or failed edits for the rest, with the read-first recovery contract (tasks 3-5).
5. A memory mutation cannot happen unaudited: the two-phase audit's attempt append is synced before the write and aborts it on failure; `by:` stamps land on stampable pages; `MEMORY.md` renders read-only with no `MigrateScopeCtx` call (task 5).
6. Grants stay scoped: no cross-thread or cross-binding use; the helper grant never appears in argv, output, journal or the same leak checks as hub bearer or provider secrets (tasks 1-2, 8).
7. Native behavior is unchanged: the native suites stay green through every extracted helper (all tasks).

## Gate for every new production behavior

Each task below names one or more small behavior cycles. Perform the following steps for each cycle, including review fixes. The red phase authorizes tests only.

```mermaid
flowchart LR
    A[DeepSeek writes tests only] --> B[Observe intended failure and stop]
    B --> C[GLM reruns RED on the test-only commit]
    C --> D[GLM records evidence and authorizes GREEN]
    D --> E[DeepSeek writes minimal production change]
    E --> F[GLM checks same tests, diff and budget]
    F --> G[Independent DeepSeek reviews completed task]
```

1. Record the clean starting SHA. In the fresh writer's brief authorize **only** tests. Use existing public or process boundaries: the real `evener serve --acp-harness` executable, the pinned ACP SDK types, `acpprofile.Load`, `acpbridge.Open`, `agent/task`, `agent/memorypages`, the `clientMutationStore` engine. A newly proposed Go symbol cannot be the only way the test compiles. Send real inputs through the existing executable or SDK and assert an observable outcome. A compile failure, missing fixture, unrelated timeout, passing control or zero matching tests is not a red.
2. The writer runs `go test -count=1 -v <package> -run '<exact test[/case]>'`, sees the named assertion fail, commits only the test, and returns without touching production, even uncommitted. The controller verifies changed paths against the previous green SHA and a clean tree, independently reruns the same command at that SHA, and records command, test name, expected/observed difference, exit status, job/transcript ref and the test-only SHA in the SDD ledger before a separate, explicit GREEN authorization. Never manufacture a red by disabling working code or checking out old code.
3. GREEN authorizes only code for the witnessed behavior on tests already on that red. Additional behavior gets another red-only checkpoint. Rerun the unchanged red test, controls and appropriate `-race` tests; keep the command, pass, SHA, reviewed diff and per-task plus cumulative counts. Extra acceptance tests that already pass are labeled verification. Modifying a test's oracle or fixture restarts the red gate for that behavior.
4. During edits, count with `git diff --no-renames --numstat bdb27f3667 -- '*.go' ':!**/*_test.go' | awk '{a+=$1; d+=$2} END{print a+0,d+0}'` plus the full line counts of every untracked non-test Go file. At each committed checkpoint require a clean tree with the same diff. Inspect filenames and patches, not just the counter. Archive evidence outside production; never include a grant or credentials. Chronology failures quarantine the work and stop.
5. Each task finishes with an independent DeepSeek review of the whole task diff for behavior and quality; findings return through the same gate. Fresh writers start at the verified green tip. The controller keeps the durable ledger and sends the parent milestone receipts.

## File and interface map

* `internal/reviewmcp` (rebased from `recovered/acp-r2-owner-read` at 02cad911de): the stdio MCP server loop and relay; transport only.
* `cmd/evener`: `reviewer_read_service.go` generalized into the worker-side private Unix-socket service and tool dispatcher; `serve_acp.go` gains the descriptor supply, binding gate, surface operations and the envelope/config seeding; a new `serve_acp_surfaces.go` area for the tool implementations.
* `internal/acpprofile`: the `[mcp.<id>]` overlay (top-level `toml.Primitive`, `Undecoded` namespace filtering, per-profile isolation, `tools`-only allowlist).
* `agent` (extraction only, native behavior unchanged): shared headless helpers for whiteboard/URL validation and `by:` stamping; the exported `clientMutationStore` headless wrapper with `noSteering` and an `UpdateMeta` persistence/rollback callback.
* `internal/acpbridge`: the atomic `UpdateMeta` seam; `MemoryProjectID` persisted in `SessionMeta.Config`; the `MCPToolsEnabled` marker.
* `server` and `cmd/evener-hub`: handler registration for opted-in roots, capability advertisement at every enumerated site, envelope and task seeding, mutation-status merges (including the worker's fault fallback), the past-root fingerprint classification.
* Introduce each type or field only at its first real production consumer; no unused vocabulary in advance.

## Tasks

### Task 1: The helper lands (target +450)
Rebase `relay.go` and `stdio.go`; generalize `reviewer_read_service.go` into the worker-side Unix service with grant minting, constant-time verification and close lifecycle; the MCP tool dispatcher skeleton answering `initialize` and `tools/list`. Reds: a real helper process answering `initialize`/`tools/list` over stdio against a test worker; a wrong-grant call refused; the service closing cleanly. Budget note: the 88-line service and 118 transport lines are the rebased spine counted here.

### Task 2: Descriptor, binding, and the overlay (target +500)
The descriptor on `session/new` and supported `session/resume`; per-binding grant lifecycle; the `[mcp.<id>]` overlay with fail-isolated decoding; the committed-binding gate; the revoked-policy binding; Pi suppression. Reds: descriptor present exactly when the resolved profile opts in; a malformed block isolating (siblings healthy, managed `binDir` and launch gate intact); a top-level malformed `mcp` value isolating; a read tool refused before the binding commits; the revoked binding refusing a surface tool on resume.

### Task 3: Notes and links (target +350)
`notes_read`, `notes_agent_set`, `urls_add`, `urls_remove` over the meta state through the `UpdateMeta` seam. Reds: the four tools through the relay against a real binding; the retry matrix pins (idempotent re-apply; `urls_remove` erroring after a lost success reply); the real refusals (unknown URL id, out-of-scope URL, 280-character label); `addedBy: "agent"`.

### Task 4: Tasks (target +250)
`task_list` (bare view, `add`, `update` with inline completion info, `reasoning_effort` omitted) over the file-backed task store. Reds: view/add/update through the relay; duplicate-task behavior on a retried add (documented, not "fixed"); the native refusals (unknown task id, second `in_progress`, empty update).

### Task 5: Memory (target +400)
The five memory tools over `agent/memorypages` with `MemoryProjectID` binding, the state root resolved fresh, `by:` stamping, the `MEMORY.md` read-only render (no `MigrateScopeCtx`), media and PDF refusal, both scopes per Jesse's ruling, and the two-phase audit. Reds: each tool both scopes; the attempt-append failure aborting a write; the result record after success; `by:` on a stampable page; `MEMORY.md` leaving disk untouched; an image refused.

### Task 6: Human verbs and mutation status (target +250)
The exported `clientMutationStore` headless wrapper; `notes/human/set` and `urls/remove` on opted-in ACP roots with `MutationProjectionReflected`/`Removed` semantics and no `PendingSteering`; the three mutation-status merges (live worker, fault fallback, archived hub). Reds: a human-note edit through the hub on an ACP root; `evener doctor` decoding the snapshot; the fault fallback still answering merged receipts; the handlers answering on `openErr != nil`.

### Task 7: Hub wiring and visibility (target +400)
Handler registration, `Features.Tasks` and `SharedNotes` advertisement at every enumerated site (both list paths, saved reads, both relay paths carrying the thread's own capabilities), the envelope and task seeding after `ReplaceAppIdentity`, the `MCPToolsEnabled` marker and fingerprint classification. Reds: a resumed opted-in thread showing persisted surfaces on first read; the failed-resume editor answering; `SharedNotes` on an archived opted-in root; the marker absent on plain ACP roots.

### Task 8: Bounds, refusals, and integration evidence (target +100)
Remaining typed refusals, output bounds, config degradation edges; the integration evidence runs from the design's bar (real ACP subprocess end to end, Codex allow-path, revoked/absent config, Pi suppression); final `-race` and gate sweeps. Reds as named by the evidence gaps found.

Total: **2,700** (150 reserve under the 2,850 ceiling).
