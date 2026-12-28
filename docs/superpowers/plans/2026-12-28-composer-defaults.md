# Composer Defaults Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show the model and effort a session will use without pinning either choice.

**Architecture:** Carry the running session’s resolved effort in the existing model list. New session combines that fact with the current launch preview for display only.

**Tech Stack:** Go, AppWire, generated TypeScript, React, Vitest.

**Spec:** [Model and effort in the web composer](../specs/2026-12-28-composer-defaults-design.md)

## Global Constraints

- Confirm the proposed `model/list` field with Jesse before implementation. No new request, preference, or change to model selection, external harnesses, or provider requests.
- Keep `high (default)` distinct from `high` in the menu. Closed controls show only the value. Never infer a default from the order of supported levels.
- Test data, selection state and outgoing requests. Check human-readable copy in the browser.

## Review Focus

- A provider drops an unsupported effort name: the catalog must omit it.
- A refresh withdraws the current model’s default: discard the old tier.
- A host or directory changes: ignore the previous preview, including late responses.
- A user pins the same tier as the default: preserve that explicit choice on a compatible model switch.
- Reasoning is unsupported, a lookup fails, or no model exists: preserve the respective control and submit states.

---

### Task 1: Report the runtime default in the model catalog

**Files:** `appwire/types_models_nav.go`, `cmdutil/cmdutil.go`, `cmdutil/model_descriptor_warnings_test.go`, `cmd/evener/internal/launchcheck/launchcheck_test.go`, generated AppWire types.

**Interfaces:** Consume `agent.DefaultReasoningEffort(res registry.Resolved) string` in `cmdutil.ModelDescriptorFromResolved`. Produce `ModelDescriptor.DefaultReasoningEffort string` with JSON tag `defaultReasoningEffort,omitempty`.

- [ ] Add `TestModelDescriptorFromResolvedDefaultEffort`: read the serialized descriptor and assert `row["defaultReasoningEffort"] == "high"` for a stated `high` on a `low, high, max` ladder. Assert key absence for an unvouched name the adapter drops and for disabled reasoning. Extend `TestLaunchCheckEffortLevelsSurviveAppWireDecode` to check the tier survives the hub’s actual decode.
- [ ] Run `go test ./cmdutil ./cmd/evener/internal/launchcheck ./agent -run 'TestModelDescriptorFromResolved|TestLaunchCheckEffortLevelsSurviveAppWireDecode|TestDefaultReasoningEffort_NamesTheTierTheWireCarries' -count=1`. Confirm the known tier is missing before changing the producer.
- [ ] Add the field and populate it from the existing resolver. Run `make generate`, rerun the focused tests and run `make lint-generated`. Expect all to pass. Review generated changes and commit the catalog contract with its tests.

### Task 2: Display inherited values without selecting them

**Files** under `cmd/evener-hub/frontend/src/`: `widgets/modelCatalog/scopedCatalog.ts` and its test, `panes/spawn/{Spawn.tsx,Spawn.modelDefaults.test.tsx,Spawn.hostSwitch.test.tsx,spawnTestUtils.tsx}`, `panes/session/chrome/{ReasoningEffortControl.tsx,StatusRow.tsx,StatusRow.test.tsx}`.

**Interfaces:** Read `modelDecision.entry?.defaultReasoningEffort` from Task 1. Keep the shared control’s `current` separate from `defaultLevel`.

- [ ] Test inherited model and effort in New session: `expect(modelValue().textContent).toBe(model)` and `expectEffortDefaultNames("high")`. Inspect `thread/start` for absent overrides. Switch to a model with a different default, repeat with a pinned `high`, and verify configured effort wins over the model’s tier.
- [ ] Test withdrawal on refresh with `expect(merged.models[0].defaultReasoningEffort).toBeUndefined()`. Switch hosts and directories with a delayed preview. Check that stale values disappear. Exercise pending, failed, required and unsupported states. In the status row check that an undisclosed default leaves `select.value` empty and the readout distinct from every explicit tier.
- [ ] Run `make web-preflight` at the root. In `cmd/evener-hub/frontend` run `npm run test:unit -- Spawn.modelDefaults.test.tsx scopedCatalog.test.ts StatusRow.test.tsx Spawn.hostSwitch.test.tsx Spawn.test.tsx`. Confirm failures for the suffix and missing or stale tier.
- [ ] Replace the catalog default on every snapshot. Render `modelTriggerLabel` without a suffix. Keep existing selection precedence and use the active row’s tier only after applicable configuration. Show `Provider decides` only for confirmed provider choice. Preserve draft, request and unsupported-control behavior.
- [ ] Rerun the focused suite and `npm run typecheck`. Inspect closed and open controls in the browser, including provider choice and a model switch. Verify the request omits untouched values and sends a pinned tier.
- [ ] Update `docs/llm-providers.md`, `docs/product/browser-data-flows.md` and `docs/product/subsystems.md`. Retire these working records once the guides cover the decisions. Run `make docs-check`, `make lint-changed` and `git diff --check`, then review and commit the web change and guides.
