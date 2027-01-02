// Session creation leads with the task: the question, then the prompt card.
// The working directory and effective access summarize beneath it, and the
// less frequently changed launch settings follow as disclosure rows. The
// directory picker commits once, so browsing does not churn
// directory-dependent configuration.

import {
  harnessSupportsPluginSelection,
  harnessUsesEvenerModels,
  type PluginSelectionState,
  pluginSelectionIssues,
  reconcilePluginSelection,
  selectedPluginNames,
  withPluginSelection,
} from "@evener/appwire-client";
import { Suspense, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { useStore } from "zustand";
import { useClient } from "../../shell/clientContext";
import { CHORD_HINTS } from "../../shell/palette/helpRows";
import type { PaneProps } from "../../shell/paneRegistry";
import { useHasSessionPane } from "../../shell/workspace";
import { useConnectionStore } from "../../stores/connection";
import { useExtensionsStore } from "../../stores/extensions";
import { prefsStore, usePrefsStore } from "../../stores/prefs";
import { ConfirmDialog, Dialog, Loader, PaneScaffold, ShortcutList, useToasts } from "../../widgets";
import { ConnectProviderDialogBoundary } from "../settings/sections/credentials/ConnectProviderDialogBoundary";
import { updateSessionInstance } from "./instanceAvailability";
import { MobileSettingRows } from "./MobileSettingRows";
import { SpawnDesktopRows } from "./SpawnDesktopRows";
import { SpawnNotices } from "./SpawnNotices";
import { SpawnPromptArea } from "./SpawnPromptArea";
import { CLASS } from "./spawnClasses";
import { holdsUnkeptSettings } from "./spawnDraftStorage";
import {
  applySpawnURL,
  retargetSpawnDraft,
  type SpawnDraft,
  selectSpawnDirectory,
  spawnDraftsStore,
  useDraftField,
} from "./spawnDrafts";
import { advancedSummaryLabel, type CompletionOwned, deriveStartGate } from "./spawnFormModel";
import { usePluginPreview } from "./usePluginPreview";
import { useProviderSetup } from "./useProviderSetup";
import { useSpawnHostCatalogs } from "./useSpawnHostCatalogs";
import { useSpawnHostTarget } from "./useSpawnHostTarget";
import { useSpawnLaunchConfig } from "./useSpawnLaunchConfig";
import { useSpawnModelCatalog } from "./useSpawnModelCatalog";
import { useSpawnPathActions } from "./useSpawnPathActions";
import { useSpawnPromptComposer } from "./useSpawnPromptComposer";
import { useSpawnProviderOnboarding } from "./useSpawnProviderOnboarding";
import { useSpawnSubmission } from "./useSpawnSubmission";

export { CONNECT_ATTACH_TIMEOUT_MS } from "./spawnFormModel";

// No route params: /new resolves to spawn with an empty param object; the
// ?dir=/?prompt= prefill is read from window.location.search, not params.
export type SpawnPaneParams = Record<string, never>;

export default function Spawn({ focused }: PaneProps<SpawnPaneParams>) {
  const draft = useStore(spawnDraftsStore, (state) => state.current);
  const prefillRevision = useStore(spawnDraftsStore, (state) => state.prefillRevision);
  const [onNewRoute, setOnNewRoute] = useState(() => window.location.pathname === "/new");
  useLayoutEffect(() => {
    applySpawnURL();
    function onPopState(): void {
      setOnNewRoute(window.location.pathname === "/new");
      if (window.location.pathname === "/new") applySpawnURL(true);
    }
    window.addEventListener("popstate", onPopState);
    return () => window.removeEventListener("popstate", onPopState);
  }, []);
  return draft ? <SpawnForm draft={draft} prefillRevision={prefillRevision} focused={focused && onNewRoute} /> : null;
}

// Keep the singleton's controls mounted while changing their backing draft.
// Store-bound setters and image continuations retain their originating scope.
function SpawnForm({
  draft,
  prefillRevision,
  focused,
}: {
  draft: SpawnDraft;
  prefillRevision: number;
  focused: boolean;
}) {
  const client = useClient();
  // The connection store outlives a render: its client and feature set update
  // in place when the hub's handshake lands, so subscribing here is what makes
  // the file gate flip without a remount.
  const connectionClient = useConnectionStore((s) => s.client);
  const connectionFileInput = useConnectionStore((s) => s.features?.fileInput);
  const toasts = useToasts();
  const hasSession = useHasSessionPane();
  const enterToSend = usePrefsStore((s) => s.enterToSend);
  const pluginRevision = useExtensionsStore((state) => state.pluginRevision);

  const [source, setSource] = useDraftField(draft, "source");
  const [harness] = useDraftField(draft, "harness");
  const [manager] = useDraftField(draft, "manager");
  const [projectManager] = useDraftField(draft, "projectManager");
  const [model, setModel] = useDraftField(draft, "model");
  const [reasoningEffort, setReasoningEffort] = useDraftField(draft, "reasoningEffort");
  const [accessMode, setAccessMode] = useDraftField(draft, "accessMode");
  const [advancedOverrides, setAdvancedOverrides] = useDraftField(draft, "advancedOverrides");
  const [advancedValues, setAdvancedValues] = useDraftField(draft, "advancedValues");
  const [advancedErrors, setAdvancedErrors] = useDraftField(draft, "advancedErrors");
  const [pluginSelection, setPluginSelection] = useDraftField(draft, "pluginSelection");
  const [knownSelectionIssues, setKnownSelectionIssues] = useDraftField(draft, "knownSelectionIssues");
  const [staleNotice, setStaleNotice] = useDraftField(draft, "staleModelNotice");
  const [sessionInstances, setSessionInstances] = useDraftField(draft, "sessionInstances");
  const [storedStartDiagnostic] = useDraftField(draft, "startDiagnostic");
  const [omittedForm, setOmittedForm] = useDraftField(draft, "omittedForm");
  const [busy, setBusy] = useDraftField(draft, "busy");
  const [busyStartedAt, setBusyStartedAt] = useDraftField(draft, "busyStartedAt");

  const readAdvancedValues = useCallback(() => draft.fields.getState().advancedValues, [draft]);
  const pluginSelectionRef = useRef(pluginSelection);
  pluginSelectionRef.current = pluginSelection;
  // Shared owner refs coordinate global model refresh protection with the
  // provider-onboarding attempt without creating a hook dependency cycle.
  const completionOwnerRef = useRef<CompletionOwned | null>(null);
  const completionGenerationRef = useRef(0);

  const cwd = draft.cwd;
  const hasDirectory = cwd.trim() !== "";
  const cwdText = cwd === "" ? "Choose a folder" : cwd;

  const hostTarget = useSpawnHostTarget({ client, draft, source, setSource, toasts });
  const { submittedSource, remoteLaunch, startHostAway, sources, chosenSource } = hostTarget;

  // Let hostCatalogs run before useProviderSetup so enabled sees the exact
  // same-render nativeSettings with zero transition lag; retry is only invoked
  // asynchronously from an effect once the away host returns.
  const retryProviderSetupRef = useRef<() => Promise<unknown>>(() => Promise.resolve());
  const retryProviderSetup = useCallback(() => retryProviderSetupRef.current(), []);

  const hostCatalogs = useSpawnHostCatalogs({
    client,
    draft,
    submittedSource,
    harness,
    startHostAway,
    retryProviderSetup,
    setPluginSelection,
    setKnownSelectionIssues,
    setAdvancedOverrides,
    setAdvancedValues,
    setAdvancedErrors,
  });

  const { nativeSettings, harnesses, activeHarnessId } = hostCatalogs;
  const providerSetup = useProviderSetup(submittedSource, nativeSettings);
  retryProviderSetupRef.current = providerSetup.retry;
  const providerInstancesSettled =
    providerSetup.status === "ready" ||
    providerSetup.status === "missing" ||
    (providerSetup.status === "error" && providerSetup.instances.length > 0);
  // A host change discards the old host's choices rather than reviving them on return.
  useEffect(() => {
    if (sessionInstances !== null && sessionInstances.source !== submittedSource) setSessionInstances(null);
  }, [submittedSource, sessionInstances, setSessionInstances]);

  const usesEvenerModels = nativeSettings && harnessUsesEvenerModels(harness, harnesses);
  const pluginSelectionSupported = nativeSettings && harnessSupportsPluginSelection(harness, harnesses);
  const combinedOverrides = pluginSelectionSupported
    ? withPluginSelection(advancedOverrides, pluginSelection)
    : withPluginSelection(advancedOverrides, { mode: "default" });

  const pathActions = useSpawnPathActions({
    client,
    submittedSource,
    remoteLaunch,
    schemaOptions: hostCatalogs.schemaOptions,
    readAdvancedValues,
    setAdvancedValues,
    setAdvancedOverrides,
    setAdvancedErrors,
  });

  const controllerFileInput =
    ((connectionClient === client ? connectionFileInput : undefined) ??
      client?.initializeResult?.features?.fileInput) === true;

  const composer = useSpawnPromptComposer({
    client,
    draft,
    cwd,
    submittedSource,
    sources,
    nativeSettings,
    pluginSelectionSupported,
    combinedOverrides,
    pluginRevision,
    prefillRevision,
    focused,
    busy,
    harness,
    harnessesHostSettled: hostCatalogs.harnessesHostSettled,
    selectedHarness: hostCatalogs.selectedHarness,
    controllerFileInput,
    toasts,
  });

  const modelCatalog = useSpawnModelCatalog({
    client,
    draft,
    submittedSource,
    harness,
    cwd,
    nativeSettings,
    usesEvenerModels,
    providerSetupInstances: providerSetup.instances,
    providerInstancesSettled,
    sessionInstances,
    completionOwnerRef,
    completionGenerationRef,
    setModel,
    setReasoningEffort,
    setStaleNotice,
    setAdvancedValues,
    setAdvancedOverrides,
  });

  const onboarding = useSpawnProviderOnboarding({
    draft,
    submittedSource,
    harness,
    cwd,
    providerSetupRetry: providerSetup.retry,
    loadModelList: modelCatalog.loadModelList,
    filterCatalog: modelCatalog.filterCatalog,
    clearModelListCache: modelCatalog.clearModelListCache,
    credentialChangeGenerationRef: modelCatalog.credentialChangeGenerationRef,
    completionOwnerRef,
    completionGenerationRef,
    textareaRef: composer.textareaRef,
    setModel,
    setStaleNotice,
  });

  const launchConfig = useSpawnLaunchConfig({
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
    schemaOptions: hostCatalogs.schemaOptions,
    schemaHostSettled: hostCatalogs.schemaHostSettled,
    scopedModelCatalog: modelCatalog.scopedModelCatalog,
    modelCatalogScopeMismatch: modelCatalog.modelCatalogScopeMismatch,
    providerSetupInstances: providerSetup.instances,
    providerInstancesSettled,
    sessionInstances,
    providerConnectionScopeMatches: onboarding.providerConnectionScopeMatches,
    prompt: composer.prompt,
    attachmentsCount: composer.attachments.items.length,
    skillNamesCount: composer.skillNames.length,
    commandNamesCount: composer.commandNames.length,
    credentialsGeneration: modelCatalog.credentialsGeneration,
    setAccessMode,
    setAdvancedOverrides,
    setReasoningEffort,
  });

  const pluginPreview = usePluginPreview({
    client,
    cwd,
    host: submittedSource,
    launchOverrides: combinedOverrides,
    pluginRevision,
    enabled: pluginSelectionSupported,
  });
  useEffect(() => {
    if (!pluginSelectionSupported) return;
    const state = pluginPreview.state;
    if (state.status !== "ready") return;
    const nextSelection = reconcilePluginSelection(pluginSelectionRef.current, state.response);
    setPluginSelection(nextSelection);
    setKnownSelectionIssues(pluginSelectionIssues(nextSelection, state.response));
    // Selection edits retain issues only for still-selected names. Only a ready
    // preview can reconcile those issues; a failed refresh cannot forgive them.
  }, [pluginPreview.state, pluginSelectionSupported, setPluginSelection, setKnownSelectionIssues]);

  const previewResponse = pluginSelectionSupported ? (pluginPreview.state.response ?? null) : null;
  const configuredPluginNames = previewResponse ? selectedPluginNames(pluginSelection, previewResponse) : [];
  const currentSelectionIssues =
    pluginPreview.state.status === "ready" ? pluginSelectionIssues(pluginSelection, pluginPreview.state.response) : [];
  const explicitSelectionLoading =
    pluginSelectionSupported && pluginSelection.mode === "explicit" && pluginPreview.state.status === "loading";
  const pluginSelectionBlocked =
    !remoteLaunch && (explicitSelectionLoading || knownSelectionIssues.length > 0 || currentSelectionIssues.length > 0);
  const providerRequired = usesEvenerModels && providerSetup.status === "missing";
  const providerInstancesPending =
    usesEvenerModels && providerSetup.instancesPending && launchConfig.resolvedDefaults !== null;
  const modelHostPending = nativeSettings && model !== "" && modelCatalog.modelHostSettled !== submittedSource;

  function handlePluginSelectionChange(next: PluginSelectionState): void {
    setKnownSelectionIssues((issues) => {
      if (next.mode === "default") return [];
      const selectedNames = new Set(next.names);
      return issues.filter((issue) => selectedNames.has(issue.name));
    });
    setPluginSelection(next);
  }

  function changeWorkingDirectory(path: string): void {
    const { harness: chosenHarness, harnessChosen } = draft.fields.getState();
    const next = selectSpawnDirectory(path);
    const hostChanged = retargetSpawnDraft(next, submittedSource);
    // Path verdicts stored with the draft came from its previous host.
    if (hostChanged) pathActions.resetPathValidationTarget();
    if (harnessChosen && !next.busyRef.current && (hostChanged || !next.fields.getState().harnessChosen)) {
      hostCatalogs.chooseHarness(next, chosenHarness);
    }
  }

  function chooseManager(next: string): void {
    draft.fields.setState({ manager: next !== "off", projectManager: next === "project" });
  }

  const submission = useSpawnSubmission({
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
    harnessConfigChoices: hostCatalogs.harnessConfigChoices,
    hostCatalogPending: hostCatalogs.hostCatalogPending,
    modelHostPending,
    harnessUnavailable: hostCatalogs.harnessUnavailable,
    modelRequired: launchConfig.modelRequired,
    sessionModelExcluded: launchConfig.sessionModelExcluded,
    providerRequired,
    providerInstancesPending,
    memoryOffHeld: launchConfig.memoryOffHeld,
    fileStartBlocked: composer.fileStartBlocked,
    hasUnbackedReference: composer.hasUnbackedReference,
    acpConfinement: launchConfig.acpConfinement,
    accessMode,
    reasoningEffort,
    manager,
    projectManager,
    prompt: composer.prompt,
    skillNames: composer.skillNames,
    commandNames: composer.commandNames,
    mentions: composer.mentions,
    attachments: composer.attachments,
    positionedStagedMarkers: composer.positionedStagedMarkers,
    launchDecisionRef: launchConfig.launchDecisionRef,
    resolveConfig: launchConfig.resolveConfig,
    setDefaultPreview: launchConfig.setDefaultPreview,
    setResolveStatus: launchConfig.setResolveStatus,
    setBusy,
    setBusyStartedAt,
    updatePrompt: composer.updatePrompt,
    handlePluginSelectionChange,
  });

  function handlePromptKeyDown(event: React.KeyboardEvent<HTMLDivElement>): void {
    // Let the IME confirm text and completion menus consume their own keys.
    if (event.defaultPrevented || event.nativeEvent.isComposing || event.keyCode === 229) return;
    if (composer.handleSlashKeyDown(event) || composer.handleFileKeyDown(event)) return;
    if (event.key !== "Enter") return;
    // Only an explicit shortcut or Start can create an empty session.
    // A file picker waiting for results has no highlighted item to commit.
    if (!event.metaKey && !event.ctrlKey) {
      if (event.shiftKey || event.altKey || !prefsStore.getState().enterToSend) return;
      if (event.repeat || composer.slashOpen || composer.fileOpen || composer.filePending || composer.emptyPrompt) {
        event.preventDefault();
        return;
      }
    }
    event.preventDefault();
    void submission.handleSpawn();
  }

  const startDiagnostic =
    storedStartDiagnostic &&
    storedStartDiagnostic.source === submittedSource &&
    storedStartDiagnostic.harness === activeHarnessId
      ? storedStartDiagnostic
      : undefined;
  const settingsNotKept = omittedForm !== null && !holdsUnkeptSettings({ advancedOverrides, advancedValues });
  const advancedSummary = nativeSettings
    ? advancedSummaryLabel(
        Object.keys(advancedOverrides).length,
        manager,
        projectManager,
        hostCatalogs.customHarnessLabel,
      )
    : hostCatalogs.customHarnessLabel;
  const { startBlocked, startBlockedReason, startTooltip } = deriveStartGate({
    busy,
    startHostAway,
    modelRequired: launchConfig.modelRequired,
    sessionModelExcluded: launchConfig.sessionModelExcluded,
    providerRequired,
    providerInstancesPending,
    pluginSelectionBlocked,
    explicitSelectionLoading,
    fileStartBlocked: composer.fileStartBlocked,
    hasUnbackedReference: composer.hasUnbackedReference,
    harnessUnavailable: hostCatalogs.harnessUnavailable,
    harness,
    hostCatalogPending: hostCatalogs.hostCatalogPending,
    modelHostPending,
    memoryOffHeld: launchConfig.memoryOffHeld,
    memoryOffUnoffered: launchConfig.memoryOffUnoffered,
    enterToSend,
    emptyPrompt: composer.emptyPrompt,
    slashOpen: composer.slashOpen,
    fileOpen: composer.fileOpen,
    filePending: composer.filePending,
  });

  const { ProviderDialog } = onboarding;

  return (
    <PaneScaffold mobileTitle="New session" scaffoldMarker="spawn">
      <div className={CLASS.form}>
        <SpawnNotices
          staleNotice={staleNotice}
          onDismissStaleNotice={() => setStaleNotice(null)}
          memoryOffUnoffered={launchConfig.memoryOffUnoffered}
          onClearMemoryChoice={() => {
            setAdvancedValues((prev) => {
              if (prev.memoryEnabled === undefined) return prev;
              const next = { ...prev };
              delete next.memoryEnabled;
              return next;
            });
            setAdvancedOverrides((prev) => {
              if (prev.memoryEnabled === undefined) return prev;
              const next = { ...prev };
              delete next.memoryEnabled;
              return next;
            });
          }}
          providerRequired={providerRequired}
          providerSetupIsLocal={onboarding.providerSetupIsLocal}
          providerSetupError={usesEvenerModels && providerSetup.status === "error"}
          remoteSourceLabel={hostTarget.remoteSourceLabel}
          onOpenProviderSetup={onboarding.openProviderSetup}
          onRetryProviderSetup={() => void providerSetup.retry()}
        />

        <SpawnPromptArea
          draft={draft}
          nativeSettings={nativeSettings}
          acceptsAttachments={hostCatalogs.acceptsAttachments}
          prompt={composer.prompt}
          skillNames={composer.skillNames}
          commandNames={composer.commandNames}
          mentions={composer.mentions}
          stagedImageRanges={composer.stagedImageRanges}
          restoreEpoch={composer.restoreEpoch}
          selectionRestoreRevision={composer.selectionRestoreRevision}
          textareaRef={composer.textareaRef}
          fileInputRef={composer.fileInputRef}
          textRef={composer.textRef}
          catalogResponse={composer.catalogResponse}
          attachments={composer.attachments}
          slashOpen={composer.slashOpen}
          slashListboxId={composer.slashListboxId}
          slashItems={composer.slashItems}
          slashActiveKey={composer.slashActiveKey}
          slashActiveId={composer.slashActiveId}
          setSlashToken={composer.setSlashToken}
          commitSlashCompletion={composer.commitSlashCompletion}
          fileOpen={composer.fileOpen}
          fileListboxId={composer.fileListboxId}
          fileQuery={composer.fileToken?.query ?? ""}
          fileItems={composer.fileItems}
          fileActiveIndex={composer.fileActiveIndex}
          fileActiveId={composer.fileActiveId}
          fileShowLoader={composer.fileShowLoader}
          fileTruncated={composer.fileTruncated}
          setFileToken={composer.setFileToken}
          commitFileCompletion={composer.commitFileCompletion}
          protectedMarkerRangesFor={composer.protectedMarkerRangesFor}
          onPromptKeyDown={handlePromptKeyDown}
          onPaste={composer.handlePaste}
          modelTriggerState={launchConfig.modelTriggerState}
          modelTriggerLabel={launchConfig.modelTriggerLabel}
          draftModel={launchConfig.draftModel}
          loadCatalog={modelCatalog.loadCatalog}
          modelListRevision={modelCatalog.modelListRevision}
          onPickModel={modelCatalog.handleModelPickEntry}
          onOpenConnection={onboarding.providerSetupIsLocal ? onboarding.openProviderSetup : undefined}
          effortLevels={launchConfig.effortLevels}
          activeReasoningEffort={launchConfig.activeReasoningEffort}
          effortDefault={launchConfig.effortDefault}
          onEffortChange={modelCatalog.handleEffortChange}
          effortDisabled={launchConfig.effortDisabled}
          acpModelOption={hostCatalogs.acpModelOption}
          acpModelPicker={hostCatalogs.acpModelPicker}
          acpModelExplicit={hostCatalogs.acpModelExplicit}
          acpModelLabel={hostCatalogs.acpModelLabel}
          acpModelValue={hostCatalogs.acpModelValue}
          acpEffortOption={hostCatalogs.acpEffortOption}
          acpEffortLevels={hostCatalogs.acpEffortLevels}
          acpEffortExplicit={hostCatalogs.acpEffortExplicit}
          acpEffortChoiceLabel={hostCatalogs.acpEffortChoiceLabel}
          acpEffortDefaultLabel={hostCatalogs.acpEffortDefaultLabel}
          acpEffortOptions={hostCatalogs.acpEffortOptions}
          onHarnessOptionChoice={hostCatalogs.setHarnessOptionChoice}
          busy={busy}
          busyStartedAt={busyStartedAt}
          startBlocked={startBlocked}
          startBlockedReason={startBlockedReason}
          startTooltip={startTooltip}
          onSpawn={() => void submission.handleSpawn()}
          fileStartBlocked={composer.fileStartBlocked}
          hasUnbackedReference={composer.hasUnbackedReference}
          unbackedReferences={composer.unbackedReferences}
          onRemoveUnbackedReferences={composer.removeUnbackedReferences}
          settingsNotKept={settingsNotKept}
          onDismissSettingsNotKept={() => setOmittedForm(null)}
          startDiagnostic={startDiagnostic}
          modelRequired={launchConfig.modelRequired}
          sessionModelExcluded={launchConfig.sessionModelExcluded}
          providerRequired={providerRequired}
          noDefaultModel={launchConfig.noDefaultModel}
          hostCatalogErrorText={hostCatalogs.hostCatalogErrorText}
          onRetryHostCatalogs={hostCatalogs.retryHostCatalogs}
          toasts={toasts}
        />

        {onboarding.connectingProvider !== null && onboarding.providerSetupIsLocal && (
          <ConnectProviderDialogBoundary
            key={onboarding.dialogChunkVersion}
            onRetry={onboarding.retryProviderDialog}
            reloadAvailable={onboarding.dialogReloadAvailable}
            onClose={onboarding.closeProviderSetup}
          >
            <Suspense
              fallback={
                <Dialog open onClose={onboarding.closeProviderSetup} title="Connect provider">
                  <Loader label="Loading…" />
                </Dialog>
              }
            >
              <ProviderDialog onClose={onboarding.closeProviderSetup} onConnected={onboarding.providerConnected} />
            </Suspense>
          </ConnectProviderDialogBoundary>
        )}

        <div className={CLASS.mobileConfig} data-testid="spawn-mobile-config">
          <MobileSettingRows
            harness={harness || "evener"}
            harnessOptions={hostCatalogs.harnessOptions}
            onHarnessChange={(next) => hostCatalogs.chooseHarness(draft, next)}
            cwd={cwd}
            onCwdChange={changeWorkingDirectory}
            complete={pathActions.complete}
            validatePath={pathActions.validatePath}
            createDirectory={pathActions.createDirectory}
            listRecents={pathActions.listRecents}
            fallbackDir={pathActions.pickerFallbackDir}
            onCwdPanelClose={pathActions.commitLastWorkingDir}
            branch={hostTarget.branch}
            hostOptions={hostTarget.showHostPicker ? hostTarget.displaySources : []}
            hostValue={hostTarget.displayHostChoice}
            hostLabel={hostTarget.displayHostLabel}
            connectingHosts={hostTarget.connectingHosts}
            onHostSelect={hostTarget.selectHost}
            onHostConnect={hostTarget.connectHost}
            onConnectHost={hostTarget.openHostsSettings}
            accessMode={accessMode}
            accessOptions={nativeSettings || launchConfig.acpConfinement ? launchConfig.accessOptions : []}
            effectiveAccessLabel={launchConfig.accessValue}
            advancedAccessOverride={launchConfig.advancedSandboxOverride}
            onAccessChange={launchConfig.changeAccessMode}
            pluginPreview={pluginPreview.state}
            pluginSelection={pluginSelection}
            pluginsSupported={pluginSelectionSupported}
            onPluginSelectionChange={handlePluginSelectionChange}
            onPluginRetry={pluginPreview.retry}
          />
        </div>

        <SpawnDesktopRows
          draft={draft}
          busy={busy}
          showHostPicker={hostTarget.showHostPicker}
          displaySources={hostTarget.displaySources}
          displayHostChoice={hostTarget.displayHostChoice}
          displayHostLabel={hostTarget.displayHostLabel}
          connectingHosts={hostTarget.connectingHosts}
          onHostSelect={hostTarget.selectHost}
          onHostConnect={hostTarget.connectHost}
          onOpenHostsSettings={hostTarget.openHostsSettings}
          cwd={cwd}
          cwdText={cwdText}
          branch={hostTarget.branch}
          pickerFallbackDir={pathActions.pickerFallbackDir}
          complete={pathActions.complete}
          listRecents={pathActions.listRecents}
          validatePath={pathActions.validatePath}
          createDirectory={pathActions.createDirectory}
          onChangeWorkingDirectory={changeWorkingDirectory}
          onCommitLastWorkingDir={pathActions.commitLastWorkingDir}
          nativeSettings={nativeSettings}
          acpConfinement={launchConfig.acpConfinement}
          accessState={launchConfig.accessState}
          effectiveSandbox={launchConfig.effectiveSandbox}
          effectiveAccessValue={launchConfig.effectiveAccess?.value}
          advancedSandboxOverride={launchConfig.advancedSandboxOverride}
          accessValue={launchConfig.accessValue}
          accessMode={accessMode}
          accessOptions={launchConfig.accessOptions}
          accessNote={launchConfig.accessNote}
          onAccessChange={launchConfig.changeAccessMode}
          pluginSelectionSupported={pluginSelectionSupported}
          previewResponse={previewResponse}
          pluginPreviewState={pluginPreview.state}
          configuredPluginNames={configuredPluginNames}
          pluginSelection={pluginSelection}
          onPluginSelectionChange={handlePluginSelectionChange}
          onPluginRetry={pluginPreview.retry}
          schemaOptions={hostCatalogs.schemaOptions}
          setAdvancedOverrides={setAdvancedOverrides}
          advancedValues={advancedValues}
          onAdvancedValuesChange={modelCatalog.handleAdvancedValuesChange}
          advancedErrors={advancedErrors}
          setAdvancedErrors={setAdvancedErrors}
          readAdvancedValues={readAdvancedValues}
          resolveConfig={launchConfig.resolveConfig}
          loadCatalog={modelCatalog.loadCatalog}
          advancedSummary={advancedSummary}
          resolvedDefaults={launchConfig.resolvedDefaults}
          sandboxOverride={launchConfig.sandboxOverride}
          harness={harness}
          harnessOptions={hostCatalogs.harnessOptions}
          onChooseHarness={hostCatalogs.chooseHarness}
          usesEvenerModels={usesEvenerModels}
          providerInstancesSettled={providerInstancesSettled}
          providerInstances={providerSetup.instances}
          availableProviders={providerSetup.availableProviders}
          catalogModels={modelCatalog.scopedModelCatalog?.models ?? []}
          writesRefused={providerSetup.writesRefused}
          sessionInstances={sessionInstances}
          submittedSource={submittedSource}
          onSessionInstanceChange={(name, enabled) =>
            setSessionInstances(updateSessionInstance(sessionInstances, submittedSource, name, enabled))
          }
          manager={manager}
          projectManager={projectManager}
          onChooseManager={chooseManager}
        />

        {usesEvenerModels && providerSetup.status === "loading" && <Loader label="Checking provider access" />}
        {!hasSession && (
          <div className={CLASS.chordHints} data-testid="spawn-chord-hints">
            <ShortcutList layout="inline" items={CHORD_HINTS} />
          </div>
        )}
      </div>

      <ConfirmDialog
        open={focused && submission.createDialogPath !== null}
        title="Create directory?"
        confirmLabel="Create & start"
        destructive={false}
        busy={busy}
        onConfirm={() => void submission.handleCreateConfirm()}
        onCancel={submission.closeCreateDialog}
      >
        The directory {submission.createDialogPath} doesn't exist yet. Create it and start the session?
      </ConfirmDialog>
    </PaneScaffold>
  );
}
