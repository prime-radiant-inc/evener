// Recently-run palette commands, remembered most-recent-first and capped at
// five (search.js:16-17,619-633). The storage key is the legacy
// "evener.search.recentCommands" - deliberately OUTSIDE the evener.prefs.*
// namespace (stores/prefs.ts), matching the legacy exactly so a recency list
// written by either UI reads back in the other. Every read/write is
// best-effort: a private-browsing mode that throws on storage access must
// never break the palette, mirroring stores/prefs.ts's own readRaw/writeRaw.

import { readStorageJSON, writeStorageJSON } from "../../stores/localStoragePort";

export const RECENT_COMMANDS_KEY = "evener.search.recentCommands";
const RECENT_COMMANDS_LIMIT = 5;

export function readRecentCommandIds(): string[] {
  const parsed: unknown = readStorageJSON(RECENT_COMMANDS_KEY);
  return Array.isArray(parsed) ? parsed.filter((id): id is string => typeof id === "string") : [];
}

export function rememberCommand(id: string): void {
  if (!id) return;
  const next = [id, ...readRecentCommandIds().filter((existing) => existing !== id)].slice(0, RECENT_COMMANDS_LIMIT);
  writeStorageJSON(RECENT_COMMANDS_KEY, next);
}
