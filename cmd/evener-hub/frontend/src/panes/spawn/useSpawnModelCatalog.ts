import type {
  AdvancedValues,
  AppwireClientLike,
  InstanceEntry,
  LaunchConfigLayer,
  ModelListResponse,
} from "@evener/appwire-client";
import { hostRequest, isLocalHost } from "@evener/appwire-client";
import { type MutableRefObject, useCallback, useEffect, useRef, useState } from "react";
import type { ModelCatalog, ModelCatalogEntry } from "../../widgets";
import { modelListToCatalog } from "../../widgets/modelCatalog/catalogClient";
import { mergeCatalogEntry, mergeCatalogSnapshot } from "../../widgets/modelCatalog/scopedCatalog";
import { filterSessionModels, type SessionInstanceSelection } from "./instanceAvailability";
import { modelValidityAgainstList, sweepStaleModels } from "./spawnDefaults";
import { markModelChoice, type SpawnDraft } from "./spawnDrafts";
import { CATALOG_SETTLE_MS, type CompletionOwned } from "./spawnFormModel";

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

export interface UseSpawnModelCatalogArgs {
  client: AppwireClientLike;
  draft: SpawnDraft;
  submittedSource: string;
  harness: string;
  cwd: string;
  nativeSettings: boolean;
  usesEvenerModels: boolean;
  providerSetupInstances: InstanceEntry[];
  providerInstancesSettled: boolean;
  sessionInstances: SessionInstanceSelection | null;
  completionOwnerRef: MutableRefObject<CompletionOwned | null>;
  completionGenerationRef: MutableRefObject<number>;
  setModel: (next: string) => void;
  setReasoningEffort: (next: string) => void;
  setStaleNotice: (next: string | null) => void;
  setAdvancedValues: (next: AdvancedValues | ((prev: AdvancedValues) => AdvancedValues)) => void;
  setAdvancedOverrides: (next: LaunchConfigLayer | ((prev: LaunchConfigLayer) => LaunchConfigLayer)) => void;
}

export function useSpawnModelCatalog({
  client,
  draft,
  submittedSource,
  harness,
  cwd,
  nativeSettings,
  usesEvenerModels,
  providerSetupInstances,
  providerInstancesSettled,
  sessionInstances,
  completionOwnerRef,
  completionGenerationRef,
  setModel,
  setReasoningEffort,
  setStaleNotice,
  setAdvancedValues,
  setAdvancedOverrides,
}: UseSpawnModelCatalogArgs) {
  // Credential/target changes only: a catalog-only launch-model publication
  // advances the catalog generation below but is not a retired credential
  // generation for an in-flight completion.
  const credentialChangeGenerationRef = useRef(0);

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
  }>({ client, instances: providerSetupInstances, generation: credentialsGeneration, entries: new Map() });
  const clearModelListCache = useCallback(() => {
    modelListCache.current.entries.clear();
  }, []);
  const modelListScope = `${submittedSource}\0${harness}\0${cwd}`;
  const loadModelList = useCallback(
    (refresh = false): Promise<ModelListResponse> => {
      if (
        modelListCache.current.client !== client ||
        modelListCache.current.instances !== providerSetupInstances ||
        modelListCache.current.generation !== credentialsGeneration
      ) {
        modelListCache.current = {
          client,
          instances: providerSetupInstances,
          generation: credentialsGeneration,
          entries: new Map(),
        };
      }
      const cache = modelListCache.current.entries;
      const cached = cache.get(modelListScope);
      if (cached && !refresh) return cached;

      const request = hostRequest(client, submittedSource, "model/list", {
        harness: harness || undefined,
        cwd: cwd || undefined,
        refresh: refresh || undefined,
        includeDisabled: true,
      });
      let tracked: Promise<ModelListResponse>;
      tracked = request.catch((error) => {
        if (cache.get(modelListScope) === tracked) cache.delete(modelListScope);
        throw error;
      });
      cache.set(modelListScope, tracked);
      return tracked;
    },
    [client, submittedSource, harness, cwd, modelListScope, providerSetupInstances, credentialsGeneration],
  );
  const filterCatalog = useCallback(
    (response: ModelListResponse): ModelListResponse => ({
      ...response,
      data: filterSessionModels(
        response.data ?? [],
        providerSetupInstances,
        sessionInstances,
        submittedSource,
        providerInstancesSettled,
      ),
      recent: filterSessionModels(
        response.recent ?? [],
        providerSetupInstances,
        sessionInstances,
        submittedSource,
        providerInstancesSettled,
      ),
    }),
    [providerSetupInstances, providerInstancesSettled, sessionInstances, submittedSource],
  );
  const modelListRevision = useSameScopeRevision(submittedSource, credentialsGeneration, providerSetupInstances);
  // Only refreshes of the same host, harness and directory can fill gaps
  // from a richer snapshot. Loader identity also fences client, instance
  // and credential changes while a pane or picker request is in flight.
  const [modelCatalog, setModelCatalog] = useState<{
    scope: string;
    loader: typeof loadModelList | null;
    catalog: ModelCatalog;
  } | null>(null);
  const currentModelList = useRef(loadModelList);
  currentModelList.current = loadModelList;
  const loadCompleteCatalog = useCallback(
    async (refresh?: boolean) => {
      const response = await loadModelList(refresh);
      if (currentModelList.current === loadModelList) {
        const catalog = modelListToCatalog(response);
        setModelCatalog((previous) => ({
          scope: modelListScope,
          loader: loadModelList,
          catalog: mergeCatalogSnapshot(previous?.scope === modelListScope ? previous.catalog : null, catalog),
        }));
      }
      return response;
    },
    [loadModelList, modelListScope],
  );
  // Picker availability is filtered from the same complete response the
  // pane uses for defaults and effort. Forward refresh to bypass the cache.
  const loadCatalog = useCallback(
    async (refresh?: boolean) => modelListToCatalog(filterCatalog(await loadCompleteCatalog(refresh))),
    [loadCompleteCatalog, filterCatalog],
  );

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
    const owned = completionOwnerRef.current;
    const ownedHere =
      owned !== null &&
      !owned.finished &&
      owned.attempt.generation === completionGenerationRef.current &&
      owned.attempt.draft === draft
        ? owned
        : null;
    if (ownedHere !== null) ownedHere.outstanding += 1;
    let ownedSettled = false;
    const settleOwned = () => {
      if (ownedHere === null || ownedSettled) return;
      ownedSettled = true;
      ownedHere.outstanding -= 1;
      if (ownedHere.finished && ownedHere.outstanding === 0 && completionOwnerRef.current === ownedHere) {
        completionOwnerRef.current = null;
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
  }, [client, submittedSource, providerSetupInstances, credentialsGeneration, nativeSettings]);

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
          providerSetupInstances,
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
    providerSetupInstances,
    providerInstancesSettled,
    sessionInstances,
    submittedSource,
  ]);

  // Load the model's effort ladder even if the picker never opens. Let
  // the directory field settle instead of chasing every keystroke.
  useEffect(() => {
    if (!nativeSettings) return;
    let active = true;
    const settle = setTimeout(() => {
      loadCompleteCatalog().catch(() => {
        if (active) setModelCatalog((previous) => previous && { ...previous, loader: null });
      });
    }, CATALOG_SETTLE_MS);
    return () => {
      active = false;
      clearTimeout(settle);
    };
  }, [loadCompleteCatalog, nativeSettings]);

  // A mismatched loader means the snapshot is stale. With no successful
  // load or a failed refresh, leave validation of a well-formed /model to Start.
  const scopedModelCatalog = modelCatalog?.loader === loadModelList ? modelCatalog.catalog : null;
  const modelCatalogScopeMismatch = modelCatalog?.loader != null && modelCatalog.loader !== loadModelList;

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

  // The picker can supply richer metadata for its selected entry. Only
  // enrich the complete snapshot loaded by that picker.
  function handleModelPickEntry(entry: ModelCatalogEntry): void {
    handleModelChange(`${entry.provider}/${entry.model}`);
    setModelCatalog((prev) => {
      if (prev?.loader !== loadModelList) return prev;
      const models = [...prev.catalog.models];
      const idx = models.findIndex((m) => m.provider === entry.provider && m.model === entry.model);
      if (idx >= 0) models[idx] = mergeCatalogEntry(models[idx], entry);
      else models.push(entry);
      return { ...prev, catalog: { ...prev.catalog, models } };
    });
  }

  return {
    credentialsGeneration,
    credentialChangeGenerationRef,
    modelHostSettled,
    loadModelList,
    clearModelListCache,
    filterCatalog,
    modelListRevision,
    loadCatalog,
    scopedModelCatalog,
    modelCatalogScopeMismatch,
    handleAdvancedValuesChange,
    handleEffortChange,
    handleModelPickEntry,
  };
}
