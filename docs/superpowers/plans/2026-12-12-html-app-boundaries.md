# HTML app boundaries implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Ship versioned previews independently, then add inspection without leaking either workflow into unattended runs.

**Architecture:** Gate authoring at local environment binding, before registration and prompting. Leave reads tied to recorded displays. Start one browser inspector per opted-in conversation with a preview.

**Tech Stack:** Go, Git, AppWire, React, TypeScript, Vitest and Playwright.

**Spec:** [HTML app session boundaries](../specs/2026-12-12-html-app-boundaries-design.md)

## Global Constraints

- Preserve the contributor’s branch and history. Limit cleanup to 500 new handwritten production lines across both changes, counting moves, deletions, generated output and tests separately.
- Follow the [web viewer policy](../../product/html-viewer.md#interactive-preview) for visible previews: the authorized viewer runs the app only after verifying that the browser enforces the connection allowlist. Otherwise it automatically shows inert source. No deployment switch controls previews.
- Keep inspection opt-in, visible apps isolated from the debugger, and historical authorization intact. No new services, caches or widget APIs.
- Exercise real code with scripted responses only at the model boundary. Assert structured data and behavior, never copy.

## Review Focus

1. An interactive session resumed by a headless process loses authoring without losing history.
2. A restored delegate with no in-memory parent ID gets no apps root. A human fork remains eligible.
3. A phone without atomic DOM moves keeps keyboard access to the app and returns focus on close.
4. An ordinary chat or source-only preview sends zero inspection requests.
5. Two previews share one inspection client. Leaving the session cancels its outstanding claim.
6. Clear closes the previous session’s expanded preview without remounting the conversation.
7. A relative `--state-dir` selects the same bucket for preview inheritance and rollback during `--resume-with`.
8. Delegates keep read-only pins for inherited displays. An Aside from the delegate can inherit those pins.
9. At startup, a relative `state_glob` and its absolute equivalent select the same existing private preview stores. Prune old unreferenced objects only there, leaving an unmatched nested store untouched. Keep pinned objects and protect recent writes with Git’s two-week grace period.
10. Check two full requests after unattended resume. Reloading history must preserve the paired results without restoring the authoring guide.
11. A relative hub `state_glob` and its absolute equivalent both complete deletion, even without a preview store.
12. Forks keep distinct editable filenames, including leading spaces, wherever the child filesystem permits them.
13. Interactive resume keeps authoring for either spelling of the default project directory. Custom directories stay unbound.
14. Capture concurrent startup diagnostics in the test’s shared, synchronized buffer.

---

### Task 1: Standalone display

**Files:** `agent/session_apps_test.go`, `agent/session_tool_{registry,definitions}.go`, `agent/session_codemode_nested.go`, `appwire/protocol.go`, `cmd/evener-hub/{web,app_rpc}.go`, `cmd/evener-hub/internal/htmlviewer/envelope.js`, `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx`, `internal/bundled/skills/building-html-apps/SKILL.md` and their inspection-only dependencies.

**Interface:** `(*Session).ToolDefinitions() []llm.ToolDefinition` exposes `display_html(path)` directly. Preserve `htmlapps.ReadRecorded` and the source route.

- [ ] Keep positive code-mode checks. In the preview test assert `direct["display_html"] && !direct["debug_html"]` and reject nested publication. Run `go test ./agent -run TestSessionAppsCodeMode -count=1` and observe the extra tool.
- [ ] Isolate the debugger in one reversible commit. Move its tests with it; split shared viewer, registry, skill, broker and schema changes. Regenerate the wire contracts with `make generate`.
- [ ] Repeat the test and run `go test ./agent/htmlapps ./cmd/evener-hub/internal/htmlviewer`. Verify no debug route, bridge, guide instructions or hidden runner. Commit the preview split by path.

### Task 2: Session boundary

**Files:** `agent/session_{apps,init,tools_ask,apps_test}.go`, `cmd/evener/{run,serve}.go` and their restore tests.

**Interface:** `bindSessionApps` receives the restored subagent bit from `meta.IsSubagent` or false on creation. Share the root predicate with `(*Session).isInteractiveRoot() bool`. Honor launch flags on restore without enabling a saved unattended session.

- [ ] Add `TestSessionAppsEligibility` using real new and restored sessions. Compare `toolNameSetFromDefinitions(s.ToolDefinitions())["display_html"]` and `e.AppsDir() != ""` with eligibility. Capture `llm.Request` and check skill, tool and environment identifiers, including code mode. Check filesystem creation, grants and historical reads separately.
- [ ] Run `go test -count=1 ./agent ./cmd/evener -run 'SessionApps|NonInteractive|Restore.*Serve'`. Observe the original leak for headless, scheduled and delegated configurations. Cover both review cases 1 and 2.
- [ ] Apply eligibility before binding. Handle inherited environments, one-shot restore and explicit non-interactive serve. Repeat the tests, then replay the isolated CLI probe and verify the four identifiers are absent from the provider request. Commit the fix.

### Task 3: Preview usability and gates

**Files:** `cmd/evener-hub/frontend/src/panes/session/transcript/tools/{SnapshotWorkspace,displayHtml,displayHtml.test}.tsx`, `agent/session_perf_test.go`, `cmd/evener-hub/{app_host_admin,app_rpc}_test.go`, `cmd/evener-hub/internal/hubcore/past_shown_fields_test.go`, `install_test.go`, `agent/htmlapps/store_test.go` and generated inventories.

- [ ] Reproduce case 3 with a real focusable app in a narrow viewport without `moveBefore`. Assert the iframe is inside the active dialog, focus reaches the control, and close restores the trigger. Check desktop state separately. Run `npm test -- displayHtml` from the frontend before adjusting `Surface` in `SnapshotWorkspace.tsx`.
- [ ] Keep desktop in-place expansion. Put the mobile fallback inside the dialog. Repeat the browser test and `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 ./cmd/evener-hub/internal/htmlviewer`.
- [ ] Reproduce the inventory failures with `go test -count=1 . ./agent ./cmd/evener-hub ./cmd/evener-hub/internal/hubcore -run 'InstallTarget|CachedSystemPromptComponents_SkillList|ShownMetaFieldsCoverSessionMeta|HostAdminAllowListMatchesCatalog|HubRPCRegistersExpectedHandlerSet'` and `make fuzz-gap-check`. Reconcile exact allowlists, skills and generated output. Register `FuzzDisplayPath` in `scripts/fuzz/fuzz-targets.txt`. For every accepted path, require `filepath.IsLocal(p)` and `filepath.Clean(p) == p`; seed traversal, absolute paths, URL schemes and nested HTML paths. Repeat both commands. Commit fixes and update the storage and viewer guides.

### Task 4: Stacked browser inspection

**Files:** the inspection paths from step 1, `appwire/html_debug.go`, `agent/session_tools_debug_html.go`, `cmd/evener-hub/frontend/src/panes/session/htmlDebug/{HTMLDebugClient.tsx,runner.ts,runner.test.ts}` and the preview workspace.

**Interfaces:** `serveInspections(sessionRef: string, signal: AbortSignal)` receives one conversation. `HTMLDebugResult` uses `snapshotRef` and `elapsedMs` on AppWire; model results keep `snapshot_ref` and `elapsed_ms`.

- [ ] In a second worktree based on the preview tip, reverse only the split commit. Repeat the session matrix for both tools. Assert real claim counts for cases 4 and 5 and check result keys on both sides. Run `go test -count=1 ./agent ./appwire ./cmd/evener-hub -run 'SessionApps|HTMLDebug|HTMLDisplay'` and frontend `npm test -- htmlDebug displayHtml`. Confirm the initial claim and casing failures.
- [ ] Scope the client to the workspace after an authorized interactive response. Stop it on session change. Keep the hidden viewer separate and map wire fields at the model boundary. Regenerate, repeat both suites and run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 go test -count=1 ./cmd/evener-hub -run TestHTMLInspectionBrowser`. Verify the visible state is unchanged. Commit on the stack only.

### Task 5: Evidence and handoff

- [ ] Record the two versions of one app, expansion, reload, fork, mobile controls and sanitized headless evidence on a disposable hub. Add hidden inspection to the tour with the second change. Check playback and verify the shared link.
- [ ] Measure both diffs. Simplify and run two competing whole-change reviewers per finished diff, reproduce findings before fixing, then run affected checks and `make lint` before pushing. Review the preview PR against main with CI and RoboRev. Keep the dependent branch ready for its own main-based checks after the preview lands. Do not merge.
