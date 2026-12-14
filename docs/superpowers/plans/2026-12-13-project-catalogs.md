# Project catalogs implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Remove Test runs everywhere without losing projects.

**Architecture:** The hub groups by archive status. Clients present two groups, preserving wire ownership when an older hub serves a third catalog.

**Tech Stack:** Go, AppWire, TypeScript, React, React Native, SwiftUI.

**Spec:** [Projects follow archive status](../specs/2026-12-13-project-catalogs-design.md)

## Global Constraints

Navigation representation 3, `evener-appwire-v7` floor. Keep `test_runs` empty until the next protocol break. Keep saved records readable. No extra dependencies, new widgets or changes to Live, pins, or running tests. Use behavior, never labels, as test oracles.

## Review Focus

- Old `origin: test` metadata on resume: same sessions, no special classification.
- Older client: required descriptor and empty page still decode.
- Old hub: archived and active projects mixed in one page appear in separate groups.
- A deep link, expansion or archive list uses the source catalog, even when placement differs.
- Later pages remain reachable across refresh and reconnect; a failed read cannot blank healthy projects.

### Task 1: Hub and saved sessions

- [ ] In `agent/session_origin_test.go`, exercise fresh creation with the old variable and restore existing metadata. In `cmd/evener-hub/navigation_projection_test.go` project all-test active and archived inputs through the real tree. Assert both location catalogs, `TestRuns.Count == 0`, and an empty catalog page with zero remaining. Run `go test ./agent ./cmd/evener-hub -run 'SessionOrigin|NavigationProjection'` and observe the old split.
- [ ] Remove the fresh marker in `agent/session_init.go` and `envvars/envvars.go`. Keep saved data readable. Remove `IsTestRun` in `cmd/evener-hub/internal/hubcore/tree.go` and the corresponding bucket in `web_api_tree.go` and `navigation_projection.go`. Keep the empty descriptor and catalog selector. Move collision tests to active/archived inputs and preserve the old-hint isolation check.
- [ ] Run `go test ./agent ./envvars ./hubapi ./cmd/evener-hub/internal/hubcore ./cmd/evener-hub -run 'SessionOrigin|Navigation|ArchivedList|FuzzHubcoreScenarios'` and `go test -tags evenerfuzz ./agent -run FuzzPersistentSessionInitRestoreProgram`. Update environment references and commit.

### Task 2: Browser rail

- [ ] In `cmd/evener-hub/frontend/src/shell/rail/Rail.test.tsx`, feed a mixed legacy page. Assert the two existing disclosures control the correct project IDs, including reveal in host-first mode and continuation from the original offset. Run `npx vitest run src/shell/rail/Rail.test.tsx` from the frontend and see the third section violate those expectations.
- [ ] In `Rail.tsx`, `railResources.ts`, `railExpansion.ts` and `useRailReveal.ts`, retire the separate disclosure. Use `is_archived` for display, keeping `catalog` for page and archive reads. Retain the shared TypeScript codec's required field. Verify the rail suite, navigation store and `npm run typecheck`; commit.

### Task 3: React Native Board

- [ ] In `mobile-native/src/board/BoardScreen.projects.test.tsx` exercise legacy-only and mixed inputs. Assert `sectionHeaders(tree)` contains only the applicable `projects` and `archived` IDs; expand a legacy row and verify its sessions and second page after reconnect. Run `npx vitest run src/board/BoardScreen.projects.test.tsx` from `mobile-native` and observe failure.
- [ ] In `board/BoardScreen.tsx`, `board/projectTree.ts` and `board/useProjectSections.ts` use two visible sections and retain the original controller for legacy rows. Make `dev/demoFleet.ts` serve ordinary projects and an empty compatible page. Verify the Board, project browser and demo tests and `make test-native`; commit.

### Task 4: Swift Board

- [ ] In `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Board/BoardManagementTests.swift` check mixed older-hub placement, expansion, retry, and later-page refresh. In `ios/UITests/BoardTests.swift` select Archived as the second choice and open an ordinary project through search. Run `ios/scripts/test-kit.sh --filter BoardManagementTests` and the targeted UI test to see the old behavior fail.
- [ ] In `EvenerCore/Board/BoardStore.swift` retain source ownership and independent page state only when the manifest advertises legacy rows. Remove the extra choice in `EvenerUI/Board/BoardSections.swift`. Move the smoke project to Projects in `EvenerCore/Demo/DemoNavigation.swift`. Run the Board and navigation tests and `ios/scripts/ui-test.sh --only BoardTests/testProjectSearchAfterBrowsingArchivedProjects` on Pro and Duo, closed, open and rotated; commit.

### Task 5: Integration

- [ ] Update `docs/product/subsystems.md`, `docs/product/session-activity.md`, `docs/web-ui/design-system.md`, `ios/README.md` and the sidebar scenarios. Verify no presentation or classification survives, including in demos. Keep wire fixtures and historical records distinct.
- [ ] Review the diff and test evidence, remove this completed plan under the product guide policy, commit, run lint and submit one PR. Document both compatibility directions and their removal conditions. Verify CI, review and ordinary merge queue result.
