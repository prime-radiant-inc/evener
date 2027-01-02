import type {
  AdvancedValues,
  InstanceEntry,
  LaunchConfigLayer,
  LaunchConfigResolved,
  LaunchOption,
  PathValidation,
  PluginPreviewResponse,
  PluginSelectionState,
  ProviderDescriptor,
  ScopedReadState,
} from "@evener/appwire-client";
import { type Dispatch, type SetStateAction, useRef, useState } from "react";
import { flushSync } from "react-dom";
import {
  Button,
  Chevron,
  DirectoryPicker,
  Disclosure,
  FormRow,
  type ModelCatalog,
  RadioGroup,
  Select,
  useFocusRehome,
} from "../../widgets";
import { AdvancedOptions } from "./AdvancedOptions";
import type { SessionInstanceSelection } from "./instanceAvailability";
import { PluginSelectionPanel } from "./PluginSelectionPanel";
import { SessionInstanceList } from "./SessionInstanceList";
import { type SpawnHostOption, SpawnHostSelection } from "./SpawnHostSelection";
import { CLASS } from "./spawnClasses";
import type { SpawnDraft } from "./spawnDrafts";
import { managerRoleChoice, pluginCountSummary, splitDirectoryPath } from "./spawnFormModel";

export interface SpawnDesktopRowsProps {
  draft: SpawnDraft;
  busy: boolean;
  showHostPicker: boolean;
  displaySources: SpawnHostOption[];
  displayHostChoice: string;
  displayHostLabel: string;
  connectingHosts: ReadonlySet<string>;
  onHostSelect: (id: string) => void;
  onHostConnect: (host: string) => void;
  onOpenHostsSettings: () => void;
  cwd: string;
  cwdText: string;
  branch: string;
  pickerFallbackDir: string;
  complete: (prefix: string, includeFiles: boolean) => Promise<string[]>;
  listRecents: () => Promise<string[]>;
  validatePath: (path: string, kind: string) => Promise<PathValidation>;
  createDirectory: (path: string) => Promise<void>;
  onChangeWorkingDirectory: (path: string) => void;
  onCommitLastWorkingDir: (path: string) => void;
  nativeSettings: boolean;
  acpConfinement: boolean;
  accessState: "pending" | "ready" | "error" | "no-directory";
  effectiveSandbox: string;
  effectiveAccessValue: string | undefined;
  advancedSandboxOverride: boolean;
  accessValue: string;
  accessMode: string;
  accessOptions: { value: string; label: string }[];
  accessNote: string;
  onAccessChange: (value: string) => void;
  pluginSelectionSupported: boolean;
  previewResponse: PluginPreviewResponse | null;
  pluginPreviewState: ScopedReadState<PluginPreviewResponse>;
  configuredPluginNames: string[];
  pluginSelection: PluginSelectionState;
  onPluginSelectionChange: (next: PluginSelectionState) => void;
  onPluginRetry: () => void;
  schemaOptions: LaunchOption[];
  setAdvancedOverrides: (next: LaunchConfigLayer) => void;
  advancedValues: AdvancedValues;
  onAdvancedValuesChange: (next: AdvancedValues) => void;
  advancedErrors: Record<string, string>;
  setAdvancedErrors: Dispatch<SetStateAction<Record<string, string>>>;
  readAdvancedValues: () => AdvancedValues;
  resolveConfig: (overrides: LaunchConfigLayer) => Promise<LaunchConfigResolved>;
  loadCatalog: (refresh?: boolean) => Promise<ModelCatalog>;
  advancedSummary: string | null;
  resolvedDefaults: LaunchConfigLayer | null;
  sandboxOverride: string | undefined;
  harness: string;
  harnessOptions: { value: string; label: string }[];
  onChooseHarness: (target: SpawnDraft, next: string) => void;
  usesEvenerModels: boolean;
  providerInstancesSettled: boolean;
  providerInstances: InstanceEntry[];
  availableProviders: ProviderDescriptor[];
  catalogModels: ModelCatalog["models"];
  writesRefused: boolean;
  sessionInstances: SessionInstanceSelection | null;
  submittedSource: string;
  onSessionInstanceChange: (name: string, enabled: boolean) => void;
  manager: boolean;
  projectManager: boolean;
  onChooseManager: (next: string) => void;
}

export function SpawnDesktopRows({
  draft,
  busy,
  showHostPicker,
  displaySources,
  displayHostChoice,
  displayHostLabel,
  connectingHosts,
  onHostSelect,
  onHostConnect,
  onOpenHostsSettings,
  cwd,
  cwdText,
  branch,
  pickerFallbackDir,
  complete,
  listRecents,
  validatePath,
  createDirectory,
  onChangeWorkingDirectory,
  onCommitLastWorkingDir,
  nativeSettings,
  acpConfinement,
  accessState,
  effectiveSandbox,
  effectiveAccessValue,
  advancedSandboxOverride,
  accessValue,
  accessMode,
  accessOptions,
  accessNote,
  onAccessChange,
  pluginSelectionSupported,
  previewResponse,
  pluginPreviewState,
  configuredPluginNames,
  pluginSelection,
  onPluginSelectionChange,
  onPluginRetry,
  schemaOptions,
  setAdvancedOverrides,
  advancedValues,
  onAdvancedValuesChange,
  advancedErrors,
  setAdvancedErrors,
  readAdvancedValues,
  resolveConfig,
  loadCatalog,
  advancedSummary,
  resolvedDefaults,
  sandboxOverride,
  harness,
  harnessOptions,
  onChooseHarness,
  usesEvenerModels,
  providerInstancesSettled,
  providerInstances,
  availableProviders,
  catalogModels,
  writesRefused,
  sessionInstances,
  submittedSource,
  onSessionInstanceChange,
  manager,
  projectManager,
  onChooseManager,
}: SpawnDesktopRowsProps) {
  const [hostPickerOpen, setHostPickerOpen] = useState(false);
  // Choosing a host closes the disclosure and unmounts the row that held the
  // keyboard. Keep focus on the Host summary instead of dropping it to <body>.
  const hostDisclosureRef = useRef<HTMLDivElement | null>(null);
  useFocusRehome(hostDisclosureRef);

  const [advancedOpen, setAdvancedOpen] = useState(false);
  const advancedOwnerRef = useRef<HTMLDivElement>(null);
  const [cwdPickerOpen, setCwdPickerOpen] = useState(false);
  const cwdTriggerRef = useRef<HTMLButtonElement | null>(null);
  const [accessOpen, setAccessOpen] = useState(false);
  const accessRowRef = useRef<HTMLDivElement | null>(null);

  // The directory row IS the picker's trigger: one click opens the shared
  // dialog. Closing returns the keyboard to the row, because the dialog owns
  // focus while it is open.
  function closeCwdPicker(): void {
    setCwdPickerOpen(false);
    cwdTriggerRef.current?.focus();
  }

  // Opening the access row lands the keyboard on the select it exists to
  // change; closing it returns the keyboard to the row, because the select is
  // unmounted with the body.
  function setAccessRowOpen(open: boolean): void {
    flushSync(() => setAccessOpen(open));
    queueMicrotask(() => {
      const row = accessRowRef.current;
      if (row === null) return;
      const target = open ? row.querySelector<HTMLElement>("#spawn-access") : row.querySelector<HTMLElement>("summary");
      target?.focus();
    });
  }

  // An Advanced sandbox override owns the effective access, so the access
  // row's note offers this jump instead of pretending its own select governs.
  function focusAccessOwner(): void {
    const owner = advancedOwnerRef.current;
    if (owner === null) return;
    flushSync(() => {
      setAccessOpen(false);
      setAdvancedOpen(true);
    });
    queueMicrotask(() => {
      const field = owner.querySelector<HTMLElement>('[data-launch-field="sandbox"]');
      const selected = field?.querySelector<HTMLElement>('[role="radio"][aria-checked="true"]');
      const firstEnabled = field?.querySelector<HTMLElement>(
        'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"]):not([aria-disabled="true"])',
      );
      (selected ?? firstEnabled)?.focus();
    });
  }

  const cwdSplit = cwd ? splitDirectoryPath(cwd) : null;

  return (
    /* The settings the launch starts from, as quiet disclosure rows in
       one hairline-divided list. The host row leads because the folder
       list, recents, and validation all come from the selected machine. */
    <div className={CLASS.quietRows}>
      {showHostPicker && (
        <div
          className={`${CLASS.desktopOnly} ${CLASS.quietRow}`}
          data-testid="spawn-host-desktop"
          ref={hostDisclosureRef}
        >
          <Disclosure
            open={hostPickerOpen}
            onOpenChange={setHostPickerOpen}
            data-testid="spawn-host-disclosure"
            disabled={busy}
            summary={
              <div className={CLASS.quietSummary} data-testid="spawn-host-summary">
                <strong>Host</strong>
                <span className={CLASS.quietSummaryValue} data-testid="spawn-host-value">
                  {displayHostLabel}
                </span>
              </div>
            }
          >
            <SpawnHostSelection
              options={displaySources}
              value={displayHostChoice}
              connecting={connectingHosts}
              onSelect={(id) => {
                setHostPickerOpen(false);
                onHostSelect(id);
              }}
              onConnect={onHostConnect}
              onConnectHost={() => {
                setHostPickerOpen(false);
                onOpenHostsSettings();
              }}
            />
          </Disclosure>
        </div>
      )}
      <div className={`${CLASS.desktopOnly} ${CLASS.quietRow}`} data-testid="spawn-cwd-desktop">
        <Button
          ref={cwdTriggerRef}
          id="spawn-cwd"
          type="button"
          variant="quiet"
          size="xs"
          block
          wrap
          data-testid="spawn-cwd-trigger"
          aria-haspopup="dialog"
          aria-expanded={cwdPickerOpen}
          aria-label={`Directory: ${cwdText}${branch !== "" ? `, branch ${branch}` : ""} — browse`}
          onClick={() => setCwdPickerOpen(true)}
        >
          <span className={`${CLASS.quietSummary} ${CLASS.quietButtonSummary}`}>
            <strong>Directory</strong>
            <span className={CLASS.dirValue}>
              <span
                className={cwd ? CLASS.dirPath : undefined}
                data-testid="spawn-cwd-value"
                data-state={cwd ? "chosen" : "unset"}
                title={cwd}
              >
                {cwdSplit !== null ? (
                  <>
                    <span className={CLASS.dirParent}>{cwdSplit[0]}</span>
                    <span className={CLASS.dirLeaf}>{cwdSplit[1]}</span>
                  </>
                ) : (
                  cwdText
                )}
              </span>
              {/* Git info is a property of that directory (HEAD there), so
                  it suffixes the directory value inline in parentheses. */}
              {branch !== "" && (
                <span className={CLASS.branchGroup}>
                  <span className={CLASS.branchParen} aria-hidden="true">
                    (
                  </span>
                  <span className={CLASS.branch} data-testid="spawn-branch">
                    {branch}
                  </span>
                  <span className={CLASS.branchParen} aria-hidden="true">
                    )
                  </span>
                </span>
              )}
            </span>
            <span className={`${CLASS.quietSummaryAction} ${CLASS.rowChevron}`} aria-hidden="true">
              <Chevron direction="right" />
            </span>
          </span>
        </Button>
        {cwdPickerOpen && (
          <DirectoryPicker
            key={cwd}
            value={cwd}
            fallbackDir={pickerFallbackDir}
            complete={complete}
            listRecents={listRecents}
            validatePath={validatePath}
            createDirectory={createDirectory}
            onPick={(path) => {
              onChangeWorkingDirectory(path);
              onCommitLastWorkingDir(path);
              closeCwdPicker();
            }}
            onClose={closeCwdPicker}
          />
        )}
      </div>
      {/* A live region: a changed access mode re-announces what the
          session will be allowed to do. */}
      <div
        className={`${CLASS.desktopOnly} ${CLASS.quietRow}`}
        data-testid="spawn-effective-access"
        hidden={!(nativeSettings || acpConfinement)}
        data-state={accessState}
        data-sandbox={accessState === "ready" ? effectiveSandbox : undefined}
        data-access={accessState === "ready" ? (effectiveAccessValue ?? effectiveSandbox) : undefined}
        data-source={advancedSandboxOverride ? "advanced" : "access"}
        ref={accessRowRef}
      >
        <Disclosure
          open={accessOpen}
          onOpenChange={setAccessRowOpen}
          data-testid="spawn-access-disclosure"
          summary={
            <div className={CLASS.quietSummary} data-testid="spawn-access-summary">
              <strong>Access</strong>
              <span className={CLASS.quietSummaryValue} role="status" data-testid="spawn-access-value">
                {accessValue}
              </span>
            </div>
          }
        >
          <FormRow label="Access mode" htmlFor="spawn-access">
            <Select
              id="spawn-access"
              value={accessMode}
              onChange={(e) => onAccessChange(e.target.value)}
              options={accessOptions}
            />
          </FormRow>
          <p className={CLASS.accessNote} data-testid="spawn-access-note">
            {accessNote}
          </p>
          {acpConfinement ? (
            <Button
              variant="quiet"
              size="xs"
              type="button"
              data-testid="spawn-access-clear"
              onClick={() => onAccessChange("")}
            >
              Clear the restriction
            </Button>
          ) : (
            advancedSandboxOverride && (
              <Button variant="quiet" size="xs" type="button" onClick={focusAccessOwner}>
                Change in Advanced
              </Button>
            )
          )}
        </Disclosure>
      </div>
      {pluginSelectionSupported && (
        <div className={`${CLASS.desktopOnly} ${CLASS.quietRow}`} data-testid="spawn-plugin-desktop">
          {previewResponse === null && (
            <div
              className={CLASS.quietSummary}
              data-testid="spawn-plugin-summary"
              data-state={pluginPreviewState.status}
              role="status"
            >
              <strong>Plugins</strong>
              {pluginPreviewState.status === "loading" && (
                <span className={CLASS.quietSummaryValue}>Inspecting plugins…</span>
              )}
              {pluginPreviewState.status === "error" && (
                <>
                  <span className={CLASS.quietSummaryValue} title={pluginPreviewState.message}>
                    Couldn't inspect plugins: {pluginPreviewState.message}
                  </span>
                  <div className={CLASS.quietSummaryAction}>
                    <Button variant="quiet" size="sm" type="button" onClick={onPluginRetry}>
                      Retry
                    </Button>
                  </div>
                </>
              )}
            </div>
          )}
          {previewResponse !== null && (
            <Disclosure
              id="spawn-plugin-selection"
              data-testid="spawn-plugin-disclosure"
              summary={
                <div
                  className={CLASS.quietSummary}
                  data-testid="spawn-plugin-summary"
                  data-state={pluginPreviewState.status}
                >
                  <strong>Plugins</strong>
                  <span
                    className={CLASS.quietSummaryValue}
                    data-testid="spawn-plugin-value"
                    title={configuredPluginNames.length > 0 ? configuredPluginNames.join(", ") : undefined}
                  >
                    {pluginCountSummary(configuredPluginNames.length, previewResponse.plugins.length)}
                  </span>
                </div>
              }
            >
              <PluginSelectionPanel
                preview={previewResponse}
                selection={pluginSelection}
                removeOnly={pluginPreviewState.status === "error"}
                onSelectionChange={onPluginSelectionChange}
                onRetry={onPluginRetry}
              />
            </Disclosure>
          )}
        </div>
      )}
      <div ref={advancedOwnerRef} className={CLASS.quietRow}>
        <AdvancedOptions
          createDirectory={createDirectory}
          options={nativeSettings ? schemaOptions : []}
          onOverridesChange={setAdvancedOverrides}
          values={advancedValues}
          onValuesChange={onAdvancedValuesChange}
          errors={advancedErrors}
          onErrorsChange={setAdvancedErrors}
          readValues={readAdvancedValues}
          draftId={draft}
          open={advancedOpen}
          onOpenChange={setAdvancedOpen}
          validatePath={validatePath}
          resolveConfig={nativeSettings ? resolveConfig : undefined}
          loadCatalog={loadCatalog}
          complete={complete}
          summary={
            <div className={CLASS.quietSummary} data-testid="spawn-advanced-summary">
              <strong>Advanced</strong>
              <span className={CLASS.quietSummaryValue} data-testid="spawn-advanced-value">
                {advancedSummary}
              </span>
            </div>
          }
          resolvedDefaults={
            sandboxOverride ? { ...resolvedDefaults, sandbox: undefined } : (resolvedDefaults ?? undefined)
          }
        >
          <div className={CLASS.desktopOnly}>
            <FormRow label="Harness" htmlFor="spawn-harness">
              <Select
                id="spawn-harness"
                value={harness || "evener"}
                onChange={(e) => onChooseHarness(draft, e.target.value)}
                options={harnessOptions}
              />
            </FormRow>
          </div>
          {usesEvenerModels && providerInstancesSettled && providerInstances.length > 0 && (
            <SessionInstanceList
              instances={providerInstances}
              availableProviders={availableProviders}
              catalogModels={catalogModels}
              writesRefused={writesRefused}
              selection={sessionInstances}
              source={submittedSource}
              onChange={onSessionInstanceChange}
            />
          )}
          {nativeSettings && (
            <div className={CLASS.managerRole} data-testid="spawn-manager-role">
              <RadioGroup
                label="Manager"
                value={managerRoleChoice(manager, projectManager)}
                options={[
                  { value: "off", label: "Off" },
                  { value: "all", label: "All projects" },
                  { value: "project", label: "This project only" },
                ]}
                onChange={onChooseManager}
              />
            </div>
          )}
        </AdvancedOptions>
      </div>
    </div>
  );
}
