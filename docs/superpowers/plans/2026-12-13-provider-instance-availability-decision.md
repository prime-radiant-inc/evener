# Provider Availability Launch Decision Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace availability-driven model mutation with one canonical decision shared by New Session display, effort, Start, and final submission.

**Architecture:** Retain a complete scope-stamped model catalog in the pane and filter it purely for each consumer. Extend the existing availability helper into one launch-model resolver, and publish current non-draft inputs through a render-assigned ref for post-preflight reconciliation. Explicit picker/provider-connection/stale-model behavior remains unchanged; only availability fallback writes and their provenance are removed.

**Tech Stack:** React 19, TypeScript, Zustand draft stores, Vitest, existing AppWire types and model widgets.

**Spec:** `docs/superpowers/specs/2026-12-13-provider-instance-availability-design.md`

## Global Constraints

- AppWire stays at v7; no protocol or widget API changes.
- Explicit model and effort choices retain their existing persistence and known-ladder behavior.
- Automatic defaults/fallbacks never write `draft.model` or sticky model defaults.
- An opted-in hub-off default waits for a confirmed available catalog row or an explicit pick.
- Direct catalog provider matching is case-insensitive and model-ID matching exact; launch uses the catalog's canonical `provider/model`. Existing slash ID/display-label matching remains unchanged and returns the canonical matched row.
- Remote launches never inherit a controller-side automatic fallback.
- Jesse approved a 1,050-line frontend production target and set a hard check-in at 1,500 lines. Report the measured final diff; the completed review-fix pass measures 1,140 lines.

## Review Focus

- Debounced or unknown catalogs must not submit an ambient hub-off default (Task 1 integration tests).
- Late preflight availability changes must use the same complete snapshot without another model-list request; credential/loader changes retain stale-catalog fail-closed behavior (Task 1 integration tests).
- Default resolution pending/error states never derive a fallback; errors retain the existing fail-open launch path (Task 1 integration tests).
- Unsupported Advanced and slash effort are suppressed after effort precedence, including removal from submission-only launch overrides (Task 1 integration tests).
- Explicit excluded models never fall through to an automatic choice (Task 1 pure tests).
- Restoring a default immediately restores its model and chosen effort without draft mutation (Task 1 integration tests).
- Slash display names and remote raw forwarding retain their existing validation contracts (Task 1 existing suites).

---

### Task 1: Canonical Session Model Decision

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/instanceAvailability.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/spawnDrafts.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/spawn/SessionInstanceList.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/spawn/instanceAvailability.test.ts`
- Test: `cmd/evener-hub/frontend/src/panes/spawn/Spawn.instanceAvailability.test.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/spawn/SessionInstanceList.test.tsx`

**Interfaces:**
- Consumes: existing `filterSessionModels`, `sessionProviderEnabled`, `sessionDefaultOptedIn`, `secondaryModelRefs`, complete `model/list` responses, and `ModelSwitchTrigger`'s unchanged props.
- Produces:

```ts
function resolveSessionLaunchModel(input: {
  slashModel: string | null;
  overrides: LaunchConfigLayer;
  model: string;
  defaultModel: string;
  defaultStatus: "pending" | "ready" | "error";
  catalog: ModelCatalog | null;
  instances: InstanceEntry[];
  selection: SessionInstanceSelection | null;
  source: string;
  settled: boolean;
  allowAutomaticFallback: boolean;
}): {
  primary: string;
  entry: ModelCatalogEntry | undefined;
  automatic: boolean;
  fallback: boolean;
  submit: boolean;
  excluded: boolean;
  secondaryExcluded: boolean;
  pending: boolean;
  availableModels: ModelCatalogEntry[] | null;
};
```

`automatic` means default/fallback rather than explicit intent, while `fallback` identifies only the latter for display. `submit` distinguishes ordinary ambient defaults from explicit, opted-in, and fallback per-launch scalars. `excluded` covers the primary and `secondaryExcluded` covers Advanced secondary fields independently. `pending` covers an opted-in default without a confirmed snapshot and a local excluded default awaiting its fallback catalog. `availableModels` is null only when the scoped snapshot is unknown.

- [ ] **Step 1: Add pure failing decision tests**

Cover precedence slash > Advanced > picker > default; canonical `OpenAI/gpt-5` to `openai/gpt-5`; exact direct-reference model-ID casing; explicit exclusion without fallback; first eligible fallback only after successful nonempty default resolution; immediate default restoration; pending opted-in defaults; missing confirmed defaults; pending/error resolution without fallback; remote/no-fallback policy; and two latest-availability decisions from one complete snapshot.

- [ ] **Step 2: Add failing Spawn integration reproductions**

Add a deferred catalog Start attempt proving an opted-in default neither submits early nor falls through ambient configuration, and a mixed-case resolved default that launches as the canonical catalog ref. Convert existing fallback/effort tests to assert `draft.model` stays empty while display, submission, sticky defaults, manual restoration, and post-Start restoration behave correctly. Add Advanced and slash `high` effort cases proving suppression from both the top-level scalar and launch overrides without mutating either choice. Add deferred/rejected `launch/resolve` cases with a nonempty catalog. Add deferred-preflight enablement with no second model-list response and a credential-generation change proving stale slash catalogs fail closed. Add mixed-case instance model inventory coverage. Keep existing slash ID casing behavior unchanged.

- [ ] **Step 3: Run the new tests and verify the failures**

Run:

```bash
npm test -- src/panes/spawn/instanceAvailability.test.ts src/panes/spawn/Spawn.instanceAvailability.test.tsx src/panes/spawn/SessionInstanceList.test.tsx
```

Expected: the new pure tests fail on missing canonical/pending behavior; the integration tests fail on early omitted model submission, exact-case membership, or draft fallback writes. Do not accept fixture errors as reproductions.

- [ ] **Step 4: Retain a complete scoped catalog**

Keep `loadCatalog` as the picker-facing filtered adapter. Add a pane loader that converts the same raw `model/list` response without draft filtering, and use its identity for the pane's scope stamp. Availability changes then recompute locally without refetching. `mergeCatalogSnapshot` may enrich only entries in the incoming response; its incoming-membership contract already prevents old-scope rows from surviving. Pass a filtered catalog to slash validation and the existing picker; pass the complete snapshot's models to `SessionInstanceList` and compare provider names case-insensitively there.

- [ ] **Step 5: Implement and use the single decision**

Implement `resolveSessionLaunchModel` in `instanceAvailability.ts`. Replace `sessionModelDecision`, `defaultOptedIn`, `resolvedDefaultExcluded`, `defaultModelUnavailable`, the fallback-writing effect, and separate opted-in submission logic with the decision. Use its primary/entry/automatic/availableModels for the model label/state, Start and keyboard guards, effort ladder, temporary effort, and thread/start scalars. Preserve explicit Advanced/slash precedence and secondary-ref checks. An Advanced model override deliberately leaves the top-level chip unchanged; validated slash choices do update it.

Publish `{scope, source, catalog, defaultModel, defaultStatus, scopeMismatch, instances, settled, allowAutomaticFallback}` through a render-assigned ref. After preflight, reject a changed host/scope or proven stale catalog, read latest draft fields, resolve slash arguments against the latest available catalog, and recompute the same decision before dispatch. Resolve slash > Advanced > picker effort first, then apply the final decision's entry; when suppression changes that effective value, delete `reasoningEffort` from a submission-only overrides clone without mutating draft or Advanced state. Save only the latest explicit draft model.

- [ ] **Step 6: Delete fallback provenance and verify deletion**

Remove `defaultModelFallback` from draft state, its reads/writes, the sticky-default special case, and test references. Do not remove provider-connection completion adoption, explicit picker writes, model-choice revision fencing, or stale-model cleanup.

Run `git grep defaultModelFallback -- cmd/evener-hub/frontend/src appwire-client` and expect no hits. Run `git diff --check` and report the cumulative frontend production diff; check in with Jesse if it reaches 1,500 lines.

- [ ] **Step 7: Run affected verification and commit**

Run the Step 3 suites plus `spawnLaunch.test.ts` and model-default/host-switch Spawn suites. Run Biome on touched frontend files and `npm run typecheck`. Confirm all new tests pass and output has no unexpected console errors.

Commit only the implementation and tests with the required Evener co-author trailer.

### Task 2: Whole-Branch Qualification and Shepherd

**Files:**
- No new product surface; update the spec only if verification exposes a mismatch requiring Jesse's approval.

- [ ] **Step 1: Run final gates**

Run `make test-web`, affected `go test` packages, `make test-web-browser` with the session Playwright browser path, and `uv run --no-project --with pytest==9.1.1 make lint`, one heavy gate at a time. Reproduce any failure on the current tree before changing code.

- [ ] **Step 2: Push once and post evidence**

Review the staged/committed diff, push `provider-enable-toggle`, post one PR comment mapping the debounce/provider-case/root-architecture findings to red-green evidence, run the CI watchdog, and start the exact-head settle wait.

- [ ] **Step 3: Merge only on repository approval**

Inspect the combined RoboRev body and per-commit review surface if the CLI is available. Merge through `scripts/ops/merge-enqueue.sh` only when required checks are green, the exact head is approved, and merge state is unblocked. Verify GitHub's merged SHA before cleanup.
