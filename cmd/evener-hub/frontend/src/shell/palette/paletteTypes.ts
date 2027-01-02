import type { GroupedSearchRow, SearchResult, ThreadItemPosition } from "@evener/appwire-client";
import { requireClass } from "../../widgets/internal/requireClass";
import type { NeedsYouChoice } from "../needsYouActions";
import styles from "./commandpalette.module.css";
import type { CommandArgsEnumItem, ScopedCommand } from "./commands";
import type { HighlightPart, InSessionMatch } from "./search";

export const CLASS = {
  dialogPanel: requireClass(styles.dialogPanel, "commandpalette.module.css", "dialogPanel"),
  dialogBody: requireClass(styles.dialogBody, "commandpalette.module.css", "dialogBody"),
  palette: requireClass(styles.palette, "commandpalette.module.css", "palette"),
  commandChip: requireClass(styles.commandChip, "commandpalette.module.css", "commandChip"),
  results: requireClass(styles.results, "commandpalette.module.css", "results"),
  sectionHeader: requireClass(styles.sectionHeader, "commandpalette.module.css", "sectionHeader"),
  row: requireClass(styles.row, "commandpalette.module.css", "row"),
  rowUnavailable: requireClass(styles.rowUnavailable, "commandpalette.module.css", "rowUnavailable"),
  rowNested: requireClass(styles.rowNested, "commandpalette.module.css", "rowNested"),
  rowIndirect: requireClass(styles.rowIndirect, "commandpalette.module.css", "rowIndirect"),
  unavailable: requireClass(styles.unavailable, "commandpalette.module.css", "unavailable"),
  glyph: requireClass(styles.glyph, "commandpalette.module.css", "glyph"),
  body: requireClass(styles.body, "commandpalette.module.css", "body"),
  title: requireClass(styles.title, "commandpalette.module.css", "title"),
  cmdId: requireClass(styles.cmdId, "commandpalette.module.css", "cmdId"),
  hint: requireClass(styles.hint, "commandpalette.module.css", "hint"),
  project: requireClass(styles.project, "commandpalette.module.css", "project"),
  metadata: requireClass(styles.metadata, "commandpalette.module.css", "metadata"),
  age: requireClass(styles.age, "commandpalette.module.css", "age"),
  snippet: requireClass(styles.snippet, "commandpalette.module.css", "snippet"),
  snippetLead: requireClass(styles.snippetLead, "commandpalette.module.css", "snippetLead"),
  mark: requireClass(styles.mark, "commandpalette.module.css", "mark"),
  help: requireClass(styles.help, "commandpalette.module.css", "help"),
};

// FIX 2: mentions "?" once, on the one thing every empty-query open shows -
// the placeholder itself - since a user hunting for the shortcut legend
// (real-browser report) checked every settings section but never learned
// this palette even has a "/" command mode or a "?" shortcut view.
export const SEARCH_TITLE = "Search sessions and commands";
export const SEARCH_PLACEHOLDER = "search · / commands · ? help";
export const SEARCH_FIRST_PLACEHOLDER = "search · / commands";
export const SEARCH_DEBOUNCE_MS = 150;
export const EMPTY_IN_SESSION: InSessionMatch[] = [];
export const EMPTY_FINDABLE_IDS: ReadonlySet<string> = new Set();

// Live-row status dot: the search API's normalized state (hubcore.
// NormalizeState) mapped onto the StatusDot widget's CadenceState via the
// shared shell/sessionStatus.ts cadenceStateFor mapping.
// Pulsing alive/attention/danger dots read as "live" for
// active/awaiting/errored, the exact set the legacy pulsed
// (search.js:1007-1009); past rows are always "ended" (neutral). The state
// first goes through the rail's displayState, so a hit blocked on an
// approval (still "active" on the wire) gets the rail's needs-you dot.

// A single navigable row in the results list.
export type PaletteItem =
  // A search row: the shared grouped row carried whole, `kind` naming its
  // section. nested (a matching subagent) indents into its group; indirect
  // (a synthesized anchor whose own session has no row in the response)
  // recedes greyed — both stay ordinary activatable rows.
  | { kind: "live" | "past"; row: GroupedSearchRow; snippet?: HighlightPart[] }
  // A session the hub matched by message text that has no live or past row.
  | { kind: "message"; result: SearchResult; snippet?: HighlightPart[] }
  | { kind: "insession"; match: InSessionMatch }
  | { kind: "findInSession"; query: string; itemId?: string }
  | { kind: "searchOlder"; status: "idle" | "searching" | "unavailable" }
  | { kind: "command"; command: ScopedCommand }
  | { kind: "arg"; item: CommandArgsEnumItem }
  // UX fix: the empty-query view's needs-you list (Mod+J's palette-visible
  // counterpart) - one row per controller-published needs-you choice.
  | { kind: "needsYou"; choice: NeedsYouChoice }
  // 2026-08-14: the ONE row a session-scoped command name prefix-match
  // resolves to (sessionScopedHandoffMatch) - see activateHandoff's own doc
  // comment. hasFocusedSession decides both the row's own copy and whether
  // it's actionable (Row's own `unavailable` calc, below).
  | { kind: "handoff"; query: string; hasFocusedSession: boolean; composerAvailable: boolean };

// One render entry: a section header or a navigable row carrying its flat
// index (which matches its position in the parallel `items` list, so
// keyboard nav and rendering can never drift apart).
// A header's section is its stable identity (rendered as data-section); the
// label is the copy shown for it.
export type Section = "needs-you" | "live" | "past" | "messages" | "in-session" | "recent" | "handoff" | "commands";
export type HeaderAction = { label: string; testId: string; onClick: () => void };
export type Entry =
  | { type: "header"; section: Section; label: string; action?: HeaderAction }
  | { type: "row"; item: PaletteItem; index: number };

export interface OlderSearchBoundary {
  query: string;
  boundaryPosition: ThreadItemPosition | null;
  boundaryItemId: string | null;
  initialOlderPageKey: string | null | undefined;
}

export interface ResultsView {
  entries: Entry[];
  items: PaletteItem[];
}
