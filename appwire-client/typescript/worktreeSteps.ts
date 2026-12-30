// What a manage_worktree step says, in both clients. The operations differ
// in consequence (a listing reads, a removal with force_dirty throws away
// uncommitted work), so the line leads with the operation and what it acted
// on, and says when uncommitted changes were discarded.
//
// Every operation returns a map with a `status` string
// (agent/session_tools_worktree.go), which the registry marshals to JSON, and
// the settled result is preferred over the arguments wherever they disagree:
// a `switch` that turned out to be a no-op reads "Already in", not "Switched
// to", and an `already_disposed` dispose never claims a dirty-discard,
// because nothing was torn down to discard.

import { hasItemFailure } from "./itemFailure";
import type { ItemModel } from "./model";
import { type StepWords, summaryOf, withDetail } from "./stepWords";
import { parseArgs, str } from "./toolCallText";
import { toolJSONResult } from "./toolEvidence";

// A refusal (a sweep that named one lane) reaches the client as error text
// with no result, so the words also read whether the call failed.
export type WorktreeStep = Pick<ItemModel, "argumentsJSON" | "output" | "error" | "status">;

// Only force_dirty earns the phrase. A plain `force` overrides merge-safety
// gating (an unmerged branch, an unmanaged sidecar) and explicitly "does NOT
// discard uncommitted changes" per the tool's own parameter description —
// claiming otherwise on the row would be the same dishonesty in the other
// direction.
const DISCARD_NOTE = "discarded uncommitted changes";

// Parsed core of a manage_worktree call's arguments: which operation it
// requested, and whether force_dirty was set. This is deliberately narrower
// than the full args object worktreeSummary below needs (it also reads
// name/path/base_ref for display text) - it's exactly the "read-vs-mutate"
// shape a caller that only cares about consequence, not display, needs.
interface WorktreeCallArgs {
  operation: string;
  forceDirty: boolean;
}

function parseWorktreeCallArgs(argumentsJSON: string | undefined): WorktreeCallArgs {
  const args = parseArgs(argumentsJSON);
  return { operation: str(args, "operation") ?? "", forceDirty: args.force_dirty === true };
}

// The worktree a call names: `name` for create/remove/switch, or `path`,
// switch's and adopt's other accepted form.
function worktreeName(args: Record<string, unknown>): string | undefined {
  return str(args, "name") || str(args, "path") || undefined;
}

// "<verb> worktree <name>", the name its target, or "<verb> a worktree" when
// the call names none, so no line ends in a dangling space.
function onWorktree(verb: string, name: string | undefined): StepWords {
  return name ? { verb: `${verb} worktree`, target: name } : { verb: `${verb} a worktree` };
}

function countOf(result: Record<string, unknown> | undefined, key: string): number | undefined {
  const value = result?.[key];
  return Array.isArray(value) ? value.length : undefined;
}

/** "Created worktree settle-fix (from main)", "Already in worktree settle-fix". */
export function worktreeWords(item: WorktreeStep): StepWords {
  const args = parseArgs(item.argumentsJSON);
  const { operation, forceDirty } = parseWorktreeCallArgs(item.argumentsJSON);
  const result = toolJSONResult(item.output);
  const status = result ? str(result, "status") : undefined;
  const name = worktreeName(args);
  const dirty = forceDirty ? DISCARD_NOTE : undefined;

  switch (operation) {
    case "create": {
      const base = str(args, "base_ref");
      const words = onWorktree("Created", name);
      return base ? { ...words, after: `(from ${base})` } : words;
    }
    case "list": {
      const found = typeof result?.total_entries === "number" ? result.total_entries : countOf(result, "entries");
      return withDetail({ verb: "Listed worktrees" }, found === undefined ? undefined : `${found} found`);
    }
    case "switch":
      // The daemon reports `unchanged` when the session was already there.
      return onWorktree(status === "unchanged" ? "Already in" : "Switched to", name);
    case "exit": {
      const left = result ? str(result, "left_path") : undefined;
      return left ? { verb: "Exited worktree at", target: left } : { verb: "Exited worktree" };
    }
    case "remove":
      return withDetail(onWorktree("Removed", name), dirty);
    // prune is the sweep's retired name; saved transcripts still carry it.
    case "sweep":
    case "prune": {
      // A refused sweep reports the refusal as error text and returns no
      // result, so it must not read as a cleanup that ran.
      if (hasItemFailure(item)) {
        return { verb: operation === "sweep" ? "Failed to sweep worktrees" : "Failed to prune worktrees" };
      }
      const removed = countOf(result, "removed");
      const skipped = countOf(result, "skipped");
      const verb = operation === "sweep" ? "Swept worktrees" : "Pruned worktrees";
      return removed === undefined && skipped === undefined
        ? { verb }
        : { verb, detail: `${removed ?? 0} removed, ${skipped ?? 0} skipped` };
    }
    case "adopt": {
      // The result names the managed worktree the adopted path became.
      const adopted = result ? str(result, "name") : undefined;
      return onWorktree("Adopted", adopted || name);
    }
    case "dispose": {
      const id = str(args, "id");
      // Idempotent no-op: the lane was already gone, so no work was discarded
      // however the call was flagged.
      const disposed = status === "already_disposed" ? "Already disposed" : "Disposed";
      const words = id ? { verb: disposed, target: id } : { verb: `${disposed} a worktree` };
      return status === "already_disposed" ? words : withDetail(words, dirty);
    }
    case "unlock": {
      // The parent-only recovery path: the delegate keeps its work and stays
      // resumable, so the row must never read like a disposal.
      const id = str(args, "id");
      return id ? { verb: "Released lane for", target: id } : { verb: "Released a delegate lane" };
    }
    default:
      // A future operation this build has never heard of still says which one
      // it was, in words, never as the bare tool name.
      return { verb: operation ? `Used manage worktree: ${operation}` : "Used manage worktree" };
  }
}

/** The operation's words as one line. */
export const worktreeSummary = summaryOf(worktreeWords);

/** What the operation says it did, in its own words (its result's
 * `message`); undefined for output that isn't the tool's JSON. */
export function worktreeMessage(output: string | undefined): string | undefined {
  const result = toolJSONResult(output);
  return result ? str(result, "message") : undefined;
}

/** What a running manage_worktree step is doing: "Creating worktree settle-fix". */
export function worktreeProgress(item: Pick<WorktreeStep, "argumentsJSON">): string {
  const args = parseArgs(item.argumentsJSON);
  const { operation } = parseWorktreeCallArgs(item.argumentsJSON);
  const name = worktreeName(args);
  const target = name ? `worktree ${name}` : "a worktree";
  switch (operation) {
    case "create":
      return `Creating ${target}`;
    case "list":
      return "Listing worktrees";
    case "switch":
      return `Switching to ${target}`;
    case "exit":
      return "Leaving the worktree";
    case "remove":
      return `Removing ${target}`;
    // prune is the sweep's retired name; saved transcripts still carry it.
    case "sweep":
      return "Sweeping worktrees";
    case "prune":
      return "Pruning worktrees";
    case "adopt":
      return `Adopting ${target}`;
    case "dispose":
      return `Disposing ${str(args, "id") || "a worktree"}`;
    case "unlock":
      return `Releasing lane for ${str(args, "id") || "a delegate"}`;
    default:
      return operation ? `Using manage worktree: ${operation}` : "Using manage worktree";
  }
}
