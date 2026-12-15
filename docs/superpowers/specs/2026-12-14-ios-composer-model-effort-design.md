# iOS Composer Model and Effort Design

## Intent

The native iPhone client's focused composer shows Attach, the draft, and Send in one glass capsule, but never the session's model or reasoning effort. People directing sessions away from their desks need to know which model will receive the message, and change the model or effort if needed, without opening Session info or typing `/model` and `/effort`.

## Goals

- When the composer is focused, or holds a draft, show one quiet cluster inside the same glass capsule under the draft: a context fullness ring followed by `Model · Effort`.
- Keep model and effort as two independent controls. The model opens the existing model catalog picker; effort opens the reasoning-effort levels. The context ring is a non-interactive status indicator.
- Keep the resting, empty, unfocused composer one line.
- Keep the full model and effort values readable above the keyboard, in light and dark appearance, and at large text sizes.
- Reuse the existing session command pickers and mutation paths. No AppWire changes.

## Non-goals

- No combined model-and-effort picker; the approved compact-footer rule keeps them independent.
- No new protocol fields or model catalog cache outside the session scope.
- No persistent model/effort readout in the transcript or title.
- No behavior change to `SessionCommandSheet` editing beyond the shared next-turn note and identifiers for UI tests.

## Constraints

- The context ring, model, and effort read as one trailing-aligned visual cluster with tight spacing and no extra boxes, pushed right beside the capsule's trailing action. Their vertical centers align with the centers of the Add and Send/Stop/Steer buttons, not horizontally centered.
- In the compact row, the model label truncates first and effort stays visible. At accessibility text sizes the cluster stacks vertically and each value wraps so the full name stays readable.
- Controls meet 44 pt tap targets and keep separate VoiceOver labels.
- If model or effort cannot be changed (read-only, offline, an unavailable owning host, or unsupported), show the plain value without a chevron.
- The cluster stays visible while a picker is open and after a change, and collapses once the composer is empty and unfocused.
- The dock reserves its scrolling rows’ minimum height when waiting messages, a harness permission choice, or a Chat failure are present, so the expanded composer cannot hide them.
- Tests assert structured state, identifiers, and selected traits; not wording.

## Approaches Considered

1. **Model/effort cluster inside the expanded composer capsule** (selected). Fits the current capsule that already holds Attach, draft, and Send. Guaranteed to stay above the keyboard; no new floating glass or scroll participation.
2. **Separate glass pill above the composer.** Competes with the liveness and triage pills, can scroll out of the dock's scrolling region, and separates the model from the input.
3. **One combined model-and-effort chip opening one sheet.** Rejected by the approved compact-footer rule that model and effort stay independent controls.

## Design

### Visibility and focus

`ComposerBar` shows the cluster when `focused`, when the draft has text or attachments/selections, or while one of the composer's session command sheets is presented. The field loses focus when a sheet rises; keeping the cluster while `invoked != nil` prevents it vanishing under the picker. Opening a picker from the cluster remembers whether the field was focused and restores focus on sheet dismissal, so the cluster and keyboard return; opening from a draft while unfocused leaves the draft visible and does not force the keyboard.

At empty, unfocused rest the capsule remains the current single row. When the composer is active, the draft takes the full capsule width; Attach, the indicators, and the trailing action share the bottom row so the draft is not squeezed into a middle column.

### Labels

- **Model:** the cached model catalog's display name for the session's `catalogModelID` when available, else the live Thread model's model id/provider, else the Board row's `modelName` while the Thread has no model identity. A successful `modelCatalog()` read stores the catalog on `SessionScope` so a model picked from the composer updates the label immediately without waiting for navigation refresh.
- **Effort:** the overridden reasoning effort when set, else the resolved default tier when reported, else “Model default”. Hidden when the model does not support reasoning and has no effort value.
- **Context:** a small ring shown when `ContextGauge` has a positive ceiling: the session's compaction threshold when set, else its context window. Pressure comes from used tokens against that ceiling (or `contextPressure` when no threshold is set). The fill uses the accent tone below 80% pressure, the needs-you amber tone from 80%, and the failed red tone from 95%; a track uses the hairline tone. The ring carries a VoiceOver label and identifier `dock.context` and is hidden when the ceiling is zero.
- The cluster uses the session picker's `reasoningEffortName` capitalization and `.supporting` text style with secondary ink and tertiary chevrons.

### Controls

- Model portion: button labeled “Model, <name>” with identifier `dock.model`; opens `SessionCommandSheet(command: .model, scope:)` when `scope.supports(.model)`, otherwise plain text.
- Effort portion: button labeled “Effort, <level>” with identifier `dock.effort`; opens `SessionCommandSheet(command: .effort, scope:)` when `scope.supports(.effort)`, otherwise plain text.
- In the compact row, the context ring, model label, and effort control sit on one line against the trailing edge; the model label has `.lineLimit(1)` and tail truncation while the context ring and effort control keep their widths. At accessibility dynamic type sizes the two controls stack vertically and both allow wrapping.
- Each button has a 44 pt minimum target. The indicator row shares the bottom row with Add and Send/Stop/Steer so their vertical centers match; the draft sits above them across the capsule width with its own top inset.
- The effort sheet rows gain identifiers `session.effort.default` and `session.effort.option.<level>` and an `.isSelected` trait for the current level. The model sheet says the change applies from the next turn and can resume a quota wait; the effort sheet says it applies from the next model request.

### Mockups

Design review mockups: https://artifacts.trout-rigel.ts.net/p/ios-composer-model-effort/

## Verification

- UI test: controls are absent at rest, appear when the composer is focused or has a draft, and open their pickers. The context ring is present and the context, model, effort, Add, and Send controls share one vertical center line. Changing the model with an unfocused draft keeps the draft, keeps the keyboard dismissed, and remembers the selection. Changing effort updates the selected level. The existing working-turn queue UI test keeps a queued message card reachable above the expanded composer, and a queued action remains tappable above a multiline draft while the keyboard and model controls remain visible.
- EvenerCore tests: model label precedence and context gauge ceilings, pressure, and tone thresholds; a successful model catalog read is retained on the session scope for display-name lookup.
- Simulator screenshots on iPhone Duo cover and Pro in light/dark, plus `make test-kit` / `ios/scripts/test-kit.sh` and build.
