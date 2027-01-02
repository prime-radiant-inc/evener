import type {
  AppwireClientLike,
  ComposerMention,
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

export interface UseSpawnSubmissionArgs {
  client: AppwireClientLike;
  draft: SpawnDraft;
  focused: boolean;
  toasts: ReturnType<typeof useToasts>;
  cwd: string;
  sources: Source[];
  chosenSource: Source | undefined;
  submittedSource: string;
  startHostAway: boolean;
  remoteLaunch: boolean;
  harness: string;
  activeHarnessId: string;
  nativeSettings: boolean;
  usesEvenerModels: boolean;
  pluginSelectionSupported: boolean;
  pluginSelection: PluginSelectionState;
  pluginSelectionBlocked: boolean;
  harnessConfigChoices: { configId: string; value: string }[];
  hostCatalogPending: boolean;
  modelHostPending: boolean;
  harnessUnavailable: boolean;
  modelRequired: boolean;
  sessionModelExcluded: boolean;
  providerRequired: boolean;
  providerInstancesPending: boolean;
  memoryOffHeld: boolean;
  fileStartBlocked: boolean;
  hasUnbackedReference: boolean;
  acpConfinement: boolean;
  accessMode: string;
  reasoningEffort: string;
  manager: boolean;
  projectManager: boolean;
  prompt: string;
  skillNames: string[];
  commandNames: string[];
  mentions: ComposerMention[] | undefined;
  attachments: ReturnType<typeof useAttachments>;
  positionedStagedMarkers: MutableRefObject<Set<string>>;
  launchDecisionRef: MutableRefObject<LaunchDecisionSnapshot>;
  resolveConfig: (overrides: LaunchConfigLayer) => Promise<{ effective: LaunchConfigLayer }>;
  setDefaultPreview: (next: { draft: SpawnDraft; host: string; effective: LaunchConfigLayer } | null) => void;
  setResolveStatus: (next: "pending" | "ready" | "error") => void;
  setBusy: (next: boolean) => void;
  setBusyStartedAt: (next: number | null) => void;
  updatePrompt: (next: string) => void;
  handlePluginSelectionChange: (next: PluginSelectionState) => void;
}

export function useSpawnSubmission({
  client,
  draft,
  focused,
  toasts,
  cwd,
  sources,
  chosenSource,
  submittedSource,
  startHostAway,
  remoteLaunch,
  harness,
  activeHarnessId,
  nativeSettings,
  usesEvenerModels,
  pluginSelectionSupported,
  pluginSelection,
  pluginSelectionBlocked,
  harnessConfigChoices,
  hostCatalogPending,
  modelHostPending,
  harnessUnavailable,
  modelRequired,
  sessionModelExcluded,
  providerRequired,
  providerInstancesPending,
  memoryOffHeld,
  fileStartBlocked,
  hasUnbackedReference,
  acpConfinement,
  accessMode,
  reasoningEffort,
  manager,
  projectManager,
  prompt,
  skillNames,
  commandNames,
  mentions,
  attachments,
  positionedStagedMarkers,
  launchDecisionRef,
  resolveConfig,
  setDefaultPreview,
  setResolveStatus,
  setBusy,
  setBusyStartedAt,
  updatePrompt,
  handlePluginSelectionChange,
}: UseSpawnSubmissionArgs) {
  const busyRef = draft.busyRef;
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
    draft.fields.setState({ startDiagnostic: null });
    busyRef.current = true;
    setBusy(true);
    setBusyStartedAt(Date.now());
  }
  function finishBusy(): void {
    busyRef.current = false;
    setBusy(false);
    setBusyStartedAt(null);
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

  function captureLaunchPrompt() {
    const {
      prompt: currentPrompt,
      promptRevision,
      pendingShares,
      skillNames: currentSkills,
      commandNames: currentCommands,
      mentions: currentMentions,
    } = draft.fields.getState();
    // Snapshot settled attachments and their tile keys together with the prompt
    // before directory preflight or creation awaits, so anything staged during
    // the wait stays in the draft rather than riding the earlier launch.
    const submittedAttachments = attachments.toInputAttachments();
    // The identities of exactly the tiles `toInputAttachments` carries: a tile
    // still encoding has no bytes on the launch and cannot place its share.
    const carriedTiles = attachments.items.filter(carriesBytes);
    const attachmentStagedIds = new Set(stagedIdsOf(carriedTiles));
    return {
      revision: promptRevision,
      message: spawnMessageKey(
        { prompt: currentPrompt, skillNames: currentSkills, commandNames: currentCommands, mentions: currentMentions },
        [...attachmentStagedIds],
      ),
      shareIds: pendingShares
        .filter((share) => shareIsPlaced(share, currentPrompt, attachmentStagedIds))
        .map((share) => share.id),
      attachments: submittedAttachments,
      attachmentStagedIds,
    };
  }

  // The submitted tiles still present under their original staging identity.
  // A late completion must not consume a newer tile that reused a marker number
  // after the shared attachment store restarted at 1.
  function survivingSubmittedAttachmentMarkers(submission: ReturnType<typeof captureLaunchPrompt>): Set<string> {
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

  async function doSpawn(
    submission: ReturnType<typeof captureLaunchPrompt>,
    ownsLaunchView: () => boolean,
    resolvedOverride?: LaunchResolution,
  ): Promise<void> {
    if (pluginSelectionBlocked) {
      finishBusy();
      return;
    }
    // A remembered confinement cannot ride an installed-harness launch (it
    // would be dropped), and it must not be silently bypassed either: hold
    // every start until the Access choice is cleared.
    if (acpConfinement) {
      toasts.push(
        "error",
        "The remembered access restriction cannot be applied to an installed harness. Clear the Access choice to start.",
        "spawn-acp-confinement",
      );
      finishBusy();
      return;
    }
    // Submit interception for the pre-session builtins (spawnSlashMenu's
    // allowlist: goal, model, reasoning-effort). Composer's own guard, ported:
    // a prompt carrying attachments is never read as a command, and on a
    // non-evener harness there is no menu and no interception - the prompt
    // always spawns verbatim (same pluginSelectionSupported gate as slashOpen).
    // A match is CONSUMED like in-session Composer: the invocation text is
    // stripped from the start input (these builtins are frontend-only, so the
    // daemon would only receive the literal slash line as noise), and the
    // builtin applies through its own path instead. Non-builtin prompts
    // (including plugin commands/skills) still spawn verbatim - the daemon
    // expands those in the first input itself.
    //
    // /goal applies post-start via runSpawnBuiltinAfterStart (goal/set has no
    // processing gate - it queues behind the running turn). /model and
    // /reasoning-effort ride thread/start as launch scalars instead: a
    // post-start thread/model/set now queues behind the first turn rather
    // than refusing, but the effort source reads the new thread from
    // threadsStore, which is empty until the session pane hydrates - so
    // neither follow-up mutation can work. Their values are pre-start
    // validated here (there is no cheaper moment to refuse), then folded
    // into the start call under the chips, which keeps floor §1.11
    // precedence (explicit slash value wins over ambient form state).
    const builtinMatch =
      pluginSelectionSupported &&
      submission.attachments.length === 0 &&
      skillNames.length === 0 &&
      commandNames.length === 0
        ? matchBuiltinInvocation(prompt, spawnBuiltinCommands())
        : null;
    // Preflight may have yielded to model, availability, credential, or scope
    // changes. Recompute from the latest draft and the same complete snapshot.
    const latestFields = draft.fields.getState();
    const latestSessionInstances = latestFields.sessionInstances;
    const latestAdvancedOverrides = latestFields.advancedOverrides;
    const latestLaunch = launchDecisionRef.current;
    if (latestLaunch.scope !== `${harness}\0${cwd}` || latestLaunch.source !== submittedSource) {
      finishBusy();
      return;
    }
    const effectiveDefaultStatus = resolvedOverride ? resolvedOverride.status : latestLaunch.defaultStatus;
    const effectiveDefaultModel = resolvedOverride
      ? (resolvedOverride.effective?.model ?? "").trim()
      : latestLaunch.defaultModel;
    const effectiveFastCheapModel = resolvedOverride
      ? resolvedOverride.effective?.fastCheapModel
      : latestLaunch.fastCheapModel;
    const effectiveModelFallbacks = resolvedOverride
      ? resolvedOverride.effective?.modelFallbacks
      : latestLaunch.modelFallbacks;
    const latestCatalog = latestLaunch.scopeMismatch ? null : latestLaunch.catalog;
    const latestDecisionInput = {
      slashModel: null,
      overrides: latestAdvancedOverrides,
      model: latestFields.model,
      defaultModel: effectiveDefaultModel,
      defaultStatus: effectiveDefaultStatus,
      catalog: latestCatalog,
      instances: latestLaunch.instances,
      selection: latestSessionInstances,
      source: submittedSource,
      settled: latestLaunch.settled,
      allowAutomaticFallback: latestLaunch.allowAutomaticFallback,
    };
    const beforeSlash = resolveSessionLaunchModel(latestDecisionInput);
    const availableCatalog =
      latestCatalog === null ? null : { ...latestCatalog, models: beforeSlash.availableModels ?? [] };
    let slashScalars: SpawnLaunchScalars | null = null;
    if (builtinMatch) {
      const launch = resolveSpawnBuiltinLaunch({
        match: builtinMatch,
        remoteLaunch,
        scopedModelCatalog: availableCatalog,
        effortCatalog: latestCatalog,
        modelCatalogScopeMismatch: latestLaunch.scopeMismatch,
        effortModel: slashEffortValidationModel({
          requested: builtinMatch.command.id === "reasoning-effort" ? builtinMatch.argsText.trim() : "",
          originalModel: latestFields.model || effectiveDefaultModel,
          selectedModel: beforeSlash.primary,
          catalog: latestCatalog,
        }),
        reasoningEffort: latestFields.reasoningEffort,
      });
      if (launch.kind === "block") {
        toasts.push("error", spawnBuiltinBlockMessage(launch));
        finishBusy();
        return;
      }
      if (launch.kind === "scalars") slashScalars = launch.scalars;
    }
    if (builtinMatch?.command.id === "model") markModelChoice(draft);
    const slashLaunchModel =
      builtinMatch?.command.id === "model" && slashScalars?.modelProvider && slashScalars.model
        ? `${slashScalars.modelProvider}/${slashScalars.model}`
        : null;
    const submittedDecision = resolveSessionLaunchModel({
      ...latestDecisionInput,
      slashModel: slashLaunchModel,
    });
    const primaryInstance = sessionPrimaryInstance(submittedDecision.primary);
    const providerAllowed = (ref: string) =>
      sessionProviderEnabled(
        ref,
        latestLaunch.instances,
        latestSessionInstances,
        submittedSource,
        latestLaunch.settled,
        primaryInstance,
        latestCatalog,
      );
    let overrides = pluginSelectionSupported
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
          submittedSource,
          latestLaunch.settled,
          primaryInstance,
          latestCatalog,
        ),
      };
    }
    if (latestAdvancedOverrides.modelFallbacks === undefined && effectiveModelFallbacks !== undefined) {
      overrides = {
        ...overrides,
        modelFallbacks: effectiveModelFallbacks.filter(providerAllowed),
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
    const launchEffort =
      (submittedDecision.automatic || slashLaunchModel !== null) &&
      effectiveEffort !== undefined &&
      effectiveEffort !== "" &&
      effectiveEffort !== "none" &&
      finalEffortLevels !== null &&
      !finalEffortLevels.includes(effectiveEffort)
        ? ""
        : effectiveEffort;
    if (launchEffort !== effectiveEffort && overrides.reasoningEffort !== undefined) {
      overrides = { ...overrides };
      delete overrides.reasoningEffort;
    }
    const scalars: { modelProvider?: string; model?: string; reasoningEffort?: string } = {
      modelProvider: slashScalars?.modelProvider ?? resolved.modelProvider,
      model: slashScalars?.model ?? resolved.model,
      reasoningEffort: launchEffort,
    };
    const inheritedProviderConfigured = (ref: string) => {
      const slash = ref.indexOf("/");
      if (slash <= 0 || !latestLaunch.settled) return true;
      const provider = ref.slice(0, slash).trim().toLowerCase();
      const instance = latestLaunch.instances.find((candidate) => candidate.name.trim().toLowerCase() === provider);
      if (!instance) return true;
      const override =
        latestSessionInstances?.source === submittedSource ? latestSessionInstances.enabled[instance.name] : undefined;
      return !instance.hidden && !instance.loadError && (override ?? !instance.disabled);
    };
    const draftExclusions = sessionHasDraftExclusions(latestLaunch.instances, latestSessionInstances, submittedSource);
    const unresolvedExclusions = effectiveDefaultStatus !== "ready" && draftExclusions;
    const defaultSubmit = !scalars.modelProvider && !scalars.model && effectiveDefaultModel === "" && draftExclusions;
    if (!latestAdvancedOverrides.fastCheapModel && effectiveFastCheapModel) {
      const inherited = effectiveFastCheapModel;
      const qualified = sessionQualifyFastCheapModel(
        inherited,
        latestLaunch.instances,
        latestSessionInstances,
        submittedSource,
        latestLaunch.settled,
        primaryInstance,
        latestCatalog,
      );
      if (qualified !== inherited) {
        overrides = { ...overrides, fastCheapModel: qualified };
      } else if (
        sessionDefaultOptedIn(inherited, latestLaunch.instances, latestSessionInstances, submittedSource) &&
        inheritedProviderConfigured(inherited)
      ) {
        overrides = { ...overrides, fastCheapModel: inherited };
      } else if (!inheritedProviderConfigured(inherited) && submittedDecision.primary) {
        overrides = { ...overrides, fastCheapModel: submittedDecision.primary };
      }
    }
    if (
      usesEvenerModels &&
      (submittedDecision.pending ||
        submittedDecision.excluded ||
        submittedDecision.secondaryExcluded ||
        unresolvedExclusions ||
        defaultSubmit)
    ) {
      finishBusy();
      return;
    }
    const resolvedReq: SpawnRequest = {
      cwd,
      harness: harness || undefined,
      source: submittedSource,
      ...(harnessConfigChoices.length > 0 && { harnessConfigOptions: harnessConfigChoices }),
      // A matched builtin is consumed: its invocation text is stripped so the
      // session starts dormant/configured rather than with a literal slash
      // line as its first turn. Anything else spawns verbatim.
      prompt: builtinMatch ? "" : prompt,
      ...(nativeSettings && {
        attachments: submission.attachments,
        skillNames,
        commandNames,
        mentions,
        modelProvider: scalars.modelProvider,
        model: scalars.model,
        reasoningEffort: scalars.reasoningEffort,
        accessMode,
        launchOverrides: Object.keys(overrides).length > 0 ? overrides : undefined,
        // Start-time role: an ordinary launch omits it entirely.
        manager,
        projectManager: manager && projectManager,
      }),
    };
    const hubFeatures = client.initializeResult?.features;
    const supportsStartIdempotency =
      hubFeatures?.threadStartIdempotency === true &&
      (isLocalHost(submittedSource) || chosenSource?.threadStartIdempotency === true);
    // Nobody has said yet whether the hub or the host takes a key. That is no
    // reason to let go of one an unanswered start went out under.
    const startIdempotencyUnknown =
      hubFeatures === undefined ||
      (hubFeatures.threadStartIdempotency === true && !isLocalHost(submittedSource) && sources.length === 0);
    const form = startFormKey(
      cwd,
      { ...latestFields, source: submittedSource, prompt, skillNames, commandNames, mentions },
      submission.attachments,
    );
    const existing = draft.fields.getState().pendingStart;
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
    let clientMutationId: string | undefined;
    let retriesUncertainStart = false;
    if (repeatsExisting && (supportsStartIdempotency || startIdempotencyUnknown)) {
      clientMutationId = existing.clientMutationId;
      retriesUncertainStart = existing.uncertain;
    } else if (supportsStartIdempotency) {
      clientMutationId = createSecureUUID();
      // Saved with the form before the request leaves, so a page that ends here
      // still knows the key.
      draft.fields.setState({ pendingStart: { clientMutationId, fingerprint, uncertain: false, form, launch } });
    } else if (existing !== null) {
      draft.fields.setState({ pendingStart: null });
    }
    let ref: string;
    try {
      ({ ref } = await startThread(client, {
        ...spawnReq,
        ...(clientMutationId ? { clientMutationId } : {}),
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
        retryablePendingStart: clientMutationId !== undefined,
        retriesUncertainStart,
      });
      return;
    }
    // The App Group file keeps a share until the person starts the session and
    // the hub accepts it.
    // Every share the launch placed is acknowledged on its own: each owns a
    // separate App Group copy, so one share's receipt never stands for another's.
    const placedShareIds = builtinMatch ? [] : submission.shareIds;
    for (const id of placedShareIds) tellIPhoneHost({ type: "sharePlaced", path: "/new", id });
    // Reset transient form state on success, before navigating away (floor
    // §1.14 L186: the pending-attachment bag is cleared and the paste
    // marker-counter reset). The spawn pane is a dockview singleton that can
    // still be mounted behind the session pane this navigates to, so without
    // this an already-sent prompt/image stays staged and re-sendable if the
    // user returns to it. Sticky defaults (harness/model/cwd/access
    // mode, floor §1.9-§1.10) are deliberately left untouched - only the
    // one-shot prompt/attachments reset.
    settleStartedForm(draft, clientMutationId, submission.message, (preserveSharedComposition) => {
      // Availability is one-shot. A newer change made while start was pending
      // belongs to the next launch and must survive this one's cleanup.
      if (draft.fields.getState().sessionInstances === latestSessionInstances) {
        draft.fields.setState({ sessionInstances: null });
      }
      draft.fields.setState({
        pendingStart: null,
        omittedForm: null,
        pendingShares: withoutPlacedShares(draft.fields.getState().pendingShares, placedShareIds),
      });
      if (preserveSharedComposition) return;
      if (draft.fields.getState().promptRevision === submission.revision) {
        updatePrompt("");
      }
      attachments.clearSubmitted(survivingSubmittedAttachmentMarkers(submission));
      if (draft.fields.getState().prompt === "") positionedStagedMarkers.current.clear();
    });
    if (builtinMatch && builtinMatch.command.id === "goal") {
      // Post-start application runs AFTER navigation below: awaiting goal/set
      // here would hold the UI in "Starting…" for the RPC timeout on a
      // delayed follow-up even though the session already exists (and a retry
      // could then create a duplicate session). Failure still toasts without
      // blocking anything - the session started fine, only the follow-up
      // setting failed. Not awaited: the pane stays mounted behind the
      // session pane (floor §1.14), and toasts are global, so the outcome
      // still surfaces.
      void runSpawnBuiltinAfterStart(builtinMatch.command.id, builtinMatch.argsText, ref, toasts);
    }
    saveDefaults({
      cwd,
      harness,
      model: latestFields.model,
      accessMode,
      reasoningEffort,
      harnessUsesEvenerModels: usesEvenerModels,
      // A remote launch's cwd/model describe the selected host, not this
      // controller, so they must not overwrite the global scalar defaults a
      // later local spawn reads.
      remoteLaunch,
    });
    if (draft.fields.getState().pluginSelection === pluginSelection) {
      handlePluginSelectionChange({ mode: "default" });
    }
    // Same defect class: both callers set busy=true before awaiting this
    // function but only their OWN catch blocks ever reset it back to false,
    // so a success fell through with the button stuck disabled/"Starting…"
    // forever on a pane that can outlive the navigation below.
    finishBusy();
    const url = paneToURL("session", { ref });
    if (url && ownsLaunchView()) navigate(url);
  }

  async function handleSpawn(): Promise<void> {
    // kata 61v2: busyRef, not `busy` state - see its declaration for why.
    if (busyRef.current || startHostAway) return;
    // kata xgk8: the Start button is already disabled in this state, but the
    // ⌘/Ctrl+Enter chord (handlePromptKeyDown) reaches this function directly
    // - a submit that CANNOT succeed must never fire regardless of path in.
    // The field's own inline note already says why, so no toast here.
    if (modelRequired || sessionModelExcluded || providerRequired || providerInstancesPending) return;
    if (pluginSelectionBlocked) return;
    // The selected host's harness/schema answers are still in flight, so the
    // draft's launch config has not been reconciled against them yet - a submit
    // now could carry a value the host does not offer. Same reasoning as the
    // disabled Start button; this catches the ⌘/Ctrl+Enter chord.
    // The model list is the same question asked of the same host, and it is the
    // field the harness/schema answer cannot vouch for, so it gates here too.
    if (hostCatalogPending || modelHostPending || harnessUnavailable) return;
    // A Memory Off the chosen host hasn't confirmed it can honor must never
    // ride a submission - the older host would silently drop the field and
    // start the session with memory on. Same reasoning as the disabled Start
    // button; this catches the ⌘/Ctrl+Enter chord.
    if (memoryOffHeld) return;
    // A staged file this target cannot take must never ride the launch. The
    // notice beside the draft says why; the chord reaches this function with
    // no disabled control to stop it.
    if (fileStartBlocked || hasUnbackedReference) return;
    if (attachments.hasPending) {
      toasts.push("error", "Attachment is still processing.");
      return;
    }
    // A blank prompt is NOT an error: it starts a dormant session, which is
    // what the prompt placeholder promises. buildInput drops the empty text
    // item, and hubThreadStart starts a turn only for a non-empty input
    // (cmd/evener-hub/app_threadlifecycle.go), so the session is created and
    // simply waits for its first prompt in the session composer.
    startBusy();
    const submission = captureLaunchPrompt();
    const ownsLaunchView = captureLaunchView();
    try {
      // The working-directory preflight is host-scoped (component 07b):
      // evener/path/validate and evener/dirs/create answer for the hub they
      // reach, so a remote target's cwd is checked - and offered for creation -
      // on the SELECTED HOST through evener/host/request, the same host the
      // launch will use.
      const outcome = await preflightDir(client, cwd, submittedSource);
      if (outcome.kind === "abort") {
        toasts.push("error", outcome.message);
        finishBusy();
        return;
      }
      if (outcome.kind === "offer-create") {
        // Stamped with the host this preflight ran against (submittedSource is
        // the value the request carried), so the confirmation is bound to that
        // host rather than to whatever is selected when it is answered. The
        // launch target, not the picker's settled value: with the manifest still
        // in flight the two differ, and the request followed submittedSource.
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
    if (busyRef.current) return; // same re-entrancy guard as handleSpawn (kata 61v2)
    const path = createDialogPath;
    if (path === null) return;
    // The confirmation belongs to the host that preflighted this path, not to
    // the host selected when the button is clicked: confirming across a host
    // change would create the path and start the session on a machine the user
    // never checked, with a draft that machine never offered. The host-switch
    // effect above dismisses the dialog, so this catches a confirm that raced
    // it or a dialog restored from the draft onto a selection that has since
    // moved. Abort rather than re-home: re-running the preflight against the
    // new host would take a second, materially different action off one click.
    if (createDialogHost !== submittedSource) {
      toasts.push(
        "error",
        "The selected host changed after this directory was checked, so nothing was created. Press Start to launch on the host you want.",
      );
      closeCreateDialog();
      return;
    }
    // The gate handleSpawn enforces (and the disabled Start button mirrors): the
    // selected host's harness/schema and model answers are still in flight, so
    // its launch config has not been reconciled against them and a submit could
    // carry a value that host does not offer. No toast: both requests always
    // SETTLE - a refusal releases the gate too - so a click here is
    // held briefly, never dead-ended, and the same reasoning as handleSpawn's
    // applies (the state is already explained, and a repeating chord must not
    // stack toasts).
    if (
      startHostAway ||
      hostCatalogPending ||
      modelHostPending ||
      harnessUnavailable ||
      fileStartBlocked ||
      hasUnbackedReference
    )
      return;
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
          const result = await resolveConfig(resolveOverrides);
          if (ownsLaunchView()) {
            setDefaultPreview({ draft, host: submittedSource, effective: result.effective });
            setResolveStatus("ready");
          }
          resolvedOverride = { status: "ready", effective: result.effective };
        } catch {
          if (ownsLaunchView()) {
            setDefaultPreview(null);
            setResolveStatus("error");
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
