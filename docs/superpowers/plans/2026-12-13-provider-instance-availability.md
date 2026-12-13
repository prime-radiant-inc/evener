# Provider Instance Availability Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add per-instance hub availability switches and draft-only Advanced overrides without deleting configuration or breaking saved-session resume.

**Architecture:** Persist an optional provider `disabled` flag. Cache a complete usable launch catalog with hub-off descriptors marked, filter default responses on the hub, and let each spawn draft filter its complete catalog by host-scoped instance selections. Keep explicit registry resolution and the existing thread/start contract unchanged.

**Tech Stack:** Go, TOML registry, AppWire JSON-RPC, React, TypeScript, Vitest, Testing Library, Playwright.

**Spec:** `docs/superpowers/specs/2026-12-13-provider-instance-availability-design.md`

## Global Constraints

- Test first: watch each new behavior fail, implement the smallest fix, then rerun the affected suite.
- Availability never deletes credentials, endpoints, model inventory, or per-model settings; explicit saved instance/model resolution remains valid.
- No availability value is added to model-cache keys or thread/start.
- No new widget or widget prop; compose the existing left-aligned `Switch` and separate edit button.
- Tests assert structured state and behavior, never human-readable copy.
- Production size target: at most 200 Go and 500 TypeScript/CSS changed lines. Jesse explicitly approved the 500-line frontend budget after reviewing the measured 445-line implementation.
- Keep AppWire at v7; run `make generate` for the additive fields and commit generated artifacts.

## Review Focus

- A disabled configured default must not launch ambiently; Task 3 tests button, keyboard, and final submission guards.
- A host switch must not reuse same-named instance selections; Task 3 tests reinitialization from the new host.
- A hub-off model enabled for one draft must survive global refresh; Task 3 tests both global and scoped complete-catalog consumers.
- A custom endpoint equal to the default after normalization must be hidden, while an environment-redirected endpoint remains visible; Task 1 tests registry metadata and Task 4 tests rendering.
- Broken provider files and remote settings listings must remain read-only; Tasks 1 and 4 cover write refusal and passive remote rows.

---

### Task 1: Persist hub availability and expose catalog metadata

**Files:**
- Modify: `llm/registry/types.go`, `llm/registry/instances.go`, `llm/registry/resolve.go`
- Test: `llm/registry/instances_test.go`, `llm/registry/disabled_test.go`
- Modify: `appwire/types_auth_commands.go`, `appwire/types_models_nav.go`, `appwire/types_protocol.go`
- Modify: `cmd/evener/internal/launchcheck/launchcheck.go`, `cmd/evener-hub/app_models.go`, `cmd/evener-hub/app_instances.go`, `cmd/evener-hub/app_rpc.go`
- Test: existing launch-check, hub model, instance, and AppWire tests plus focused new cases
- Generated: outputs from `make generate`

**Interfaces:**
- Produce `Provider.Disabled *bool`, `Instance.Disabled bool`, and `Instance.BaseURLIsDefault bool`.
- Produce `InstanceEntry.Disabled`, `InstanceEntry.BaseURLIsDefault`, `ModelDescriptor.InstanceDisabled`, and `ModelListParams.IncludeDisabled`.
- Produce `InstanceSetDisabledParams{Name string, Disabled bool, OriginClientId string}`, RPC `evener/instance/setDisabled`, and `hubInstancesController.SetDisabled`.
- Default `model/list` omits `instanceDisabled` rows; `includeDisabled: true` retains them. Explicit `Resolve` and `ResolveInstanceModelFacts` do not reject hub-off instances.

- [ ] **Step 1: Write failing registry tests** for omitted availability, sparse round-trip, sibling independence, default/discovery exclusion, explicit resolution, credential preservation, and canonical default endpoint classification. Assert endpoint URLs and structured booleans, not messages.
- [ ] **Step 2: Run the registry tests and verify RED.** Run `go test ./llm/registry`; expect missing fields/behavior only from the new cases.
- [ ] **Step 3: Implement registry availability.** Fold `disabled` through provider layers, mark listing rows, skip disabled rows in `DefaultInstance` and `FindModel`, and compute `BaseURLIsDefault` with default variable lookup plus `sameEndpointURL`.
- [ ] **Step 4: Run `go test ./llm/registry` and verify GREEN.**
- [ ] **Step 5: Write failing AppWire, launch-check, model-list, and mutation tests.** Cover unchanged protocol v7, descriptor markers, cached full/default responses, implicit sparse shadows, write refusal, endpoint metadata, notifications, and preservation of authored fields.
- [ ] **Step 6: Run focused hub/launch/AppWire tests and verify RED.**
- [ ] **Step 7: Implement the wire and hub behavior.** Mark launch-check rows, filter after cache reads, register the focused mutation through the existing serialized transaction, and map registry metadata into `InstanceEntry`.
- [ ] **Step 8: Run focused tests and `make generate`; verify GREEN and inspect generated diffs.**
- [ ] **Step 9: Measure production Go diff and commit the backend slice.** Include only named files and generated artifacts.

### Task 2: Add draft-owned session availability

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/spawnDrafts.ts`, `cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx`
- Create: a small spawn availability helper and its unit test if extraction keeps `Spawn.tsx` simpler
- Test: existing Spawn unit tests plus focused availability cases

**Interfaces:**
- Consume `InstanceEntry.disabled` and complete `ModelListResponse` catalogs from Task 1.
- Produce a draft-only, host-scoped enabled-instance selection initialized from hub defaults.
- Produce one filtered catalog loader used by model controls, adoption, effort metadata, validation, and submission.

- [ ] **Step 1: Write failing draft/catalog tests.** Cover hub-off opt-in, hub-on opt-out, host switching, cache reuse, global refresh preservation, per-model disabled rows, and compact model inventory inputs.
- [ ] **Step 2: Run the focused frontend tests and verify RED.** Use the repository Make/npm wrapper after `web-preflight`; do not run `npm ci` through a symlink.
- [ ] **Step 3: Implement draft state and complete-catalog filtering.** Both scoped and global requests send `includeDisabled: true`; filter after the existing cache promises resolve and reinitialize selections on host changes.
- [ ] **Step 4: Run focused tests and verify GREEN.**
- [ ] **Step 5: Commit the draft-state slice.**

### Task 3: Enforce availability across every launch path

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx` and its existing launch helper/test files

**Interfaces:**
- Consume Task 2's filtered catalog and selected-instance predicate.
- Preserve existing precedence: `/model`, Advanced model fields, top-level model, then resolved default; reject any selected value from an unselected instance.

- [ ] **Step 1: Write failing submission tests** for excluded resolved defaults, zero remaining models, remote launches, Advanced model/fallback fields, automatic fallback, `/model`, button and keyboard entry, and late state changes before `thread/start`.
- [ ] **Step 2: Run focused tests and verify RED by an excluded model reaching or satisfying Start.**
- [ ] **Step 3: Implement one central availability reconciliation at submission plus derived Start gating.** Automatic fallback reads only filtered models; an excluded resolved default does not satisfy the model requirement.
- [ ] **Step 4: Run focused tests and verify GREEN.**
- [ ] **Step 5: Commit the launch-guard slice.**

### Task 4: Build both switch surfaces and update owning docs

**Files:**
- Modify: `cmd/evener-hub/frontend/src/stores/credentials.ts` and its tests
- Modify: credentials `ProviderInstanceGroups.tsx`, `InstanceRow.tsx`, their scoped CSS and tests
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/AdvancedOptions.tsx`, `Spawn.tsx`, scoped CSS and tests
- Modify: `docs/llm-provider-config-and-launch.md` and the owning rows/guides in `docs/product/`

**Interfaces:**
- Add a credentials-store `setDisabled` action using `evener/instance/setDisabled` and existing mutation/reload protections.
- Local settings rows compose a left `Switch` with a separate edit affordance; remote settings rows stay passive.
- Advanced rows use draft-only switches; unusable rows have a disabled switch and settings link; enabled rows list compact inline model ids.

- [ ] **Step 1: Write failing store and settings-row tests** for targeted mutations, pending/write refusal, sibling independence, separate editing, default URL omission, non-default URL display, metadata wrapping, and remote read-only rows.
- [ ] **Step 2: Run focused tests and verify RED.**
- [ ] **Step 3: Implement the store action and settings rows using existing widgets and tokens.**
- [ ] **Step 4: Write failing Advanced-row tests** for initial hub state, draft-only toggles, unusable settings links, and model lists only while enabled.
- [ ] **Step 5: Run those tests and verify RED, then implement the rows and verify GREEN.**
- [ ] **Step 6: Update evergreen product/config docs with present-tense behavior.**
- [ ] **Step 7: Measure production TypeScript/CSS diff and commit the UI/docs slice.**

### Task 5: Verify full journeys, review, simplify, and shepherd

**Files:**
- Modify only defects reproduced by verification or review; each fix follows RED-GREEN.

- [ ] **Step 1: Run targeted Go and frontend suites, `make test-web`, typecheck, Biome, generated checks, and one `make lint` run.** Read every failure and fix root causes.
- [ ] **Step 2: Exercise the whole journey with the real hub:** disable one of two instances, opt in for one launch, start its model, confirm hub state and cold explicit resume; exclude a hub-on default and confirm no ambient launch.
- [ ] **Step 3: Run the warranted browser E2E and inspect both surfaces in light/dark at desktop and 390px with no horizontal overflow.**
- [ ] **Step 4: Run PAR once on the immutable base/head diff with the spec, plan, and behavior evidence; adjudicate every finding and verify accepted fixes test-first.**
- [ ] **Step 5: Run `/simplify-code`, rerun affected checks, then use `/shepherd-pr` and the repository merge-queue process.**
