import type { HarnessConfigOption, LaunchConfigLayer } from "@evener/appwire-client";
import { chordLabel, type ModelCatalog } from "../../widgets";
import { modelListToCatalog } from "../../widgets/modelCatalog/catalogClient";
import { sessionManagerLabel } from "../session/chrome/SessionAboutParts";
import { accessModeForSandbox } from "./accessMode";
import type { SpawnDraft } from "./spawnDrafts";

/** One provider-setup attempt's originating state. The completion may act only
 * while this object is still the current attempt, which a draft/host/harness
 * change, a remount or a newer attempt revokes. The generation is monotonic so
 * a late result can never be mistaken for a newer flow. */
export interface ProviderCompletionAttempt {
  draft: SpawnDraft;
  source: string;
  harness: string;
  cwd: string;
  modelChoiceRevision: number;
  generation: number;
}

/** The finite lifetime of the completion's own refresh work. Unlike the
 * attempt (which answers "may THIS result adopt?"), this says "this global
 * catalog request was caused by the owned completion and belongs to its
 * originating draft". It is retired when the completion's work finishes and
 * its last owned request settles. */
export interface CompletionOwned {
  attempt: ProviderCompletionAttempt;
  outstanding: number;
  finished: boolean;
}

/** A launch resolution computed synchronously for a pending start, so the
 * decision does not wait for the draft preview state to commit. */
export type LaunchResolution = { status: "ready"; effective: LaunchConfigLayer } | { status: "error"; effective: null };

// How long the working-directory field must be quiet before the pane reloads
// the model catalog behind the Effort ladder. Long enough to collapse a typed
// path into one load, short enough that the ladder is right by the time anyone
// opens the select.
export const CATALOG_SETTLE_MS = 250;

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

// kata xgk8: the empty-value label Model shows when the hub has confirmed it
// has no default to fall back to - never "(default)", which reads exactly
// like Effort's own working default and invites a submit the daemon refuses
// ("model is required", app_threadlifecycle.go).
export const MODEL_CHOOSE_LABEL = "Choose a model";

export function splitDirectoryPath(path: string): [string, string] | null {
  const trimmedEnd = path.length > 1 && path.endsWith("/") ? path.slice(0, -1) : path;
  const slash = trimmedEnd.lastIndexOf("/");
  if (slash < 0 || slash === trimmedEnd.length - 1) return null;
  return [path.slice(0, slash + 1), path.slice(slash + 1)];
}

// The harness's offered values, with the selected value kept selectable even
// when the list omits it, so the row never shows a blank face.
export function acpSelectValues(option: HarnessConfigOption, selected = option.currentValue) {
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
export function acpModelCatalog(option: HarnessConfigOption, provider: string, chosen: string): ModelCatalog {
  return modelListToCatalog({
    data: acpSelectValues(option, chosen).map((value) => ({
      provider,
      model: value.value,
      displayName: value.label,
    })),
  });
}

export function pluginCountSummary(enabledCount: number, totalCount: number): string {
  if (enabledCount === 0 || totalCount === 0) return "None";
  if (enabledCount === totalCount) return `${enabledCount} enabled`;
  return `${enabledCount} of ${totalCount}`;
}

export function advancedSummaryLabel(
  overrideCount: number,
  manager: boolean,
  projectManager: boolean,
  customHarnessLabel: string | null,
): string {
  const parts: string[] = [];
  if (manager) parts.push(sessionManagerLabel(projectManager ? "project" : "global"));
  if (customHarnessLabel !== null) parts.push(customHarnessLabel);
  if (overrideCount > 0) parts.push(overrideCount === 1 ? "1 override" : `${overrideCount} overrides`);
  return parts.length > 0 ? parts.join(", ") : "Defaults";
}

export function managerRoleChoice(manager: boolean, projectManager: boolean): string {
  if (!manager) return "off";
  return projectManager ? "project" : "all";
}

export function deriveAccessRowState(args: {
  acpConfinement: boolean;
  sandboxOverride: string | undefined;
  hasDirectory: boolean;
  cwd: string;
  resolveStatus: "pending" | "ready" | "error";
  effectiveSandbox: string;
  effectiveAccessLabel: string | undefined;
  effectiveAccessDescription: string | undefined;
  advancedSandboxOverride: boolean;
}): {
  accessState: "pending" | "ready" | "error" | "no-directory";
  accessValue: string;
  accessNote: string;
} {
  const {
    acpConfinement,
    sandboxOverride,
    hasDirectory,
    cwd,
    resolveStatus,
    effectiveSandbox,
    effectiveAccessLabel,
    effectiveAccessDescription,
    advancedSandboxOverride,
  } = args;

  let accessValue: string;
  if (acpConfinement) accessValue = accessModeForSandbox(sandboxOverride ?? "")?.label ?? sandboxOverride ?? "";
  else if (!hasDirectory) accessValue = "Choose a folder";
  else if (resolveStatus === "ready") accessValue = effectiveAccessLabel ?? (effectiveSandbox || "inherited");
  else if (resolveStatus === "error") accessValue = "Unresolved";
  else if (!cwd.trim())
    accessValue = accessModeForSandbox(sandboxOverride ?? "")?.label ?? (sandboxOverride || "Default");
  else accessValue = "Resolving…";

  let accessNote: string;
  if (acpConfinement) {
    accessNote =
      "An installed harness runs outside Evener's sandbox, so this choice cannot be applied to it. Clear it to start.";
  } else if (!hasDirectory) {
    accessNote = "Choose a folder to see the access this session will start with.";
  } else if (resolveStatus === "ready") {
    accessNote = `${advancedSandboxOverride ? "Set by the Advanced sandbox override." : "Set by Access mode."}${
      effectiveAccessDescription ? ` ${effectiveAccessDescription}` : ""
    }`;
  } else if (resolveStatus === "error") {
    accessNote = "Effective access is unresolved because launch settings could not be resolved.";
  } else if (!cwd.trim()) {
    accessNote = "Choose a folder to check effective access.";
  } else {
    accessNote = "Effective access is being resolved.";
  }

  return {
    accessState: hasDirectory ? resolveStatus : "no-directory",
    accessValue,
    accessNote,
  };
}

export function deriveStartGate(args: {
  busy: boolean;
  startHostAway: boolean;
  modelRequired: boolean;
  sessionModelExcluded: boolean;
  providerRequired: boolean;
  providerInstancesPending: boolean;
  pluginSelectionBlocked: boolean;
  explicitSelectionLoading: boolean;
  fileStartBlocked: boolean;
  hasUnbackedReference: boolean;
  harnessUnavailable: boolean;
  harness: string;
  hostCatalogPending: boolean;
  modelHostPending: boolean;
  memoryOffHeld: boolean;
  memoryOffUnoffered: boolean;
  enterToSend: boolean;
  emptyPrompt: boolean;
  slashOpen: boolean;
  fileOpen: boolean;
  filePending: boolean;
}): {
  startBlocked: boolean;
  startBlockedReason: string | undefined;
  startShortcut: string[];
  startTooltip: string;
} {
  const {
    busy,
    startHostAway,
    modelRequired,
    sessionModelExcluded,
    providerRequired,
    providerInstancesPending,
    pluginSelectionBlocked,
    explicitSelectionLoading,
    fileStartBlocked,
    hasUnbackedReference,
    harnessUnavailable,
    harness,
    hostCatalogPending,
    modelHostPending,
    memoryOffHeld,
    memoryOffUnoffered,
    enterToSend,
    emptyPrompt,
    slashOpen,
    fileOpen,
    filePending,
  } = args;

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

  const startShortcut =
    enterToSend && !emptyPrompt && !slashOpen && !fileOpen && !filePending ? ["Enter"] : ["Mod", "Enter"];
  const startTooltip =
    startBlockedReason ?? `${emptyPrompt ? "Start an empty session" : "Start session"} · ${chordLabel(startShortcut)}`;

  return { startBlocked, startBlockedReason, startShortcut, startTooltip };
}
