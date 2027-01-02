import type {
  AppwireClientLike,
  ComposerMention,
  InputAttachment,
  InstanceEntry,
  LaunchConfigLayer,
  PluginSelectionState,
  Source,
} from "@evener/appwire-client";
import {
  attachmentMarkerKey,
  harnessDiagnosticOf,
  isLocalHost,
  matchBuiltinInvocation,
  resolveScalars,
  withPluginSelection,
} from "@evener/appwire-client";
import { HydrationError } from "@evener/appwire-client/state/mutation";
import { type MutableRefObject, useCallback, useEffect, useLayoutEffect, useRef } from "react";
import { tellIPhoneHost } from "../../shell/iPhoneHost";
import { navigate, paneToURL } from "../../shell/routing";
import { withLaunchConfig } from "../../stores/launchConfig";
import { createSecureUUID } from "../../stores/secureUUID";
import type { ModelCatalog, useToasts } from "../../widgets";
import { carriesBytes, stagedIdsOf, type useAttachments } from "../session/composer/attachments/useAttachments";
import { mergeAccessModeSandbox } from "./accessMode";
import {
  resolveSessionLaunchModel,
  type SessionInstanceSelection,
  sessionDefaultOptedIn,
  sessionHasDraftExclusions,
  sessionPrimaryInstance,
  sessionProviderEnabled,
  sessionQualifyFastCheapModel,
} from "./instanceAvailability";
import { preflightDir } from "./preflight";
import { saveDefaults } from "./spawnDefaults";
import { completeLaunch } from "./spawnDraftStorage";
import {
  markModelChoice,
  type PendingStart,
  type SpawnDraft,
  settleStartedForm,
  shareIsPlaced,
  spawnDraftsStore,
  spawnMessageKey,
  startFormKey,
  useDraftField,
  withoutPlacedShares,
} from "./spawnDrafts";
import type { LaunchResolution } from "./spawnFormModel";
import {
  catalogEffortLevels,
  resolveSpawnBuiltinLaunch,
  type SpawnLaunchScalars,
  slashEffortValidationModel,
  spawnBuiltinBlockMessage,
} from "./spawnLaunch";
import { runSpawnBuiltinAfterStart, spawnBuiltinCommands } from "./spawnSlashMenu";
import {
  classifyStartFailure,
  formatStartFailureToast,
  type SpawnRequest,
  type StartFailureContext,
  spawnRequestFingerprint,
  splitSpawnRequest,
  startThread,
} from "./startThread";

export interface LaunchDecisionSnapshot {
  scope: string;
  scopeMismatch: boolean;
  fastCheapModel: string | undefined;
  modelFallbacks: string[] | undefined;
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
}

export interface SpawnSubmissionTarget {
  sources: Source[];
  chosenSource: Source | undefined;
  submittedSource: string;
  startHostAway: boolean;
  remoteLaunch: boolean;
  activeHarnessId: string;
  nativeSettings: boolean;
  usesEvenerModels: boolean;
  pluginSelectionSupported: boolean;
  harnessConfigChoices: { configId: string; value: string }[];
}

export interface SpawnSubmissionGates {
  /** Gates `handleSpawn` (mirrors the disabled Start button and submit chord). */
  spawnBlocked: boolean;
  /** Gates `handleCreateConfirm` while host catalogs or attachments are unsettled. */
  createConfirmBlocked: boolean;
  /** Checked in both `handleSpawn` and `doSpawn`. */
  pluginSelectionBlocked: boolean;
  /** Remembered confinement cannot ride an installed-harness launch; toasts inside `doSpawn`. */
  acpConfinement: boolean;
}

export interface SpawnSubmissionComposer {
  attachments: ReturnType<typeof useAttachments>;
  positionedStagedMarkers: MutableRefObject<Set<string>>;
  updatePrompt: (next: string) => void;
}

export interface SpawnSubmissionLaunch {
  launchDecisionRef: MutableRefObject<LaunchDecisionSnapshot>;
  resolveConfig: (overrides: LaunchConfigLayer) => Promise<{ effective: LaunchConfigLayer }>;
  setDefaultPreview: (next: { draft: SpawnDraft; host: string; effective: LaunchConfigLayer } | null) => void;
  setResolveStatus: (next: "pending" | "ready" | "error") => void;
  handlePluginSelectionChange: (next: PluginSelectionState) => void;
}

export interface UseSpawnSubmissionArgs {
  client: AppwireClientLike;
  draft: SpawnDraft;
  focused: boolean;
  toasts: ReturnType<typeof useToasts>;
  target: SpawnSubmissionTarget;
  gates: SpawnSubmissionGates;
  composer: SpawnSubmissionComposer;
  launch: SpawnSubmissionLaunch;
}

interface LaunchPromptSnapshot {
  revision: number;
  message: string;
  shareIds: string[];
  attachments: InputAttachment[];
  attachmentStagedIds: Set<string>;
  prompt: string;
  skillNames: string[];
  commandNames: string[];
  mentions: ComposerMention[] | undefined;
  harness: string;
  accessMode: string;
  reasoningEffort: string;
  manager: boolean;
  projectManager: boolean;
  pluginSelection: PluginSelectionState;
}

type DraftFields = ReturnType<SpawnDraft["fields"]["getState"]>;

type BuiltinMatch = ReturnType<typeof matchBuiltinInvocation>;

type PrepareSpawnResult =
  | { kind: "block"; markModelChoice: boolean; errorMessage?: string }
  | {
      kind: "ready";
      markModelChoice: boolean;
      builtinMatch: BuiltinMatch;
      latestSessionInstances: SessionInstanceSelection | null;
      latestModel: string;
      resolvedReq: SpawnRequest;
    };

interface StartIdempotencyResult {
  spawnReq: SpawnRequest;
  clientMutationId: string | undefined;
  retriesUncertainStart: boolean;
  nextPendingStart: PendingStart | null | undefined;
}

const ACP_CONFINEMENT_ERROR =
  "The remembered access restriction cannot be applied to an installed harness. Clear the Access choice to start.";

function computeEffectiveLaunchDefaults(latestLaunch: LaunchDecisionSnapshot, resolvedOverride?: LaunchResolution) {
  return {
    defaultStatus: resolvedOverride ? resolvedOverride.status : latestLaunch.defaultStatus,
    defaultModel: resolvedOverride ? (resolvedOverride.effective?.model ?? "").trim() : latestLaunch.defaultModel,
    fastCheapModel: resolvedOverride ? resolvedOverride.effective?.fastCheapModel : latestLaunch.fastCheapModel,
    modelFallbacks: resolvedOverride ? resolvedOverride.effective?.modelFallbacks : latestLaunch.modelFallbacks,
    catalog: latestLaunch.scopeMismatch ? null : latestLaunch.catalog,
  };
}

function isInheritedProviderConfigured(
  ref: string,
  latestLaunch: LaunchDecisionSnapshot,
  latestSessionInstances: SessionInstanceSelection | null,
  submittedSource: string,
): boolean {
  const slash = ref.indexOf("/");
  if (slash <= 0 || !latestLaunch.settled) return true;
  const provider = ref.slice(0, slash).trim().toLowerCase();
  const instance = latestLaunch.instances.find((candidate) => candidate.name.trim().toLowerCase() === provider);
  if (!instance) return true;
  const override =
    latestSessionInstances?.source === submittedSource ? latestSessionInstances.enabled[instance.name] : undefined;
  return !instance.hidden && !instance.loadError && (override ?? !instance.disabled);
}

// A prompt carrying attachments or tokens is never intercepted as a frontend
// builtin, and non-Evener harnesses always spawn verbatim.
function matchSubmissionBuiltin(submission: LaunchPromptSnapshot, pluginSelectionSupported: boolean): BuiltinMatch {
  if (
    !pluginSelectionSupported ||
    submission.attachments.length > 0 ||
    submission.skillNames.length > 0 ||
    submission.commandNames.length > 0
  ) {
    return null;
  }
  return matchBuiltinInvocation(submission.prompt, spawnBuiltinCommands());
}

function resolveSlashLaunch(
  builtinMatch: BuiltinMatch,
  target: SpawnSubmissionTarget,
  latestLaunch: LaunchDecisionSnapshot,
  latestFields: DraftFields,
  defaults: ReturnType<typeof computeEffectiveLaunchDefaults>,
  beforeSlash: ReturnType<typeof resolveSessionLaunchModel>,
): { kind: "block"; errorMessage: string } | { kind: "ok"; scalars: SpawnLaunchScalars | null } {
  if (!builtinMatch) return { kind: "ok", scalars: null };
  const availableCatalog =
    defaults.catalog === null ? null : { ...defaults.catalog, models: beforeSlash.availableModels ?? [] };
  const launch = resolveSpawnBuiltinLaunch({
    match: builtinMatch,
    remoteLaunch: target.remoteLaunch,
    scopedModelCatalog: availableCatalog,
    effortCatalog: defaults.catalog,
    modelCatalogScopeMismatch: latestLaunch.scopeMismatch,
    effortModel: slashEffortValidationModel({
      requested: builtinMatch.command.id === "reasoning-effort" ? builtinMatch.argsText.trim() : "",
      originalModel: latestFields.model || defaults.defaultModel,
      selectedModel: beforeSlash.primary,
      catalog: defaults.catalog,
    }),
    reasoningEffort: latestFields.reasoningEffort,
  });
  if (launch.kind === "block") return { kind: "block", errorMessage: spawnBuiltinBlockMessage(launch) };
  return { kind: "ok", scalars: launch.kind === "scalars" ? launch.scalars : null };
}

function applyInheritedFastCheapModel(
  overrides: LaunchConfigLayer,
  effectiveFastCheapModel: string,
  submittedDecisionPrimary: string,
  latestLaunch: LaunchDecisionSnapshot,
  latestSessionInstances: SessionInstanceSelection | null,
  submittedSource: string,
  primaryInstance: ReturnType<typeof sessionPrimaryInstance>,
  latestCatalog: ModelCatalog | null,
): LaunchConfigLayer {
  const qualified = sessionQualifyFastCheapModel(
    effectiveFastCheapModel,
    latestLaunch.instances,
    latestSessionInstances,
    submittedSource,
    latestLaunch.settled,
    primaryInstance,
    latestCatalog,
  );
  if (qualified !== effectiveFastCheapModel) return { ...overrides, fastCheapModel: qualified };
  const configured = isInheritedProviderConfigured(
    effectiveFastCheapModel,
    latestLaunch,
    latestSessionInstances,
    submittedSource,
  );
  if (
    configured &&
    sessionDefaultOptedIn(effectiveFastCheapModel, latestLaunch.instances, latestSessionInstances, submittedSource)
  ) {
    return { ...overrides, fastCheapModel: effectiveFastCheapModel };
  }
  if (!configured && submittedDecisionPrimary) return { ...overrides, fastCheapModel: submittedDecisionPrimary };
  return overrides;
}

function resolveOverridesAndScalars(input: {
  latestFields: DraftFields;
  latestLaunch: LaunchDecisionSnapshot;
  defaults: ReturnType<typeof computeEffectiveLaunchDefaults>;
  submittedDecision: ReturnType<typeof resolveSessionLaunchModel>;
  slashScalars: SpawnLaunchScalars | null;
  slashLaunchModel: string | null;
  target: SpawnSubmissionTarget;
}) {
  const { latestFields, latestLaunch, defaults, submittedDecision, slashScalars, slashLaunchModel, target } = input;
  const latestSessionInstances = latestFields.sessionInstances;
  const latestAdvancedOverrides = latestFields.advancedOverrides;
  const primaryInstance = sessionPrimaryInstance(submittedDecision.primary);
  let overrides = target.pluginSelectionSupported
    ? withPluginSelection(latestAdvancedOverrides, latestFields.pluginSelection)
    : withPluginSelection(latestAdvancedOverrides, { mode: "default" });
  // The decision already carries Advanced model precedence and canonical identity.
  overrides = { ...overrides };
  delete overrides.model;
  if (typeof overrides.fastCheapModel === "string" && overrides.fastCheapModel.trim() !== "") {
    overrides = {
      ...overrides,
      fastCheapModel: sessionQualifyFastCheapModel(
        overrides.fastCheapModel,
        latestLaunch.instances,
        latestSessionInstances,
        target.submittedSource,
        latestLaunch.settled,
        primaryInstance,
        defaults.catalog,
      ),
    };
  }
  if (latestAdvancedOverrides.modelFallbacks === undefined && defaults.modelFallbacks !== undefined) {
    overrides = {
      ...overrides,
      modelFallbacks: defaults.modelFallbacks.filter((ref) =>
        sessionProviderEnabled(
          ref,
          latestLaunch.instances,
          latestSessionInstances,
          target.submittedSource,
          latestLaunch.settled,
          primaryInstance,
          defaults.catalog,
        ),
      ),
    };
  }
  const resolved = resolveScalars(
    {
      model: submittedDecision.submit ? submittedDecision.primary : "",
      reasoningEffort: latestFields.reasoningEffort,
    },
    overrides,
  );
  const effectiveEffort = slashScalars?.reasoningEffort ?? resolved.reasoningEffort;
  const finalEffortLevels = catalogEffortLevels(submittedDecision.entry);
  const dropEffort =
    (submittedDecision.automatic || slashLaunchModel !== null) &&
    effectiveEffort !== undefined &&
    effectiveEffort !== "" &&
    effectiveEffort !== "none" &&
    finalEffortLevels !== null &&
    !finalEffortLevels.includes(effectiveEffort);
  const launchEffort = dropEffort ? "" : effectiveEffort;
  if (dropEffort && overrides.reasoningEffort !== undefined) {
    overrides = { ...overrides };
    delete overrides.reasoningEffort;
  }
  const scalars = {
    modelProvider: slashScalars?.modelProvider ?? resolved.modelProvider,
    model: slashScalars?.model ?? resolved.model,
    reasoningEffort: launchEffort,
  };
  if (!latestAdvancedOverrides.fastCheapModel && defaults.fastCheapModel) {
    overrides = applyInheritedFastCheapModel(
      overrides,
      defaults.fastCheapModel,
      submittedDecision.primary,
      latestLaunch,
      latestSessionInstances,
      target.submittedSource,
      primaryInstance,
      defaults.catalog,
    );
  }
  return { overrides, scalars };
}

function buildSpawnRequest(
  submission: LaunchPromptSnapshot,
  cwd: string,
  target: SpawnSubmissionTarget,
  builtinMatch: BuiltinMatch,
  scalars: { modelProvider?: string; model?: string; reasoningEffort?: string },
  overrides: LaunchConfigLayer,
): SpawnRequest {
  return {
    cwd,
    harness: submission.harness || undefined,
    source: target.submittedSource,
    ...(target.harnessConfigChoices.length > 0 && { harnessConfigOptions: target.harnessConfigChoices }),
    // A matched builtin is consumed: its invocation text is stripped so the
    // session starts dormant/configured rather than with a literal slash line
    // as its first turn. Anything else spawns verbatim.
    prompt: builtinMatch ? "" : submission.prompt,
    ...(target.nativeSettings && {
      attachments: submission.attachments,
      skillNames: submission.skillNames,
      commandNames: submission.commandNames,
      mentions: submission.mentions,
      modelProvider: scalars.modelProvider,
      model: scalars.model,
      reasoningEffort: scalars.reasoningEffort,
      accessMode: submission.accessMode,
      launchOverrides: Object.keys(overrides).length > 0 ? overrides : undefined,
      // Start-time role: an ordinary launch omits it entirely.
      manager: submission.manager,
      projectManager: submission.manager && submission.projectManager,
    }),
  };
}

function prepareSpawnRequest(input: {
  submission: LaunchPromptSnapshot;
  cwd: string;
  latestFields: DraftFields;
  latestLaunch: LaunchDecisionSnapshot;
  resolvedOverride?: LaunchResolution;
  target: SpawnSubmissionTarget;
}): PrepareSpawnResult {
  const { submission, cwd, latestFields, latestLaunch, resolvedOverride, target } = input;
  // Preflight may have yielded to model, availability, credential, or scope
  // changes. Recompute from the latest draft and the same complete snapshot.
  if (latestLaunch.scope !== `${submission.harness}\0${cwd}` || latestLaunch.source !== target.submittedSource) {
    return { kind: "block", markModelChoice: false };
  }
  const defaults = computeEffectiveLaunchDefaults(latestLaunch, resolvedOverride);
  const latestDecisionInput = {
    slashModel: null,
    overrides: latestFields.advancedOverrides,
    model: latestFields.model,
    defaultModel: defaults.defaultModel,
    defaultStatus: defaults.defaultStatus,
    catalog: defaults.catalog,
    instances: latestLaunch.instances,
    selection: latestFields.sessionInstances,
    source: target.submittedSource,
    settled: latestLaunch.settled,
    allowAutomaticFallback: latestLaunch.allowAutomaticFallback,
  };
  const beforeSlash = resolveSessionLaunchModel(latestDecisionInput);
  const builtinMatch = matchSubmissionBuiltin(submission, target.pluginSelectionSupported);
  const slashResult = resolveSlashLaunch(builtinMatch, target, latestLaunch, latestFields, defaults, beforeSlash);
  if (slashResult.kind === "block") {
    return { kind: "block", markModelChoice: false, errorMessage: slashResult.errorMessage };
  }
  const slashScalars = slashResult.scalars;
  const shouldMarkModelChoice = builtinMatch?.command.id === "model";
  const slashLaunchModel =
    shouldMarkModelChoice && slashScalars?.modelProvider && slashScalars.model
      ? `${slashScalars.modelProvider}/${slashScalars.model}`
      : null;
  const submittedDecision = resolveSessionLaunchModel({ ...latestDecisionInput, slashModel: slashLaunchModel });
  const { overrides, scalars } = resolveOverridesAndScalars({
    latestFields,
    latestLaunch,
    defaults,
    submittedDecision,
    slashScalars,
    slashLaunchModel,
    target,
  });
  const draftExclusions = sessionHasDraftExclusions(
    latestLaunch.instances,
    latestFields.sessionInstances,
    target.submittedSource,
  );
  const unresolvedExclusions = defaults.defaultStatus !== "ready" && draftExclusions;
  const defaultSubmit = !scalars.modelProvider && !scalars.model && defaults.defaultModel === "" && draftExclusions;
  if (
    target.usesEvenerModels &&
    (submittedDecision.pending ||
      submittedDecision.excluded ||
      submittedDecision.secondaryExcluded ||
      unresolvedExclusions ||
      defaultSubmit)
  ) {
    return { kind: "block", markModelChoice: shouldMarkModelChoice };
  }
  return {
    kind: "ready",
    markModelChoice: shouldMarkModelChoice,
    builtinMatch,
    latestSessionInstances: latestFields.sessionInstances,
    latestModel: latestFields.model,
    resolvedReq: buildSpawnRequest(submission, cwd, target, builtinMatch, scalars, overrides),
  };
}

function resolveStartIdempotency(input: {
  client: AppwireClientLike;
  target: SpawnSubmissionTarget;
  cwd: string;
  latestFields: DraftFields;
  submission: LaunchPromptSnapshot;
  resolvedReq: SpawnRequest;
}): StartIdempotencyResult {
  const { client, target, cwd, latestFields, submission, resolvedReq } = input;
  const hubFeatures = client.initializeResult?.features;
  const supportsStartIdempotency =
    hubFeatures?.threadStartIdempotency === true &&
    (isLocalHost(target.submittedSource) || target.chosenSource?.threadStartIdempotency === true);
  // Nobody has said yet whether the hub or the host takes a key. That is no
  // reason to let go of one an unanswered start went out under.
  const startIdempotencyUnknown =
    hubFeatures === undefined ||
    (hubFeatures.threadStartIdempotency === true &&
      !isLocalHost(target.submittedSource) &&
      target.sources.length === 0);
  const form = startFormKey(
    cwd,
    {
      ...latestFields,
      source: target.submittedSource,
      prompt: submission.prompt,
      skillNames: submission.skillNames,
      commandNames: submission.commandNames,
      mentions: submission.mentions,
    },
    submission.attachments,
  );
  const existing = latestFields.pendingStart;
  // A key from a saved form or an unanswered start goes back with the request it
  // went out with: what the hub defaults fill in may not have loaded again, or
  // may have changed.
  const { composition, launch } = splitSpawnRequest(resolvedReq);
  const repeatsForm =
    existing !== null && (existing.fingerprint === null || existing.uncertain) && existing.form === form;
  const spawnReq: SpawnRequest = repeatsForm
    ? { ...completeLaunch(existing.launch, latestFields.advancedOverrides), ...composition }
    : resolvedReq;
  const fingerprint = spawnRequestFingerprint(spawnReq);
  const repeatsExisting = existing !== null && (repeatsForm || existing.fingerprint === fingerprint);
  if (repeatsExisting && (supportsStartIdempotency || startIdempotencyUnknown)) {
    return {
      spawnReq,
      clientMutationId: existing.clientMutationId,
      retriesUncertainStart: existing.uncertain,
      nextPendingStart: undefined,
    };
  }
  if (supportsStartIdempotency) {
    const clientMutationId = createSecureUUID();
    // Saved with the form before the request leaves, so a page that ends here
    // still knows the key.
    return {
      spawnReq,
      clientMutationId,
      retriesUncertainStart: false,
      nextPendingStart: { clientMutationId, fingerprint, uncertain: false, form, launch },
    };
  }
  return {
    spawnReq,
    clientMutationId: undefined,
    retriesUncertainStart: false,
    nextPendingStart: existing !== null ? null : undefined,
  };
}

export function useSpawnSubmission({
  client,
  draft,
  focused,
  toasts,
  target,
  gates,
  composer,
  launch,
}: UseSpawnSubmissionArgs) {
  const busyRef = draft.busyRef;
  const { submittedSource, startHostAway, activeHarnessId, nativeSettings } = target;
  const [createDialogPath, setCreateDialogPath] = useDraftField(draft, "createDialogPath");
  // The host that preflighted createDialogPath. The pair is one action: the
  // dialog offers to create a path ON the host that just validated it, and the
  // draft's launch config was reconciled against that host's catalogs.
  const [createDialogHost, setCreateDialogHost] = useDraftField(draft, "createDialogHost");
  // Opened, confirmed, and dismissed as a unit, so neither half can outlive the
  // other.
  const closeCreateDialog = useCallback(() => {
    setCreateDialogPath(null);
    setCreateDialogHost(null);
  }, [setCreateDialogPath, setCreateDialogHost]);
  // The selection can change while the dialog is open: the manifest's `online`
  // flag is live, and an offline source makes hostChoice fall back to "local"
  // (see its derivation). Left open, "Create & start" would then create THIS
  // path and launch THIS draft on whichever host is selected now - a launch the
  // newly selected host never offered, which is the remote-draft-silently-
  // converted-to-a-local-launch class the normal Start path already refuses.
  // A host switch dismisses the pending create rather than re-homing it:
  // the user confirmed a path on one machine, so the same click must not act on
  // another. handleCreateConfirm re-checks the binding as well, because a
  // confirm can race this effect.
  const createDialogHostRef = useRef(submittedSource);
  useEffect(() => {
    if (createDialogHostRef.current === submittedSource && !startHostAway) return;
    createDialogHostRef.current = submittedSource;
    closeCreateDialog();
  }, [submittedSource, startHostAway, closeCreateDialog]);

  // The two edges of a launch attempt. busyRef is the synchronous re-entrancy
  // guard, busy and busyStartedAt are the draft state the Start button renders;
  // every exit from an attempt (success, refusal, thrown error) hands Start
  // back through finishBusy.
  function startBusy(): void {
    busyRef.current = true;
    draft.fields.setState({ startDiagnostic: null, busy: true, busyStartedAt: Date.now() });
  }
  function finishBusy(): void {
    busyRef.current = false;
    draft.fields.setState({ busy: false, busyStartedAt: null });
  }
  function isCurrentDraft(): boolean {
    return spawnDraftsStore.getState().current?.fields === draft.fields;
  }

  // A launch may finish its draft after departure, but it cannot take back the
  // screen. Observe transitions, not just the final URL/current draft: a picker
  // need not change the URL, and A -> B -> A must not revive A's old authority.
  const viewOwnership = useRef({});
  useLayoutEffect(() => {
    const revoke = () => {
      viewOwnership.current = {};
    };
    const unsubscribe = spawnDraftsStore.subscribe((state, previous) => {
      if (state.current?.fields !== previous.current?.fields) revoke();
    });
    // The user's most recent navigation wins: ANY real URL change - even a
    // query-only one that keeps the same /new pathname and draft - retires a
    // pending launch's claim to the screen. A popstate carrying no URL
    // change (a redundant dispatch) does not revoke, and the launch's own
    // programmatic navigate() is safe: ownsLaunchView() runs before it.
    let lastURL = window.location.href;
    const onNavigation = () => {
      if (window.location.href === lastURL) return;
      lastURL = window.location.href;
      revoke();
    };
    window.addEventListener("popstate", onNavigation);
    return () => {
      revoke();
      unsubscribe();
      window.removeEventListener("popstate", onNavigation);
    };
  }, []);
  // Focus can change without routing (for example, a contextual dock pane).
  // Cleanup also permanently retires a launch when this form is unmounted.
  useLayoutEffect(() => {
    if (!focused) viewOwnership.current = {};
    return () => {
      viewOwnership.current = {};
    };
  }, [focused]);

  function captureLaunchView(): () => boolean {
    const owner = viewOwnership.current;
    const active = focused && isCurrentDraft() && window.location.pathname === "/new";
    return () => active && viewOwnership.current === owner && isCurrentDraft() && window.location.pathname === "/new";
  }

  function captureLaunchPrompt(): LaunchPromptSnapshot {
    const fields = draft.fields.getState();
    // Snapshot settled attachments and their tile keys together with the prompt
    // before directory preflight or creation awaits, so anything staged during
    // the wait stays in the draft rather than riding the earlier launch.
    const submittedAttachments = composer.attachments.toInputAttachments();
    // The identities of exactly the tiles `toInputAttachments` carries: a tile
    // still encoding has no bytes on the launch and cannot place its share.
    const carriedTiles = composer.attachments.items.filter(carriesBytes);
    const attachmentStagedIds = new Set(stagedIdsOf(carriedTiles));
    return {
      revision: fields.promptRevision,
      message: spawnMessageKey(
        {
          prompt: fields.prompt,
          skillNames: fields.skillNames,
          commandNames: fields.commandNames,
          mentions: fields.mentions,
        },
        [...attachmentStagedIds],
      ),
      shareIds: fields.pendingShares
        .filter((share) => shareIsPlaced(share, fields.prompt, attachmentStagedIds))
        .map((share) => share.id),
      attachments: submittedAttachments,
      attachmentStagedIds,
      prompt: fields.prompt,
      skillNames: fields.skillNames,
      commandNames: fields.commandNames,
      mentions: fields.mentions,
      harness: fields.harness,
      accessMode: fields.accessMode,
      reasoningEffort: fields.reasoningEffort,
      manager: fields.manager,
      projectManager: fields.projectManager,
      pluginSelection: fields.pluginSelection,
    };
  }

  // The submitted tiles still present under their original staging identity.
  // A late completion must not consume a newer tile that reused a marker number
  // after the shared attachment store restarted at 1.
  function survivingSubmittedAttachmentMarkers(submission: LaunchPromptSnapshot): Set<string> {
    const markers = new Set<string>();
    for (const item of draft.attachments.getState().items) {
      if (item.stagedId === undefined || !submission.attachmentStagedIds.has(item.stagedId)) continue;
      markers.add(attachmentMarkerKey(item.kind, item.marker));
    }
    return markers;
  }

  // Classify pre-dispatch failures separately from post-dispatch thread/start
  // rejections: once thread/start leaves the client, a timeout or socket drop
  // may still have created the session on the hub, so the toast must report
  // that uncertainty instead of claiming "Start failed: Something went wrong."
  // and pre-dispatch errors must never clear an earlier pendingStart key.
  function reportStartFailure(err: unknown, context: StartFailureContext): void {
    const outcome = classifyStartFailure(err, context);
    const { pendingStart } = draft.fields.getState();
    if (outcome.clearPendingStart) {
      draft.fields.setState({ pendingStart: null });
    } else if (outcome.retryable && pendingStart) {
      draft.fields.setState({ pendingStart: { ...pendingStart, uncertain: true } });
    }
    const failure = harnessDiagnosticOf(err);
    draft.fields.setState({
      startDiagnostic: failure ? { source: submittedSource, harness: activeHarnessId, ...failure } : null,
    });
    toasts.push("error", formatStartFailureToast(outcome, err), outcome.kind);
    finishBusy();
  }

  function finalizeStartedLaunch(
    ref: string,
    submission: LaunchPromptSnapshot,
    plan: Extract<PrepareSpawnResult, { kind: "ready" }>,
    clientMutationId: string | undefined,
    ownsLaunchView: () => boolean,
  ): void {
    // Each share the launch placed is acknowledged on its own: each owns a
    // separate App Group copy, so one share's receipt never stands for another's.
    const placedShareIds = plan.builtinMatch ? [] : submission.shareIds;
    for (const id of placedShareIds) tellIPhoneHost({ type: "sharePlaced", path: "/new", id });
    // Reset transient form state on success before navigating away: the spawn
    // pane is a dockview singleton that can stay mounted behind the session
    // pane, so sticky defaults stay while the one-shot prompt and attachments
    // reset.
    settleStartedForm(draft, clientMutationId, submission.message, (preserveSharedComposition) => {
      // Availability is one-shot. A newer change made while start was pending
      // belongs to the next launch and must survive this one's cleanup.
      if (draft.fields.getState().sessionInstances === plan.latestSessionInstances) {
        draft.fields.setState({ sessionInstances: null });
      }
      draft.fields.setState({
        pendingStart: null,
        omittedForm: null,
        pendingShares: withoutPlacedShares(draft.fields.getState().pendingShares, placedShareIds),
      });
      if (preserveSharedComposition) return;
      if (draft.fields.getState().promptRevision === submission.revision) {
        composer.updatePrompt("");
      }
      composer.attachments.clearSubmitted(survivingSubmittedAttachmentMarkers(submission));
      if (draft.fields.getState().prompt === "") composer.positionedStagedMarkers.current.clear();
    });
    if (plan.builtinMatch && plan.builtinMatch.command.id === "goal") {
      // Post-start application runs after navigation so awaiting goal/set
      // never holds the UI in "Starting…" once the session exists.
      void runSpawnBuiltinAfterStart(plan.builtinMatch.command.id, plan.builtinMatch.argsText, ref, toasts);
    }
    saveDefaults({
      cwd: draft.cwd,
      harness: submission.harness,
      model: plan.latestModel,
      accessMode: submission.accessMode,
      reasoningEffort: submission.reasoningEffort,
      harnessUsesEvenerModels: target.usesEvenerModels,
      // A remote launch's cwd/model describe the selected host, not this
      // controller, so they must not overwrite global local defaults.
      remoteLaunch: target.remoteLaunch,
    });
    if (draft.fields.getState().pluginSelection === submission.pluginSelection) {
      launch.handlePluginSelectionChange({ mode: "default" });
    }
    finishBusy();
    const url = paneToURL("session", { ref });
    if (url && ownsLaunchView()) navigate(url);
  }

  async function doSpawn(
    submission: LaunchPromptSnapshot,
    ownsLaunchView: () => boolean,
    resolvedOverride?: LaunchResolution,
  ): Promise<void> {
    if (gates.pluginSelectionBlocked) {
      finishBusy();
      return;
    }
    // A remembered confinement cannot ride an installed-harness launch (it
    // would be dropped), and it must not be silently bypassed either: hold
    // every start until the Access choice is cleared.
    if (gates.acpConfinement) {
      toasts.push("error", ACP_CONFINEMENT_ERROR, "spawn-acp-confinement");
      finishBusy();
      return;
    }
    const latestFields = draft.fields.getState();
    const plan = prepareSpawnRequest({
      submission,
      cwd: draft.cwd,
      latestFields,
      latestLaunch: launch.launchDecisionRef.current,
      resolvedOverride,
      target,
    });
    if (plan.markModelChoice) markModelChoice(draft);
    if (plan.kind === "block") {
      if (plan.errorMessage !== undefined) toasts.push("error", plan.errorMessage);
      finishBusy();
      return;
    }
    const idempotency = resolveStartIdempotency({
      client,
      target,
      cwd: draft.cwd,
      latestFields,
      submission,
      resolvedReq: plan.resolvedReq,
    });
    if (idempotency.nextPendingStart !== undefined) {
      draft.fields.setState({ pendingStart: idempotency.nextPendingStart });
    }
    let ref: string;
    try {
      ({ ref } = await startThread(client, {
        ...idempotency.spawnReq,
        ...(idempotency.clientMutationId ? { clientMutationId: idempotency.clientMutationId } : {}),
      }));
    } catch (err) {
      // The wire boundary refused the staging itself (a cap the tiles grew
      // past, bytes that never arrived). The draft is kept and the reason is
      // said plainly; this is not a start failure the hub might have accepted.
      if (err instanceof HydrationError) {
        toasts.push("error", "Attachments can't be sent: remove some and try again.", "attachment-hydration");
        finishBusy();
        return;
      }
      reportStartFailure(err, {
        startDispatched: true,
        retryablePendingStart: idempotency.clientMutationId !== undefined,
        retriesUncertainStart: idempotency.retriesUncertainStart,
      });
      return;
    }
    finalizeStartedLaunch(ref, submission, plan, idempotency.clientMutationId, ownsLaunchView);
  }

  async function handleSpawn(): Promise<void> {
    if (busyRef.current || startHostAway || gates.spawnBlocked) return;
    if (composer.attachments.hasPending) {
      toasts.push("error", "Attachment is still processing.");
      return;
    }
    startBusy();
    const submission = captureLaunchPrompt();
    const ownsLaunchView = captureLaunchView();
    try {
      const outcome = await preflightDir(client, draft.cwd, submittedSource);
      if (outcome.kind === "abort") {
        toasts.push("error", outcome.message);
        finishBusy();
        return;
      }
      if (outcome.kind === "offer-create") {
        setCreateDialogPath(outcome.path);
        setCreateDialogHost(submittedSource);
        finishBusy();
        return;
      }
      await doSpawn(submission, ownsLaunchView);
    } catch (err) {
      reportStartFailure(err, { startDispatched: false, retryablePendingStart: false });
    }
  }

  async function handleCreateConfirm(): Promise<void> {
    if (busyRef.current) return;
    const path = createDialogPath;
    if (path === null) return;
    if (createDialogHost !== submittedSource) {
      toasts.push(
        "error",
        "The selected host changed after this directory was checked, so nothing was created. Press Start to launch on the host you want.",
      );
      closeCreateDialog();
      return;
    }
    if (startHostAway || gates.createConfirmBlocked) return;
    startBusy();
    const submission = captureLaunchPrompt();
    const ownsLaunchView = captureLaunchView();
    try {
      await withLaunchConfig(submittedSource, (config) => config.createDirectory(path));
      let resolvedOverride: LaunchResolution | undefined;
      if (nativeSettings) {
        const latestFields = draft.fields.getState();
        const resolveOverrides = mergeAccessModeSandbox(latestFields.advancedOverrides, latestFields.accessMode) ?? {};
        try {
          const result = await launch.resolveConfig(resolveOverrides);
          if (ownsLaunchView()) {
            launch.setDefaultPreview({ draft, host: submittedSource, effective: result.effective });
            launch.setResolveStatus("ready");
          }
          resolvedOverride = { status: "ready", effective: result.effective };
        } catch {
          if (ownsLaunchView()) {
            launch.setDefaultPreview(null);
            launch.setResolveStatus("error");
          }
          resolvedOverride = { status: "error", effective: null };
        }
      }
      await doSpawn(submission, ownsLaunchView, resolvedOverride);
    } catch (err) {
      reportStartFailure(err, { startDispatched: false, retryablePendingStart: false });
    } finally {
      closeCreateDialog();
    }
  }

  return {
    createDialogPath,
    closeCreateDialog,
    handleSpawn,
    handleCreateConfirm,
  };
}
