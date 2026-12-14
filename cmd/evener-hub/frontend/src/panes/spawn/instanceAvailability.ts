import type { InstanceEntry, LaunchConfigLayer } from "@evener/appwire-client";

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
  return models.filter((descriptor) => enabled.get(descriptor.provider.trim().toLowerCase()) !== false);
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
): boolean {
  const slash = ref.indexOf("/");
  if (slash <= 0 || !settled) return true;
  const provider = ref.slice(0, slash).trim().toLowerCase();
  const instance = instances.find((candidate) => candidate.name.trim().toLowerCase() === provider);
  return instance === undefined || sessionInstanceEnabled(instance, selection, source);
}
