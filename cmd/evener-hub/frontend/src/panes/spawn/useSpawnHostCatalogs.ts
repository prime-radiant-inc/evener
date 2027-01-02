import type {
  AdvancedValues,
  AppwireClientLike,
  HarnessConfigOption,
  HarnessDescriptor,
  LaunchConfigLayer,
  LaunchOption,
} from "@evener/appwire-client";
import {
  errorText,
  harnessSupportsPluginSelection,
  harnessUsesEvenerModels,
  hostRequest,
  isLocalHost,
  type PluginSelectionError,
  type PluginSelectionState,
  perLaunchEvenerOptions,
} from "@evener/appwire-client";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useStore } from "zustand";
import { type SpawnDraft, setDraftField, useDraftField } from "./spawnDrafts";
import { acpModelCatalog, acpSelectValues } from "./spawnFormModel";

export interface UseSpawnHostCatalogsArgs {
  client: AppwireClientLike;
  draft: SpawnDraft;
  submittedSource: string;
  harness: string;
  startHostAway: boolean;
  retryProviderSetup: () => Promise<unknown>;
  setPluginSelection: (next: PluginSelectionState) => void;
  setKnownSelectionIssues: (
    next: PluginSelectionError[] | ((prev: PluginSelectionError[]) => PluginSelectionError[]),
  ) => void;
  setAdvancedOverrides: (next: LaunchConfigLayer | ((prev: LaunchConfigLayer) => LaunchConfigLayer)) => void;
  setAdvancedValues: (next: AdvancedValues | ((prev: AdvancedValues) => AdvancedValues)) => void;
  setAdvancedErrors: (
    next: Record<string, string> | ((prev: Record<string, string>) => Record<string, string>),
  ) => void;
}

export function useSpawnHostCatalogs({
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
}: UseSpawnHostCatalogsArgs) {
  const hasAttachments = useStore(draft.attachments, (state) => state.items.length > 0);

  // Every host-dependent discovery/validation call below is issued against
  // submittedSource (component 07b): remote hosts read models, harnesses,
  // launch config, paths, projects, the slash catalog, git HEAD, plugin
  // diagnostics, and provider instances through evener/host/request; "local"
  // keeps the plain call. submittedSource is the value the form submits as
  // ThreadStartParams.Source, so discovery describes the machine the launch
  // will use - including while the manifest is still settling, when the
  // draft already names the host.
  const [harnesses, setHarnesses] = useState<HarnessDescriptor[]>([]);
  const [harnessesHostSettled, setHarnessesHostSettled] = useState<string | null>(null);
  const hostHarnesses = harnessesHostSettled === submittedSource ? harnesses : [];
  const selectedHarness = hostHarnesses.find((candidate) => candidate.id === (harness || "evener"));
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

  const [schemaOptions, setSchemaOptions] = useState<LaunchOption[]>([]);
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
    !hasAttachments;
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
    if (selectedHarness?.kind !== "acp") return;
    if (selectedHarness.configOptions?.length) {
      setAcpConfigOptions(selectedHarness.configOptions);
      return;
    }
    let active = true;
    void hostRequest(client, submittedSource, "evener/harness/options", { harness: selectedHarness.id }).then(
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
  }, [client, submittedSource, selectedHarness]);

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

  // A restored draft may name an ACP harness while carrying a Manager role.
  // Once the host's harness catalog settles, drop a role that harness cannot
  // start with, just as choosing that harness directly does.
  useEffect(() => {
    if (harnessesHostSettled !== submittedSource || nativeSettings) return;
    const fields = draft.fields.getState();
    if (fields.manager || fields.projectManager) {
      draft.fields.setState({ manager: false, projectManager: false });
    }
  }, [draft, harnessesHostSettled, submittedSource, nativeSettings]);

  function chooseHarness(target: SpawnDraft, next: string): void {
    const nextSelected = hostHarnesses.find((candidate) => candidate.id === (next || "evener"));
    const supportsManager = nextSelected ? nextSelected.kind !== "acp" : harnessUsesEvenerModels(next, []);
    target.fields.setState({
      harness: next,
      harnessChosen: true,
      ...(supportsManager ? {} : { manager: false, projectManager: false }),
    });
    if (!harnessSupportsPluginSelection(next, harnesses)) {
      target.fields.setState({ pluginSelection: { mode: "default" }, knownSelectionIssues: [] });
    }
    // Switching to a non-evener harness always blanks the model; switching to a
    // evener-model harness only blanks a value that isn't already provider/model
    // shaped (floor §1.10).
    const { model: current } = target.fields.getState();
    if (!harnessUsesEvenerModels(next, harnesses) || !current.includes("/")) setDraftField(target, "model", "");
  }

  const harnessOptions =
    harnesses.length > 0
      ? harnesses.map((h) => ({ value: h.id, label: h.label }))
      : [{ value: "evener", label: "evener" }];
  if (harnessUnavailable && !harnessOptions.some((option) => option.value === harness)) {
    harnessOptions.push({ value: harness, label: harness });
  }
  const customHarnessLabel =
    harness !== "" && harness !== "evener"
      ? (harnessOptions.find((option) => option.value === harness)?.label ?? harness)
      : null;

  return {
    harnesses,
    harnessesHostSettled,
    selectedHarness,
    nativeSettings,
    acceptsAttachments,
    activeHarnessId,
    setHarnessOptionChoice,
    acpModelOption,
    acpEffortOption,
    acpModelValue,
    acpModelExplicit,
    acpModelPicker,
    acpModelLabel,
    acpEffortOptions,
    acpEffortLevels,
    acpEffortChoiceLabel,
    acpEffortDefaultLabel,
    acpEffortExplicit,
    harnessConfigChoices,
    schemaOptions,
    schemaHostSettled,
    hostCatalogPending,
    harnessUnavailable,
    hostCatalogErrorText,
    retryHostCatalogs,
    harnessOptions,
    customHarnessLabel,
    chooseHarness,
  };
}
