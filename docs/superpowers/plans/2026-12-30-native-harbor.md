# Native Harbor Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Bring Harbor's reading hierarchy, session filters, and decision handling to the Swift iPhone app.

**Architecture:** Keep the SwiftUI shell and the existing session scopes. EvenerDesign owns appearance, EvenerUI owns presentation, and EvenerCore owns session state and navigation. Use the existing native controls, hub data and demo transport.

**Tech Stack:** Swift 6, SwiftUI, Swift Testing, XCTest, iOS 27.1 and later.

**Spec:** [Harbor](../../web-ui/harbor-design-system.md), [native constraints](../../../ios/AGENTS.md) and [visual boards](../../../ios/design/README.md). The approved visual changes below supersede older visual examples.

## Global Constraints

- Read the owning guides in `ios/AGENTS.md`, the native design spec, design guide, product guide, subsystem map, session activity and `docs/developing-evener/testing.md` before edits. Follow the root rules. Test first, see red, then green. Assert geometry, accessible states, navigation or data, never copy. Use existing suites and production flows.
- Keep the app native: SF for prose, titles and controls, SF Mono for code, adaptive semantic colors, Dynamic Type, 44 pt targets, VoiceOver, Increase Contrast, Reduce Motion, and the existing safe-area and Duo behavior. Keep identifiers for unchanged functions. Do not change the wire, build system, browser or generated files. Keep unchanged workflows intact.
- Scope is the native app. Use `/Applications/Xcode.app/Contents/Developer` as DEVELOPER_DIR and only the simulator assigned to your worktree. Run from the repo root. Review staged diffs and commit scoped paths, no pushes. Do not edit another task's files.

## Review Focus

- A short sent message, code links and Find highlights must stay legible on a light tint in both appearances.
- A narrow or accessibility-size Board must still expose all filters and the final row.
- An arriving page or update must not silently retarget a decision or jump over unseen rows.
- A partially answered question is scoped to its session and question, even after the last visible reader leaves.
- Light and dark mode must distinguish waiting from warnings, and action fills must retain readable text.

---

### Task 1: Reading and composing

**Files:** `ios/Packages/EvenerUI/Sources/EvenerUI/Transcript/`, `Composer/ComposerBar.swift`, `Composer/ComposerTextView.swift`, `Composer/ComposerModelEffort.swift`, `ios/UITests/TranscriptTests.swift`, existing affected EvenerViewTests (PersonBubbleTests, MatchMarkTests and related owners). No changes to question/approval controls, deck, Gallery or Board.

**Interfaces:** Consume existing `Theme.wash`, `Theme.ink`, `Theme.accentInk` or their actual existing semantic equivalents. Do not change shared tokens. Preserve `PersonBubble` and row interaction APIs. The shared theme will separately set SF and blue; `Theme.accentFill` is for filled actions only.

- [ ] In `TranscriptTests` change the trailing-edge requirement to test the Harbor reading edge: `XCTAssertEqual(sent.frame.minX, call.frame.minX, accuracy: 3)` for the existing example, with a real check on readable content and distinct geometry where appropriate. Keep the time and selectable content checks. Exercise the delivered-message find and link colors and agent byline in their existing owning tests. Run `ios/scripts/ui-test.sh --only TranscriptTests --simulator <assigned>` or the focused method to see the old layout fail.
- [ ] Put sent text on a subtle wash with normal ink and links, aligning its first line, agent prose, progress and collapsed steps. Retain sender identity, delivery and attachment states, streaming position, collapsible work and verbosity. Use the Harbor composer hierarchy: native accessible icons for Send, Steer, queued sending and red octagonal Stop, rightmost primary action, guard accidental immediate Send-to-Stop taps. Keep keyboard, model/effort and existing actions. Add coverage before behavior changes.
- [ ] Run the affected transcript, composer and rendering tests with `ios/scripts/test-views.sh` and `ios/scripts/ui-test.sh` with focused `--only` filters and the assigned simulator. Inspect screenshots and commit.

### Task 2: Board filters and session rows

**Files:** `ios/Packages/EvenerUI/Sources/EvenerUI/Board/` except BoardDeck.swift; `ios/UITests/BoardTests.swift`, `SessionSearchTests.swift`, related Board view tests. Own `BoardIndex.swift`, `BoardView.swift` and `BoardSessionRow.swift`. Keep selection within the Board's current hub, using the existing scoped presentation owner if needed. Do not edit `EvenerCore/Board/BoardStore.swift`, `HubScope.swift`, `NeedsYouDeck.swift`, or the sort control.

**Interfaces:** Use `hub.board.bands`, `hub.deck.cards` in their provided order, existing paging, search and native routes. Consume existing Theme styles. `BoardDeck(hub:saysWhenEmpty:)` remains the Needs You renderer. No new wire calls or order policy.

- [ ] In `BoardTests`, replace jump assertions with real filtering: select a status, show matching rows, exclude other statuses and projects, tap an active filter again, visit and return, clear to All. Assert `.exists` and `.isSelected` and row refs, not labels. Test that clearing search retains the filter. Run the focused UI test and observe red.
- [ ] Replace the jump strip with an adaptive Harbor filter strip: All, Needs you, Working, Waiting, Idle (use existing native status data). Preserve empty/partial states, search across sessions and paging when a filter initially has no matches. Preserve the selected filter and position on return; retain All's project, pin and host access. Use readable three-line phone rows with title, activity or question, and project, remote host and age; use neutral status typography, selected wash, accessible selection. Avoid duplicating the active section's status marks. Preserve native menus, actions, and reachability of New session.
- [ ] Run `ios/scripts/ui-test.sh --only BoardTests --only SessionSearchTests --simulator <assigned>` and affected view tests. Inspect normal and enlarged screenshots and commit.

### Task 3: Live order, next destination and deferral

**Files:** `ios/Packages/EvenerKit/Sources/EvenerCore/{App,Board,Composer}/`, the corresponding EvenerCoreTests (`NeedsYouDeckTests.swift`, `QuestionAndApprovalStoreTests.swift`, Board suites); `ios/Packages/EvenerUI/Sources/EvenerUI/Board/{BoardMasthead,BoardDeck}.swift`, `Composer/{ConversationDock,QuestionDock,AcpPermissionDock}.swift`, `Transcript/TranscriptApproval.swift`, `ios/UITests/DockTests.swift` and related existing suites. Own the order control in `BoardMasthead.swift`. Do not edit the filter, BoardView, session rows, theme, Gallery or ComposerBar.

**Interfaces:** Use `ProjectSessionOrder.created` (default) and `.lastActivity` as the native equivalents of Harbor's live order, distinct from project order. Keep `BoardStore.bands`, `NeedsYouDeck.cards`, `next(from:)` and existing session routes available to consumers. Follow `cmd/evener-hub/frontend/src/shell/needsYouActions.ts` and `panes/session/SkipDecision.tsx` for user intent. Use real session-scoped data, no server/schema change.

- [ ] Extend existing suites: assert distinct `.map(\.ref)` order under both choices including a failure, correct page boundaries, and restoration of draft selections, notes and custom text when reopening the same question after session disposal. Prove no answer sent on defer, isolation across hub/session/question, and no carryover after resolution. `ios/scripts/test-kit.sh --filter 'NeedsYouDeckTests|QuestionAndApprovalStoreTests'` must show the missing behavior first.
- [ ] Apply saved live order consistently to live rows and Needs you, leaving page offsets and Retry intact. Preserve the intended destination through updates and avoid wrapping over unread pages. Expose the two choices through a native Board control. Let Skip for now leave the question or approval pending and move to another waiting session only when there is a destination. Keep explicit skipping/submitting distinct. Preserve edits across scope changes, invalidating stale or resolved work. Use existing store lifetimes and persistence mechanisms, without persisting new sensitive data outside existing boundaries.
- [ ] Verify green via affected kit tests including Board, and focused UI and view tests with an assigned simulator. Cover no destination, paging, changing priorities and returning to partial answers. Review and commit.

### Task 4: Native visual contract

**Files:** `ios/design/README.md`, `ios/design/src/`, `ios/design/boards/`, `ios/AGENTS.md` look section. No Swift, app runtime, scripts, product docs or plan edits.

**Interfaces:** The current native design boards and guide explain the intended visual contract. Use the repository's board generation/authoring convention, keep unchanged historical illustrations identified as such. No new dependencies.

- [ ] Inspect the current appearance and identify conflicts with the agreed design. Treat the boards as design documentation, not executable tests. Use actual authored HTML with standalone rendering, not textual assertions on the files.
- [ ] Update the affected visual references and guidance for blue (#375FAD light, #A6BDFF dark) labeled attention separate from warnings, SF family and SF Mono, neutral paper, tinted user messages sharing the reading edge, Steps and inline decisions, native composer and three-line session rows, filters and chosen-order Needs You and Skip for now. Prefer one coherent current board for the affected screens over regenerating unrelated prior explorations. Ensure references to older examples are unambiguous. Preserve native safe areas, Dynamic Type and system controls.
- [ ] Check that the edited boards render, inspect layout and links, run `git diff --check` and commit the design files.

### Task 5: Native visual foundation, Gallery and supporting screens

**Files:** `ios/Packages/EvenerUI/Sources/EvenerDesign/` including `Theme.swift`, `TextStyle.swift`, `Gallery/`, `EvenerUI/{Overview,Evidence,Settings,NewSession}/`, the owning view tests and product guides.

**Interfaces:** Keep the shared Theme API. Use blue (#375FAD light, #A6BDFF dark), ink on wash for sent text, contrast-safe action fills, and a distinct warning role. Keep marks and accessible sizing. Preserve the native shell, forms, sheets and actual user data.

- [ ] In the owning view suite test rendered or resolved colors in light, dark and increased contrast, e.g. `#expect(attention == action)` and `#expect(warning != attention)` after trait resolution. Verify text size and monospaced code behavior. Observe old rendering and failing tests via `ios/scripts/test-views.sh`.
- [ ] Apply the palette, SF text roles and hierarchy to shared surfaces and the remaining screens. Update Gallery to show a sent message, collapsed work, streaming reply and a pending question. Update product and native usage guides for the new behavior.
- [ ] Run native view, app model and UI tests. Capture Gallery and real demo scenarios in light, dark and large type, including Duo, compare with mobile Harbor and verify the visible screens and behavior. Commit and review each scoped change.
