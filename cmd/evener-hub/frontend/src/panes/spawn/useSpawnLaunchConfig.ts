import type {
  AdvancedValues,
  InstanceEntry,
  LaunchConfigLayer,
  LaunchOption,
  PluginSelectionState,
} from "@evener/appwire-client";
import { FALLBACK_EFFORT_LEVELS, matchBuiltinInvocation, withPluginSelection } from "@evener/appwire-client";
import { useCallback, useEffect, useRef, useState } from "react";
import { withLaunchConfig } from "../../stores/launchConfig";
import type { ModelCatalog } from "../../widgets";
import {
  ACCESS_MODE_OPTIONS,
  accessModeDefaultLabel,
  accessModeDescription,
  accessModeForSandbox,
  heldConfinement,
  mergeAccessModeSandbox,
} from "./accessMode";
import { filterSessionModels, resolveSessionLaunchModel, type SessionInstanceSelection } from "./instanceAvailability";
import type { SpawnDraft } from "./spawnDrafts";
import { CATALOG_SETTLE_MS, deriveAccessRowState, MODEL_CHOOSE_LABEL } from "./spawnFormModel";
import {
  catalogEffortLevels,
  configuredEffortPreview,
  resolveSpawnBuiltinLaunch,
  slashEffortValidationModel,
} from "./spawnLaunch";
import { spawnBuiltinCommands } from "./spawnSlashMenu";

export interface UseSpawnLaunchConfigArgs {
  draft: SpawnDraft;
  cwd: string;
  hasDirectory: boolean;
  submittedSource: string;
  remoteLaunch: boolean;
  harness: string;
  nativeSettings: boolean;
  usesEvenerModels: boolean;
  pluginSelectionSupported: boolean;
  pluginSelection: PluginSelectionState;
  accessMode: string;
  model: string;
  reasoningEffort: string;
  advancedOverrides: LaunchConfigLayer;
  advancedValues: AdvancedValues;
  schemaOptions: LaunchOption[];
  schemaHostSettled: string | null;
  scopedModelCatalog: ModelCatalog | null;
  modelCatalogScopeMismatch: boolean;
  providerSetupInstances: InstanceEntry[];
  providerInstancesSettled: boolean;
  sessionInstances: SessionInstanceSelection | null;
  providerConnectionScopeMatches: boolean;
  prompt: string;
  attachmentsCount: number;
  skillNamesCount: number;
  commandNamesCount: number;
  credentialsGeneration: number;
  setAccessMode: (next: string) => void;
  setAdvancedOverrides: (next: LaunchConfigLayer | ((prev: LaunchConfigLayer) => LaunchConfigLayer)) => void;
  setReasoningEffort: (next: string) => void;
}

export function useSpawnLaunchConfig({
  draft,
  cwd,
  hasDirectory,
  submittedSource,
  remoteLaunch,
  harness,
  nativeSettings,
  usesEvenerModels,
  pluginSelectionSupported,
  pluginSelection,
  accessMode,
  model,
  reasoningEffort,
  advancedOverrides,
  advancedValues,
  schemaOptions,
  schemaHostSettled,
  scopedModelCatalog,
  modelCatalogScopeMismatch,
  providerSetupInstances,
  providerInstancesSettled,
  sessionInstances,
  providerConnectionScopeMatches,
  prompt,
  attachmentsCount,
  skillNamesCount,
  commandNamesCount,
  credentialsGeneration,
  setAccessMode,
  setAdvancedOverrides,
  setReasoningEffort,
}: UseSpawnLaunchConfigArgs) {
  // Own the effective layer by draft AND host so neither its gate nor inherited
  // labels can describe the previous project or host while the current resolve
  // is pending. A remote host's default model is that host's own
  // (evener/launch/resolve is host-scoped), so a same-cwd host switch must not
  // let the previous host's default satisfy - or fail - the Start model check.
  const [defaultPreview, setDefaultPreview] = useState<{
    draft: SpawnDraft;
    host: string;
    effective: LaunchConfigLayer;
  } | null>(null);
  const [resolveStatus, setResolveStatus] = useState<"pending" | "ready" | "error">("pending");
  // A preview belongs to one directory draft on one host.
  const resolvedDefaults =
    defaultPreview?.draft === draft && defaultPreview.host === submittedSource ? defaultPreview.effective : null;
  // kata xgk8: true only once evener/launch/resolve has CONFIRMED the hub has
  // no default model for this cwd (Effective.Model resolves empty with no
  // overrides) - never set on a rejection or before cwd is chosen, so an
  // unconfirmable state never blocks Start (same fail-open shape as
  // preflightDir).
  const noDefaultModel = resolvedDefaults !== null && (resolvedDefaults.model ?? "").trim() === "";
  // The inherited model supplies the effort ladder until a choice overrides it.
  const resolvedDefaultModel = (resolvedDefaults?.model ?? "").trim();

  const resolveConfig = useCallback(
    (overrides: LaunchConfigLayer) =>
      withLaunchConfig(submittedSource, (config) =>
        config.resolve(
          cwd,
          pluginSelectionSupported
            ? withPluginSelection(overrides, pluginSelection)
            : withPluginSelection(overrides, { mode: "default" }),
        ),
      ),
    [submittedSource, cwd, pluginSelection, pluginSelectionSupported],
  );

  // Resolve the same layered launch config thread/start uses. Credential and
  // instance changes re-resolve; draft-only availability filtering stays in the
  // adoption effect. Fail open when no cwd or the resolve request fails.
  // biome-ignore lint/correctness/useExhaustiveDependencies: credentialsGeneration and providerSetupInstances are trigger-only dependencies that refresh resolved defaults after host configuration changes
  useEffect(() => {
    if (!nativeSettings || !hasDirectory) {
      setDefaultPreview(null);
      setResolveStatus("pending");
      return undefined;
    }
    let active = true;
    setDefaultPreview(null);
    setResolveStatus("pending");
    const settle = setTimeout(() => {
      // Choosing inherited effort clears the Advanced pin. Preview the same
      // configuration that will remain after that choice.
      const { reasoningEffort: _pin, ...previewOverrides } = advancedOverrides;
      resolveConfig(mergeAccessModeSandbox(previewOverrides, accessMode) ?? {}).then(
        (result) => {
          if (!active) return;
          setDefaultPreview({
            draft,
            host: submittedSource,
            effective: result.effective,
          });
          setResolveStatus("ready");
        },
        () => {
          if (active) {
            setDefaultPreview(null);
            setResolveStatus("error");
          }
        },
      );
    }, CATALOG_SETTLE_MS);
    return () => {
      active = false;
      clearTimeout(settle);
    };
  }, [
    cwd,
    draft,
    submittedSource,
    advancedOverrides,
    accessMode,
    resolveConfig,
    nativeSettings,
    credentialsGeneration,
    providerSetupInstances,
  ]);

  // The model that will actually launch: an Advanced-options override first,
  // then the top-level chip, then the hub's resolved default (spawnSchema's
  // resolveScalars). Derived once here so the requirement check, the effort
  // ladder, and submission all judge the same value.
  const advancedModel = typeof advancedOverrides.model === "string" ? advancedOverrides.model.trim() : "";

  const allowAutomaticFallback = !remoteLaunch && usesEvenerModels && !providerConnectionScopeMatches;
  const slashModelMatch =
    pluginSelectionSupported && attachmentsCount === 0 && skillNamesCount === 0 && commandNamesCount === 0
      ? matchBuiltinInvocation(prompt, spawnBuiltinCommands())
      : null;
  const availableSlashCatalog =
    scopedModelCatalog === null
      ? null
      : {
          ...scopedModelCatalog,
          models: filterSessionModels(
            scopedModelCatalog.models,
            providerSetupInstances,
            sessionInstances,
            submittedSource,
            providerInstancesSettled,
          ),
        };
  const decisionInput = {
    slashModel: null,
    overrides: advancedOverrides,
    model,
    defaultModel: resolvedDefaultModel,
    defaultStatus: resolveStatus,
    catalog: scopedModelCatalog,
    instances: providerSetupInstances,
    selection: sessionInstances,
    source: submittedSource,
    settled: providerInstancesSettled,
    allowAutomaticFallback,
  };
  const availabilityDecision = resolveSessionLaunchModel(decisionInput);
  const draftModel = advancedModel || model;
  const slashPreview = slashModelMatch
    ? resolveSpawnBuiltinLaunch({
        match: slashModelMatch,
        remoteLaunch,
        scopedModelCatalog: availableSlashCatalog,
        effortCatalog: scopedModelCatalog,
        modelCatalogScopeMismatch,
        effortModel: slashEffortValidationModel({
          requested: slashModelMatch.command.id === "reasoning-effort" ? slashModelMatch.argsText.trim() : "",
          originalModel: draftModel || resolvedDefaultModel,
          selectedModel: availabilityDecision.primary,
          catalog: scopedModelCatalog,
        }),
        reasoningEffort,
      })
    : null;
  const slashPreviewModel =
    slashPreview?.kind === "scalars" && slashPreview.scalars.modelProvider && slashPreview.scalars.model
      ? `${slashPreview.scalars.modelProvider}/${slashPreview.scalars.model}`
      : null;
  const modelDecision = resolveSessionLaunchModel({ ...decisionInput, slashModel: slashPreviewModel });
  const noSessionModels =
    resolvedDefaults !== null &&
    modelDecision.availableModels?.length === 0 &&
    (sessionInstances?.source === submittedSource || resolvedDefaultModel === "");
  const explicitModel = modelDecision.primary !== "" && !modelDecision.automatic;
  const modelRequired =
    usesEvenerModels &&
    (modelDecision.pending ||
      modelDecision.excluded ||
      (!explicitModel && !remoteLaunch && (noDefaultModel || providerConnectionScopeMatches)) ||
      (!explicitModel && noSessionModels));
  const advancedOverrideOwnsModel = advancedModel !== "" && model === "" && slashPreviewModel === null;
  const providerChoiceRequired = !remoteLaunch && providerConnectionScopeMatches && draftModel === "";
  const modelTriggerState =
    providerChoiceRequired || modelRequired
      ? "required"
      : advancedOverrideOwnsModel
        ? resolvedDefaultModel !== ""
          ? "resolved-default"
          : "default"
        : explicitModel || modelDecision.fallback
          ? "chosen"
          : resolvedDefaultModel !== ""
            ? "resolved-default"
            : "default";
  const modelTriggerLabel = modelTriggerState === "required" ? MODEL_CHOOSE_LABEL : modelDecision.primary || "Model";
  const currentLaunch = {
    scope: `${harness}\0${cwd}`,
    scopeMismatch: modelCatalogScopeMismatch,
    fastCheapModel: resolvedDefaults?.fastCheapModel,
    modelFallbacks: resolvedDefaults?.modelFallbacks,
    ...decisionInput,
  };
  const launchDecisionRef = useRef(currentLaunch);
  launchDecisionRef.current = currentLaunch;

  // The Effort ladder belongs to the model that will actually launch, in the
  // same precedence thread/start applies (floor §1.11, spawnSchema's
  // resolveScalars): an Advanced-options model override first, then the
  // top-level chip, then the hub's resolved default for this cwd.
  const knownEffortLevels = catalogEffortLevels(modelDecision.entry);
  const effortLevels = knownEffortLevels ?? FALLBACK_EFFORT_LEVELS;
  const effortDisabled = !usesEvenerModels || (knownEffortLevels !== null && knownEffortLevels.length === 0);
  const automaticFallback = modelDecision.automatic || slashPreviewModel !== null;
  const advancedEffort =
    typeof advancedOverrides.reasoningEffort === "string" ? advancedOverrides.reasoningEffort.trim() : "";
  const winningReasoningEffort =
    (slashPreview?.kind === "scalars" ? slashPreview.scalars.reasoningEffort : undefined) ??
    (advancedEffort || reasoningEffort);
  const activeReasoningEffort =
    automaticFallback &&
    winningReasoningEffort !== "" &&
    winningReasoningEffort !== "none" &&
    knownEffortLevels !== null &&
    !knownEffortLevels.includes(winningReasoningEffort)
      ? ""
      : winningReasoningEffort;
  // Only a current preview can rule out a configured effort. The catalog
  // describes the selected model, not a choice to send with thread/start.
  let effortDefault: string | undefined;
  if (resolvedDefaults && knownEffortLevels?.length !== 0) {
    const entry = !effortDisabled && modelTriggerState !== "required" ? modelDecision.entry : undefined;
    const configured =
      resolvedDefaults.reasoningEffort?.trim() || resolvedDefaults.env?.EVENER_REASONING_EFFORT?.trim();
    const preview = configured ? configuredEffortPreview(configured, knownEffortLevels) : undefined;
    // model/list uses the hub's provider settings. Even an empty override
    // changes which settings Start loads, so neither defaults nor limits carry over.
    const usesHubProviders = resolvedDefaults.env?.EVENER_PROVIDERS_CONFIG === undefined;
    // Fallback menu choices don't establish that the adapter sends a named tier.
    const unreported = entry && !knownEffortLevels && !entry.defaultReasoningEffort;
    if (preview === "none" || (usesHubProviders && !unreported)) {
      effortDefault = preview ?? entry?.defaultReasoningEffort;
    }
  }

  // An automatic fallback derives its own display/launch effort without
  // discarding the choice that the restored model can use again. Other known
  // ladder changes clear an unsupported choice; unknown ladders never do.
  useEffect(() => {
    if (automaticFallback || knownEffortLevels === null || scopedModelCatalog === null) return;
    if (reasoningEffort !== "" && reasoningEffort !== "none" && !knownEffortLevels.includes(reasoningEffort)) {
      setReasoningEffort("");
    }
  }, [automaticFallback, knownEffortLevels, reasoningEffort, setReasoningEffort, scopedModelCatalog]);

  // The preview includes explicit access overrides. Only name it as the
  // inherited default when no sandbox override contributed to that preview.
  const sandboxOverride = mergeAccessModeSandbox(advancedOverrides, accessMode)?.sandbox?.trim();
  const accessOptions = [
    { value: "", label: accessModeDefaultLabel(sandboxOverride ? "" : (resolvedDefaults?.sandbox ?? "")) },
    ...ACCESS_MODE_OPTIONS,
  ];
  const effectiveSandbox = typeof resolvedDefaults?.sandbox === "string" ? resolvedDefaults.sandbox.trim() : "";
  const effectiveAccess = accessModeForSandbox(effectiveSandbox);
  const effectiveAccessDescription = accessModeDescription(effectiveSandbox);
  const advancedSandboxOverride =
    typeof advancedOverrides.sandbox === "string" && advancedOverrides.sandbox.trim() !== "";
  // An installed harness runs outside Evener's sandbox, so a confinement the
  // draft remembers from a native launch cannot be honored there. Dropping it
  // from the request would launch unrestricted without anyone choosing that,
  // so the choice stays visible and holds Start until the user clears it.
  const acpConfinement = !nativeSettings && heldConfinement(sandboxOverride);

  // The Access choice's default option releases a remembered confinement on
  // an installed harness: the Advanced panel that owns the override is empty
  // there, so this row is the only place the choice can be cleared, and it
  // must clear both layers at once or the hold never releases.
  function changeAccessMode(value: string): void {
    setAccessMode(value);
    if (!nativeSettings && value === "") {
      const { sandbox: _advanced, ...rest } = advancedOverrides;
      setAdvancedOverrides(rest);
    }
  }

  const { accessState, accessValue, accessNote } = deriveAccessRowState({
    acpConfinement,
    sandboxOverride,
    hasDirectory,
    cwd,
    resolveStatus,
    effectiveSandbox,
    effectiveAccessLabel: effectiveAccess?.label,
    effectiveAccessDescription,
    advancedSandboxOverride,
  });

  const memoryChoiceOff = advancedOverrides.memoryEnabled === false || advancedValues.memoryEnabled?.value === "false";
  const memoryOfferConfirmed =
    schemaHostSettled === submittedSource && schemaOptions.some((option) => option.wireField === "memoryEnabled");
  // A Memory Off is consent the chosen host must be able to honor: an older
  // host silently drops the unknown field and starts the session with memory
  // on, so Start waits for the host's schema to confirm the field rather than
  // trusting silence - a pending or failed answer holds, and an answer that
  // does not name the field holds until the choice is cleared. The values half
  // keeps the choice live after a later edit re-collects overrides against the
  // unoffering host's schema.
  const memoryOffHeld = nativeSettings && memoryChoiceOff && !memoryOfferConfirmed;
  const memoryOffUnoffered = memoryOffHeld && schemaHostSettled === submittedSource;
  const sessionModelExcluded = usesEvenerModels && (modelDecision.excluded || modelDecision.secondaryExcluded);

  return {
    resolvedDefaults,
    setDefaultPreview,
    setResolveStatus,
    noDefaultModel,
    resolveConfig,
    draftModel,
    modelRequired,
    sessionModelExcluded,
    modelTriggerState,
    modelTriggerLabel,
    launchDecisionRef,
    effortLevels,
    effortDisabled,
    activeReasoningEffort,
    effortDefault,
    sandboxOverride,
    accessOptions,
    effectiveSandbox,
    effectiveAccess,
    advancedSandboxOverride,
    acpConfinement,
    accessState,
    accessValue,
    accessNote,
    changeAccessMode,
    memoryOffHeld,
    memoryOffUnoffered,
  };
}
