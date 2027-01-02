import type { CommandDescriptor, SearchResponse } from "@evener/appwire-client";
import { countSearchMatches, groupSearchResults } from "@evener/appwire-client";
import type { NeedsYouChoice } from "../needsYouActions";
import {
  type Command,
  type CommandArgsEnumItem,
  filterCommands,
  type ScopedCommand,
  sessionScopedHandoffMatch,
} from "./commands";
import type { computeMode } from "./mode";
import { type buildPaletteContext, sessionHasComposer } from "./paletteContext";
import type { Entry, PaletteItem, ResultsView } from "./paletteTypes";
import { type InSessionMatch, messageMatchRows, messageSnippets, withoutQuotes } from "./search";

function paletteItemIdentity(item: PaletteItem): string {
  switch (item.kind) {
    case "command":
      return `command:${item.command.id}`;
    case "live":
      return `live:${item.row.result.ref}`;
    case "past":
      return `past:${item.row.result.ref}`;
    case "message":
      return `message:${item.result.ref}`;
    case "insession":
      return `insession:${item.match.itemId}`;
    case "findInSession":
      return item.itemId ? `findInSession:${item.itemId}` : `findInSession:${item.query}`;
    case "searchOlder":
      return "searchOlder";
    case "needsYou":
      return `needsYou:${item.choice.summary.ref}`;
    case "handoff":
      return `handoff:${item.query}`;
    case "arg":
      return `arg:${item.item.id}`;
  }
}

// Preserves an explicitly arrow-selected row across list rebuilds (such as
// late search responses or streaming assistant deltas) when the query has not
// changed, matching by stable row identity and same-key occurrence ordinal.
export function findPreservedActiveIndex(
  previousItems: readonly PaletteItem[],
  previousIndex: number,
  nextItems: readonly PaletteItem[],
): number {
  const selected = previousItems[previousIndex];
  if (!selected) return -1;
  const target = paletteItemIdentity(selected);
  let occurrence = 0;
  for (let i = 0; i < previousIndex; i += 1) {
    const item = previousItems[i];
    if (item && paletteItemIdentity(item) === target) occurrence += 1;
  }
  let seen = 0;
  let lastMatch = -1;
  for (let i = 0; i < nextItems.length; i += 1) {
    const item = nextItems[i];
    if (item && paletteItemIdentity(item) === target) {
      if (seen === occurrence) return i;
      lastMatch = i;
      seen += 1;
    }
  }
  return lastMatch;
}

// Default active row for a rebuilt list (§2.3/§2.4): an empty query highlights
// row 0; under searchFirst (mobile Search magnifier) plain-text search prefers
// a loaded transcript match, then a direct matching session (skipping
// synthesized indirect grouping anchors), then an exact command, and only
// selects the older-history fallback when those are absent; ordinary Cmd-K
// keeps exact-command priority ahead of non-command rows.
export function pickDefaultActiveIndex(
  items: readonly PaletteItem[],
  query: string,
  mode: ReturnType<typeof computeMode>,
  searchFirst: boolean,
  searchPending: boolean,
): number {
  const trimmed = query.trim();
  const q = query.replace(/^\/+/, "").trim().toLowerCase();
  if (trimmed === "" || (mode === "command-filter" && q === "")) return items.length > 0 ? 0 : -1;
  // Rows a search can open straight away, message rows aside: a session
  // already open is searched through its In session rows, so those keep the
  // default selection ahead of another session's message match.
  const firstResult = items.findIndex(
    (item) => item.kind !== "command" && item.kind !== "searchOlder" && item.kind !== "message",
  );
  const firstMessage = items.findIndex((item) => item.kind === "message");
  const firstFallback = items.findIndex((item) => item.kind === "searchOlder");
  if (mode === "search" && searchFirst) {
    const firstInSession = items.findIndex((item) => item.kind === "insession" || item.kind === "findInSession");
    if (firstInSession >= 0) return firstInSession;
    const firstDirectResult = items.findIndex(
      (item) =>
        item.kind !== "command" &&
        item.kind !== "searchOlder" &&
        !((item.kind === "live" || item.kind === "past") && item.row.indirect === true),
    );
    if (firstDirectResult >= 0) return firstDirectResult;
    // Wait for a pending hub search before implicitly selecting an exact
    // command or older-history action so pressing Search on the mobile
    // keyboard never fires a command before a matching session title arrives.
    if (searchPending) return -1;
  }
  const exactCommand =
    q === ""
      ? -1
      : items.findIndex(
          (item) =>
            item.kind === "command" && (item.command.id.toLowerCase() === q || item.command.title.toLowerCase() === q),
        );
  if (exactCommand >= 0) return exactCommand;
  if (firstResult >= 0) return firstResult;
  return firstMessage >= 0 ? firstMessage : firstFallback;
}

// buildView computes the ordered rows for the current mode plus the parallel
// flat nav list. Section headers carry no index; rows carry the flat index
// matching their position in `items`.
export function buildView(args: {
  searchFirst: boolean;
  sessionTitle: string | null | undefined;
  mode: ReturnType<typeof computeMode>;
  query: string;
  inSessionMatches: readonly InSessionMatch[];
  findInSessionItemId: string | null;
  findInSessionBeforePreviews: boolean;
  hasOlder: boolean;
  seekingOlder: boolean;
  olderPermanent: boolean;
  onOpenFindInSession: (() => void) | undefined;
  ctx: ReturnType<typeof buildPaletteContext>;
  searchResp: SearchResponse | null;
  selectedCommand: Command | null;
  enumItems: CommandArgsEnumItem[];
  showingHelp: boolean;
  catalogCommands: CommandDescriptor[];
  needsYouChoices: readonly NeedsYouChoice[];
}): ResultsView {
  const {
    mode,
    query,
    inSessionMatches,
    findInSessionItemId,
    findInSessionBeforePreviews,
    hasOlder,
    seekingOlder,
    olderPermanent,
    onOpenFindInSession,
    ctx,
    searchResp,
    selectedCommand,
    enumItems,
    showingHelp,
    catalogCommands,
    needsYouChoices,
  } = args;
  const entries: Entry[] = [];
  const items: PaletteItem[] = [];
  const push = (item: PaletteItem) => {
    entries.push({ type: "row", item, index: items.length });
    items.push(item);
  };
  const pushRecent = (recent: ScopedCommand[]) => {
    if (recent.length) {
      entries.push({ type: "header", section: "recent", label: "Recent" });
      for (const command of recent) push({ kind: "command", command });
    }
  };
  const pushCommands = (commands: ScopedCommand[], alwaysShowHeader = false) => {
    if (commands.length || alwaysShowHeader) {
      entries.push({ type: "header", section: "commands", label: "Commands" });
      for (const command of commands) push({ kind: "command", command });
    }
  };
  const pushCommandMatches = (filter: string) => {
    const { recent, commands } = filterCommands(ctx, filter);
    const searchVisible = (command: ScopedCommand) => command.id !== "upgrade" && command.id !== "search";
    const q = filter.replace(/^\/+/, "").toLowerCase().trim();
    const named = q
      ? commands
          .filter(searchVisible)
          .filter((command) => command.id.toLowerCase().startsWith(q) || command.title.toLowerCase().startsWith(q))
      : commands.filter(searchVisible);
    pushRecent(recent.filter(searchVisible));
    pushCommands(named);
  };

  // The help panel is inert (§2.8, search.js:695-696,713): no navigable rows
  // underneath, so ArrowDown/Enter can't fire a hidden registry command.
  // Typing clears showingHelp (input onChange), which returns a real list.
  if (showingHelp) return { entries, items };

  if (mode === "search") {
    const trimmed = query.trim();
    // The empty-query view leads with needs-you sessions (Mod+J's own
    // tree-order list, opened the same way - needsYouCycle.ts), then the
    // app-global Commands list, so the palette shows what it can do instead
    // of opening as a near-blank card. A plain query puts matching commands
    // ahead of live/past/in-session search: typing "settings" finds
    // "Open settings" without requiring the "/" prefix.
    if (!trimmed) {
      if (needsYouChoices.length > 0) {
        entries.push({ type: "header", section: "needs-you", label: "Needs you" });
        for (const choice of needsYouChoices) push({ kind: "needsYou", choice });
      }
      pushCommandMatches("");
      return { entries, items };
    }
    // Subagent hits group under their top-level session (shared client
    // rule): a matched live anchor nests its family inline, an absent anchor
    // arrives greyed, and a topLevel-less (older-hub) response stays flat.
    // A slash-prefixed query that reached search mode (such as "//" or "/open"
    // from mobile Search) was already classified as a literal search, so skip
    // command matching for it.
    if (!args.searchFirst && !trimmed.startsWith("/")) pushCommandMatches(query);
    const grouped = groupSearchResults(searchResp?.live ?? [], searchResp?.past ?? []);
    const snippets = messageSnippets(searchResp);
    const listed = new Set([...grouped.live, ...grouped.past].map((row) => row.result.ref));
    // The focused session's message matches are reached through its In session
    // rows and Find when it has them: a message row for it would open the
    // session it is already in and take the default selection from the
    // transcript row. With neither, the hub's row stands in, since its
    // snippet is the evidence that the session holds the words (a quoted
    // phrase may span punctuation the palette's own scan cannot match).
    if (ctx.sessionRef !== null && (inSessionMatches.length > 0 || findInSessionItemId !== null)) {
      listed.add(ctx.sessionRef);
    }
    const messageRows = messageMatchRows(searchResp, listed);
    const hasLocal = inSessionMatches.length > 0 || findInSessionItemId !== null;
    const localFirst = args.searchFirst && hasLocal;
    const pushLocal = () => {
      if (!onOpenFindInSession && !hasLocal && !hasOlder) return;
      const suffix = hasOlder ? "+" : "";
      const scope = args.sessionTitle ? `In ${args.sessionTitle}` : "In this session";
      const label = inSessionMatches.length > 0 ? `${scope} · ${inSessionMatches.length}${suffix}` : scope;
      entries.push({
        type: "header",
        section: "in-session",
        label,
        action: onOpenFindInSession
          ? { label: "Find in session", testId: "palette-open-find", onClick: onOpenFindInSession }
          : undefined,
      });
      if (findInSessionItemId !== null && findInSessionBeforePreviews) {
        push({ kind: "findInSession", query: withoutQuotes(trimmed), itemId: findInSessionItemId });
      }
      for (const match of inSessionMatches) push({ kind: "insession", match });
      if (findInSessionItemId !== null && !findInSessionBeforePreviews) {
        push({ kind: "findInSession", query: withoutQuotes(trimmed), itemId: findInSessionItemId });
      }
      if (hasOlder) {
        let status: "idle" | "searching" | "unavailable" = "idle";
        if (olderPermanent) status = "unavailable";
        else if (seekingOlder) status = "searching";
        push({ kind: "searchOlder", status });
      }
    };
    if (localFirst) pushLocal();
    if (grouped.live.length) {
      // A title hit can be the reader's own session, even alongside a local transcript hit.
      const other = localFirst && grouped.live.every(({ result }) => result.ref !== ctx.sessionRef);
      entries.push({ type: "header", section: "live", label: other ? "Other sessions · Live" : "Live sessions" });
      for (const row of grouped.live) {
        const snippet = snippets.get(row.result.ref);
        push(row.nested ? { kind: "past", row, snippet } : { kind: "live", row, snippet });
      }
    }
    if (grouped.past.length) {
      entries.push({ type: "header", section: "past", label: `Past · ${countSearchMatches(grouped.past)}` });
      for (const row of grouped.past) {
        push({ kind: "past", row, snippet: snippets.get(row.result.ref) });
      }
    }
    if (messageRows.length) {
      entries.push({ type: "header", section: "messages", label: `Found in messages · ${messageRows.length}` });
      for (const result of messageRows) {
        push({ kind: "message", result, snippet: snippets.get(result.ref) });
      }
    }
    if (!localFirst) pushLocal();
    if (args.searchFirst && !trimmed.startsWith("/")) pushCommandMatches(query);
    return { entries, items };
  }

  if (mode === "command-filter") {
    const { recent, commands } = filterCommands(ctx, query);
    pushRecent(recent);
    // The ONE handoff row (2026-08-14 decision): the typed name prefixes a
    // session-scoped command (built-in or plugin) - shown ahead of the
    // app-global Commands section, since it's the more specific answer to
    // what was actually typed. sessionScopedHandoffMatch never fires on an
    // empty query, so the palette's plain empty-query view (Recent +
    // Commands, or the needs-you list above) is undisturbed.
    if (sessionScopedHandoffMatch(query, catalogCommands)) {
      entries.push({ type: "header", section: "handoff", label: "Continue in the composer" });
      push({
        kind: "handoff",
        query,
        hasFocusedSession: ctx.sessionRef !== null,
        composerAvailable: sessionHasComposer(ctx.sessionRef),
      });
    }
    pushCommands(commands, true);
    return { entries, items };
  }

  // command-args (enum only produces rows; free-arg mode has none).
  if (selectedCommand?.args?.kind === "enum") {
    const q = query.toLowerCase().trim();
    const filtered = q
      ? enumItems.filter((it) => it.label.toLowerCase().includes(q) || it.id.toLowerCase().includes(q))
      : enumItems;
    for (const it of filtered) push({ kind: "arg", item: it });
  }
  return { entries, items };
}
