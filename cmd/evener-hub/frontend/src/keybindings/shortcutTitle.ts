import { ACTIONS } from "@evener/appwire-client";

// The stack shows one session at a time. Its pane shortcuts traverse
// history, and its navigation drawer is distinct from the details sidebar.
const mobileTitles: Readonly<Record<string, string>> = {
  [ACTIONS.railToggle]: "Toggle the session list",
  [ACTIONS.sessionNext]: "Go forward in session history",
  [ACTIONS.sessionPrevious]: "Go back in session history",
};

export function shortcutTitle(row: { actionId: string; title: string }, mobile: boolean): string {
  return mobile ? (mobileTitles[row.actionId] ?? row.title) : row.title;
}
