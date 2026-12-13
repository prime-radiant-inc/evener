# iPhone conversation implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the native transcript easier to read, check times with a pull, and ship to TestFlight.

**Architecture:** Project recorded times onto the same blocks the transcript and Find arrange. Use the transcript's existing drag and the Board's existing reason. Keep the next-session button in the system rail.

**Tech Stack:** Swift 6, SwiftUI, Swift Testing, XCTest, Xcode.

**Spec:** [Reading an iPhone conversation](../specs/2026-12-12-ios-conversation-design.md)

## Global Constraints

- iOS 27.1 or later. No new dependencies, wire fields or ambient test inputs. Assert identifiers, state and geometry, never copy.
- Paths below are relative to `ios/`. Core is `Packages/EvenerKit/Sources/EvenerCore`; UI is `Packages/EvenerUI/Sources/EvenerUI`. Run commands from the repository root.

## Review Focus

- Find must open the right group across the unread boundary.
- A reply split into Markdown blocks has one clock; an undated item has none.
- Scrolling a wide code block must still work, and cancellation must hide the clocks.
- A waiting session may have no running parent turn. Tapping its status must still open Agents.
- Folding the Duo or growing a draft must leave the keyboard and Send usable.

---

### Task 1: Arrange actions and recorded times

**Files:** Core `Transcript/{TranscriptRows,SessionRows,TranscriptBlocks,TranscriptPresentation}.swift`; `Packages/EvenerKit/Tests/EvenerCoreTests/Transcript/{TranscriptBlockTests,SessionRowsTests}.swift`.

**Interfaces:** Pass `dividerTurnId: String?` to `arrangedRows` in both call sites. Project `timestamp: Date?` from `TranscriptRow` to `TranscriptBlock`.

- [ ] Extend the cross-turn and Find cases: `#expect(groupedActions(blocks).map(\.count) == [11, 3])` with the unread boundary; without it expect `[14]`. Check expanded IDs and a match on the far side. For a sent message, split reply, group and undated item, assert `#expect(blocks.compactMap(\.timestamp) == [sent, replied, firstCall])`.
- [ ] Run `ios/scripts/test-kit.sh --filter 'TranscriptBlockTests|SessionRowsTests'`; confirm extra groups and absent times.
- [ ] Preserve per-turn runs, merge adjacent ordinary calls at presentation, skip intervening gap clocks, keep calendar context and real boundaries. Carry item dates once per message and use the first call for the header.
- [ ] Rerun the filter including `TranscriptPresentationTests|TranscriptRowsTests`; require green, review and commit.

### Task 2: Reveal times and normalize reading size

**Files:** UI `Transcript/{TranscriptView,TranscriptBlockView,MachineryWords,MachineryLines,NoticeViews}.swift`; `UITests/{TranscriptTests,SettingsTests}.swift`.

**Interfaces:** Consume the projected timestamp. Reuse the existing simultaneous drag and a transient `@GestureState` for the reveal. Apply the existing reading scale to the folded opening.

- [ ] Exercise a dated conversation and capture the adjacent italic lines at normal and minimum reading sizes. Check `XCTAssertFalse(element("transcript.timestamp").isHittable)` at rest and after release, plus the clocks during a held pull with simulator capture. Confirm no reveal and a size jump on the base.
- [ ] Expose trailing localized times on leftward horizontal motion only. Keep block IDs, layout height and spoken times stable. Avoid taking gestures from links, selection, code and navigation. Use the same scaled italic face for thought openings and tool intents.
- [ ] Run `ios/scripts/ui-test.sh --only TranscriptTests --only SettingsTests/testCodeCanGrowIndependentlyAndReturnToThePhoneSize`. Repeat the held pull, cancellation, vertical scroll and code pan on the simulator. Compare both sizes and commit when green.

### Task 3: One status and aligned controls

**Files:** UI `Transcript/{ConversationChrome,ConversationTitle}.swift`, `Composer/{LivenessLine,ConversationDock}.swift`, `Shell/ConversationView.swift`; `UITests/{DockTests,ShellTests,TranscriptTests}.swift`.

**Interfaces:** Use `BoardRow.secondLine(spoken:)` for working and waiting. Retain live fallback, urgency and existing detail destinations. Keep the system toolbar and the shell's safe-area placement.

- [ ] In the waiting demo verify a single tappable top status, no `dock.facts`, and the opened Agents list. Check stopping removes activity. With the rail beside the composer assert `XCTAssertEqual(send.frame.midY, next.frame.midY, accuracy: 1)` before and after a multiline draft.
- [ ] Run `ios/scripts/ui-test.sh --simulator 'Evener Native Duo' --only ShellTests --only DockTests/testStopEndsTheRunningTurn --only TranscriptTests/testAReplyStreamsWhileThePersonReadsElsewhere`; verify misplaced status and the 16-point discrepancy.
- [ ] Place live work in the heading only. Preserve the scrolling title, attention states, details, Stop and queued messages. Align rail and composer through layout without device-specific inset guesses.
- [ ] Rerun targeted tests and check Pro and both Duo displays, including rotation and keyboard clearance. Update `../docs/product/session-activity.md` and `README.md` with the behavior and identifiers. Review and commit.

### Task 4: Verify and distribute

- [ ] Refresh `TestFlight.txt`. Run `ios/scripts/test-kit.sh`, `ios/scripts/build-app.sh` and `cd ios && bundle _2.7.2_ exec ruby scripts/test-ios-distribution.rb`; require success. Review the diff, run simplification, independent review and `make lint`, then commit the notes.
- [ ] Follow [PR shepherding](../../developing-evener/pr-shepherding.md) through review and merge. Recheck tags and TestFlight builds. Use [the iOS distribution workflow](../../design/mobile/ios-build-distribution.md) on verified main with the next unused patch and automatic build number. Verify the exact revision, version, build and internal availability from the receipt.
