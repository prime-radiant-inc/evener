// Merges a later model catalog snapshot into the entries already visible to a
// pane. The model/list response now carries the complete descriptor, so this
// helper only protects a visible entry from a less-informed refresh.
import type { ModelCatalog, ModelCatalogEntry } from "./index";

function key(provider: string, model: string): string {
  return `${provider}/${model}`;
}

// A refresh can be less informed than the snapshot already visible to the
// pane. Entries are only mergeable when their provider/model identities match;
// a same-identity refresh must not erase metadata already supplied by an
// earlier response.
export function mergeCatalogEntry(
  existing: ModelCatalogEntry | undefined,
  incoming: ModelCatalogEntry,
): ModelCatalogEntry {
  if (existing === undefined) return incoming;
  if (existing.provider !== incoming.provider || existing.model !== incoming.model) return incoming;

  // Availability and the resolved default belong to this snapshot. Omission
  // can withdraw a tier even when the supported levels haven't changed.
  const merged: ModelCatalogEntry = {
    ...existing,
    instanceDisabled: incoming.instanceDisabled,
    defaultReasoningEffort: incoming.defaultReasoningEffort,
  };
  if (incoming.displayName !== "") merged.displayName = incoming.displayName;

  const optionalFields = [
    "contextWindow",
    "maxInputTokens",
    "supportsTools",
    "supportsVision",
    "maxOutputTokens",
    "supportsWebSearch",
    "supportsReasoning",
    "inputCostPerMillion",
    "outputCostPerMillion",
    "reasoningEffortLevels",
  ] as const;
  for (const field of optionalFields) {
    const value = incoming[field];
    if (value !== undefined) Object.assign(merged, { [field]: value });
  }
  // Warnings are a finding about the resolution behind this snapshot, not a
  // capability: the same model under a global location (or another project)
  // arrives without them, and the later snapshot has its word. Keeping an
  // earlier scope's warnings would warn about a location the pane has left.
  if (incoming.warnings === undefined) {
    delete merged.warnings;
  } else {
    merged.warnings = incoming.warnings;
  }
  if (incoming.supportsReasoning === false && incoming.reasoningEffortLevels === undefined) {
    merged.reasoningEffortLevels = [];
  }

  return merged;
}

// Apply a later catalog snapshot without allowing a less-informed response to
// downgrade entries already visible to the pane. The incoming model set still
// owns membership and ordering, so changing cwd/harness cannot retain stale
// models from the previous scope.
export function mergeCatalogSnapshot(previous: ModelCatalog | null, incoming: ModelCatalog): ModelCatalog {
  if (previous === null) return incoming;
  const existing = new Map(previous.models.map((entry) => [key(entry.provider, entry.model), entry]));
  return {
    ...incoming,
    models: incoming.models.map((entry) => mergeCatalogEntry(existing.get(key(entry.provider, entry.model)), entry)),
  };
}
