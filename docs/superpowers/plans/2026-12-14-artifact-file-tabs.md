# Artifact file tabs implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let the conversation scroll past a content-sized app and keep the same app running in a file tab beside chat.

**Architecture:** The trusted viewer sets one size on its own embedding element. The existing document opener routes a snapshot by owner and display ID. A shared surface above both workspace hosts keeps the frame connected as the transcript and tab take turns displaying it.

**Tech Stack:** Go-embedded JavaScript, React, TypeScript, CSS modules, Dockview, Vitest and Playwright.

**Spec:** [Fit inline artifacts and open them beside chat](../specs/2026-12-14-artifact-file-tabs-design.md)

## Global constraints

- At most 300 new handwritten production lines against `96db7e0e94`, excluding tests, docs and exact moves. Allow 46 for sizing and 254 for tabs; share unused lines. Reuse the existing live frame, retry logic and non-atomic fallback. Report measured overage before proceeding.
- Keep the sandbox, eligibility check, inert fallback and authenticated reads. No reporting, native, inspector, dependency, widget API or setting changes.
- Paths below start at `cmd/evener-hub/`; `src` means `frontend/src`, `tools` means `src/panes/session/transcript/tools`. Run Make and Go at the repository root and frontend commands in `frontend`.
- Set `PLAYWRIGHT_BROWSERS_PATH` to the pinned browser directory for browser and docs checks. In the planning session it is `$EVENER_SCRATCH_DIR/engines`; pass the resolved path to each worker.

## Review focus

1. A shrinking app loses its extra space after a filter changes or text reflows.
2. A viewport-sized game stays usable without a resize loop.
3. A same-named revision and a parent or fork never exchange live state.
4. A phone unmount or a desktop tab close cannot silently restart a live app on a browser with atomic moves.
5. Closing after reading newer chat keeps the reader there. Clear and deletion release even a hidden frame.

---

### Task 1: Fit the inline frame

**Files:** `internal/htmlviewer/envelope.js`, `tools/displayHtml.module.css`; tests in `frontend/scripts/check-html-viewer.mjs` and `internal/htmlviewer/viewer_test.go`.

**Interface:** Only the trusted viewer writes `--snapshot-height` in pixels on its same-origin `frameElement`. The inline CSS consumes it; the file tab fills its own available space.

- [ ] Extend the existing `rendered` check with a real flow block, dynamic grow/shrink and viewport-based content. Preserve the counter and fallback checks. Assert `assert.ok(grown.height > before.height)` and `assert.ok(shrunk.height < grown.height)` on the actual author viewport, with no vertical overflow for the fitting case. Verify unrelated frame messages leave the size unchanged.
- [ ] Run `EVENER_HTML_VIEWER_BROWSER_TESTS=1 EVENER_CHROMIUM_PATH='/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' go test -count=1 -v ./cmd/evener-hub/internal/htmlviewer` with the pinned Playwright installs. Expect unchanged height on Chrome before the fix.
- [ ] After the sentinel succeeds, observe content inside the author document. Account for body margins and reflow, avoid feeding viewport height back as intrinsic size, and coalesce changes. Accept only a bounded positive finite size from this child. Keep the initial size for apps with no measurable flow. Remove both inline caps for live frames, replacing them with one `200dvh` ceiling. Retain bounded source scrolling.
- [ ] Rerun the same four-engine check. Expect Chrome to run the app and the three pinned engines to show source. In the built hub, narrow and widen the chat to check reflow without scaling text. Verify `assert.ok(tall.height <= 2 * viewport.height)` with a longer document and stable height for viewport-based content.
- [ ] Review the staged diff, count additions and commit sizing alone.

### Task 2: Hand the same app to the normal file tab

**Files:** `src/panes/doc/{index.tsx,openDoc.ts,DocPane.tsx}`, `src/shell/{workspace.ts,AppShell.tsx,mobile/StackHost.tsx}`, `src/panes/session/ConversationBody.tsx`, `tools/{SnapshotWorkspace.tsx,displayHtml.tsx,displayHtml.module.css}`. Update [viewer policy](../../product/html-viewer.md) and [ownership](../../product/subsystems.md). Extend `tools/displayHtml.test.tsx`, `src/panes/session/Session.states.test.tsx`, `src/panes/doc/{openDoc.test.ts,DocPane.test.tsx}` and `src/shell/AppShell.routing.test.tsx`.

**Interfaces:** `SnapshotParams = { kind: "snapshot"; session: string; owner: string; displayID: string; path: string }`. `openSnapshotBeside(params: SnapshotParams, sourcePaneId: string): void` shares origin, promotion, deduplication and Back with `openDocBeside`. `SnapshotPane({ params }: { params: SnapshotParams })` supplies the tab slot. `SnapshotWorkspace({ children }: { children: ReactNode })` holds live surfaces across host changes.

- [ ] Use real workspace records. After opening twice, assert `expect(docs).toHaveLength(1)` and `expect(documentPaneState(docs[0]!)?.origin).toBe(source)`. Exercise new revisions, owner changes, restore, deletion, failed-read retry, row recycling, hidden tabs and phone Back. Replace the obsolete aside and dialog assertions with equivalent checks on the real pane, focus, unchanged scroll after user movement and `expect(returnedFrame).toBe(originalFrame)`.
- [ ] Run `npx vitest run displayHtml.test.tsx Session.states.test.tsx openDoc.test.ts DocPane.test.tsx AppShell.routing.test.tsx`. Confirm opening still produces no document tab on the old code.
- [ ] Put the filename and existing `OpenButton` in the disclosure header using `DisclosureHeading.action`. Only the button opens or refocuses the tab. Leave app clicks to the app.
- [ ] Store structured snapshot params, never a source URL or file reference. Branch before filesystem reads, reconstruct the authorized display URL from validated fields and retain the exact transcript source pane for Back. Preserve ordinary file and image bindings.
- [ ] Lift the existing frame handoff above `DockHost` and `StackHost`. Keep owner resolution local to each conversation. Use one portal per owner and display, move its container before disconnection, and park it only for a live tab or pending return. Use Dockview’s `onWillMutateLayout` if removal precedes React cleanup. Retain the existing non-atomic fallback. Remove the custom splitter, phone dialog and return action. Preserve focus without resetting current scroll. Close stale tabs on Clear and deletion.
- [ ] Repeat the focused tests. Use disposable published artifacts in the built hub. In Chrome at 1440×900 and 1280×720, change a control, open twice, type in chat, move the divider, switch tabs, scroll chat and close. At 390×844, open and use Back. Verify the same value and version inline, one frame, current reading position, keyboard access and both themes. Repeat without atomic moves, allowing a restart only where the documented fallback does. Keep the original playground untouched.
- [ ] Run Biome on changed frontend sources, `npm run typecheck`, `node scripts/ds-audit.mjs` (no increase), `make test-web`, `make test-web-browser` and `make docs-check` sequentially.
- [ ] Compare the complete production diff to the ceiling, review staged changes, commit by path and independently review the integrated change. Stop before publication or merge.
