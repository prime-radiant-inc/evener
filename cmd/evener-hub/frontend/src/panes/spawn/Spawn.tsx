// Session creation leads with the task: the question, then the prompt card.
// The working directory and effective access summarize beneath it, and the
// less frequently changed launch settings follow as disclosure rows. The
// directory picker commits once, so browsing does not churn
// directory-dependent configuration.

import type {
  HarnessConfigOption,
  HarnessDescriptor,
  LaunchConfigLayer,
  LaunchOption,
  ModelListResponse,
} from "@evener/appwire-client";
import {
  type AdvancedValues,
  attachmentMarkerKey,
  attachmentMarkerRanges,
  collectAdvancedOverrides,
  errorText,
  FALLBACK_EFFORT_LEVELS,
  friendlyLaunchErrorMessage,
  harnessDiagnosticOf,
  harnessSupportsPluginSelection,
  harnessUsesEvenerModels,
  hostRequest,
  isLocalHost,
  matchBuiltinInvocation,
  mergeSlashCommands,
  type PathValidation,
  type PluginSelectionState,
  parseSlashToken,
  perLaunchEvenerOptions,
  pluginSelectionIssues,
  reconcilePluginSelection,
  resolveScalars,
  schemaPathKind,
  selectedPluginNames,
  slashCommandInvocation,
  stripMarkerAt,
  type TextSplice,
  withPluginSelection,
} from "@evener/appwire-client";
import { HydrationError } from "@evener/appwire-client/state/mutation";
import { type JSX, memo, Suspense, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import { useStore } from "zustand";
import { useClient } from "../../shell/clientContext";
import { resolveHeadBranch } from "../../shell/gitLocation";
import { tellIPhoneHost, useIPhoneShare } from "../../shell/iPhoneHost";
import { CHORD_HINTS } from "../../shell/palette/helpRows";
import { usePaneDocument } from "../../shell/paneDocument";
import type { PaneProps } from "../../shell/paneRegistry";
import { navigate, paneToURL } from "../../shell/routing";
import { useMountAutofocus } from "../../shell/useMountAutofocus";
import { useVisibleInterval } from "../../shell/useVisibleInterval";
import { useHasSessionPane } from "../../shell/workspace";
import { useConnectionStore } from "../../stores/connection";
import { useExtensionsStore } from "../../stores/extensions";
import { withLaunchConfig } from "../../stores/launchConfig";
import { selectDisplaySources, selectSources } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import { createSecureUUID } from "../../stores/secureUUID";
import {
  Button,
  Chevron,
  CloseIcon,
  ConfirmDialog,
  chordLabel,
  Dialog,
  DirectoryPicker,
  Disclosure,
  Dropzone,
  FormRow,
  IconButton,
  InlineNotice,
  Loader,
  type ModelCatalog,
  type ModelCatalogEntry,
  PaneScaffold,
  PromptCard,
  Select,
  SendIcon,
  ShortcutList,
  Switch,
  Tooltip,
  useFocusRehome,
  useToasts,
} from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { modelListToCatalog } from "../../widgets/modelCatalog/catalogClient";
import { mergeCatalogEntry, mergeCatalogSnapshot } from "../../widgets/modelCatalog/scopedCatalog";
import { HarnessDiagnosticNotice } from "../harness/HarnessDiagnosticNotice";
import { ModelSwitchTrigger } from "../session/chrome/ModelSwitchTrigger";
import { ReasoningEffortControl } from "../session/chrome/ReasoningEffortControl";
import { AttachmentTile } from "../session/composer/AttachmentTile";
import { AttachControl } from "../session/composer/attachments/AttachControl";
import { filesFromClipboard } from "../session/composer/attachments/clipboard";
import { ImagePickerInput } from "../session/composer/attachments/ImagePickerInput";
import {
  carriesBytes,
  stagedIdsOf,
  type TextEditor,
  useAttachments,
} from "../session/composer/attachments/useAttachments";
import { FileCompletionMenu } from "../session/composer/FileCompletionMenu";
import { SkillEditor, type SkillEditorHandle, type SkillEditorValue } from "../session/composer/SkillEditor";
import { SlashCompletionMenu } from "../session/composer/SlashCompletionMenu";
import { maskSkillAtoms } from "../session/composer/skillDocument";
import { UnbackedAttachmentNotice } from "../session/composer/UnbackedAttachmentNotice";
import { resolveCompletionTokens, useFileCompletion } from "../session/composer/useFileCompletion";
import { useSlashCompletion } from "../session/composer/useSlashCompletion";
import {
  ConnectProviderDialogBoundary,
  useConnectProviderDialogChunk,
} from "../settings/sections/credentials/ConnectProviderDialogBoundary";
import { AdvancedOptions } from "./AdvancedOptions";
import {
  ACCESS_MODE_OPTIONS,
  accessModeDefaultLabel,
  accessModeDescription,
  accessModeForSandbox,
  heldConfinement,
  mergeAccessModeSandbox,
} from "./accessMode";
import {
  filterSessionModels,
  resolveSessionLaunchModel,
  sessionDefaultOptedIn,
  sessionHasDraftExclusions,
  sessionPrimaryInstance,
  sessionProviderEnabled,
  sessionQualifyFastCheapModel,
  updateSessionInstance,
} from "./instanceAvailability";
import { MobileSettingRows } from "./MobileSettingRows";
import { PluginSelectionPanel } from "./PluginSelectionPanel";
import { preflightDir } from "./preflight";
import { SessionInstanceList } from "./SessionInstanceList";
import { SpawnHostSelection } from "./SpawnHostSelection";
import styles from "./spawn.module.css";
import {
  getGlobalLastWorkingDir,
  modelValidityAgainstList,
  saveDefaults,
  setGlobalLastWorkingDir,
  sweepStaleModels,
} from "./spawnDefaults";
import { completeLaunch, holdsUnkeptSettings } from "./spawnDraftStorage";
import {
  applySpawnURL,
  carryPendingShare,
  controllerDefaultDirectory,
  holdDraftSaving,
  markModelChoice,
  namesUnansweredStart,
  prepareShareAppend,
  reseedSpawnDirectory,
  resumeDraftSaving,
  retargetSpawnDraft,
  type SpawnDraft,
  savedFormHoldsShare,
  selectSpawnDirectory,
  setDraftField,
  settleStartedForm,
  shareIsPlaced,
  spawnDraftsStore,
  startFormKey,
  updateSpawnPrompt,
  useDraftField,
  withoutPlacedShares,
} from "./spawnDrafts";
import {
  catalogEffortLevels,
  resolveSpawnBuiltinLaunch,
  type SpawnLaunchScalars,
  slashEffortValidationModel,
  spawnBuiltinBlockMessage,
} from "./spawnLaunch";
import { PRE_SESSION_BUILTIN_IDS, runSpawnBuiltinAfterStart, spawnBuiltinCommands } from "./spawnSlashMenu";
import {
  classifyStartFailure,
  formatStartFailureToast,
  type SpawnRequest,
  type StartFailureContext,
  spawnRequestFingerprint,
  splitSpawnRequest,
  startThread,
} from "./startThread";
import { usePluginPreview } from "./usePluginPreview";
import { useProviderSetup } from "./useProviderSetup";
import { useSpawnSlashCatalog } from "./useSpawnSlashCatalog";

// Below-the-fold dialog: mounted only after the user clicks "Connect
// provider" (connectingProvider state), never on first paint. The chunk -
// the dialog plus its instance-credential editors (instanceDialogs,
// oauthDialogs, oauthFlow) - stays out of the spawn pane's initial bundle
// and loads on first open.
//
// A rejected chunk lands on ConnectProviderDialogBoundary from
// settings/sections/credentials/ConnectProviderDialogBoundary, scoped
// to the dialog so the lazy() rethrow does not bubble into this pane's own
// workspace-failure boundary. The Suspense fallback is a real dialog reading
// "Loading…": a null fallback would leave the click that opened the dialog
// with no visible response while the chunk fetches, and the boundary renders
// the same Dialog shell on failure so pending and failure share one frame.

// No route params: /new resolves to spawn with an empty param object; the
// ?dir=/?prompt= prefill is read from window.location.search, not params.
export type SpawnPaneParams = Record<string, never>;

/** One provider-setup attempt's originating state. The completion may act only
 * while this object is still the current attempt, which a draft/host/harness
 * change, a remount or a newer attempt revokes. The generation is monotonic so
 * a late result can never be mistaken for a newer flow. */
interface ProviderCompletionAttempt {
  draft: SpawnDraft;
  source: string;
  harness: string;
  cwd: string;
  modelChoiceRevision: number;
  generation: number;
}

/** A launch resolution computed synchronously for a pending start, so the
 * decision does not wait for the draft preview state to commit. */
type LaunchResolution = { status: "ready"; effective: LaunchConfigLayer } | { status: "error"; effective: null };

// How long the working-directory field must be quiet before the pane reloads
// the model catalog behind the Effort ladder. Long enough to collapse a typed
// path into one load, short enough that the ladder is right by the time anyone
// opens the select.
const CATALOG_SETTLE_MS = 250;

// CONNECT_ATTACH_TIMEOUT_MS bounds the Connect action's `evener/host/attach`
// RPC. The AppWire client's default request timeout is 30s
// (DEFAULT_REQUEST_TIMEOUT_MS in appwire-client/typescript/client.ts), but the
// Ensure seam behind the handler runs sequential bounded phases far beyond
// that: up to three deployLimit phases (deploy + restart + launch-contract
// refresh, 10 minutes each — deployLimit in
// cmd/evener-hub/internal/sshconn/manager.go), up to three attemptLimit phases
// (preflight, running-hub probe, hub-presence probe; 70s by default: 4x10s
// connect + 30s init), and the attach handshake itself (initTimeout, 30s) —
// about 34 minutes worst case. 35 minutes clears that server bound with
// headroom, the same shape as hubUpdate's APPLY_TIMEOUT_MS over its server
// bound: a slow but valid deploy resolves instead of failing the toast at 30s
// while the server-side attach still succeeds. There is no attach-status RPC
// to poll instead (adding one would touch the router catalog), so the explicit
// long timeout is the whole fix.
export const CONNECT_ATTACH_TIMEOUT_MS = 35 * 60_000;

const CLASS = {
  form: requireClass(styles.form, "spawn.module.css", "form"),
  startReason: requireClass(styles.startReason, "spawn.module.css", "startReason"),
  chordHints: requireClass(styles.chordHints, "spawn.module.css", "chordHints"),
  dirValue: requireClass(styles.dirValue, "spawn.module.css", "dirValue"),
  dirPath: requireClass(styles.dirPath, "spawn.module.css", "dirPath"),
  dirParent: requireClass(styles.dirParent, "spawn.module.css", "dirParent"),
  dirLeaf: requireClass(styles.dirLeaf, "spawn.module.css", "dirLeaf"),
  branchGroup: requireClass(styles.branchGroup, "spawn.module.css", "branchGroup"),
  branchParen: requireClass(styles.branchParen, "spawn.module.css", "branchParen"),
  branch: requireClass(styles.branch, "spawn.module.css", "branch"),
  accessNote: requireClass(styles.accessNote, "spawn.module.css", "accessNote"),
  quietRows: requireClass(styles.quietRows, "spawn.module.css", "quietRows"),
  quietRow: requireClass(styles.quietRow, "spawn.module.css", "quietRow"),
  desktopOnly: requireClass(styles.desktopOnly, "spawn.module.css", "desktopOnly"),
  quietSummary: requireClass(styles.quietSummary, "spawn.module.css", "quietSummary"),
  quietSummaryValue: requireClass(styles.quietSummaryValue, "spawn.module.css", "quietSummaryValue"),
  quietButtonSummary: requireClass(styles.quietButtonSummary, "spawn.module.css", "quietButtonSummary"),
  rowChevron: requireClass(styles.rowChevron, "spawn.module.css", "rowChevron"),
  quietSummaryAction: requireClass(styles.quietSummaryAction, "spawn.module.css", "quietSummaryAction"),
  attachments: requireClass(styles.attachments, "spawn.module.css", "attachments"),
  leading: requireClass(styles.leading, "spawn.module.css", "leading"),
  modelTrigger: requireClass(styles.modelTrigger, "spawn.module.css", "modelTrigger"),
  mobileConfig: requireClass(styles.mobileConfig, "spawn.module.css", "mobileConfig"),
  promptIntro: requireClass(styles.promptIntro, "spawn.module.css", "promptIntro"),
  promptHeading: requireClass(styles.promptHeading, "spawn.module.css", "promptHeading"),
  promptAnchor: requireClass(styles.promptAnchor, "spawn.module.css", "promptAnchor"),
  submitLabel: requireClass(styles.submitLabel, "spawn.module.css", "submitLabel"),
};

function splitDirectoryPath(path: string): [string, string] | null {
  const trimmedEnd = path.length > 1 && path.endsWith("/") ? path.slice(0, -1) : path;
  const slash = trimmedEnd.lastIndexOf("/");
  if (slash < 0 || slash === trimmedEnd.length - 1) return null;
  return [path.slice(0, slash + 1), path.slice(slash + 1)];
}

// The one model slot in the composer's control row. Native models and an ACP
// harness's advertised options both render here, so the shared widget and the
// slot's placement cannot drift apart.
function ComposerModelSlot({
  state,
  label,
  value,
  loadCatalog,
  refreshKey,
  onPick,
  onOpenConnection,
}: {
  state: string;
  label: string;
  value: string;
  loadCatalog: (refresh?: boolean) => Promise<ModelCatalog>;
  refreshKey?: unknown;
  onPick: (entry: ModelCatalogEntry) => void;
  onOpenConnection?: () => void;
}) {
  return (
    <span className={CLASS.modelTrigger} data-testid="spawn-model-slot" data-state={state}>
      <ModelSwitchTrigger
        fill
        shrink
        label={label}
        value={value}
        loadCatalog={loadCatalog}
        refreshKey={refreshKey}
        onPick={onPick}
        onOpenConnection={onOpenConnection}
        data-testid="spawn-model-trigger"
        valueTestId="spawn-model-value"
      />
    </span>
  );
}

// The harness's offered values, with the selected value kept selectable even
// when the list omits it, so the row never shows a blank face.
function acpSelectValues(option: HarnessConfigOption, selected = option.currentValue) {
  const values = (option.values ?? []).map((value) => ({ value: value.value, label: value.label }));
  if (selected && !values.some((value) => value.value === selected)) {
    values.unshift({ value: selected, label: selected });
  }
  return values;
}

// ACP options are opaque value/label pairs rather than provider model ids. The
// shared ModelSwitchTrigger speaks the rich catalog shape, so present the
// harness's own list as a one-provider catalog: the provider names the harness
// the way it appears in Advanced, and the model keeps the raw option value the
// launch must send back. onPick reads entry.model, so a value is never parsed
// out of the qualified provider/model string.
function acpModelCatalog(option: HarnessConfigOption, provider: string, chosen: string): ModelCatalog {
  return modelListToCatalog({
    data: acpSelectValues(option, chosen).map((value) => ({
      provider,
      model: value.value,
      displayName: value.label,
    })),
  });
}

function pluginCountSummary(enabledCount: number, totalCount: number): string {
  if (enabledCount === 0 || totalCount === 0) return "None";
  if (enabledCount === totalCount) return `${enabledCount} enabled`;
  return `${enabledCount} of ${totalCount}`;
}

function advancedSummaryLabel(overrideCount: number, manager: boolean, customHarnessLabel: string | null): string {
  const parts: string[] = [];
  if (manager) parts.push("Manager");
  if (customHarnessLabel !== null) parts.push(customHarnessLabel);
  if (overrideCount > 0) parts.push(overrideCount === 1 ? "1 override" : `${overrideCount} overrides`);
  return parts.length > 0 ? parts.join(", ") : "Defaults";
}

// kata xgk8: the empty-value label Model shows when the hub has confirmed it
// has no default to fall back to - never "(default)", which reads exactly
// like Effort's own working default and invites a submit the daemon refuses
// ("model is required", app_threadlifecycle.go).
const MODEL_CHOOSE_LABEL = "Choose a model";

// StartingLoader owns the busy elapsed clock: it ticks its own `now` once a
// second while mounted and renders the SAME Loader the pane rendered inline
// (label "Starting", startedAt as stamped by the submit). Mounted only while
// `busy`, so the interval exists exactly as long as the old pane-level effect
// ran it - but a tick re-renders this leaf alone, never the whole pane.
const StartingLoader = memo(function StartingLoader({ startedAt }: { startedAt: number }): JSX.Element {
  const [now, setNow] = useState(() => Date.now());
  const ownerDocument = usePaneDocument();
  // The elapsed label is a rendering clock: a hidden tab is not reading it,
  // and the resume tick keeps the first visible frame's seconds exact. It
  // watches the spawn pane's own document, so a popout keeps counting.
  useVisibleInterval(() => setNow(Date.now()), 1000, true, ownerDocument);
  return <Loader label="Starting" startedAt={startedAt} now={now} />;
});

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
  const advancedOwnerRef = useRef<HTMLDivElement>(null);
  const [source, setSource] = useDraftField(draft, "source");
  const [manager, setManager] = useDraftField(draft, "manager");
  // The manifest carries every configured launch source (Component 06a). It is
  // empty until it loads, and in the common single-host case holds only
  // "local" - either way no picker renders, so the existing form is unchanged.
  //
  // Two views of it, deliberately. `sources` is the SETTLED list
  // and owns every decision: the launchable host below, the submitted source,
  // and the write-back; `displaySources` (below) is last-known data for DISPLAY
  // only, so a revalidation cannot make the picker vanish.
  const sources = useNavigationStore(selectSources);
  // A draft may name a host that is no longer launchable: removed from the
  // manifest while the draft lived, or still listed but offline (the hub keeps
  // offline sources in the manifest - only the online flag flips). Both fall
  // back to local rather than submitting a source the hub rejects with
  // "spawn source is not available". The fallback is written back into the
  // draft below so the picker's value and the submitted source never diverge: a
  // stale draft value would otherwise survive the fallback and, when the host
  // came back online, silently flip both the select and the launch target back
  // to it. Affirmatively settling on local cannot rewrite the stale value -
  // selecting "Local" fires no change event while the select already reads
  // local - so the draft, not the remembered host, must carry the choice.
  //
  // An EMPTY manifest is not that evidence.
  // `sources` is empty both while the manifest is in flight (and if its fetch
  // failed) and when the manifest genuinely lists nothing remote, so its
  // emptiness cannot decide the target: reading it as a fallback silently
  // converted a remote draft into a controller launch - the draft kept naming
  // its host while every discovery call and thread/start ran on this one. Until
  // the manifest has named its sources, the draft's own value is the last host
  // that was CONFIRMED (the picker writes it), so it stays the launch AND
  // discovery target until the manifest arrives to confirm or contradict it.
  // This is the same `sources.length > 0` gate component 06b's `submittedSource`
  // reads, so both branches agree on the wire value in every case.
  const chosenSource = sources.find((candidate) => candidate.id === source);
  // A form whose start has no answer yet does not fall back: the machine may have
  // made that session, and only the same request finds it again. Start waits for
  // the machine, or the person chooses another one.
  const keepsStart = useStore(draft.fields, (fields) => namesUnansweredStart(fields, draft.cwd));
  const startHostAway = sources.length > 0 && keepsStart && !isLocalHost(source) && !chosenSource?.online;
  const hostChoice = chosenSource?.online || startHostAway ? source : "local";
  // `sources` is empty both while the manifest loads (and if it never arrives)
  // and when it genuinely lists no remote host, so its emptiness is not
  // evidence the draft's host is gone. Until the manifest lists the sources,
  // the submission carries the draft's own value; only a settled manifest - the
  // same `sources.length > 0` gate the write-back below uses - can confirm the
  // fallback. Reading the loading window as a fallback would start the session
  // locally with no indication while the draft still names a remote host
  // (Component 06b review).
  const submittedSource = sources.length > 0 ? hostChoice : source;
  useEffect(() => {
    // Guarded on a loaded manifest: while the sources are still in flight
    // hostChoice is a provisional "local", and rewriting the draft then would
    // discard a persisted remote host that is merely still loading.
    if (sources.length > 0 && source !== hostChoice) {
      holdDraftSaving(draft);
      setSource(hostChoice);
    }
  }, [draft, sources.length, source, hostChoice, setSource]);

  // The explicit attach trigger (component 06's Connect action). A configured
  // host with no live channel is listed offline and its spawn option is
  // disabled, and every implicit path is attached-only by design (the snapshot
  // walk and the non-explicit thread/list fan-out skip an unattached source),
  // so nothing else the picker does can attach it. This is the one shipped
  // client that issues `evener/host/attach`, the browser-reachable method that
  // dials the host through the manager's Ensure seam. It is fire-and-forget:
  // the hub's attach event flips the manifest's online flag (and invalidates
  // navigation), so success needs no local bookkeeping beyond clearing the
  // pending marker; a failure is surfaced rather than leaving a dead row.
  const [connectingHosts, setConnectingHosts] = useState<ReadonlySet<string>>(() => new Set());
  // The in-flight guard is a ref, not the state above: setConnectingHosts is
  // asynchronous, so two activations in the same tick both read the pre-update
  // `connectingHosts` set and double-dial. The ref is mutated synchronously, so
  // the second activation sees the first one already in flight. The state stays
  // for rendering (the Connect button's disabled state and label).
  const connectingHostsRef = useRef<Set<string>>(new Set());
  const connectHost = useCallback(
    (host: string) => {
      if (isLocalHost(host) || connectingHostsRef.current.has(host)) return;
      connectingHostsRef.current.add(host);
      setConnectingHosts((current) => new Set(current).add(host));
      void client
        .request("evener/host/attach", { host }, { timeoutMs: CONNECT_ATTACH_TIMEOUT_MS })
        .catch((error: unknown) => {
          toasts.push("error", `Connect ${host} failed: ${friendlyLaunchErrorMessage(error)}`);
        })
        .finally(() => {
          connectingHostsRef.current.delete(host);
          setConnectingHosts((current) => {
            if (!current.has(host)) return current;
            const next = new Set(current);
            next.delete(host);
            return next;
          });
        });
    },
    [client, toasts],
  );

  // Every host-dependent discovery/validation call below is issued against
  // submittedSource (component 07b): remote hosts read models, harnesses,
  // launch config, paths, projects, the slash catalog, git HEAD, plugin
  // diagnostics, and provider instances through evener/host/request; "local"
  // keeps the plain call. submittedSource is the value the form submits as
  // ThreadStartParams.Source, so discovery describes the machine the launch
  // will use - including while the manifest is still settling, when the
  // draft already names the host.
  const [harness] = useDraftField(draft, "harness");
  const [harnesses, setHarnesses] = useState<HarnessDescriptor[]>([]);
  const [harnessesHostSettled, setHarnessesHostSettled] = useState<string | null>(null);
  const selectedHarness =
    harnessesHostSettled === submittedSource
      ? harnesses.find((candidate) => candidate.id === (harness || "evener"))
      : undefined;
  // A custom ID is opaque until this host describes it. Only legacy and
  // native runtimes take Evener launch settings; ACP takes plain text.
  const nativeSettings = selectedHarness ? selectedHarness.kind !== "acp" : harnessUsesEvenerModels(harness, []);
  // A text-only ACP harness takes only prompt text: new pasted or dropped
  // files are not staged. Attachments already in the draft stay visible and
  // removable, and Start still holds until they are removed.
  const acceptsAttachments = nativeSettings;
  const [acpConfigOptions, setAcpConfigOptions] = useState<HarnessConfigOption[]>([]);
  // Explicit choices live in the draft store, scoped to the host and harness so
  // compact-web pane unmounts preserve them; untouched rows are omitted so the
  // harness resolves its own defaults and discovery arriving mid-flight keeps
  // the retry fingerprint and clientMutationId stable.
  const [storedOptionChoices, setStoredOptionChoices] = useDraftField(draft, "harnessOptionChoices");
  const activeHarnessId = harness || "evener";
  const [storedStartDiagnostic] = useDraftField(draft, "startDiagnostic");
  const startDiagnostic =
    storedStartDiagnostic &&
    storedStartDiagnostic.source === submittedSource &&
    storedStartDiagnostic.harness === activeHarnessId
      ? storedStartDiagnostic
      : undefined;
  const harnessOptionChoices =
    storedOptionChoices &&
    storedOptionChoices.source === submittedSource &&
    storedOptionChoices.harness === activeHarnessId
      ? storedOptionChoices.values
      : {};
  const setHarnessOptionChoice = useCallback(
    (optionId: string, value: string) => {
      setStoredOptionChoices((prev) => {
        const current = prev && prev.source === submittedSource && prev.harness === activeHarnessId ? prev.values : {};
        return {
          source: submittedSource,
          harness: activeHarnessId,
          values: { ...current, [optionId]: value },
        };
      });
    },
    [setStoredOptionChoices, submittedSource, activeHarnessId],
  );
  const acpModelOption = acpConfigOptions.find((option) => option.category === "model");
  const acpEffortOption = acpConfigOptions.find((option) => option.category === "thought_level");
  const acpModelChoice = acpModelOption
    ? (harnessOptionChoices[acpModelOption.id] ?? acpModelOption.currentValue ?? "")
    : "";
  const acpEffortChoice = acpEffortOption
    ? (harnessOptionChoices[acpEffortOption.id] ?? acpEffortOption.currentValue ?? "")
    : "";
  const acpModelProvider = selectedHarness?.label || selectedHarness?.id || "ACP harness";
  const acpModelValue = acpModelChoice === "" ? "" : `${acpModelProvider}/${acpModelChoice}`;
  const acpModelExplicit = acpModelOption ? harnessOptionChoices[acpModelOption.id] !== undefined : false;
  // A picker snapshot plus its stable loader, both derived from the harness's
  // advertised values. Null while the selected harness has no model option,
  // which is exactly when the trigger below is not rendered.
  const acpModelPicker = useMemo(() => {
    if (!acpModelOption) return null;
    const catalog = acpModelCatalog(acpModelOption, acpModelProvider, acpModelChoice);
    const label =
      catalog.models.find((entry) => entry.model === acpModelChoice)?.displayName || acpModelChoice || "(default)";
    return { label, load: async () => catalog };
  }, [acpModelOption, acpModelProvider, acpModelChoice]);
  const acpModelLabel = acpModelPicker?.label ?? "(default)";
  const acpEffortOptions = useMemo(
    () => (acpEffortOption ? acpSelectValues(acpEffortOption).filter((value) => value.value !== "") : []),
    [acpEffortOption],
  );
  // ReasoningEffortControl speaks a ladder of labels, while the launch must
  // send the harness's raw value. Use the labels as the control's values and
  // translate the pick back on change.
  const acpEffortLevels = useMemo(
    () => acpEffortOptions.map((option) => option.label || option.value),
    [acpEffortOptions],
  );
  const acpEffortChoiceLabel =
    acpEffortOptions.find((option) => option.value === acpEffortChoice)?.label || acpEffortChoice;
  const acpEffortDefaultLabel =
    acpEffortOptions.find((option) => option.value === acpEffortOption?.currentValue)?.label ||
    acpEffortOption?.currentValue ||
    "";
  const acpEffortExplicit = acpEffortOption ? harnessOptionChoices[acpEffortOption.id] !== undefined : false;
  const harnessConfigChoices =
    selectedHarness && selectedHarness.kind === "acp"
      ? [acpModelOption, acpEffortOption]
          .flatMap((option) => (option ? [{ configId: option.id, value: harnessOptionChoices[option.id] ?? "" }] : []))
          .filter((choice) => choice.value !== "")
      : [];
  const providerSetup = useProviderSetup(submittedSource, nativeSettings);
  const [sessionInstances, setSessionInstances] = useDraftField(draft, "sessionInstances");
  const providerInstancesSettled =
    providerSetup.status === "ready" ||
    providerSetup.status === "missing" ||
    (providerSetup.status === "error" && providerSetup.instances.length > 0);
  // A host change discards the old host's choices rather than reviving them on return.
  useEffect(() => {
    if (sessionInstances !== null && sessionInstances.source !== submittedSource) setSessionInstances(null);
  }, [submittedSource, sessionInstances, setSessionInstances]);
  // The generation of the attempt whose dialog is mounted, or null. It is the
  // attempt's generation rather than a bare flag so a revocation can close
  // exactly the dialog it retired: a cleanup that runs after a replacement
  // setup opened must leave that newer owner alone.
  const [connectingProvider, setConnectingProvider] = useState<number | null>(null);
  // The draft remembers which source/harness/cwd scope entered onboarding, so
  // the uncredentialed-default fallback stays suppressed there across a pane
  // remount. It is one field per draft (not a pane-wide set), which is what
  // keeps draft B from forgetting draft A: each draft owns its own scope.
  const [providerConnectionScope, setProviderConnectionScope] = useDraftField(draft, "providerConnectionScope");
  const providerCompletion = useRef<ProviderCompletionAttempt | null>(null);
  // The finite lifetime of the completion's own refresh work. Unlike the
  // attempt (which answers "may THIS result adopt?"), this says "this global
  // catalog request was caused by the owned completion and belongs to its
  // originating draft". It is retired when the completion's work finishes and
  // its last owned request settles.
  const completionOwned = useRef<{
    attempt: ProviderCompletionAttempt;
    outstanding: number;
    finished: boolean;
  } | null>(null);
  const providerCompletionGeneration = useRef(0);
  // Credential/target changes only: a catalog-only launch-model publication
  // advances the catalog generation below but is not a retired credential
  // generation for an in-flight completion.
  const credentialChangeGenerationRef = useRef(0);
  const closeProviderSetup = useCallback(() => {
    providerCompletion.current = null;
    completionOwned.current = null;
    setConnectingProvider(null);
  }, []);
  // ConnectProviderDialog is a CONTROLLER-scoped editor: it reads and writes the
  // package store's top-level fields and issues its auth/test flows on the plain
  // connection, so it can only configure the controller's own hub. A remote
  // host's registry lives in that host's own partition (useProviderSetup) and
  // can only be configured on the host itself, so the connect action is offered
  // for the controller only - opening it while a remote target is selected
  // would "connect" the wrong machine and leave the remote spawn blocked with
  // Start still disabled.
  const providerSetupIsLocal = isLocalHost(submittedSource);
  // A target switch while the dialog is open must not leave it mounted over the
  // newly selected host (or re-open it when the controller is chosen again).
  const providerDialogHostRef = useRef(submittedSource);
  useEffect(() => {
    if (providerDialogHostRef.current === submittedSource) return;
    providerDialogHostRef.current = submittedSource;
    providerCompletion.current = null;
    completionOwned.current = null;
    setConnectingProvider(null);
  }, [submittedSource]);
  // The chunk hook owns the lazy payload and its cache-busted retry state;
  // see ConnectProviderDialogBoundary.tsx.
  const {
    Dialog: ProviderDialog,
    retry: retryProviderDialog,
    reloadAvailable: dialogReloadAvailable,
    version: dialogChunkVersion,
  } = useConnectProviderDialogChunk();

  const [prompt] = useDraftField(draft, "prompt");
  const [skillNames] = useDraftField(draft, "skillNames");
  const [commandNames] = useDraftField(draft, "commandNames");
  const [mentions] = useDraftField(draft, "mentions");
  const [stagedImageRanges] = useDraftField(draft, "stagedImageRanges");
  const [missingAttachments] = useDraftField(draft, "missingAttachments");
  const [omittedForm, setOmittedForm] = useDraftField(draft, "omittedForm");
  const [selectionRestoreRevision] = useDraftField(draft, "selectionRestoreRevision");
  const [restoreEpoch, setRestoreEpoch] = useState(0);
  // biome-ignore lint/correctness/useExhaustiveDependencies: project and URL changes authoritatively replace the editor document
  useLayoutEffect(() => {
    setRestoreEpoch((epoch) => epoch + 1);
  }, [draft.fields, prefillRevision]);
  const [model, setModel] = useDraftField(draft, "model"); // qualified "provider/model", or "" for the harness default
  const [reasoningEffort, setReasoningEffort] = useDraftField(draft, "reasoningEffort");
  // The display-only view of the same manifest, used by the picker alone:
  // last-known data, so a revalidation (loading/stale) cannot
  // make the picker vanish or the visible host flip to Local while the fresh
  // manifest is in flight.
  const displaySources = useNavigationStore(selectDisplaySources);
  // The select's own value, and its option list: last-known data, so the picker
  // stays visible while the manifest revalidates and keeps showing the host the
  // draft names (only `sources` above may decide the launch target). While the
  // manifest is unsettled a submit carries `source` itself, so the visible
  // choice follows the draft rather than reading the withheld list as "the host
  // is gone". Once settled this is exactly hostChoice, preserving
  // the round-eight preselection and offline fallback unchanged.
  const displaySource = displaySources.find((candidate) => candidate.id === source);
  const displayHostChoice = sources.length > 0 ? hostChoice : (displaySource?.id ?? hostChoice);
  // The one host list is shared by the quiet-row disclosure and the phone
  // Sheet. The manifest labels every source, including the hub itself
  // ("<hostname> (hub)"), so the picker renders those rows directly.
  // A form that waits for a machine the manifest no longer lists still needs the
  // picker, to choose another one.
  const showHostPicker = startHostAway || displaySources.some((candidate) => candidate.id !== "local");
  const displayHostLabel =
    displaySources.find((candidate) => candidate.id === displayHostChoice)?.label ?? displayHostChoice;
  const cwd = draft.cwd;
  // Entering onboarding records the draft's own scope; the fallback below is
  // suppressed for exactly that source+harness+directory. A later scope in the
  // same pane mount still gets its own default, and a connection-driven
  // re-render - which never changes the draft scope - cannot clear the choice.
  // The attempt object is what binds the eventual completion to THIS draft,
  // host, harness and directory: any change revokes it (see the ownership
  // effect below), so A -> B -> A cannot revive an old result.
  const openProviderSetup = useCallback(() => {
    const fields = draft.fields.getState();
    setProviderConnectionScope({ source: submittedSource, harness: fields.harness, cwd: draft.cwd });
    const attempt = {
      draft,
      source: submittedSource,
      harness: fields.harness,
      cwd: draft.cwd,
      modelChoiceRevision: fields.modelChoiceRevision,
      generation: ++providerCompletionGeneration.current,
    };
    providerCompletion.current = attempt;
    // The flow owns its originating draft from the moment setup opens: the
    // connector's own listing refresh during submit is part of the same
    // operation and must not undo a preserved choice before the access check
    // even succeeds.
    completionOwned.current = { attempt, outstanding: 0, finished: false };
    setConnectingProvider(attempt.generation);
  }, [draft, submittedSource, setProviderConnectionScope]);
  // The completion belongs to the attempt, not to the pane: leaving this draft,
  // changing the host/harness/directory it was opened from, navigating away or
  // unmounting retires it. Cleanup on each dependency change is what makes an
  // A -> B -> A round trip unable to revive A's old completion.
  // biome-ignore lint/correctness/useExhaustiveDependencies: draft/host/harness/directory are deliberate revocation triggers - the body retires the attempt, but must re-run whenever they change
  useEffect(() => {
    const revoke = () => {
      const retired = providerCompletion.current?.generation ?? null;
      providerCompletion.current = null;
      completionOwned.current = null;
      // Dismiss the originating dialog with its attempt. Ownership is the
      // generation, so a replacement dialog opened between this revocation's
      // commit and its cleanup is not closed with it.
      setConnectingProvider((owner) => (owner !== null && owner === retired ? null : owner));
    };
    window.addEventListener("popstate", revoke);
    return () => {
      window.removeEventListener("popstate", revoke);
      revoke();
    };
  }, [draft, submittedSource, harness, cwd]);
  const [hostPickerOpen, setHostPickerOpen] = useState(false);
  // Choosing a host closes the disclosure and unmounts the row that held the
  // keyboard. Keep focus on the Host summary instead of dropping it to <body>.
  const hostDisclosureRef = useRef<HTMLDivElement | null>(null);
  useFocusRehome(hostDisclosureRef);
  // Scoped by cwd AND host so neither a draft switch nor a host switch can show
  // the previous project's/host's branch while the new evener/git/head request
  // is in flight - or indefinitely after it fails (resolveHeadBranch fails soft
  // to ""). The stamped host is submittedSource, the machine the effect below
  // actually asks, so the readout has to be keyed on that same value: a same-cwd
  // host switch must invalidate the previous host's answer immediately, and
  // while the manifest is unsettled - when hostChoice is a provisional "local"
  // and the draft's own host is what every request is issued against - the
  // readout must keep describing the tree the answer came from rather than
  // blanking until the manifest settles.
  const [branchHead, setBranchHead] = useState<{ cwd: string; host: string; head: string } | null>(null);
  const branch =
    branchHead !== null && branchHead.host === submittedSource && branchHead.cwd === cwd ? branchHead.head : ""; // display-only (floor §1.7)
  const [accessMode, setAccessMode] = useDraftField(draft, "accessMode");
  const [schemaOptions, setSchemaOptions] = useState<LaunchOption[]>([]);
  const [advancedOverrides, setAdvancedOverrides] = useDraftField(draft, "advancedOverrides");
  // The model that will actually launch: an Advanced-options override first,
  // then the top-level chip, then the hub's resolved default (spawnSchema's
  // resolveScalars). Derived once here so the requirement check, the effort
  // ladder, and submission all judge the same value.
  const advancedModel = typeof advancedOverrides.model === "string" ? advancedOverrides.model.trim() : "";
  const [advancedValues, setAdvancedValues] = useDraftField(draft, "advancedValues");
  const [advancedErrors, setAdvancedErrors] = useDraftField(draft, "advancedErrors");
  const readAdvancedValues = useCallback(() => draft.fields.getState().advancedValues, [draft]);
  const [pluginSelection, setPluginSelection] = useDraftField(draft, "pluginSelection");
  const [knownSelectionIssues, setKnownSelectionIssues] = useDraftField(draft, "knownSelectionIssues");
  const pluginSelectionRef = useRef(pluginSelection);
  pluginSelectionRef.current = pluginSelection;
  const [staleNotice, setStaleNotice] = useDraftField(draft, "staleModelNotice");
  const [globalModelRequest, setGlobalModelRequest] = useState<{
    active: boolean;
    promise: Promise<ModelListResponse>;
    /** The originating draft for a request a provider completion's own refresh
     * causes, or null for an ordinary request. Only that exact draft skips
     * destructive cleanup; every other draft keeps its usual validation. */
    completionOrigin: SpawnDraft | null;
  } | null>(null);
  // The host whose global model list has ANSWERED since the last host change
  // (null while the current host's is outstanding). It is the model half of the
  // submit gate: a non-empty model is host-derived exactly as the harness is -
  // it was chosen from, or persisted against, the catalog of whichever host was
  // selected at the time - so until the SELECTED host's list lands, a submit
  // could carry a model this host never offered (`hostCatalogPending` covers
  // only the harness/schema requests). A
  // LOCAL mount starts settled: nothing about it is host-derived, so the form
  // stays startable exactly as it was before host routing existed. Settlement,
  // not success, is the bar - see the effect below.
  const modelHostRef = useRef(submittedSource);
  const [modelHostSettled, setModelHostSettled] = useState<string | null>(() =>
    isLocalHost(submittedSource) ? submittedSource : null,
  );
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
  // The working directory a new session is seeded with belongs to the machine
  // the session starts on - the cwd half of the same owner model the create
  // dialog above, the branch readout, and the plugin/model gates follow. A
  // change of the host the form targets re-resolves it over the SELECTED host
  // alone: that host is asked whether it has the directory, and only a refusal
  // re-seeds it from that host's own default - its home, resolved over itself
  // through evener/path/validate's "~" expansion - or, for the local host, the
  // directory a fresh local mount computes (?dir= prefill, else the sticky
  // global working-dir default), which IS the controller's own resolution. So
  // the controller's default never rides to a host that does not have it, and
  // the form never keeps a path the selected host refused; a path the host DOES
  // have is kept - the host resolved it itself, exactly as the phone's New
  // session does when the project exists on the host it moves to (ruling 17).
  //
  // A host that cannot answer keeps the directory: unknown is not absent, and
  // the submit's own host-routed preflight is the authority on the path then.
  // An unresolved own default (a host refusing "~" too, or naming no directory)
  // leaves no directory at all rather than a foreign one - the picker already
  // opens at the selected host's home in that state.
  //
  // A reconnect is not a switch: only a change of the target host can
  // re-resolve, so a same-host re-read (a manifest revalidation, a re-attach, a
  // pane remount restoring the draft) never discards the directory in the form.
  // A mount is not a switch either: the first run only records, so the rail's
  // ?dir=&host= project-copy prefill keeps the directory it named, and the
  // re-resolution happens only when the person (or a fallback) actually changes
  // the host. And a different draft is not a switch: the re-seed is a property
  // of ONE draft, so a draft change (a directory pick opens that directory's
  // own draft) leaves the newly current draft's own directory and host
  // standing. The ref records the pair, so a late answer can be checked against
  // both the host and the draft it was issued for.
  const cwdHostRef = useRef<{ host: string; draft: SpawnDraft } | null>(null);
  // Every switch's resolution is a NEW question, even when it names a host the
  // form has visited before and the draft is the same object (a round trip
  // A -> B -> A -> B): the issuance counter is what tells an answer apart from
  // an answer to an earlier visit's question. The non-switch runs above must
  // not bump it, so a resolution still in flight for this host and this draft
  // can still land; a draft transition does invalidate it (below) without
  // asking anything.
  const cwdIssuanceRef = useRef(0);
  // The guard belongs to the form INSTANCE and dies with it: the draft store is
  // module scope and outlives the pane, so an answer still in flight at unmount
  // must not seed the form a later mount shows for the same draft. Reset at
  // setup (StrictMode runs setup/cleanup/setup) and set in the cleanup, which
  // every run returns so an unmount always cancels.
  const cwdCancelledRef = useRef(false);
  useEffect(() => {
    cwdCancelledRef.current = false;
    const cancel = () => {
      cwdCancelledRef.current = true;
    };
    const previous = cwdHostRef.current;
    cwdHostRef.current = { host: submittedSource, draft };
    if (previous === null) return cancel;
    if (previous.draft !== draft) {
      // A draft transition invalidates whatever was in flight: the same draft
      // object can come back (a directory round trip), and an answer from
      // before the trip must not pass for the return.
      cwdIssuanceRef.current++;
      return cancel;
    }
    if (previous.host === submittedSource) return cancel;
    const issuedFor = submittedSource;
    const issuance = ++cwdIssuanceRef.current;
    // Every answer below is a statement about the machine selected NOW, for the
    // question asked NOW: one that lands after another switch, after the draft
    // moved on, or after this form went away describes a moment the form has
    // left, so it is dropped.
    const superseded = () =>
      cwdCancelledRef.current ||
      cwdIssuanceRef.current !== issuance ||
      cwdHostRef.current?.host !== issuedFor ||
      cwdHostRef.current?.draft !== draft;
    const seedOwnDefault = () => {
      if (isLocalHost(issuedFor)) {
        reseedSpawnDirectory(draft, controllerDefaultDirectory());
        return;
      }
      hostRequest(client, issuedFor, "evener/path/validate", { path: "~", kind: "dir" }).then(
        (result) => {
          if (superseded()) return;
          // `path` is typed non-optional, but evener/host/request hands a remote
          // host's answer back through a cast - an answer missing it (an older
          // host, a malformed one) must seed no directory, never a non-string key
          // in the string-keyed drafts map.
          const home = typeof result.path === "string" && result.path !== "" ? result.path : "";
          reseedSpawnDirectory(draft, home);
        },
        () => {
          if (superseded()) return;
          reseedSpawnDirectory(draft, "");
        },
      );
    };
    hostRequest(client, issuedFor, "evener/path/validate", { path: draft.cwd, kind: "dir" }).then(
      (result) => {
        if (superseded()) return;
        // The selected host itself resolved the directory as one it has.
        if (result.valid) return;
        seedOwnDefault();
      },
      () => {},
    );
    return cancel;
  }, [client, draft, submittedSource]);
  const [busy, setBusy] = useDraftField(draft, "busy");
  useIPhoneShare(focused && !busy ? "/new" : null, (id, text, files) => {
    if (draft.busyRef.current) return;
    const detached = spawnDraftsStore.getState().detachedShares;
    if (detached?.ids.includes(id) && detached.cwd === draft.cwd && detached.url === window.location.href) return;
    // Every project launcher shares the /new destination. A redelivery
    // belongs to the draft that already accepted it, even while another is open.
    for (const retained of spawnDraftsStore.getState().drafts.values()) {
      if (retained.fields.getState().pendingShares.some((share) => share.id === id)) return;
    }
    if (savedFormHoldsShare(id)) return;
    const current = draft.fields.getState();
    if (files.length === 0) {
      const { prompt, start } = prepareShareAppend(draft, text);
      updatePrompt(prompt);
      draft.fields.setState({
        pendingShares: [...draft.fields.getState().pendingShares, { id, text, start, stagedIds: [], filesBrought: 0 }],
        selectionRestoreRevision: current.selectionRestoreRevision + 1,
      });
      return;
    }
    const hasText = text.trim() !== "";
    const beforeIds = new Set(stagedIdsOf(draft.attachments.getState().items));
    attachments.ingestFiles(files, (message) => toasts.push("error", message, "attachment-rejected"), {
      insertAt: "end",
    });
    const shareStagedIds = stagedIdsOf(draft.attachments.getState().items).filter(
      (stagedId) => !beforeIds.has(stagedId),
    );
    const caption = hasText ? prepareShareAppend(draft, text) : null;
    if (caption !== null) updatePrompt(caption.prompt);
    draft.fields.setState({
      pendingShares: [
        ...draft.fields.getState().pendingShares,
        {
          id,
          text: hasText ? text : null,
          start: caption?.start ?? null,
          stagedIds: shareStagedIds,
          filesBrought: files.length,
        },
      ],
      selectionRestoreRevision: current.selectionRestoreRevision + 1,
    });
  });
  // Loader's elapsed readout is pure-render (widgets/loader's own doc
  // comment - no internal timer, so it can't drift or fake liveness): the
  // caller owns the clock. busyStartedAt is stamped once, at the submit that
  // flips busy true; StartingLoader below owns the 1s tick and mounts only
  // while busy, so no interval runs with nothing on screen reading it.
  const [busyStartedAt, setBusyStartedAt] = useDraftField(draft, "busyStartedAt");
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
  // Every unset launch-config control names its entry in this effective layer:
  // "high (default)", "On (default)", etc. Unknown defaults remain plain.
  const resolvedDefaults =
    defaultPreview?.draft === draft && defaultPreview.host === submittedSource ? defaultPreview.effective : null;
  // kata xgk8: true only once evener/launch/resolve has CONFIRMED the hub has
  // no default model for this cwd (Effective.Model resolves empty with no
  // overrides) - never set on a rejection or before cwd is chosen, so an
  // unconfirmable state never blocks Start (same fail-open shape as
  // preflightDir).
  const noDefaultModel = resolvedDefaults !== null && (resolvedDefaults.model ?? "").trim() === "";
  // The launchable-model catalog, loaded at pane level so the Effort select can
  // read the selected model's own reasoningEffortLevels without waiting for a
  // picker to open. null = not loaded or the load failed - the select stays on
  // the fallback ladder.
  const [modelCatalog, setModelCatalog] = useState<ModelCatalog | null>(null);
  // Validity stamp for the pane catalog: the scope ("harness + cwd") the
  // committed snapshot was fetched for, plus the loader identity that
  // fetched it. The catalog merges snapshots across scopes for picker
  // display continuity, but /model pre-start validation must only read a
  // snapshot fetched for the CURRENT scope by the CURRENT loader: during
  // the settle window after a cwd/harness change — or while a credential
  // change-triggered refresh is pending — modelCatalog still holds the
  // previous snapshot, and a value valid only there must not validate.
  // null means never successfully loaded (or the last refresh failed): a
  // /model value then cannot be validated against this scope at all, so the
  // pre-start check treats it as "don't know" and forwards a shape-valid value
  // for thread/start to judge (effort falls back to its ladder). Only a
  // scope/loader MISMATCH is proven staleness and still fail-closes: there
  // modelCatalog holds the previous snapshot, and a value valid only in that
  // scope must not validate.
  const [modelCatalogStamp, setModelCatalogStamp] = useState<{
    scope: string;
    loader: () => Promise<ModelCatalog>;
  } | null>(null);
  // The hub's resolved default model for this cwd ("" until resolve confirms
  // one): what the Effort ladder keys off while Model reads "(default)".
  const resolvedDefaultModel = (resolvedDefaults?.model ?? "").trim();
  const usesEvenerModels = nativeSettings && harnessUsesEvenerModels(harness, harnesses);
  const providerInstancesPending = usesEvenerModels && providerSetup.instancesPending && resolvedDefaults !== null;
  const pluginRevision = useExtensionsStore((state) => state.pluginRevision);
  const pluginSelectionSupported = nativeSettings && harnessSupportsPluginSelection(harness, harnesses);
  const combinedOverrides = pluginSelectionSupported
    ? withPluginSelection(advancedOverrides, pluginSelection)
    : withPluginSelection(advancedOverrides, { mode: "default" });

  // The backend already resolved the selection for this cwd plus overrides
  // (evener/spawn/slashCatalog), so no plugin filtering applies here the
  // way Composer's visibleCatalogCommands filters its global catalog by
  // live session plugins.
  const slashCatalog = useSpawnSlashCatalog({
    client,
    cwd,
    host: submittedSource,
    harness,
    launchOverrides: combinedOverrides,
    pluginRevision,
    enabled: pluginSelectionSupported,
  });
  // Fail-soft: loading and error both render from the last (or empty)
  // response, never an empty loading flash or a guessed zero.
  const catalogResponse = slashCatalog.state.response ?? { commands: [], skills: [] };
  // Interaction honesty: while a same-cwd refresh is in flight — or the last
  // refresh errored — the hook retains the previous response, but the menu
  // must not offer rows the new config may have removed: a picked stale
  // entry would submit as literal text once the session no longer loads it.
  // Only ready rows complete; the pre-session builtins stay offered throughout.
  const slashCatalogResponse = slashCatalog.state.status === "ready" ? catalogResponse : { commands: [], skills: [] };
  // Pre-session builtins reserve their invocations: a catalog command or
  // skill addressing the same "/name" would display as the builtin but always
  // lose to it at submit (matchBuiltinInvocation runs first), so offering it
  // is a lie. Plugin-qualified "/plugin:name" invocations never collide and
  // pass through untouched.
  const builtinInvocations = new Set(PRE_SESSION_BUILTIN_IDS.map((id) => `/${id}`));
  const slashMenuCatalog = mergeSlashCommands(
    spawnBuiltinCommands(),
    slashCatalogResponse.commands.filter((command) => !builtinInvocations.has(slashCommandInvocation(command))),
    (slashCatalogResponse.skills ?? []).filter((skill) => !builtinInvocations.has(`/${skill.name}`)),
  );
  const textareaRef = useRef<SkillEditorHandle>(null);

  // Attachments reuse the composer's staged-image pipeline via a TextEditor
  // bridge over the prompt textarea (see Composer.tsx's own bridge for the
  // React controlled-input rationale). textRef mirrors `prompt` synchronously
  // so a late decode-failure callback never reverts newer typing.
  const textRef = useRef(prompt);
  textRef.current = prompt;
  const fileInputRef = useRef<HTMLInputElement>(null);
  const cursorRef = useRef<number | null>(null);
  // kata 61v2: `busy` state alone is not a re-entrancy guard. Three clicks
  // dispatched before React commits the first one's setBusy(true) all read
  // the SAME stale `busy === false` from their own render's closure, so all
  // three pass `if (busy) return` and all three spawn a session. A plain ref
  // is mutated synchronously, in the SAME tick as the click that set it, so a
  // second click arriving before the next render commits still sees it set.
  // `busy` state stays: it still drives the disabled attribute/"Starting…"
  // label, which is the honest UI reflection of `busyRef` once React catches
  // up - this ref is only the guard of record.
  const busyRef = draft.busyRef;
  // Selecting a host is never itself an attach request: an online row is
  // already attached (a dial would only be redundant), and an offline row is
  // not selectable, so the Connect control on its row is the single path that
  // reaches an offline host. Both host surfaces share this action.
  function selectHost(id: string): void {
    if (busyRef.current) return;
    setSource(id);
    resumeDraftSaving(draft);
  }
  function openHostsSettings(): void {
    navigate("/settings/hosts");
  }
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

  function updatePrompt(next: string, splice?: TextSplice): void {
    if (isCurrentDraft()) textRef.current = next;
    updateSpawnPrompt(draft, next, undefined, splice);
  }

  useLayoutEffect(() => {
    if (cursorRef.current !== null && textareaRef.current) {
      textareaRef.current.setSelection(cursorRef.current);
      cursorRef.current = null;
    }
  });

  const textEditor: TextEditor = {
    read: () => {
      const text = draft.fields.getState().prompt;
      const cursor = isCurrentDraft()
        ? (cursorRef.current ?? textareaRef.current?.getCursor() ?? draft.fields.getState().prompt.length)
        : draft.fields.getState().prompt.length;
      // Preserve Spawn's existing insertion-at-caret behavior.
      return { text, cursor, selection: { start: cursor, end: cursor } };
    },
    write: (next, cursor, source, splice) => {
      updatePrompt(next, splice);
      // A pending submission can finish after this form unmounts. Its draft
      // owns restoration so the currently mounted editor sees the exact atoms.
      if (source === "submission")
        draft.fields.setState((fields) => ({ selectionRestoreRevision: fields.selectionRestoreRevision + 1 }));
      if (isCurrentDraft()) cursorRef.current = cursor;
    },
  };
  // The menu is only ever open when a token matched AND the merged catalog
  // has at least one fuzzy label hit for it - a matched-but-empty token
  // (e.g. "/zzz" against a real catalog) shows no menu at all, same as no
  // token matching. The pluginSelectionSupported gate is load-bearing: the
  // hook reports ready-empty for non-evener harnesses, but
  // spawnBuiltinCommands() merges unconditionally, so without it typing
  // "/goal" on an external harness would still open a one-row builtin menu
  // for a session that loads no plugins.
  const {
    setToken: setSlashToken,
    items: slashItems,
    open: slashOpen,
    activeKey: slashActiveKey,
    activeId: slashActiveId,
    listboxId: slashListboxId,
    commit: commitSlashCompletion,
    handleKeyDown: handleSlashKeyDown,
  } = useSlashCompletion({
    catalog: slashMenuCatalog,
    enabled: pluginSelectionSupported,
    initialToken: () => parseSlashToken(prompt, prompt.length),
    editorRef: textareaRef,
    textRef,
    textEditor,
    plainKeysOnly: true,
  });
  const fileCompletionHostReady =
    isLocalHost(submittedSource) || Boolean(sources.find((candidate) => candidate.id === submittedSource)?.online);
  const fileCompletionEnabled = nativeSettings && client !== null && cwd.trim() !== "" && fileCompletionHostReady;
  const fileTarget = useMemo(
    () => (cwd.trim() !== "" ? ({ kind: "cwd", host: submittedSource, cwd } as const) : null),
    [submittedSource, cwd],
  );
  const protectedMarkerRangesFor = useCallback(
    (maskedText: string) => {
      const items = draft.attachments.getState().items;
      if (items.length === 0) return [];
      const activeMarkers = new Set(items.map((item) => item.marker));
      return attachmentMarkerRanges(maskedText).filter((range) => activeMarkers.has(range.marker));
    },
    [draft.attachments],
  );
  const {
    token: fileToken,
    setToken: setFileToken,
    items: fileItems,
    open: fileOpen,
    showLoader: fileShowLoader,
    truncated: fileTruncated,
    activeIndex: fileActiveIndex,
    activeId: fileActiveId,
    listboxId: fileListboxId,
    commit: commitFileCompletion,
    handleKeyDown: handleFileKeyDown,
    reset: resetFileCompletion,
  } = useFileCompletion({
    client,
    target: fileTarget,
    enabled: fileCompletionEnabled,
    editorRef: textareaRef,
    textRef,
    draft: prompt,
    plainKeysOnly: true,
    getProtectedRanges: () => protectedMarkerRangesFor(textRef.current),
  });
  const prevFileCompletionScopeRef = useRef({ submittedSource, cwd, draft });
  useEffect(() => {
    const prev = prevFileCompletionScopeRef.current;
    if (prev.submittedSource === submittedSource && prev.cwd === cwd && prev.draft === draft) return;
    prevFileCompletionScopeRef.current = { submittedSource, cwd, draft };
    resetFileCompletion();
  }, [submittedSource, cwd, draft, resetFileCompletion]);
  // URL writes bypass the keystroke path, including a prefill for the current
  // project. A restored draft should offer the same completion as typed text.
  // biome-ignore lint/correctness/useExhaustiveDependencies: prefillRevision triggers URL-only writes independently of keystrokes
  useEffect(() => {
    const text = draft.fields.getState().prompt;
    setSlashToken(parseSlashToken(text, text.length));
    setFileToken(null);
    cursorRef.current = null;
  }, [draft, prefillRevision]);
  // Completion can clear this draft through an older, unmounted form. Retire
  // the token from the current prompt, not from that form's stale continuation.
  useEffect(() => {
    if (prompt === "") {
      setSlashToken(null);
      setFileToken(null);
    }
  }, [prompt, setSlashToken, setFileToken]);
  const attachments = useAttachments(textEditor, draft.attachments);

  // Every catalog and readiness signal this form reads - provider instances,
  // the resolved default model, the harness list, plugin previews, the slash
  // catalog, path validate/browse/create - is fetched from THIS controller. A
  // remote launch instead runs on the selected source's own hub: appsource's
  // RemoteHubSource.StartThread forwards thread/start (clearing the controller's
  // source id) and that hub spawns on ITS host, resolving the model, credentials
  // and plugins from its own configuration. So a controller-local "missing" is
  // not evidence a remote launch cannot succeed, and must not BLOCK it - the
  // remote hub's own thread/start error is the authority.
  const remoteLaunch = submittedSource !== "" && submittedSource !== "local";
  // The selected target's own label for the notices and disclosures that name
  // it; falls back to the raw source id only while no manifest has ever named
  // the host (the display view keeps the label across a revalidation, when the
  // settled list is empty).
  const remoteSourceLabel =
    displaySources.find((candidate) => candidate.id === submittedSource)?.label ?? submittedSource;
  // The provider verdict is host-scoped (component 07b): providerSetup reads the
  // selected host's own partition, so a remote target with no configured
  // provider on THAT host blocks Start the way a local one does, and the banner
  // below offers the host-side remediation instead of this controller's editor.
  const providerRequired = usesEvenerModels && providerSetup.status === "missing";
  // The draft's own connection flow suppresses the fallback only in the exact
  // source/harness/directory scope that entered setup. An explicit choice made
  // elsewhere, or a later scope, keeps the ordinary fallback.
  const providerConnectionScopeMatches =
    providerConnectionScope !== null &&
    providerConnectionScope.source === submittedSource &&
    providerConnectionScope.harness === harness &&
    providerConnectionScope.cwd === cwd;
  // The model half of the host gate: a
  // non-empty model belongs to the host whose catalog offered it, so it cannot
  // be submitted until the SELECTED host's model list has settled - see
  // modelHostSettled above for why settlement (not success) is the bar.
  const modelHostPending = nativeSettings && model !== "" && modelHostSettled !== submittedSource;

  // A credential change can make models discoverable (a stored Vertex
  // credential JSON enables the publisher-model listing) or take them away,
  // so the scoped cache and global cleanup use two signals of it: this generation,
  // which evener/auth/updated advances the moment it arrives, and the
  // instance list's identity, which follows the credentials store's debounced
  // refetch and also covers an instance being added, edited or removed. On
  // either, the loader identities change, the catalog effect and pickers reload,
  // and global cleanup retires its old authority before requesting a new catalog.
  const [credentialsGeneration, setCredentialsGeneration] = useState(0);
  // The completion's fresh catalog is only evidence while it belongs to the
  // generation current when the request was issued: a late answer from a
  // retired generation must not adopt a model.
  useEffect(
    () =>
      client.onNotification((n) => {
        if (n.method === "evener/auth/updated") {
          // Both forms refresh the catalog. Only a credential/target change
          // retires an in-flight completion: a catalog-only launch-model
          // publication ("models_changed") is the completion's own fresh
          // listing changing what pickers show, not a stale credential
          // generation. Every other broadcast, including the empty-payload
          // instance-change form, still advances the credential generation.
          if (n.params.reason !== "models_changed") credentialChangeGenerationRef.current += 1;
          setCredentialsGeneration((generation) => generation + 1);
          return;
        }
        // A remote host's own evener/auth/updated is re-emitted to this browser
        // wrapped in evener/host/notification tagged with the host
        // (cmd/evener-hub/app_host_admin.go's remoteHostConfigNotifications).
        // The selected remote host's catalog must observe it too: otherwise a
        // credential or model change made on that host never invalidates this
        // pane's model/list cache, and the form keeps validating against a
        // stale list (a removed credential still reads "configured", an added
        // one still reads "missing"). Only the host whose catalog this form
        // reads - submittedSource, which every request below is scoped to - has
        // a relevant wrapper; another host's never moves this form. While the
        // manifest is unsettled that is the draft's own host, not hostChoice's
        // provisional "local": keying this listener on hostChoice dropped the
        // wrapper for the length of every revalidation.
        if (
          n.method === "evener/host/notification" &&
          n.params.host === submittedSource &&
          n.params.method === "evener/auth/updated"
        ) {
          setCredentialsGeneration((generation) => generation + 1);
        }
      }),
    [client, submittedSource],
  );
  const modelListCache = useRef<{
    client: object;
    instances: object;
    generation: number;
    entries: Map<string, Promise<ModelListResponse>>;
  }>({ client, instances: providerSetup.instances, generation: credentialsGeneration, entries: new Map() });
  const loadModelList = useCallback(
    (refresh = false): Promise<ModelListResponse> => {
      if (
        modelListCache.current.client !== client ||
        modelListCache.current.instances !== providerSetup.instances ||
        modelListCache.current.generation !== credentialsGeneration
      ) {
        modelListCache.current = {
          client,
          instances: providerSetup.instances,
          generation: credentialsGeneration,
          entries: new Map(),
        };
      }
      const cache = modelListCache.current.entries;
      const key = `${submittedSource}\0${harness}\0${cwd}`;
      const cached = cache.get(key);
      if (cached && !refresh) return cached;

      const request = hostRequest(client, submittedSource, "model/list", {
        harness: harness || undefined,
        cwd: cwd || undefined,
        refresh: refresh || undefined,
        includeDisabled: true,
      });
      let tracked: Promise<ModelListResponse>;
      tracked = request.catch((error) => {
        if (cache.get(key) === tracked) cache.delete(key);
        throw error;
      });
      cache.set(key, tracked);
      return tracked;
    },
    [client, submittedSource, harness, cwd, providerSetup.instances, credentialsGeneration],
  );
  const filterCatalog = useCallback(
    (response: ModelListResponse): ModelListResponse => ({
      ...response,
      data: filterSessionModels(
        response.data ?? [],
        providerSetup.instances,
        sessionInstances,
        submittedSource,
        providerInstancesSettled,
      ),
      recent: filterSessionModels(
        response.recent ?? [],
        providerSetup.instances,
        sessionInstances,
        submittedSource,
        providerInstancesSettled,
      ),
    }),
    [providerSetup.instances, providerInstancesSettled, sessionInstances, submittedSource],
  );
  const modelListRevision = useSameScopeRevision(submittedSource, credentialsGeneration, providerSetup.instances);
  // Every model-valued control in the spawn pane consumes this one scoped
  // response, including default-model adoption, so opening a picker and
  // resolving the working directory share one model/list request.
  // The pane retains the complete scoped response. Availability is derived
  // without refetching; loadCatalog remains the picker-facing filtered adapter.
  const loadCompleteCatalog = useCallback(
    (refresh?: boolean) => loadModelList(refresh).then((response) => modelListToCatalog(response)),
    [loadModelList],
  );
  const loadCatalog = useCallback(
    (refresh?: boolean) => {
      // ModelSwitchTrigger's contract: refresh:true must bypass the caller's
      // cache. Without this, the pane's per-scope request cache could answer a
      // post-connection refresh with the listing it fetched before connecting,
      // and only providerConnected's own entries.clear() would be holding that
      // apart - an invisible coupling the loader itself should own.
      return loadModelList(refresh).then((response) => {
        const complete = modelListToCatalog(response);
        setModelCatalog((previous) => mergeCatalogSnapshot(previous, complete));
        setModelCatalogStamp({ scope: `${harness}\0${cwd}`, loader: loadCompleteCatalog });
        return modelListToCatalog(filterCatalog(response));
      });
    },
    [loadModelList, filterCatalog, harness, cwd, loadCompleteCatalog],
  );
  // A successful access check returns to the draft that opened setup. The
  // connector has already retired its own operation; here we close the dialog
  // first, refresh the instance and catalog owners, and only then consider one
  // automatic model. Every step is fenced by the originating attempt, so a
  // late result cannot close a newer dialog, act on another draft or overwrite
  // a later choice.
  const providerConnected = useCallback(
    (name?: string) => {
      const attempt = providerCompletion.current;
      if (attempt === null || attempt.generation !== providerCompletionGeneration.current) return;
      const fields = attempt.draft.fields.getState();
      if (
        spawnDraftsStore.getState().current !== attempt.draft ||
        fields.harness !== attempt.harness ||
        fields.source !== attempt.source ||
        attempt.draft.cwd !== attempt.cwd
      ) {
        return;
      }
      // Restore focus to the composer only while this flow still owns it: the
      // dialog must still hold focus at the moment it closes.
      const dialog = document.querySelector('[role="dialog"]');
      // A disabled submit during saving/checking blurs to the document body:
      // that is the flow's own busy transition, not the person leaving setup.
      // Body focus therefore still counts as owned; a deliberate move to any
      // other control outside the dialog does not, and keeps that control.
      const activeElement = document.activeElement;
      const ownsFocus =
        dialog !== null &&
        (activeElement === null || activeElement === document.body || dialog.contains(activeElement));
      setConnectingProvider(null);
      modelListCache.current.entries.clear();
      const credentialGenerationAtRequest = credentialChangeGenerationRef.current;
      const existing = completionOwned.current;
      const owned =
        existing !== null && existing.attempt === attempt ? existing : { attempt, outstanding: 0, finished: false };
      owned.finished = false;
      completionOwned.current = owned;
      void (async () => {
        try {
          try {
            await providerSetup.retry();
          } catch {
            return;
          }
          if (providerCompletion.current !== attempt) return;
          let response: ModelListResponse;
          try {
            response = await loadModelList(true);
          } catch {
            // A failed fresh discovery leaves the ordinary inline model recovery
            // in charge; cached rows may still display, but they are not evidence.
            return;
          }
          if (providerCompletion.current !== attempt) return;
          if (credentialChangeGenerationRef.current !== credentialGenerationAtRequest) return;
          if (spawnDraftsStore.getState().current !== attempt.draft) return;
          const current = attempt.draft.fields.getState();
          if (
            current.harness !== attempt.harness ||
            current.source !== attempt.source ||
            attempt.draft.cwd !== attempt.cwd ||
            current.modelChoiceRevision !== attempt.modelChoiceRevision
          ) {
            return;
          }
          // Only an untouched first run may adopt: a saved model (revision 1) or
          // any explicit choice (even empty) is preserved as the person left it.
          if (attempt.modelChoiceRevision !== 0) return;
          // A /model invocation is explicit intent too, bare included.
          if (matchBuiltinInvocation(current.prompt, spawnBuiltinCommands())?.command.id === "model") return;
          if (name === undefined || name.trim() === "") return;
          const marked = (filterCatalog(response).data ?? []).filter(
            (model) => model.instanceDefault === true && model.provider === name,
          );
          if (marked.length !== 1) return;
          const chosen = marked[0];
          if (chosen === undefined) return;
          // Not handleModelChange/saveDefaults: automatic adoption is draft-local
          // and must not record an explicit choice or persist a global default.
          setStaleNotice(null);
          setModel(`${chosen.provider}/${chosen.model}`);
        } finally {
          // The attempt and its protection are copies of THIS operation, not a
          // standing flag: once its own refresh work is over, later ordinary
          // refreshes get the usual validation back.
          if (providerCompletion.current === attempt) providerCompletion.current = null;
          owned.finished = true;
          if (owned.outstanding === 0 && completionOwned.current === owned) completionOwned.current = null;
        }
      })();
      if (ownsFocus) {
        queueMicrotask(() => {
          if (spawnDraftsStore.getState().current !== attempt.draft) return;
          if (document.querySelector('[role="dialog"]') !== null) return;
          textareaRef.current?.focus();
        });
      }
    },
    [providerSetup.retry, loadModelList, filterCatalog, setModel, setStaleNotice],
  );
  // An EMPTY Go slice marshals as JSON null rather than [] - a hub with no
  // remembered projects. types.gen.ts declares `data: string[]`, so the compiler
  // is no help here; this coalesces so a consumer counting entries never sees
  // null. (The launch-config store does the same for paths/complete.)
  const listRecents = useCallback(
    () => hostRequest(client, submittedSource, "evener/projects/recent", {}).then((r) => r.data ?? []),
    [client, submittedSource],
  );
  // Injected into the pane's path controls (the working directory's directory
  // picker and the advanced panel's path/pathList fields): the widgets derive
  // includeFiles from their own kind, so this just forwards it.
  const complete = useCallback(
    (prefix: string, includeFiles: boolean) =>
      withLaunchConfig(submittedSource, (config) => config.completePaths(prefix, includeFiles)),
    [submittedSource],
  );
  // Path unfolding is host-scoped (component 07b). evener/path/validate answers
  // for the filesystem of the hub it reaches, so a remote target's paths are
  // validated by the SELECTED HOST through evener/host/request - the same
  // authority model the preflight, provider, plugin and model gates follow on
  // this pane, and the reason a directory that exists only on that host neither
  // reads as invalid here nor gets dropped from launchOverrides. Local targets
  // keep the plain call, byte-for-byte.
  // The host the pane is on RIGHT NOW, for async answers issued for an earlier
  // one. Assigned during render, so a switch is visible to a pending response's
  // microtask before the new host's own effects run - a path check answers for
  // the MACHINE that ran it, never for the one the reader moved to.
  const activeHostRef = useRef(submittedSource);
  activeHostRef.current = submittedSource;
  const validatePath = useCallback(
    (path: string, kind: string): Promise<PathValidation> => {
      // `path` is the server-canonicalized spelling, which a pathList add stores
      // in place of the raw input (matching the settings-side pathList field).
      const ask = (host: string) =>
        withLaunchConfig(host, (config) => config.validatePath(path, kind)).then((r) => ({
          valid: r.valid,
          error: r.error,
          path: r.path,
        }));
      // A superseded host's answer must not land: the advanced panel accepts a validation result on FIELD identity
      // alone, and a pathList add goes on its "ok" verdict, so a response issued
      // for host A could still mark - or re-add - an override after the reader
      // switched to host B, which then rides thread/start to a machine that
      // never accepted it. The answer is discarded and the question re-asked of
      // the host selected now, so every consumer acts on an answer for the
      // machine it is about to launch on. Only a switch DURING a request can
      // continue the loop; each round is one real RPC.
      const askSelectedHost = (issuedFor: string): Promise<PathValidation> =>
        ask(issuedFor).then((result) => {
          const current = activeHostRef.current;
          return current === issuedFor ? result : askSelectedHost(current);
        });
      return askSelectedHost(submittedSource);
    },
    [submittedSource],
  );
  // Creating a folder is a WRITE, and evener/dirs/create MkdirAll's it on the
  // filesystem of the hub it reaches. A remote target's path belongs to the
  // SELECTED HOST, so the picker's "New folder" is issued against that host
  // through evener/host/request (component 07b): the folder is created on the
  // machine the launch will use, never here.
  const createDirectory = useCallback(
    (path: string) => withLaunchConfig(submittedSource, (config) => config.createDirectory(path)),
    [submittedSource],
  );
  // A path-kind value's verdict belongs to the TARGET it was judged for, but
  // the record the advanced panel keeps carries no target with it: `invalid`
  // in advancedValues (and its message in advancedErrors) says "this target
  // cannot see this path", which is a fact about one host only. Because the
  // verdict is made at the moment the field's value changes, a later switch of
  // the Host picker leaves it asserting a fact about the wrong host: a path
  // typed while local stays marked "no such file or directory" after a remote
  // source is selected, so collectAdvancedOverrides keeps dropping it from
  // launchOverrides even though the disclosure below says the selected host
  // resolves these paths. Re-validate the stored values whenever
  // the launch target changes - the first run counts, so a remount under a
  // remote target clears a flag a local era left behind - so the flag, the
  // message and the collected overrides always describe the CURRENT target.
  // The write is the same one the panel's own updateScalar makes (values +
  // errors + the collected overrides), so a field the reader is looking at
  // updates in place.
  const pathValidationTarget = useRef<string | null>(null);
  useEffect(() => {
    const previous = pathValidationTarget.current;
    pathValidationTarget.current = submittedSource;
    // Only a target change invalidates a stored verdict; within one target,
    // editing a value is what re-judges it.
    if (previous === submittedSource) return;
    const stored = readAdvancedValues();
    for (const option of schemaOptions) {
      if (!option.pathKind) continue;
      const field = stored[option.wireField];
      if (!field) continue;
      const value = field.value;
      if (typeof value !== "string" || value.trim() === "") continue;
      // Every stored value is re-judged for the new target: a flag this pass
      // must SET is invisible in the record it is reading (the previous
      // target's verdict may have been "valid"), so the pass cannot skip the
      // unflagged ones.
      validatePath(value, schemaPathKind(option.pathKind)).then(
        (result) => {
          // A later edit owns this field now, even if it returned to the same
          // text - and a second target change owns the verdict: its own run has
          // already re-stamped the target this one was registered under, so
          // this response no longer describes the target in front of the
          // reader.
          if (pathValidationTarget.current !== submittedSource) return;
          const current = readAdvancedValues();
          if (current[option.wireField] !== field) return;
          const next: AdvancedValues = { ...current, [option.wireField]: { value, invalid: !result.valid } };
          setAdvancedValues(next);
          setAdvancedOverrides(collectAdvancedOverrides(schemaOptions, next));
          setAdvancedErrors((prev) => ({
            ...prev,
            [option.wireField]: result.valid ? "" : (result.error ?? "invalid path"),
          }));
        },
        // A failing validator never blocks (fail-open), matching the panel.
        () => {},
      );
    }
  }, [
    submittedSource,
    schemaOptions,
    validatePath,
    readAdvancedValues,
    setAdvancedValues,
    setAdvancedOverrides,
    setAdvancedErrors,
  ]);
  // The seed both picker surfaces open from when no directory is committed yet.
  // It is the CONTROLLER's own last accepted directory, so a remote host's
  // picker must not start there: the picker validates its opening path before
  // showing anything, and a controller path usually does not exist on the other
  // machine, so remote browsing began by refusing a stranger's directory.
  // A remote picker opens from the committed
  // cwd, or the selected host's home when there is none.
  const pickerFallbackDir = isLocalHost(submittedSource) ? getGlobalLastWorkingDir() : "";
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

  // A refresh triggered by a selection toggle keeps the previous response on
  // the loading state (see usePluginPreview), so the disclosure and its list
  // stay mounted instead of flashing an empty "Inspecting plugins…" panel.
  const previewResponse = pluginSelectionSupported ? (pluginPreview.state.response ?? null) : null;
  const configuredPluginNames = previewResponse ? selectedPluginNames(pluginSelection, previewResponse) : [];
  const currentSelectionIssues =
    pluginPreview.state.status === "ready" ? pluginSelectionIssues(pluginSelection, pluginPreview.state.response) : [];
  const explicitSelectionLoading =
    pluginSelectionSupported && pluginSelection.mode === "explicit" && pluginPreview.state.status === "loading";
  // The plugin preview is the CONTROLLER's own inspection (evener/plugin/preview
  // answers for this hub's host). A remote launch runs on the selected source's
  // own hub, which resolves its own plugins, so a controller-local "this plugin
  // is missing/loading" is not evidence the remote launch cannot succeed and
  // must not disable Start or refuse the submit - the selection is forwarded and
  // the selected host validates it at start, the same authority model the cwd
  // preflight and provider check already follow. (Source-aware discovery needs
  // the evener/host/request proxy, absent from this branch.) The local path
  // keeps every gate unchanged.
  const pluginSelectionBlocked =
    !remoteLaunch && (explicitSelectionLoading || knownSelectionIssues.length > 0 || currentSelectionIssues.length > 0);

  // Writing the prompt is what starting an agent IS, so the caret starts
  // there rather than on whichever field happens to be first in the DOM. A
  // dedicated effect, not folded into the catalog loading below: an unrelated
  // fetch refactor must never silently change focus behavior.
  useMountAutofocus(textareaRef, focused);

  // Draft defaults and URL prefill are owned above the form's lifetime.
  // Load the host-dependent catalogs and focus the current prompt. Reloaded
  // when the selected host changes (component 07b): harnesses and launch
  // schema describe the host, so a remote selection must not keep showing the
  // controller's lists - neither while the new host's answer is in flight (the
  // switch clears them) nor after it fails, when a retained catalog would let
  // the user pick a harness the selected host does not have.
  const catalogHostRef = useRef(submittedSource);
  // The host whose harness catalog and launch schema are the answers in hand
  // (null until the current host's first load ANSWERS - a failed load settles
  // without being an answer). The reconciliation below must not read a catalog
  // that has not answered yet, or an empty one would read as "the host offers
  // nothing" and wipe a perfectly valid draft. Tracked PER CATALOG because the
  // two loads answer and fail independently: a host that answers one and
  // refuses the other still owns the half it answered, and only that half may
  // be reconciled against it.
  const [schemaHostSettled, setSchemaHostSettled] = useState<string | null>(null);
  // True while the CURRENT host's answers are outstanding. A switch is pending
  // because the catalogs have just been cleared and the draft's host-derived
  // launch config has not been reconciled against the new host's, so a submit in
  // that window could carry a value the host does not offer. A mount that starts
  // on a REMOTE draft is pending for the same reason: drafts persist at module
  // scope, so the form can come back with a remote source and a launch config
  // chosen from that host's (or another one's) catalogs before this mount has
  // heard an answer from it. A LOCAL mount is deliberately still not pending:
  // nothing about it is host-derived, so the form stays startable exactly as it
  // was before host routing existed.
  const [harnessReadPending, setHarnessReadPending] = useState(() => !isLocalHost(submittedSource));
  const [schemaReadPending, setSchemaReadPending] = useState(() => !isLocalHost(submittedSource) || !nativeSettings);
  const hostCatalogPending = harnessReadPending || (nativeSettings && schemaReadPending);
  // A failed catalog read (a full forwarded-read pool, a host briefly
  // unreachable) is said, with a Retry: nothing else re-reads the catalogs
  // until the host changes. Retry bumps catalogRetryRevision, which re-runs the
  // load below without the host-change reset, so the draft keeps what it has.
  // Each catalog's failure is kept on its own, so a host refusing both says both.
  const [hostCatalogErrors, setHostCatalogErrors] = useState<{
    harnesses?: { host: string; message: string };
    schema?: string;
  }>({});
  const harnessError = hostCatalogErrors.harnesses;
  // Native text needs no discovered profile. A saved attachment still needs this host's answer.
  const nativeTextWithoutCatalog =
    harness === "evener" &&
    harnessError?.host === submittedSource &&
    harnessesHostSettled !== submittedSource &&
    attachments.items.length === 0;
  const harnessUnavailable = harness !== "" && !selectedHarness && !nativeTextWithoutCatalog;
  const hostCatalogErrorText = [
    harnessError?.host === submittedSource
      ? `Couldn't load this host's harnesses: ${harnessError.message}.`
      : harnessUnavailable &&
        harness !== "evener" &&
        harnessesHostSettled === submittedSource &&
        `This host didn't offer ${harness}. Check its installation and acp-harnesses.toml, then retry, or choose another harness.`,
    nativeSettings &&
      hostCatalogErrors.schema !== undefined &&
      `Couldn't load this host's launch options: ${hostCatalogErrors.schema}.`,
  ]
    .filter(Boolean)
    .join(" ");
  const [catalogRetryRevision, setCatalogRetryRevision] = useState(0);
  const retryHostCatalogs = useCallback(() => setCatalogRetryRevision((revision) => revision + 1), []);
  // What the form asked a machine that was away has failed, and its return is no
  // change of host that would ask again.
  const awayHostRef = useRef<string | null>(null);
  const retryProviderSetup = providerSetup.retry;
  useEffect(() => {
    const returned = !startHostAway && awayHostRef.current === submittedSource;
    awayHostRef.current = startHostAway ? submittedSource : null;
    if (!returned) return;
    retryHostCatalogs();
    void retryProviderSetup();
  }, [startHostAway, submittedSource, retryHostCatalogs, retryProviderSetup]);
  // biome-ignore lint/correctness/useExhaustiveDependencies: catalogRetryRevision is a trigger-only dep - Retry bumps it to read both catalogs again
  useEffect(() => {
    let active = true;
    // A changed target retires the previous host's catalogs before the new
    // host's answer lands (and when it fails), so a retained list can never let
    // the reader pick a harness the selected host does not have.
    if (catalogHostRef.current !== submittedSource) {
      catalogHostRef.current = submittedSource;
      setHarnesses([]);
      setSchemaOptions([]);
      setHarnessReadPending(true);
      setSchemaReadPending(true);
      setHarnessesHostSettled(null);
      setSchemaHostSettled(null);
      // A plugin selection is a list of names resolved against the SELECTED
      // host's own preview, and a preview that fails for the new host never
      // reconciles it: pluginSelectionBlocked goes false again (no host that
      // never answered has reported an issue) while the previous host's explicit
      // names still ride combinedOverrides into the new host's preview, slash
      // catalog and thread/start. A selection this host cannot resolve is not a
      // selection, so a host switch drops it back to the host's own default -
      // the same reset chooseHarness applies when a harness does not
      // support plugin selection. Blocking until the new host's preview succeeds
      // instead would dead-end: the failed-with-no-list state renders no panel,
      // so no control is left to clear the block but Retry, which may never
      // succeed against the very selection it would retry.
      setPluginSelection({ mode: "default" });
      setKnownSelectionIssues([]);
    }
    setHostCatalogErrors({});
    void hostRequest(client, submittedSource, "evener/harnesses/list", {}).then(
      (r) => {
        if (!active) return;
        setHarnesses(r.data);
        setHarnessesHostSettled(submittedSource);
        setHarnessReadPending(false);
      },
      (err: unknown) => {
        if (!active) return;
        setHostCatalogErrors((errors) => ({
          ...errors,
          harnesses: { host: submittedSource, message: errorText(err) },
        }));
        setHarnessReadPending(false);
      },
    );
    return () => {
      active = false;
    };
  }, [client, submittedSource, setPluginSelection, setKnownSelectionIssues, catalogRetryRevision]);

  // ACP harness selectors: the descriptor carries options the host already
  // probed; a cold cache asks the host for one probe on selection. A harness
  // without advertised options - or one whose probe cannot run - shows no
  // selectors, and the launch never depends on them.
  useEffect(() => {
    setAcpConfigOptions([]);
    const selected =
      harnessesHostSettled === submittedSource
        ? harnesses.find((candidate) => candidate.id === (harness || "evener"))
        : undefined;
    if (selected?.kind !== "acp") return;
    if (selected.configOptions?.length) {
      setAcpConfigOptions(selected.configOptions);
      return;
    }
    let active = true;
    void hostRequest(client, submittedSource, "evener/harness/options", { harness: selected.id }).then(
      (r) => {
        if (active) setAcpConfigOptions(r.options ?? []);
      },
      () => {
        if (active) setAcpConfigOptions([]);
      },
    );
    return () => {
      active = false;
    };
  }, [client, submittedSource, harness, harnesses, harnessesHostSettled]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: entering a draft or retrying refreshes its native schema along with the harness catalog
  useEffect(() => {
    if (!nativeSettings) return;
    let active = true;
    void hostRequest(client, submittedSource, "evener/launch/schema", {}).then(
      (r) => {
        if (!active) return;
        setSchemaOptions(perLaunchEvenerOptions(r));
        setSchemaHostSettled(submittedSource);
        setHostCatalogErrors((errors) => ({ ...errors, schema: undefined }));
        setSchemaReadPending(false);
      },
      (err: unknown) => {
        if (!active) return;
        setHostCatalogErrors((errors) => ({ ...errors, schema: errorText(err) }));
        setSchemaReadPending(false);
      },
    );
    return () => {
      active = false;
    };
  }, [client, draft, submittedSource, catalogRetryRevision, nativeSettings]);

  useEffect(() => {
    // The Advanced-options maps are chosen from the launch schema alone, so
    // without a schema answer for this host there is no authority to filter
    // them.
    if (!nativeSettings || schemaHostSettled !== submittedSource) return;
    const offered = new Set(schemaOptions.map((option) => option.wireField));
    // An explicit Memory choice is consent, not preference: silently dropping
    // it on a host that never heard of the field would re-enable what the
    // person turned off, so it survives the switch and Start is held over it
    // instead (the memory hold by the submit button).
    const keeps = (field: string) => offered.has(field) || field === "memoryEnabled";
    const overrides = draft.fields.getState().advancedOverrides;
    const keptOverrides = Object.fromEntries(Object.entries(overrides).filter(([field]) => keeps(field)));
    if (Object.keys(keptOverrides).length !== Object.keys(overrides).length) {
      setAdvancedOverrides(keptOverrides);
    }
    const values = draft.fields.getState().advancedValues;
    const keptValues = Object.fromEntries(Object.entries(values).filter(([field]) => keeps(field)));
    if (Object.keys(keptValues).length !== Object.keys(values).length) {
      setAdvancedValues(keptValues);
    }
    // A choice kept in the values across an unoffering host (the filters above
    // preserve it) must ride submissions again once a host that offers the
    // field answers: the panel re-collects overrides only on edit, so without
    // this the toggle would show Off while the submission silently drops it.
    if (offered.has("memoryEnabled")) {
      const keptChoice = draft.fields.getState().advancedValues.memoryEnabled?.value;
      const currentOverrides = draft.fields.getState().advancedOverrides;
      if ((keptChoice === "true" || keptChoice === "false") && currentOverrides.memoryEnabled === undefined) {
        setAdvancedOverrides({ ...currentOverrides, memoryEnabled: keptChoice === "true" });
      }
    }
    // An error is state about a FIELD, not about the host: the error of a kept
    // field survives (it explains a validation the user still has to fix), while
    // a dropped field's error goes with the field. Clearing the whole map here
    // discarded the kept fields' errors - the fields stayed invalid with nothing
    // left saying why.
    const errors = draft.fields.getState().advancedErrors;
    const keptErrors = Object.fromEntries(Object.entries(errors).filter(([field]) => offered.has(field)));
    if (Object.keys(keptErrors).length !== Object.keys(errors).length) {
      setAdvancedErrors(keptErrors);
    }
  }, [
    nativeSettings,
    schemaHostSettled,
    submittedSource,
    schemaOptions,
    draft,
    setAdvancedOverrides,
    setAdvancedValues,
    setAdvancedErrors,
  ]);
  // Persisted defaults span every project, so only an explicitly global Evener
  // catalog has authority to sweep them. Picker catalogs may belong to another
  // harness or directory. Refresh/unmount retires the request for all consumers.
  // biome-ignore lint/correctness/useExhaustiveDependencies: auth generation and provider instances trigger a fresh global catalog
  useEffect(() => {
    if (!nativeSettings) return;
    // A host change owes a fresh answer: the previous host's list says nothing
    // about the one selected now, so the gate reopens until this host's lands.
    if (modelHostRef.current !== submittedSource) {
      modelHostRef.current = submittedSource;
      setModelHostSettled(null);
    }
    // Only a request started while the completion's own refresh work is live
    // belongs to it, and only for its originating draft. The revision is
    // deliberately not part of this test: an explicit choice made while the
    // refresh was pending must still be shielded from that refresh's cleanup.
    const owned = completionOwned.current;
    const ownedHere =
      owned !== null &&
      !owned.finished &&
      owned.attempt.generation === providerCompletionGeneration.current &&
      owned.attempt.draft === draft
        ? owned
        : null;
    if (ownedHere !== null) ownedHere.outstanding += 1;
    let ownedSettled = false;
    const settleOwned = () => {
      if (ownedHere === null || ownedSettled) return;
      ownedSettled = true;
      ownedHere.outstanding -= 1;
      if (ownedHere.finished && ownedHere.outstanding === 0 && completionOwned.current === ownedHere) {
        completionOwned.current = null;
      }
    };
    const request = {
      active: true,
      promise: hostRequest(client, submittedSource, "model/list", { harness: "evener", includeDisabled: true }),
      completionOrigin: ownedHere === null ? null : ownedHere.attempt.draft,
    };
    setGlobalModelRequest(request);
    request.promise.then(
      (r) => {
        settleOwned();
        if (!request.active) return;
        // An answer - the host's own list, for the host it names.
        setModelHostSettled(submittedSource);
        // model/list can serialize an empty Go slice as `data: null`
        // (appwire.ModelListResponse.Data carries no omitempty). Normalize here
        // so the sweep never iterates a non-iterable and skips its work.
        // Persisted defaults are the CONTROLLER's own localStorage, and a
        // remote host's catalog describes only that host. Sweeping local
        // defaults against it would permanently delete models the controller
        // still offers. Only the local host's catalog has authority here; a
        // remote draft is validated against the remote list by the effect
        // below, which never writes storage.
        // A completion's own refresh may add or retire display rows, but it
        // must not rewrite the controller's saved defaults for its origin.
        if (isLocalHost(submittedSource) && request.completionOrigin !== draft) sweepStaleModels(r.data ?? []);
      },
      () => {
        settleOwned();
        // A refusal is a SETTLEMENT, not an answer: it releases the submit gate
        // (an offline host must not hold Start hostage - the same rule the
        // harness/schema gate follows) while the draft validator below still
        // clears a model this host turns out not to serve.
        if (request.active) setModelHostSettled(submittedSource);
      },
    );
    return () => {
      request.active = false;
      settleOwned();
    };
  }, [client, submittedSource, providerSetup.instances, credentialsGeneration, nativeSettings]);

  // Validate each entered draft independently of storage: an earlier sweep may
  // already have deleted its saved model while the live draft still retains it.
  // Navigation does not cancel origin-owned validation; provider refresh does.
  //
  // The catalog it judges against is the SELECTED host's (component 07b): the
  // routed model/list answers for that host, so a draft's model is discarded
  // when the host does not offer it. Storage stays the controller's business -
  // the sweep above is local-only - so this path never writes a saved default.
  useEffect(() => {
    if (!globalModelRequest || !usesEvenerModels) return;
    // The completion's own catalog refresh must not erase a choice the person
    // preserved into the flow it originates. Every other draft - and every
    // later ordinary refresh - keeps its usual validation.
    if (globalModelRequest.completionOrigin === draft) return;
    const initial = draft.fields.getState();
    if (!initial.model) return;
    globalModelRequest.promise.then(
      (r) => {
        const current = draft.fields.getState();
        if (!globalModelRequest.active || current.model !== initial.model || current.harness !== initial.harness)
          return;
        const models = filterSessionModels(
          r.data ?? [],
          providerSetup.instances,
          sessionInstances,
          submittedSource,
          providerInstancesSettled,
        );
        const verdict = modelValidityAgainstList(initial.model, models);
        if (verdict === "stale" || verdict === "malformed") {
          draft.fields.setState({ model: "", staleModelNotice: initial.model });
        }
      },
      () => {},
    );
  }, [
    draft,
    globalModelRequest,
    usesEvenerModels,
    providerSetup.instances,
    providerInstancesSettled,
    sessionInstances,
    submittedSource,
  ]);

  // Pane-level merged catalog for the Effort select's per-model ladder: the
  // same model/list catalog the pickers load on demand. Reloads with the
  // harness/cwd scope, exactly like loadCatalog itself. Fail-open: a rejected
  // load leaves modelCatalog null and the select on the fallback ladder.
  // Debounced because cwd updates straight from the path field's onChange. The
  // catalog is scoped by harness+cwd, so it settles with the path instead of
  // chasing every keystroke; model pickers call the same keyed loader on
  // demand.
  // biome-ignore lint/correctness/useExhaustiveDependencies: harness/cwd are trigger-only deps - the effect body only snapshots them into requestScope, but must re-run (and re-stamp) whenever the scope they define changes, same idiom as the cursor-restore layout effect in the composer
  useEffect(() => {
    if (!nativeSettings) return;
    let active = true;
    // The scope this request fetches for, stamped on commit below. A scope
    // change re-runs the effect and retires the previous run via active, so
    // only the latest scope's response commits its stamp. loadCatalog's own
    // identity is the full refresh-trigger key (client, harness, cwd,
    // instances, generation), so stamping it invalidates the snapshot across
    // credential/client refreshes too — not just scope changes.
    const requestScope = `${harness}\0${cwd}`;
    const requestLoader = loadCompleteCatalog;
    const settle = setTimeout(() => {
      loadCompleteCatalog().then(
        (catalog) => {
          if (active) {
            setModelCatalog((previous) => mergeCatalogSnapshot(previous, catalog));
            setModelCatalogStamp({ scope: requestScope, loader: requestLoader });
          }
        },
        () => {
          // Fail the stamp closed on refresh failure: the merged catalog
          // keeps serving display, but validation must not accept values
          // against a snapshot a failed refresh may have left behind.
          if (active) setModelCatalogStamp(null);
        },
      );
    }, CATALOG_SETTLE_MS);
    return () => {
      active = false;
      clearTimeout(settle);
    };
  }, [loadCompleteCatalog, nativeSettings]);
  // The catalog pre-start /model validation may read: the pane catalog only
  // when its stamp matches the current scope AND the current loader, null
  // otherwise. Display surfaces (pickers, effort ladder) keep the merged
  // catalog for continuity; validation fail-closes through the mismatch
  // window instead of accepting a value the new scope never offered.
  const scopedModelCatalog =
    modelCatalogStamp !== null &&
    modelCatalogStamp.scope === `${harness}\0${cwd}` &&
    modelCatalogStamp.loader === loadCompleteCatalog
      ? modelCatalog
      : null;
  // Proven staleness: a snapshot committed for a DIFFERENT scope or loader.
  // Unlike a never-committed catalog (stamp null), this is positive knowledge
  // that the snapshot on hand belongs elsewhere, so validation fail-closes on
  // it rather than treating the value as "don't know".
  const modelCatalogScopeMismatch =
    modelCatalogStamp !== null &&
    (modelCatalogStamp.scope !== `${harness}\0${cwd}` || modelCatalogStamp.loader !== loadCompleteCatalog);

  const allowAutomaticFallback = !remoteLaunch && usesEvenerModels && !providerConnectionScopeMatches;
  const slashModelMatch =
    pluginSelectionSupported && attachments.items.length === 0 && skillNames.length === 0 && commandNames.length === 0
      ? matchBuiltinInvocation(prompt, spawnBuiltinCommands())
      : null;
  const availableSlashCatalog =
    scopedModelCatalog === null
      ? null
      : {
          ...scopedModelCatalog,
          models: filterSessionModels(
            scopedModelCatalog.models,
            providerSetup.instances,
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
    instances: providerSetup.instances,
    selection: sessionInstances,
    source: submittedSource,
    settled: providerInstancesSettled,
    allowAutomaticFallback,
  };
  const availabilityDecision = resolveSessionLaunchModel(decisionInput);
  const slashPreview = slashModelMatch
    ? resolveSpawnBuiltinLaunch({
        match: slashModelMatch,
        remoteLaunch,
        scopedModelCatalog: availableSlashCatalog,
        effortCatalog: scopedModelCatalog,
        modelCatalogScopeMismatch,
        effortModel: slashEffortValidationModel({
          requested: slashModelMatch.command.id === "reasoning-effort" ? slashModelMatch.argsText.trim() : "",
          originalModel: advancedModel || model || resolvedDefaultModel,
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
  const providerChoiceRequired =
    !remoteLaunch && providerConnectionScopeMatches && model === "" && advancedModel === "";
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
  const modelTriggerLabel =
    modelTriggerState === "required"
      ? MODEL_CHOOSE_LABEL
      : advancedOverrideOwnsModel
        ? resolvedDefaultModel !== ""
          ? `${resolvedDefaultModel} (default)`
          : "(default)"
        : modelDecision.primary === ""
          ? "(default)"
          : modelDecision.automatic && !modelDecision.fallback
            ? `${modelDecision.primary} (default)`
            : modelDecision.primary;
  const currentLaunch = {
    scope: `${harness}\0${cwd}`,
    scopeMismatch: modelCatalogScopeMismatch,
    fastCheapModel: resolvedDefaults?.fastCheapModel,
    modelFallbacks: resolvedDefaults?.modelFallbacks,
    ...decisionInput,
  };
  const launchDecisionRef = useRef(currentLaunch);
  launchDecisionRef.current = currentLaunch;

  // Branch HEAD resolution (floor §1.7): the readout is read-only, so HEAD is
  // its ONLY source - re-resolved on every working-dir change with no
  // user-edited escape hatch to respect. `active` still guards a late response
  // from a directory the user has already navigated away from.
  useEffect(() => {
    if (cwd.trim() === "") return undefined;
    let active = true;
    resolveHeadBranch(client, cwd, submittedSource).then((head) => {
      if (active) setBranchHead({ cwd, host: submittedSource, head });
    });
    return () => {
      active = false;
    };
  }, [client, cwd, submittedSource]);

  // Resolve the same layered launch config thread/start uses. Credential and
  // instance changes re-resolve; draft-only availability filtering stays in the
  // adoption effect. Fail open when no cwd or the resolve request fails.
  // biome-ignore lint/correctness/useExhaustiveDependencies: credentialsGeneration and providerSetup.instances are trigger-only dependencies that refresh resolved defaults after host configuration changes
  useEffect(() => {
    if (!nativeSettings || cwd.trim() === "") {
      setDefaultPreview(null);
      setResolveStatus("pending");
      return undefined;
    }
    let active = true;
    setDefaultPreview(null);
    setResolveStatus("pending");
    const settle = setTimeout(() => {
      resolveConfig(mergeAccessModeSandbox(advancedOverrides, accessMode) ?? {}).then(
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
    providerSetup.instances,
  ]);

  // The Effort ladder belongs to the model that will actually launch, in the
  // same precedence thread/start applies (floor §1.11, spawnSchema's
  // resolveScalars): an Advanced-options model override first, then the
  // top-level chip, then the hub's resolved default for this cwd.
  // advancedModel itself is derived above, next to the override state.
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
  // The effort a session started now would inherit, once launch/resolve has
  // landed with one: the open list names it on the empty option's
  // "(default)", and the closed readout shows it as the effort itself.
  const resolvedEffortDefault =
    typeof resolvedDefaults?.reasoningEffort === "string" ? resolvedDefaults.reasoningEffort.trim() : "";
  const effortDefault =
    winningReasoningEffort !== "" && activeReasoningEffort === "" ? undefined : resolvedEffortDefault;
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
  // The row and the dialog name the same destination, and the access summary
  // and its note read the same resolution, so each is derived once.
  const cwdText = cwd === "" ? "Choose a folder" : cwd;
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

  // Both picker surfaces browse the selected host, so the path they return is a
  // directory on that host: its draft targets that host, whichever one it named
  // before. A harness chosen in the form comes along, unless the directory's
  // draft already holds a choice made for this same host.
  function changeWorkingDirectory(path: string): void {
    const { harness: chosenHarness, harnessChosen } = draft.fields.getState();
    const next = selectSpawnDirectory(path);
    const hostChanged = retargetSpawnDraft(next, submittedSource);
    // Path verdicts stored with the draft came from its previous host.
    if (hostChanged) pathValidationTarget.current = null;
    if (harnessChosen && !next.busyRef.current && (hostChanged || !next.fields.getState().harnessChosen)) {
      chooseHarness(next, chosenHarness);
    }
    const outcome = carryPendingShare(draft, next);
    if (outcome === "pending") {
      toasts.push("info", "Shared files stayed on the previous project while images finish preparing.", "share-carry");
    } else if (outcome === "destination-full") {
      toasts.push(
        "info",
        "Shared files stayed on the previous project because this draft is at the attachment limit.",
        "share-carry",
      );
    }
  }
  // The ACP-held row shows the retained mode; the native row shows the
  // resolved effective access. Both stay derived once, read where the row and
  // the dialog agree.
  function accessRowValue(): string {
    if (acpConfinement) return accessModeForSandbox(sandboxOverride ?? "")?.label ?? sandboxOverride ?? "";
    if (resolveStatus === "ready") return effectiveAccess?.label ?? (effectiveSandbox || "inherited");
    if (resolveStatus === "error") return "Unresolved";
    return "Resolving…";
  }
  function accessRowNote(): string {
    if (acpConfinement) {
      return "An installed harness runs outside Evener's sandbox, so this choice cannot be applied to it. Clear it to start.";
    }
    if (resolveStatus === "ready") {
      return `${advancedSandboxOverride ? "Set by the Advanced sandbox override." : "Set by Access mode."}${
        effectiveAccessDescription ? ` ${effectiveAccessDescription}` : ""
      }`;
    }
    if (resolveStatus === "error")
      return "Effective access is unresolved because launch settings could not be resolved.";
    return "Effective access is being resolved.";
  }
  const accessValue = accessRowValue();
  const accessNote = accessRowNote();

  const [advancedOpen, setAdvancedOpen] = useState(false);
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

  // An automatic fallback derives its own display/launch effort without
  // discarding the choice that the restored model can use again. Other known
  // ladder changes clear an unsupported choice; unknown ladders never do.
  useEffect(() => {
    if (automaticFallback || knownEffortLevels === null || scopedModelCatalog === null) return;
    if (reasoningEffort !== "" && reasoningEffort !== "none" && !knownEffortLevels.includes(reasoningEffort)) {
      setReasoningEffort("");
    }
  }, [automaticFallback, knownEffortLevels, reasoningEffort, setReasoningEffort, scopedModelCatalog]);

  function handlePluginSelectionChange(next: PluginSelectionState): void {
    setKnownSelectionIssues((issues) => {
      if (next.mode === "default") return [];
      const selectedNames = new Set(next.names);
      return issues.filter((issue) => selectedNames.has(issue.name));
    });
    setPluginSelection(next);
  }

  function chooseHarness(target: SpawnDraft, next: string): void {
    target.fields.setState({ harness: next, harnessChosen: true });
    if (!harnessSupportsPluginSelection(next, harnesses)) {
      target.fields.setState({ pluginSelection: { mode: "default" }, knownSelectionIssues: [] });
    }
    // Switching to a non-evener harness always blanks the model; switching to a
    // evener-model harness only blanks a value that isn't already provider/model
    // shaped (floor §1.10).
    const { model: current } = target.fields.getState();
    if (!harnessUsesEvenerModels(next, harnesses) || !current.includes("/")) setDraftField(target, "model", "");
  }

  // Touching the visible top-level Model or Effort control is the user's newest
  // intent, so a standing Advanced-options override for that SAME field must not
  // silently win at submit (roborev: the chip would display the new value while
  // thread/start launched the stale override). Clear only that field's raw
  // advanced value and its collected override - the Advanced panel must not keep
  // displaying a value that is no longer launched. The OTHER field's override is
  // deliberately untouched, and an Advanced override set afterwards still wins.
  function clearAdvancedOverride(wireField: "model" | "reasoningEffort"): void {
    setAdvancedValues((prev) => {
      if (!(wireField in prev)) return prev;
      const next = { ...prev };
      delete next[wireField];
      return next;
    });
    setAdvancedOverrides((prev) => {
      if (prev[wireField] === undefined) return prev;
      const next = { ...prev };
      delete next[wireField];
      return next;
    });
  }

  function handleModelChange(next: string): void {
    // The act of choosing is what the completion fences on; record it even
    // when the picker lands on the value already shown.
    markModelChoice(draft);
    setModel(next);
    clearAdvancedOverride("model");
    if (next !== "") setStaleNotice(null); // any new model clears the discard notice (floor §1.10)
  }

  // Advanced-options edits are the panel's own user entry points. Only a change
  // to the per-launch model field is a model choice; path validation and other
  // automatic writes go through setAdvancedValues directly and never mark one.
  function handleAdvancedValuesChange(next: AdvancedValues): void {
    const previous = draft.fields.getState().advancedValues;
    setAdvancedValues(next);
    // The panel writes a fresh field object for the field the user touched;
    // untouched fields keep their reference. Identity therefore records a
    // same-value Advanced model pick too, while automatic path re-validation
    // (which rewrites only its own path field) does not mark a model choice.
    if (previous.model !== next.model) markModelChoice(draft);
  }

  function handleEffortChange(next: string): void {
    setReasoningEffort(next);
    clearAdvancedOverride("reasoningEffort");
  }

  // The picker already loaded the picked entry's catalog (with
  // reasoningEffortLevels / supportsReasoning) when the user selected a model;
  // merge that entry into the pane-level modelCatalog so the Effort ladder is
  // correct immediately. Without this, the Effort select waits for the
  // pane-level debounced catalog load (which may have failed enrichment, or
  // not landed yet) and falls back to the generic ladder instead of the
  // model's own.
  function handleModelPickEntry(entry: ModelCatalogEntry): void {
    handleModelChange(`${entry.provider}/${entry.model}`);
    setModelCatalog((prev) => {
      const models = prev?.models ?? [];
      const recent = prev?.recent ?? [];
      const diagnostics = prev?.diagnostics ?? [];
      const key = `${entry.provider}/${entry.model}`;
      const idx = models.findIndex((m) => `${m.provider}/${m.model}` === key);
      if (idx >= 0) {
        const nextModels = [...models];
        nextModels[idx] = mergeCatalogEntry(nextModels[idx], entry);
        return { models: nextModels, recent, diagnostics };
      }
      return { models: [...models, entry], recent, diagnostics };
    });
    // The successful picker load already stamped its complete raw response;
    // this merge contributes only the picked entry's richer metadata.
  }

  function handlePromptKeyDown(event: React.KeyboardEvent<HTMLDivElement>): void {
    // Inline slash-completion's own keyboard mechanics, ADAPTED for Spawn's
    // submit model (deliberately NOT a verbatim Composer port - Composer's
    // Enter sends, Spawn's plain Enter is a newline and only Mod/Ctrl+Enter
    // submits): ArrowUp/Down move the highlighted option (wrapping at both
    // ends) OVER the caret rather than moving the caret itself, unmodified Tab
    // OR unmodified non-composing Enter commits the highlighted option,
    // Escape dismisses without touching the prompt. Modified Tab (notably
    // Shift+Tab) falls through for focus navigation. The committing Enter never
    // steals a submit path - it IS the newline key in Spawn, and
    // Mod/Ctrl+Enter always falls through to the submit branch below even
    // with the menu open. Shift+Enter, Alt+Enter, and composing Enter keep
    // their existing behavior (newline/composition).
    if (handleSlashKeyDown(event) || handleFileKeyDown(event)) return;
    // ⌘/Ctrl+Enter submits (floor §1.12).
    if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
      event.preventDefault();
      void handleSpawn();
    }
  }

  function handlePaste(event: React.ClipboardEvent<HTMLDivElement>): void {
    const files = filesFromClipboard(event.clipboardData);
    if (files.length > 0) attachments.ingestFiles(files, (message) => toasts.push("error", message));
  }

  const sessionModelExcluded = usesEvenerModels && (modelDecision.excluded || modelDecision.secondaryExcluded);

  function captureLaunchPrompt() {
    const { promptRevision, pendingShares } = draft.fields.getState();
    // Snapshot settled attachments and their tile keys together with the prompt
    // before directory preflight or creation awaits, so anything staged during
    // the wait stays in the draft rather than riding the earlier launch.
    const submittedAttachments = attachments.toInputAttachments();
    // The identities of exactly the tiles `toInputAttachments` carries: a tile
    // still encoding has no bytes on the launch and cannot place its share.
    const submittedStagedIds = new Set(stagedIdsOf(attachments.items.filter(carriesBytes)));
    const submittedMarkers = new Set(submittedAttachments.map((item) => attachmentMarkerKey(item.kind, item.marker)));
    return {
      revision: promptRevision,
      shareIds: pendingShares
        .filter((share) => shareIsPlaced(share, prompt, submittedStagedIds))
        .map((share) => share.id),
      attachments: submittedAttachments,
      submittedMarkers,
    };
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
    settleStartedForm(draft, clientMutationId, () => {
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
      if (draft.fields.getState().promptRevision === submission.revision) {
        updatePrompt("");
      }
      attachments.clearSubmitted(submission.submittedMarkers);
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

  // The dir-picker's "last accepted directory" seed (GLOBAL_LAST_WORKING_DIR_KEY)
  // is the CONTROLLER's own browse history: it seeds this hub's pickers, local
  // ones included. A remote target's cwd belongs to the SELECTED HOST, so
  // recording it would open the next local picker at a path that usually does
  // not exist here.
  const commitLastWorkingDir = useCallback(
    (path: string) => {
      if (!remoteLaunch) setGlobalLastWorkingDir(path);
    },
    [remoteLaunch],
  );

  const harnessOptions =
    harnesses.length > 0
      ? harnesses.map((h) => ({ value: h.id, label: h.label }))
      : [{ value: "evener", label: "evener" }];
  if (harnessUnavailable && !harnessOptions.some((option) => option.value === harness)) {
    harnessOptions.push({ value: harness, label: harness });
  }
  const hasSession = useHasSessionPane();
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
  // Files are opt-in end to end: this controller's handshake, the selected
  // host's own catalog answer, and the selected harness must all say the start
  // path takes {type:"file"} items. Anything less holds Start - for a local and
  // a remote launch alike - and the staged files stay in the draft.
  const carriesFiles = attachments.items.some((item) => (item.kind ?? "image") === "file");
  const controllerFileInput =
    ((connectionClient === client ? connectionFileInput : undefined) ??
      client?.initializeResult?.features?.fileInput) === true;
  const canStartWithFiles =
    controllerFileInput && harnessesHostSettled === submittedSource && selectedHarness?.fileInput === true;
  // References the saved form staged whose bytes did not come back with it.
  const unbackedReferences = (stagedImageRanges ?? []).filter((range) => {
    const key = attachmentMarkerKey(range.kind, range.marker);
    return (
      missingAttachments.includes(key) &&
      !attachments.items.some((item) => attachmentMarkerKey(item.kind, item.marker) === key)
    );
  });
  const hasUnbackedReference = unbackedReferences.length > 0;
  const settingsNotKept = omittedForm !== null && !holdsUnkeptSettings({ advancedOverrides, advancedValues });
  function removeUnbackedReferences(): void {
    for (const range of [...unbackedReferences].reverse()) {
      const { text, cursor } = textEditor.read();
      const stripped = stripMarkerAt(text, cursor, range);
      textEditor.write(stripped.value, stripped.cursor ?? cursor, undefined, stripped.splice);
    }
  }
  const fileStartBlocked = nativeSettings ? carriesFiles && !canStartWithFiles : attachments.items.length > 0;
  const startBlocked =
    busy ||
    startHostAway ||
    modelRequired ||
    sessionModelExcluded ||
    providerRequired ||
    providerInstancesPending ||
    pluginSelectionBlocked ||
    fileStartBlocked ||
    hasUnbackedReference ||
    harnessUnavailable ||
    hostCatalogPending ||
    modelHostPending ||
    memoryOffHeld;
  const startBlockedReason =
    !startBlocked || busy
      ? undefined
      : startHostAway
        ? "Waiting for the host to answer; Start is available when it does."
        : harnessUnavailable
          ? `This host hasn't offered ${harness}. Choose an available harness to start.`
          : providerRequired
            ? "Connect a provider to start."
            : modelRequired || sessionModelExcluded
              ? "Choose a model to start."
              : explicitSelectionLoading
                ? "Waiting for the host to answer; Start is available when it does."
                : pluginSelectionBlocked
                  ? "Resolve the plugin selection to start."
                  : fileStartBlocked
                    ? "This session can't take file attachments. Remove them to start."
                    : memoryOffHeld
                      ? memoryOffUnoffered
                        ? "The chosen host can't turn memory off for this session. Clear the Memory choice to start."
                        : "Waiting for the host to answer; Start is available when it does."
                      : hostCatalogPending || modelHostPending
                        ? "Waiting for the host to answer; Start is available when it does."
                        : undefined;
  const cwdSplit = cwd ? splitDirectoryPath(cwd) : null;
  const customHarnessLabel =
    harness !== "" && harness !== "evener"
      ? (harnessOptions.find((option) => option.value === harness)?.label ?? harness)
      : null;
  const advancedSummary = nativeSettings
    ? advancedSummaryLabel(Object.keys(advancedOverrides).length, manager, customHarnessLabel)
    : customHarnessLabel;
  const startTooltip =
    startBlockedReason ??
    `${prompt.trim() === "" && attachments.items.length === 0 ? "Start an empty session" : "Start session"} · ${chordLabel(["Mod", "Enter"])}`;
  return (
    <PaneScaffold mobileTitle="New session" scaffoldMarker="spawn">
      <div className={CLASS.form}>
        {staleNotice !== null && (
          <InlineNotice
            action={
              <IconButton
                label="Dismiss notice"
                icon={<CloseIcon />}
                variant="quiet"
                size="sm"
                onClick={() => setStaleNotice(null)}
              />
            }
          >
            Discarded last-used model {staleNotice} — no longer offered by this hub.
          </InlineNotice>
        )}
        {memoryOffUnoffered && (
          <InlineNotice
            action={
              <Button
                variant="quiet"
                size="sm"
                type="button"
                data-testid="spawn-memory-clear"
                onClick={() => {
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
              >
                Clear the Memory choice
              </Button>
            }
          >
            The chosen host can't turn memory off for this session.
          </InlineNotice>
        )}

        <div className={CLASS.promptIntro} data-testid="spawn-prompt-intro">
          <h2 className={CLASS.promptHeading}>What's next?</h2>
        </div>

        {providerRequired && (
          <InlineNotice
            data-testid="spawn-provider-prerequisite"
            action={
              <>
                {providerSetupIsLocal && (
                  <Button variant="secondary" onClick={openProviderSetup}>
                    Connect provider
                  </Button>
                )}
                <Button variant="quiet" onClick={() => void providerSetup.retry()}>
                  Retry provider check
                </Button>
              </>
            }
          >
            {providerSetupIsLocal
              ? "Connect a provider to use a model. Sign in or add an API key here."
              : `No provider is configured on ${remoteSourceLabel}. Configure one on that host to use a model.`}
          </InlineNotice>
        )}
        {usesEvenerModels && providerSetup.status === "error" && (
          <InlineNotice
            tone="danger"
            live="status"
            action={
              <>
                <Button onClick={() => void providerSetup.retry()}>Retry provider check</Button>
                {providerSetupIsLocal && (
                  <Button variant="quiet" onClick={openProviderSetup}>
                    Review providers
                  </Button>
                )}
              </>
            }
          >
            Could not check provider configuration.
          </InlineNotice>
        )}

        {/* The prompt shares its card and attachment controls with the session composer. */}
        {/* The positioned anchor for the inline slash menu above the card -
            PromptCard's props are field/leading/actions only, so the menu
            cannot go inside it (nor is Composer's own menu inside its card
            either - it sits in Composer.tsx's positioned .formAnchor
            wrapper). Rendered as this wrapper's first child, mirroring
            Composer's anchor-above-card placement. */}
        <div className={CLASS.promptAnchor}>
          {slashOpen && (
            <SlashCompletionMenu
              id={slashListboxId}
              items={slashItems}
              activeKey={slashActiveKey}
              onSelect={commitSlashCompletion}
            />
          )}
          {fileOpen && (
            <FileCompletionMenu
              id={fileListboxId}
              query={fileToken?.query ?? ""}
              items={fileItems}
              highlightedIndex={fileActiveIndex}
              placement="below"
              showLoader={fileShowLoader}
              truncated={fileTruncated}
              onSelect={commitFileCompletion}
            />
          )}
          <Dropzone
            disabled={!acceptsAttachments}
            onFiles={(files) => attachments.ingestFiles(files, (message) => toasts.push("error", message))}
          >
            <PromptCard
              data-testid="spawn-prompt-card"
              controlsTestId="spawn-controls"
              field={
                <SkillEditor
                  ref={textareaRef}
                  value={
                    nativeSettings
                      ? { text: prompt, skillNames, commandNames, mentions, stagedImageRanges }
                      : { text: prompt, skillNames: [], stagedImageRanges }
                  }
                  restoreEpoch={restoreEpoch + selectionRestoreRevision}
                  aria-controls={slashActiveId ? slashListboxId : fileOpen ? fileListboxId : undefined}
                  aria-activedescendant={slashActiveId ?? fileActiveId ?? undefined}
                  skillDetails={(name) =>
                    catalogResponse.skills?.find((item) => item.name === name)?.description ??
                    `${name} — no longer in this launch catalog`
                  }
                  commandDetails={(name) =>
                    catalogResponse.commands.find((item) => slashCommandInvocation(item) === `/${name}`)?.description ??
                    `${name} — no longer in this launch catalog`
                  }
                  onChange={(value: SkillEditorValue, caret, meta) => {
                    textRef.current = value.text;
                    updateSpawnPrompt(draft, value, meta?.replacedRange);
                    const masked = maskSkillAtoms(value);
                    const tokens = resolveCompletionTokens(
                      masked,
                      caret,
                      Boolean(meta?.isPaste),
                      protectedMarkerRangesFor(masked),
                    );
                    setSlashToken(tokens.slashToken);
                    setFileToken(tokens.fileToken);
                  }}
                  onSelectionChange={(caret) => {
                    const fields = draft.fields.getState();
                    const masked = maskSkillAtoms({
                      text: fields.prompt,
                      skillNames: fields.skillNames,
                      commandNames: fields.commandNames,
                      mentions: fields.mentions,
                    });
                    const tokens = resolveCompletionTokens(masked, caret, false, protectedMarkerRangesFor(masked));
                    setSlashToken(tokens.slashToken);
                    setFileToken(tokens.fileToken);
                  }}
                  onKeyDown={handlePromptKeyDown}
                  onPaste={acceptsAttachments ? handlePaste : undefined}
                  // Blur is the slash menu's own "clicked/tabbed away
                  // entirely" close: without it a Tab-away leaves a stale
                  // menu. SlashCompletionMenu's own options preventDefault()
                  // on their mousedown specifically so a MOUSE click on an
                  // option never reaches this handler in the first place -
                  // see that component's own comment - so this only ever
                  // fires for a genuine "focus left the field".
                  onBlur={() => {
                    setSlashToken(null);
                    setFileToken(null);
                  }}
                  placeholder="How can I help? Tell me what needs doing. The more descriptive, the better."
                  aria-label="Prompt"
                  // The PromptCard around it draws the one border this field
                  // needs and owns the focus ring - without this the field drew
                  // its own box inside the card's, and its resize grabber floated
                  // loose in the corner between them.
                  // The page's primary input, so it opens at a size worth writing
                  // in rather than growing into one while keeping the settings
                  // list tight below it.
                  minLines={4}
                />
              }
              leading={
                /* The composer's own leading cluster (Composer.tsx's .leading):
                   attach at the start, then the model trigger hugged to effort
                   at the far end. All stay INSIDE the card's control row at
                   every width - choosing a model and an effort is the same act
                   wherever it happens, so it is the same component
                   (ModelSwitchTrigger) and the same StatusRow quiet-effort
                   recipe rather than a bespoke boxed variant below the card. */
                nativeSettings ? (
                  <div className={CLASS.leading}>
                    <AttachControl inputRef={fileInputRef} testId="spawn-attach" />
                    {/* The label follows the same rules the old desktop field's
                      did - the required-choice word when the hub has confirmed
                      no default (kata xgk8), otherwise the chosen model, the
                      resolved default model's own "<model> (default)", or
                      plain "(default)" until the resolve lands. */}
                    <ComposerModelSlot
                      state={modelTriggerState}
                      label={modelTriggerLabel}
                      value={model}
                      loadCatalog={loadCatalog}
                      refreshKey={modelListRevision}
                      onPick={handleModelPickEntry}
                      onOpenConnection={providerSetupIsLocal ? openProviderSetup : undefined}
                    />
                    {/* The selected model's ladder, the fallback when the catalog
                      can't say, and a disabled control when the model cannot
                      reason at all (effortDisabled) rather than no control -
                      pre-launch the setting is still discoverable beside the
                      model it belongs to. The card always offers an explicit
                      off, even when the ladder does not name "none". */}
                    <ReasoningEffortControl
                      levels={effortLevels}
                      current={activeReasoningEffort}
                      defaultLevel={effortDefault}
                      onChange={handleEffortChange}
                      testId="spawn-effort"
                      id="spawn-reasoning-effort"
                      ariaLabel="Prompt reasoning effort"
                      disabled={effortDisabled}
                      offerNone
                    />
                  </div>
                ) : (
                  (acpModelOption || acpEffortOption) && (
                    <div className={CLASS.leading}>
                      {/* Same widget and slot as the regular branch; only the catalog
                          source and the pick's meaning differ. */}
                      {acpModelOption && acpModelPicker && (
                        <ComposerModelSlot
                          state={acpModelExplicit ? "chosen" : "default"}
                          label={acpModelLabel}
                          value={acpModelValue}
                          loadCatalog={acpModelPicker.load}
                          onPick={(entry) => setHarnessOptionChoice(acpModelOption.id, entry.model)}
                        />
                      )}
                      {acpEffortOption && (
                        <ReasoningEffortControl
                          levels={acpEffortLevels}
                          current={acpEffortExplicit ? acpEffortChoiceLabel : ""}
                          defaultLevel={acpEffortDefaultLabel || undefined}
                          onChange={(label) => {
                            const chosen = acpEffortOptions.find((option) => (option.label || option.value) === label);
                            setHarnessOptionChoice(acpEffortOption.id, chosen?.value ?? label);
                          }}
                          testId="spawn-effort"
                          id="spawn-reasoning-effort"
                          ariaLabel="Prompt reasoning effort"
                        />
                      )}
                    </div>
                  )
                )
              }
              actions={
                <Tooltip label={startTooltip}>
                  <Button
                    variant="primary"
                    size="xs"
                    data-testid="spawn-submit"
                    data-compact-action={busy ? undefined : ""}
                    aria-label="Start"
                    icon={busy ? undefined : <SendIcon />}
                    onClick={() => void handleSpawn()}
                    disabled={startBlocked}
                  >
                    {busy ? (
                      <StartingLoader startedAt={busyStartedAt ?? Date.now()} />
                    ) : (
                      <span className={CLASS.submitLabel}>Start</span>
                    )}
                  </Button>
                </Tooltip>
              }
            />
          </Dropzone>
        </div>
        {startBlockedReason !== undefined && !fileStartBlocked && (
          <p className={CLASS.startReason} data-testid="spawn-start-reason">
            {startBlockedReason}
          </p>
        )}
        {fileStartBlocked && (
          <InlineNotice tone="danger" live="off" data-testid="spawn-file-unsupported">
            This harness can't take the staged attachments. Remove them to start, or choose a harness that accepts them.
          </InlineNotice>
        )}
        {hasUnbackedReference && (
          <UnbackedAttachmentNotice
            data-testid="spawn-unbacked-attachment"
            references={unbackedReferences}
            acceptsAttachments={acceptsAttachments}
            onRemove={removeUnbackedReferences}
          />
        )}
        {settingsNotKept && (
          <InlineNotice
            live="off"
            data-testid="spawn-settings-not-kept"
            action={
              <IconButton
                label="Dismiss notice"
                icon={<CloseIcon />}
                variant="quiet"
                size="sm"
                data-testid="spawn-settings-not-kept-dismiss"
                onClick={() => setOmittedForm(null)}
              />
            }
          >
            Environment values and inline MCP servers are not kept in the browser and must be entered again.
          </InlineNotice>
        )}
        {startDiagnostic && (
          <HarnessDiagnosticNotice
            data-testid="spawn-harness-diagnostic"
            diagnostic={startDiagnostic.diagnostic}
            text={startDiagnostic.text}
          />
        )}

        {/* The same AttachmentTile the session composer draws (kata kbg7):
            staging an image is one act, so it looks like one thing whichever
            surface starts it. The tile is also the whole pending signal - it
            deliberately says nothing in words, since a pending attachment
            resolves in a few frames and this UI cannot report progress it
            does not have (widgets/skeleton's honest-liveness rule). */}
        {attachments.items.length > 0 && (
          <div className={CLASS.attachments} data-testid="spawn-attachments">
            {attachments.items.map((item) => (
              <AttachmentTile
                key={item.marker}
                item={item}
                onRemove={() => {
                  // The share keeps the tile's id, which the launch no longer
                  // carries, so a removed tile can never claim a placement.
                  attachments.removeItem(item.marker, item.kind);
                }}
              />
            ))}
          </div>
        )}

        {/* The modelRequired note lives with the card's own model trigger
            above: it explains why Start is disabled, so it sits beside the
            control it names rather than in a form row that no longer exists. */}
        {(modelRequired || sessionModelExcluded) && !providerRequired && (
          <InlineNotice live="alert" data-reason={noDefaultModel ? "no-default-model" : "provider-model"}>
            {noDefaultModel
              ? "This hub has no default model configured — choose one to start."
              : "Choose one of the connected provider's models to start."}
          </InlineNotice>
        )}

        {hostCatalogErrorText !== "" && (
          <InlineNotice
            tone="danger"
            live="status"
            data-testid="spawn-host-catalog-error"
            action={
              <Button variant="quiet" type="button" onClick={retryHostCatalogs}>
                Retry
              </Button>
            }
          >
            {hostCatalogErrorText}
          </InlineNotice>
        )}

        {connectingProvider !== null && providerSetupIsLocal && (
          <ConnectProviderDialogBoundary
            key={dialogChunkVersion}
            onRetry={retryProviderDialog}
            reloadAvailable={dialogReloadAvailable}
            onClose={closeProviderSetup}
          >
            <Suspense
              fallback={
                <Dialog open onClose={closeProviderSetup} title="Connect provider">
                  <Loader label="Loading…" />
                </Dialog>
              }
            >
              <ProviderDialog onClose={closeProviderSetup} onConnected={providerConnected} />
            </Suspense>
          </ConnectProviderDialogBoundary>
        )}
        {acceptsAttachments && (
          <ImagePickerInput
            inputRef={fileInputRef}
            onFiles={(files) => attachments.ingestFiles(files, (message) => toasts.push("error", message))}
          />
        )}

        <div className={CLASS.mobileConfig} data-testid="spawn-mobile-config">
          <MobileSettingRows
            harness={harness || "evener"}
            harnessOptions={harnessOptions}
            onHarnessChange={(next) => chooseHarness(draft, next)}
            cwd={cwd}
            onCwdChange={changeWorkingDirectory}
            complete={complete}
            validatePath={validatePath}
            createDirectory={createDirectory}
            listRecents={listRecents}
            fallbackDir={pickerFallbackDir}
            onCwdPanelClose={commitLastWorkingDir}
            branch={branch}
            hostOptions={showHostPicker ? displaySources : []}
            hostValue={displayHostChoice}
            hostLabel={displayHostLabel}
            connectingHosts={connectingHosts}
            onHostSelect={selectHost}
            onHostConnect={connectHost}
            onConnectHost={openHostsSettings}
            accessMode={accessMode}
            accessOptions={nativeSettings || acpConfinement ? accessOptions : []}
            effectiveAccessLabel={accessValue}
            advancedAccessOverride={advancedSandboxOverride}
            onAccessChange={changeAccessMode}
            pluginPreview={pluginPreview.state}
            pluginSelection={pluginSelection}
            pluginsSupported={pluginSelectionSupported}
            onPluginSelectionChange={handlePluginSelectionChange}
            onPluginRetry={pluginPreview.retry}
          />
        </div>

        {/* The settings the launch starts from, as quiet disclosure rows in
            one hairline-divided list. The host row leads because the folder
            list, recents, and validation all come from the selected machine. */}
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
                    selectHost(id);
                  }}
                  onConnect={connectHost}
                  onConnectHost={() => {
                    setHostPickerOpen(false);
                    openHostsSettings();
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
                  changeWorkingDirectory(path);
                  commitLastWorkingDir(path);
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
            data-state={resolveStatus}
            data-sandbox={resolveStatus === "ready" ? effectiveSandbox : undefined}
            data-access={resolveStatus === "ready" ? (effectiveAccess?.value ?? effectiveSandbox) : undefined}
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
                  onChange={(e) => changeAccessMode(e.target.value)}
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
                  onClick={() => changeAccessMode("")}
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
                  data-state={pluginPreview.state.status}
                  role="status"
                >
                  <strong>Plugins</strong>
                  {pluginPreview.state.status === "loading" && (
                    <span className={CLASS.quietSummaryValue}>Inspecting plugins…</span>
                  )}
                  {pluginPreview.state.status === "error" && (
                    <>
                      <span className={CLASS.quietSummaryValue} title={pluginPreview.state.message}>
                        Couldn't inspect plugins: {pluginPreview.state.message}
                      </span>
                      <div className={CLASS.quietSummaryAction}>
                        <Button variant="quiet" size="sm" type="button" onClick={pluginPreview.retry}>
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
                      data-state={pluginPreview.state.status}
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
                    removeOnly={pluginPreview.state.status === "error"}
                    onSelectionChange={handlePluginSelectionChange}
                    onRetry={pluginPreview.retry}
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
              onValuesChange={handleAdvancedValuesChange}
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
              <FormRow label="Harness" htmlFor="spawn-harness">
                <Select
                  id="spawn-harness"
                  value={harness || "evener"}
                  onChange={(e) => chooseHarness(draft, e.target.value)}
                  options={harnessOptions}
                />
              </FormRow>
              {usesEvenerModels && providerInstancesSettled && providerSetup.instances.length > 0 && (
                <SessionInstanceList
                  instances={providerSetup.instances}
                  availableProviders={providerSetup.availableProviders}
                  catalogModels={scopedModelCatalog?.models ?? []}
                  writesRefused={providerSetup.writesRefused}
                  selection={sessionInstances}
                  source={submittedSource}
                  onChange={(name, enabled) =>
                    setSessionInstances(updateSessionInstance(sessionInstances, submittedSource, name, enabled))
                  }
                />
              )}
              {nativeSettings && (
                <Switch
                  label="Start as Manager"
                  description="The session can manage any session its hub can reach. This is a start-time property: it lasts until the session ends."
                  checked={manager}
                  onChange={setManager}
                />
              )}
            </AdvancedOptions>
          </div>
        </div>
        {usesEvenerModels && providerSetup.status === "loading" && <Loader label="Checking provider access" />}
        {!hasSession && (
          <div className={CLASS.chordHints} data-testid="spawn-chord-hints">
            <ShortcutList layout="inline" items={CHORD_HINTS} />
          </div>
        )}
      </div>

      <ConfirmDialog
        open={focused && createDialogPath !== null}
        title="Create directory?"
        confirmLabel="Create & start"
        destructive={false}
        busy={busy}
        onConfirm={() => void handleCreateConfirm()}
        onCancel={closeCreateDialog}
      >
        The directory {createDialogPath} doesn't exist yet. Create it and start the session?
      </ConfirmDialog>
    </PaneScaffold>
  );
}

/** useSameScopeRevision counts the changes to a model list that leave its
 * scope alone: a new credential generation, or a new instance list for the
 * same host. The model picker reloads in place when it moves, keeping its list
 * up while the newer one loads. A host switch also brings the host's own
 * instance list, but that is a new scope, so the count holds still and the
 * picker's loader change alone reloads it from scratch. It is derived during
 * render, before the effects that compare it, so the picker sees the count
 * and the loader move in the same commit; recomputing it for the same inputs
 * is a no-op. */
function useSameScopeRevision(host: string, generation: number, instances: unknown): number {
  const last = useRef({ host, generation, instances, revision: 0 });
  const seen = last.current;
  if (seen.host !== host) {
    last.current = { host, generation, instances, revision: seen.revision };
  } else if (seen.generation !== generation || seen.instances !== instances) {
    last.current = { host, generation, instances, revision: seen.revision + 1 };
  }
  return last.current.revision;
}
