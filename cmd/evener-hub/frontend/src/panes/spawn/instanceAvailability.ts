import type { InstanceEntry, LaunchConfigLayer } from "@evener/appwire-client";
import type { ModelCatalog, ModelCatalogEntry } from "../../widgets";

/** Draft-only instance choices. A source mismatch means the new host's hub defaults. */
export interface SessionInstanceSelection {
  source: string;
  enabled: Record<string, boolean>;
}

export function updateSessionInstance(
  selection: SessionInstanceSelection | null,
  source: string,
  name: string,
  enabled: boolean,
): SessionInstanceSelection {
  return {
    source,
    enabled: { ...(selection?.source === source ? selection.enabled : {}), [name]: enabled },
  };
}

export function sessionInstanceUsable(instance: InstanceEntry): boolean {
  return !instance.hidden && !instance.loadError && (!instance.credentialRequired || instance.activeSource !== "none");
}

export function sessionInstanceEnabled(
  instance: InstanceEntry,
  selection: SessionInstanceSelection | null,
  source: string,
): boolean {
  const override = selection?.source === source ? selection.enabled[instance.name] : undefined;
  return sessionInstanceUsable(instance) && (override ?? !instance.disabled);
}

/** Before instances settle, descriptors retain their hub defaults instead of erasing draft choices. */
export function filterSessionModels<T extends { provider: string; instanceDisabled?: boolean }>(
  models: T[],
  instances: InstanceEntry[],
  selection: SessionInstanceSelection | null,
  source: string,
  settled: boolean,
): T[] {
  if (!settled) return models.filter((descriptor) => !descriptor.instanceDisabled);
  const enabled = new Map(
    instances.map((instance) => [
      instance.name.trim().toLowerCase(),
      sessionInstanceEnabled(instance, selection, source),
    ]),
  );
  const draftEnabled = new Map(
    instances.map((instance) => [
      instance.name.trim().toLowerCase(),
      selection?.source === source && selection.enabled[instance.name] === true,
    ]),
  );
  return models.filter((descriptor) => {
    const provider = descriptor.provider.trim().toLowerCase();
    if (descriptor.instanceDisabled && !draftEnabled.get(provider)) return false;
    return enabled.get(provider) !== false;
  });
}

export function launchModelRefs(overrides: LaunchConfigLayer): string[] {
  return [overrides.model, overrides.fastCheapModel, ...(overrides.modelFallbacks ?? [])].filter(
    (value): value is string => typeof value === "string" && value.trim() !== "",
  );
}

/** Explicit secondary choices remain subject to the draft's availability. */
export function secondaryModelRefs(overrides: LaunchConfigLayer): string[] {
  return launchModelRefs({
    fastCheapModel: overrides.fastCheapModel,
    modelFallbacks: overrides.modelFallbacks,
  });
}

/** Bare model refs inherit the availability-aware registry default and need no provider gate. */
export function sessionProviderEnabled(
  ref: string,
  instances: InstanceEntry[],
  selection: SessionInstanceSelection | null,
  source: string,
  settled: boolean,
  primaryInstance?: string,
  catalog?: ModelCatalog | null,
): boolean {
  const trimmed = ref.trim();
  const slash = trimmed.indexOf("/");
  if (slash <= 0 || !settled) return true;
  const provider = trimmed.slice(0, slash).trim().toLowerCase();
  const instance = instances.find((candidate) => candidate.name.trim().toLowerCase() === provider);
  if (instance === undefined || sessionInstanceEnabled(instance, selection, source)) return true;
  return sessionCatalogServesRef(catalog ?? null, primaryInstance, trimmed);
}

/** The instance prefix of a qualified primary model ref, or "" for a bare model. */
export function sessionPrimaryInstance(primary: string): string {
  const slash = primary.indexOf("/");
  return slash > 0 ? primary.slice(0, slash).trim() : "";
}

/** Whether the scoped catalog shows instance serving the whole model ref as a model id. */
export function sessionCatalogServesRef(
  catalog: ModelCatalog | null,
  instance: string | undefined,
  ref: string,
): boolean {
  const target = instance?.trim().toLowerCase() ?? "";
  const model = ref.trim();
  if (!catalog || target === "" || model === "") return false;
  return catalog.models.some((entry) => entry.provider.trim().toLowerCase() === target && entry.model.trim() === model);
}

/** Keeps a full model ID on the primary instance when its excluded provider prefix is otherwise unavailable. */
export function sessionQualifyFastCheapModel(
  ref: string,
  instances: InstanceEntry[],
  selection: SessionInstanceSelection | null,
  source: string,
  settled: boolean,
  primaryInstance?: string,
  catalog?: ModelCatalog | null,
): string {
  const trimmed = ref.trim();
  if (trimmed === "" || !settled) return trimmed;
  if (sessionProviderEnabled(trimmed, instances, selection, source, settled)) return trimmed;
  const primary = primaryInstance?.trim() ?? "";
  if (primary === "" || !sessionCatalogServesRef(catalog ?? null, primary, trimmed)) return trimmed;
  return `${primary}/${trimmed}`;
}

export function sessionDefaultOptedIn(
  defaultModel: string,
  instances: InstanceEntry[],
  selection: SessionInstanceSelection | null,
  source: string,
): boolean {
  const provider = defaultModel.split("/", 1)[0]?.trim().toLowerCase() ?? "";
  return instances.some(
    (instance) =>
      instance.disabled &&
      instance.name.trim().toLowerCase() === provider &&
      selection?.source === source &&
      selection.enabled[instance.name] === true,
  );
}

export function sessionHasDraftExclusions(
  instances: InstanceEntry[],
  selection: SessionInstanceSelection | null,
  source: string,
): boolean {
  return (
    selection?.source === source &&
    instances.some((instance) => !instance.disabled && selection.enabled[instance.name] === false)
  );
}

function sessionCatalogEntry(catalog: ModelCatalog | null, ref: string): ModelCatalogEntry | undefined {
  const slash = ref.indexOf("/");
  if (slash <= 0) return undefined;
  const provider = ref.slice(0, slash).trim().toLowerCase();
  const model = ref.slice(slash + 1).trim();
  return catalog?.models.find((entry) => entry.provider.trim().toLowerCase() === provider && entry.model === model);
}

function qualifiedModel(entry: ModelCatalogEntry): string {
  return `${entry.provider}/${entry.model}`;
}

/** One canonical model decision for display, Start, effort, and final submission. */
export function resolveSessionLaunchModel(input: {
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
} {
  const availableModels =
    input.catalog === null
      ? null
      : filterSessionModels(input.catalog.models, input.instances, input.selection, input.source, input.settled);
  const advanced = typeof input.overrides.model === "string" ? input.overrides.model.trim() : "";
  const explicit = input.slashModel?.trim() || advanced || input.model.trim();
  let entry = sessionCatalogEntry(input.catalog, explicit);
  let primary = entry ? qualifiedModel(entry) : explicit;
  let automatic = false;
  let fallback = false;
  let submit = explicit !== "";
  let pending = false;
  let excluded =
    explicit !== "" && !sessionProviderEnabled(explicit, input.instances, input.selection, input.source, input.settled);

  if (explicit === "") {
    primary = "";
    entry = undefined;
    submit = false;
    const defaultModel = input.defaultModel.trim();
    if (defaultModel !== "" && input.defaultStatus === "ready") {
      automatic = true;
      primary = defaultModel;
      entry = sessionCatalogEntry(input.catalog, defaultModel);
      const optedIn = sessionDefaultOptedIn(defaultModel, input.instances, input.selection, input.source);
      const defaultEnabled = sessionProviderEnabled(
        defaultModel,
        input.instances,
        input.selection,
        input.source,
        input.settled,
      );
      if (optedIn) {
        submit = true;
        if (input.catalog === null) {
          pending = true;
        } else if (!entry || !availableModels?.includes(entry)) {
          primary = "";
          excluded = true;
          submit = false;
        } else {
          primary = qualifiedModel(entry);
        }
      } else {
        const slash = defaultModel.indexOf("/");
        const defaultProvider = (slash === -1 ? defaultModel : defaultModel.slice(0, slash)).toLowerCase();
        const providerOffered =
          availableModels?.some((candidate) => candidate.provider.toLowerCase() === defaultProvider) ?? false;
        if (defaultEnabled && (input.catalog === null || providerOffered)) {
          primary = entry ? qualifiedModel(entry) : defaultModel;
        } else if (input.allowAutomaticFallback && availableModels === null) {
          primary = "";
          entry = undefined;
          pending = true;
        } else if (input.allowAutomaticFallback && availableModels?.[0]) {
          entry = availableModels[0];
          primary = qualifiedModel(entry);
          fallback = true;
          submit = true;
        } else {
          excluded = !defaultEnabled;
        }
      }
    }
  }
  const primaryInstance = sessionPrimaryInstance(primary);
  const secondaryExcluded = secondaryModelRefs(input.overrides).some(
    (ref) =>
      !sessionProviderEnabled(
        ref,
        input.instances,
        input.selection,
        input.source,
        input.settled,
        primaryInstance,
        input.catalog,
      ),
  );
  return { primary, entry, automatic, fallback, submit, excluded, secondaryExcluded, pending, availableModels };
}
