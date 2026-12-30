import {
  approvalDecisionOf,
  filePathArg,
  hasItemFailure,
  type ItemModel,
  isInProgressStatus,
  type TurnModel,
  toolStepWords,
} from "@evener/appwire-client";

const actions = new Map([
  ["write_file", "Write"],
  ["edit_file", "Edit"],
  ["read_file", "Read"],
  ["apply_patch", "Patch"],
]);

// File tools resolve relative arguments with filepath.Join. Compare
// lexical segments only, without interpreting symlinks or URL escapes.
function fileTarget(path: string | undefined, cwd?: string) {
  const name = path?.trim();
  if (!name) return;
  if (name.startsWith("/")) return name;
  if (!cwd?.startsWith("/")) return;
  const segments: string[] = [];
  for (const part of `${cwd}/${name}`.split("/")) {
    if (part === "..") segments.pop();
    else if (part && part !== ".") segments.push(part);
  }
  return `/${segments.join("/")}`;
}

// A sandbox decision names a tool and an absolute path, but has no direct
// call ID for ordinary file operations. Match only an unambiguous denial
// inside the call's own window in this turn. A later retry is independent.
function denied(item: ItemModel, path: string, turn: TurnModel, cwd?: string): boolean {
  const target = fileTarget(path, cwd);
  const index = turn.items.findIndex((row) => row.id === item.id);
  if (index < 0 || !target) return false;
  for (let i = index + 1; i < turn.items.length; i++) {
    const row = turn.items[i];
    if (!row) continue;
    if (row.position && item.completedAtEntry && row.position.entry >= item.completedAtEntry) break;
    if (
      row.type === "commandExecution" &&
      row.toolName === item.toolName &&
      fileTarget(filePathArg(row), cwd) === target
    )
      break;
    const decision = approvalDecisionOf(row);
    if (!decision || decision.tool !== item.toolName || decision.deniedPath !== target) continue;
    if (decision.approved) return false;
    // Two in-flight calls to the same file cannot be disambiguated.
    return !turn.items
      .slice(0, index)
      .some(
        (other) =>
          other.toolName === item.toolName &&
          fileTarget(filePathArg(other), cwd) === target &&
          hasItemFailure(other) &&
          (!other.completedAtEntry || !row.position || other.completedAtEntry > row.position.entry),
      );
  }
  return false;
}

// Completed calls keep the registered renderer's complete summary, including
// line ranges, additions/removals and file controls. Never infer success or
// a human decision from the wording of a command, receipt or error.
export function fileCallOutcome(item: ItemModel, turn?: TurnModel, cwd?: string, live = false) {
  const action = actions.get(item.toolName ?? "");
  if (!action) return;
  const failed = hasItemFailure(item);
  if (!failed && !live && !isInProgressStatus(item.status)) return;
  const path = filePathArg(item);
  const isDenied = !!(failed && path && turn && denied(item, path, turn, cwd));
  const state = isDenied ? "denied" : failed ? "failed" : "requested";
  const verb = isDenied ? `${action} denied` : failed ? `${action} attempt` : `${action} requested`;
  const target = item.toolName === "apply_patch" ? (toolStepWords(item).target ?? path) : path;
  return { state, summary: target ? `${verb} · ${target}` : verb };
}
