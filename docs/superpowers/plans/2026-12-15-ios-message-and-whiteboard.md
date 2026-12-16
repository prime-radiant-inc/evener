# iPhone message and whiteboard evidence implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Read a message to an agent or a whiteboard update directly in an expanded action, with full details one tap away.

**Architecture:** EvenerCore derives the displayed material from each recorded item. The existing SwiftUI action and evidence views use those facts and keep their current destinations and verbosity.

**Tech Stack:** Swift 6, SwiftUI, Swift Testing, iOS 27.1.

**Spec:** [Native conversation design](../specs/2026-12-01-evener-ios-native-design.md#conversation) and Jesse’s request for native `delegate_send` and whiteboard renderers.

## Global Constraints

- Keep tools in action groups. Preserve navigation, raw evidence, Find and Copy. No wire or web changes.
- Use EvenerDesign, system symbols and native text sizes. No assertions on wording.

## Review Focus

- A resolved agent must not hide the outgoing message.
- A Manager receipt and a background handoff must not become replies.
- Failed calls must keep their diagnostic, including when an agent resolves.
- Stored whiteboard text or a clear wins over attempted text; keep any diagnostic.
- Preserve both next steps and unstructured Markdown, including long lines.

### Task 1: Native tool rows and full details

**Files:** Under `ios/Packages/EvenerKit`, `Sources/EvenerCore/Transcript/{ToolPayload,ToolSummary,HousekeepingEvidence}.swift`, `Sources/EvenerCore/Demo/DemoStories.swift`, `Tests/EvenerCoreTests/Transcript/ToolPayloadTests.swift`. Under `ios/Packages/EvenerUI`, `Sources/EvenerUI/Transcript/{MachineryLines,MachineryWords,InlineToolPreview}.swift`, `Sources/EvenerUI/Evidence/{EvidenceBody,EvidenceWords}.swift`, `Sources/EvenerUI/Composer/LivenessLine.swift`. `ios/UITests/TranscriptTests.swift`, `ios/README.md`, `docs/product/subsystems.md`.

**Interfaces:** Consume `ItemModel`, `HousekeepingEvidence.change` and `SessionScope.inlineAgents(for:)`. Use `ToolPayload.outgoingMessage: [Part]`, `ToolPayload.whiteboard: String?`, `ToolSummary.message(to: String?)` and a failable structured note presentation. Leave generic input intact.

- [ ] Show red with real payload tests for Manager receipts and whiteboard writes (`#expect(payload.result.isEmpty)`), diagnostic tails, failure, typed input, and handoffs. Prove the link and previews coexist by accessibility identifiers in the idle demo. Run `DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer ios/scripts/test-kit.sh --filter ToolPayloadTests`.
- [ ] Show outgoing content and any actual responses in order. Use the existing destination as recipient when available and plain recorded target otherwise. Keep request and result bookkeeping behind disclosures. Use the stored whiteboard and format only recognizable progress lines, preserving ordinary Markdown and clears.
- [ ] Run focused and full `ios/scripts/test-kit.sh`, build for iPhone, run the new simulator test if supported, inspect both layouts, update the two guides. Expect zero failures; record any simulator limits.
- [ ] Review scoped changes, commit, and retire this plan per the product guide.
