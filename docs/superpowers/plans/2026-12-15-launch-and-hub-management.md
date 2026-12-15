# Session launch and hub management implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let people start a session from a familiar composer, decide what to do about this hub, and update just the remote hubs they choose.

**Architecture:** Keep the app's launch draft and maintenance controllers. Use existing host planning, confirmation and operation tracking; planning a host supersedes its last review, so never plan from a list read.

**Tech Stack:** SwiftUI, EvenerDesign, Swift Testing and XCTest; React, existing Settings widgets, CSS modules and Vitest.

**Spec:** The workflow below, [native design](../specs/2026-12-01-evener-ios-native-design.md), [web design system](../../web-ui/design-system.md) and [remote operations](../../evener-hub-remote-operations.md).

## Global Constraints

- Keep the wire protocol, capability checks, confirmation boundaries, recovery, draft and operation identity intact. Never retry an uncertain mutation as a new operation.
- Use native controls and existing web Settings patterns. No new web widget, prop, color, dependency or shared style system. Keep saved connections distinct from managed hosts and session daemons.
- Test behavior first through real models. Assert state or effects, never phrasing. Check layout visually.

## Review Focus

- A model with effort options permits changing effort without reselecting a model.
- Returning from a picker or rotating keeps draft text and attachments.
- A staged build can differ from a newer offer. Restarting must not install the offer.
- A lost restart reply is not evidence that the hub stopped or needs another mutation.
- Switching modes, cancelling a review, or inspecting another host never deploys by itself.

### Task 1: Start a session on iPhone

**Files:** `ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/{NewSessionSheet,LaunchPickers,LaunchOptionsView,LaunchAttachmentRow,ProjectPicker,AdvancedLaunchView}.swift`, `ios/UITests/NewSessionTests.swift`.

**Interfaces:** Keep `NewSessionSheet`, the existing `LaunchStore` and start gate. Use `newSession.effort` directly on the launch form for eligible models.

- [ ] Extend `NewSessionTests` to select effort directly and return with the same draft, alongside existing attachment, picker, rotation and one-start checks. Verify the direct control test fails first.
- [ ] Match the conversation composer: prompt first, add menu, separate model and effort, one Start in the toolbar opposite Cancel. Group project, relevant host, access and an Options summary below it. Keep diagnostics actionable and advanced controls reachable.
- [ ] Run `ios/scripts/ui-test.sh --only NewSessionTests` with the designated simulator, inspect screenshots and commit the launch change.

### Task 2: Manage hubs and hosts on iPhone

**Files:** `ios/Packages/EvenerUI/Sources/EvenerUI/Settings/{AdministrationView,HubDetailsView,HubUpdatesView,HostInventory,HostProvisionView}.swift`, `Pairing/HubsList.swift` in the same UI target, `ios/Packages/EvenerKit/Sources/EvenerCore/App/HubUpdates.swift`, `ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/HubMaintenanceTests.swift`, `ios/UITests/SettingsTests.swift`.

**Interfaces:** `HubUpdates.install(restart:)`, `restart()`, `HubSession.call`, existing host operations and receipt tracking.

- [ ] Add failing behavior coverage for the staged-versus-offered choice and switching to individual host review. Check unconfirmed restart recovery and cancellation without deployment.
- [ ] Lead with a single next action, put build evidence in disclosure, keep local restart separate from install, retain channel and recovery. Group the management paths by task. Give Hosts a Manage and Update hubs choice, with review for one selected host, a named confirmation, and operation status. Keep repair, provisioning and removal safeguards.
- [ ] Run `ios/scripts/test-kit.sh --filter HubMaintenanceTests` and `ios/scripts/ui-test.sh --only SettingsTests`, inspect screenshots and commit.

### Task 3: Manage hubs and hosts on the web

**Files:** `cmd/evener-hub/frontend/src/panes/settings/sections/{hub,hubUpdates,hubResidents,hosts,hostProvision}.{tsx,module.css,test.tsx}` as needed.

**Interfaces:** Keep `HubSection`, `HubUpdates` and `HostsSection`; use `hubUpdateStore` and `DeployDialog` with the existing host operation store.

- [ ] Run focused Vitest cases red for opening build details, a staged restart versus a different offer, install without restart, and reviewing only the selected host. Preserve timeout, retry, repair and cancellation checks.
- [ ] Use Settings section headings, disclosures, segmented controls, rows and detail sheets. Keep actionable status and warnings visible. Put version evidence and secondary actions in context. Show per-host results on the list and preserve the management path.
- [ ] Run `npx vitest run src/panes/settings/sections/{hub,hubUpdates,hubResidents,hosts,hostProvision}.test.tsx` in the frontend, check both themes and narrow widths, then commit.

### Task 4: Verify the integrated experience

**Files:** `ios/README.md`, `docs/evener-hub-remote-operations.md`, `docs/product/subsystems.md`.

**Interfaces:** Describe the actual launch and maintenance paths and test identifiers.

- [ ] Update owning guides; check the integrated diff for wire changes or lost controls. Review the native and web flows against the same decisions.
- [ ] Run the focused native suites and `make test-web`, review the branch and commit the documentation.
