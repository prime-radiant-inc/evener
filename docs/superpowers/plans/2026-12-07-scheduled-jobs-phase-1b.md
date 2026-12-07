# Scheduled Jobs Phase 1b: the Schedules page — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the Schedules page — a hub web pane that lists scheduled jobs, expands run history, and runs the three control actions (run now, enable/disable, delete) over the five `evener/hub/schedule/*` RPCs phase 1a shipped.

**Architecture:** One new self-registering pane under `src/panes/schedules/` following the doc pane's registration pattern, reached through a command-palette entry, loading data through the shell client's `request()` API. All UI composes from existing widgets through the barrel; a single data hook owns the five RPC calls and refresh behavior.

**Tech Stack:** React + Vitest (jsdom) for unit tests, Playwright for one E2E smoke journey, `@evener/appwire-client` types for the wire shapes (already codegen'd), CSS modules composed from the shared surface recipes.

**Spec:** `docs/design/2026-12-07-scheduled-jobs.md` §11.1 (the page contract) and §11.2 (the RPC surface it rides). The plan argues from the spec; executors read both.

## Global Constraints

- Read and control only: no create form, no definition editor. Creating and editing jobs stays with the Manager tool and the TOML file (spec §11.1).
- Rail badges and an Overview section are phase 2 (spec §11.1). Reachability for 1b is the command palette alone.
- Compose only from `src/widgets` through the barrel `src/widgets/index.ts`. No raw `<button>`, `<input>`, `<select>`, `<textarea>`, no CSS reaching into a widget's DOM, no module class that re-creates a widget. If a new widget or a widget prop change seems needed, STOP and report — that is Jesse's design decision, not the implementer's.
- Tokens only: every color, space, radius, size, weight, z-index, shadow, and duration is `var(--name)`. No color literals.
- Status vocabulary: run/job status is rendered with `Badge`/`Chip` tones, NOT `StatusDot` (StatusDot is the session/agent status vocabulary; scheduled-run status is a different domain).
- Copy is not a test oracle: locate controls by role and accessible name; assert state and requests, never phrasing.
- Import the client types by package name (`@evener/appwire-client`), never by relative path into `appwire-client/typescript`.
- Biome runs from `cmd/evener-hub/frontend` (never a root `npx biome`); `make` targets run from the repository root; `npm run typecheck` is required — a green Vitest run proves nothing about types.
- No `page.waitForTimeout`, no fixed sleeps, no custom browser harnesses in Playwright; every journey fails on runtime errors.
- Every commit carries the session trailer line.

## Review Focus

The five failure modes the spec implies but a happy-path build is most likely to miss; each is pinned by a test in the owning task:

1. A job whose TOML broke while the page is open still appears in the list (the hub serves the cached definition with a warning — spec §4); the page renders the warning, never drops the row silently. → Task 1, `warns-and-keeps-row` test.
2. `run_now` refused because a run is already active surfaces the refusal on the row; the page never stacks a second action while one is in flight. → Task 2, refusal-state test.
3. Delete issues its RPC only after the confirm dialog, and the row leaves the list on success — never before. → Task 2, confirm-gate test.
4. A long run history pages through `runs` with load-more; the pane never renders unbounded rows. → Task 2, paging test.
5. A failed list request shows a retryable error surface (not an empty list, not a stuck spinner); retry re-issues the request. → Task 1, error-retry test.

---

### Task 1: Schedules pane, registration, palette entry, jobs list

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/schedules/index.tsx` — eager `registerPane` with `lazy(() => import("./SchedulesPane"))`, id `schedules`, split from the component exactly as `panes/doc/index.tsx` is.
- Create: `cmd/evener-hub/frontend/src/panes/schedules/SchedulesPane.tsx` — the pane component.
- Create: `cmd/evener-hub/frontend/src/panes/schedules/useSchedules.ts` — the data hook owning all RPC calls.
- Create: `cmd/evener-hub/frontend/src/panes/schedules/schedulesPane.module.css` — layout only; `composes:` from `src/styles/surface.module.css` recipes.
- Create: `cmd/evener-hub/frontend/src/panes/schedules/openSchedules.ts` — the open helper, importing `./index` for its registration side effect (donor: `panes/doc/openDoc.ts`).
- Modify: `cmd/evener-hub/frontend/src/shell/palette/commands.ts` — add a command that calls `openSchedules()`.
- Test: `SchedulesPane.test.tsx`, `useSchedules.test.ts` in the same directory.

**Interfaces:**
- Consumes: `client.request("evener/hub/schedule/list", {})` returning `ScheduleListResponse` (`jobs: ScheduleJobView[]`, `warnings: string[]`, `schedulesDir: string`) — follow the `client.request(...)` call shape used by `shell/rail/actions.ts` and `shell/palette/search.ts` to obtain the shell client.
- Produces (Task 2 builds on these): `useSchedules()` returning at minimum `{ state: { jobs, warnings, schedulesDir, status }, refresh() }` where `status` is `"loading" | "ready" | "error"`; and the pane renders one row per job keyed by `job.id`.

The list row shows, from `ScheduleJobView`: `name` and `id`; `cron` and `timezone`; the first of `nextOccurrences` through `Timestamp`; the target mode derived from `session` (empty + sticky default, `sticky`, `fresh`, or the explicit ref); `lastRun.status` and `lastRun.endedAt` when present; `activeRun.status` as a live badge when present; `failStreak` as a badge when above zero; `pausedBy` as a chip when set; and the enable state as a `Switch` (wired in Task 2 — Task 1 renders it reflecting `enabled` without mutation). Layout is `PaneScaffold` with the rows as `ListRow`s.

Empty state (jobs empty): `EmptyState` carrying the `schedulesDir` value and a copyable example file rendered with `CodeBlock` + `CopyButton` (the example is a minimal valid job TOML: id-less name/cron/prompt/session/cwd/model keys as `writeDefinitionFile` accepts). Loading: `Skeleton` rows. Error: `InlineNotice` with a retry action calling `refresh()`.

- [ ] **Step 1: Write the failing tests.** `useSchedules.test.ts`: a fake client at the AppWire boundary (scripted `request` responses, no store mocks) pins — list load issues `evener/hub/schedule/list` once on mount; a failed request yields `status: "error"` and `refresh()` re-issues it; a successful load exposes `jobs`, `warnings`, `schedulesDir`. `SchedulesPane.test.tsx` (rendering with the fake client): renders one accessible row per fixture job located by each job's name; a fixture with one valid job plus one warning string surfaces the warning text (the warning is server data, not UI copy — asserting its presence is allowed); `jobs: []` renders the empty state exposing the fixture `schedulesDir` value; while loading, no job rows render. No assertion reads labels or phrasing beyond server-provided data values.
- [ ] **Step 2: Run to verify failure.** `cd cmd/evener-hub/frontend && npx vitest run src/panes/schedules` — fails, modules undefined.
- [ ] **Step 3: Implement** the hook, pane, registration, open helper, palette command, and CSS per the files above. The palette command follows an existing pane-opening command in `commands.ts`; the pane registers itself in `index.tsx` exactly as `panes/doc/index.tsx` does (no `AppShell.tsx` edit — the pane opens on demand).
- [ ] **Step 4: Verify.** `npx vitest run src/panes/schedules` passes; `npx biome check --write src/panes/schedules ../../../appwire-client/typescript` then `npm run typecheck` clean; `npm run dev` and open the pane through the palette to check both themes visually.
- [ ] **Step 5: Commit.** `feat(web): schedules pane with jobs list and palette entry`

### Task 2: Run history expansion and row actions

**Files:**
- Modify: `.../panes/schedules/SchedulesPane.tsx` — row expansion and action wiring.
- Create: `.../panes/schedules/JobRow.tsx` — one job row: summary line, expand control, action cluster.
- Create: `.../panes/schedules/RunsDisclosure.tsx` — the expanded run history.
- Modify: `.../panes/schedules/useSchedules.ts` — add `runs(id, limit, offset)`, `runNow(id)`, `setEnabled(id, enabled)`, `deleteJob(id)` issuing `evener/hub/schedule/runs|run_now|set_enabled|delete` with the exact params shapes from `appwire/types_schedule.go` (`{id, limit, offset}`, `{id}`, `{id, enabled}`, `{id}`).
- Test: `JobRow.test.tsx`, `RunsDisclosure.test.tsx`.

**Interfaces:**
- Consumes: Task 1's `useSchedules()` surface; `ScheduleRun` wire fields (`runId, slot, manual, collapsedCount, status, reason, sessionId, ref, turnId, startedAt, endedAt, error`); `ScheduleRunNowResponse.run`.
- Produces: the final pane surface — nothing downstream consumes this task.

Row expansion: `Disclosure` per row lazily loads the first page (`limit 20`) on first expand; `RunsDisclosure` renders one line per run: `slot` via `Timestamp`, `manual` as a chip, `status` as a `Badge` (succeeded → positive tone, failed/interrupted → danger tone, everything else → neutral), `reason`, the duration derived from `startedAt`/`endedAt`, `collapsedCount` when above zero, and a link that opens the run's session by its `ref` using the existing helper the rail uses to open a session by ref (find it in `shell/rail/actions.ts`). A full page shows a load-more control issuing the next offset; a short page shows none.

Actions: the `Switch` from Task 1 becomes live — it issues `setEnabled(job.id, next)` and reflects the confirmed state only after the response (never optimistic). Run-now is a `Button`; on success it toasts (via `useToasts`), marks the row's live badge from the returned `ScheduleRun`, and calls `refresh()`; on a typed refusal (the wire error the hub returns for an active run or busy target) it surfaces an `InlineNotice` on the row and restores the control. Delete is an `IconButton` (danger) opening `ConfirmDialog`; the `delete` RPC issues only on confirm, and success removes the row from the list state and toasts. Only one action may be in flight per row; controls disable while their own action is pending.

- [ ] **Step 1: Write the failing tests.** `RunsDisclosure.test.tsx`: expanding issues the `runs` request with `{id, limit: 20, offset: 0}`; fixture runs render one line each located by `runId`; a full 20-run page shows the load-more control issuing `offset: 20`, a partial page shows none. `JobRow.test.tsx`: the switch issues `set_enabled` with the next value and reflects it only after the scripted response; run-now success surfaces the returned run as the row's live state and triggers `refresh()`; run-now refusal (scripted typed error) surfaces an inline notice and re-enables the control without a second request; delete issues nothing until the confirm dialog is confirmed, then issues `{id}` and the row leaves the list; a second action click while one is in flight issues no request.
- [ ] **Step 2: Run to verify failure.** `npx vitest run src/panes/schedules` — new cases fail.
- [ ] **Step 3: Implement** the three files and the hook additions. Tone mapping and the status vocabulary are the one naming decision: `STATUS_TONE: Record<string, BadgeTone>` local to `RunsDisclosure.tsx`.
- [ ] **Step 4: Verify.** Targeted vitest passes; `npx biome check --write src/panes/schedules` then `npm run typecheck`; visual pass in both themes.
- [ ] **Step 5: Commit.** `feat(web): schedules run history and control actions`

### Task 3: E2E smoke journey, product docs, full gates

**Files:**
- Create: `cmd/evener-hub/frontend/e2e/schedules.spec.ts` — one journey.
- Modify: `docs/product/subsystems.md` — the "Find the owner from the user's task" table gains `See and control the hub's scheduled jobs → the Schedules page`, and the pane is added to the owning surfaces entry's file list the way `panes/spawn/Spawn.tsx` is listed.
- Test: the journey itself.

- [ ] **Step 1: Write the failing journey.** Open the app against the real e2e hub (server has no schedules), open the Schedules pane through the palette (web-first locators only), and assert the empty state is visible and exposes the hub's real schedules directory value. No sleeps; `pageerror` and console-error assertions stay active. This is the only new Playwright test — the disable/run flows are already pinned in Vitest and the hub RPC path in the Go integration test, so a second journey would be overtesting.
- [ ] **Step 2: Run it.** `make test-web-browser` — the new journey fails before the pane ships its final registration.
- [ ] **Step 3: Fix** whatever the journey reveals (registration, palette wiring, or the empty state's data path) — not the test's assertions.
- [ ] **Step 4: Docs.** Update `subsystems.md` as above, present tense, no rollout narrative.
- [ ] **Step 5: Full gates, all green:** from `cmd/evener-hub/frontend`: `npx biome check --write` on touched paths, `npm run typecheck`; from the repository root: `make test-web`, `make test-web-browser`, and `node scripts/ds-audit.mjs` with no count increase vs. before the branch.
- [ ] **Step 6: Commit.** `test(web): schedules pane e2e journey and product doc row`
