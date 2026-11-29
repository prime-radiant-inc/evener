// The palette hosts three modes over one shared input + results list, and
// recomputes the active mode from state on every keystroke (parity-m6-
// surfaces.md §2.2, search.js:123-127). Priority is fixed: an in-progress
// command (args mode) wins over a "/"-prefixed filter, which wins over free
// search.

export type PaletteMode = "search" | "command-filter" | "command-args";

export interface ModeInput {
  query: string;
  hasSelectedCommand: boolean;
}

// Multi-component absolute paths (e.g. /tmp/build.log) start with "/" and have
// a second "/" inside their first whitespace-delimited token, whereas slash
// commands (/clear, /project /tmp/foo, /skill:name) never contain "/" inside
// the command name itself. Keeping absolute paths in search mode lets phone
// users search for paths without accidentally sending them as messages.
function isAbsolutePathQuery(query: string): boolean {
  const firstToken = query.split(/\s/, 1)[0] ?? "";
  return firstToken.startsWith("/") && firstToken.indexOf("/", 1) !== -1;
}

export function computeMode({ query, hasSelectedCommand }: ModeInput): PaletteMode {
  if (hasSelectedCommand) return "command-args";
  if (query.startsWith("/") && !isAbsolutePathQuery(query)) return "command-filter";
  return "search";
}
