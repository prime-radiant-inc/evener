// The command palette overlay body (T3 fills T1's stub). Mounted once by
// AppShell beside <ToastRegion/>, it subscribes to the shared paletteStore and
// renders the three-mode search/command surface over Wave-5's action layer.
// The overlay chrome (scrim, focus trap, Escape, close button) is the shared
// Dialog widget; this component fills its body with the mode state machine,
// the keyboard-navigable results list, the inline error strip, and the help
// panel - all ported from search.js, adapted to React state instead of
// imperative innerHTML.

import type {
  CommandDescriptor,
  GroupedSearchRow,
  ItemModel,
  SearchResponse,
  SearchResult,
  ThreadItemPosition,
  ThreadModel,
} from "@evener/appwire-client";
import {
  comparePositions,
  countSearchMatches,
  errorText,
  groupSearchResults,
  isHubLaunchError,
  resolveEffectiveConfig,
  sessionPluginNames,
} from "@evener/appwire-client";
import { hostLabeler, keyID } from "@evener/appwire-client/state/navigation";
import { type KeyboardEvent, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useStore } from "zustand";
import { isIMECompositionKeydown } from "../../keybindings/dispatcher";
import { requestComposerFocus } from "../../panes/session/composer/composerFocus";
import { requestQuoteInsert } from "../../panes/session/composer/quoteInsert";
import { findableItemIds, isOverlay } from "../../panes/session/find/findHits";
import { useOlderSearchDemand } from "../../panes/session/find/useOlderSearchDemand";
import { resolveThreadName } from "../../panes/session/threadTitle";
import { useHydratedThreadModel } from "../../panes/session/transcript/bodyHydration";
import type { TranscriptReader } from "../../panes/session/transcript/transcriptPaging";
import { type UseTranscriptResult, useTranscriptReader } from "../../panes/session/transcript/useTranscript";
import { useCommandCatalog } from "../../stores/commandCatalog";
import { useConnectionStore } from "../../stores/connection";
import {
  relativeAge,
  selectDisplaySources,
  selectGlobalRows,
  selectNextSectionOffset,
  selectSectionCanDemand,
  selectSectionRemaining,
  selectSessionSummary,
} from "../../stores/navigation/selectors";
import { navigationStore, useNavigationStore } from "../../stores/navigation/store";
import { threadsStore, useOutlineHydrator } from "../../stores/threads";
import { transcriptDisplayStore } from "../../stores/transcriptDisplay";
import {
  Button,
  Chip,
  Dialog,
  EmptyState,
  Eyebrow,
  InlineNotice,
  Input,
  ShortcutList,
  type ShortcutListItem,
  Skeleton,
  StatusDot,
  useToasts,
} from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { mermaidRenderVersion, subscribeMermaidRender } from "../../widgets/mermaid/renderState";
import { useClient } from "../clientContext";
import { useNeedsYou } from "../NeedsYouProvider";
import type { NeedsYouChoice, NeedsYouController, NeedsYouSnapshot } from "../needsYouActions";
import { openInNewTab } from "../openInNewTab";
import { displayState } from "../rail/railNodes";
import { RailTickProvider, useRailNow } from "../rail/railNow";
import { observeRouteHistory } from "../routing";
import { matchesSessionIdentity, useRemoteHost } from "../sessionIdentity";
import { openSessionByRef } from "../sessionPlacement";
import { cadenceStateFor } from "../sessionStatus";
import { workspaceStore } from "../workspace";
import { isBlocked } from "./blocked";
import styles from "./commandpalette.module.css";
import {
  appGlobalCommandsInScope,
  type Command,
  type CommandArgsEnumItem,
  filterCommands,
  type PaletteRunContext,
  type PaletteUi,
  rememberableId,
  type ScopedCommand,
  sessionScopedHandoffMatch,
  showFindIn,
  visibleCatalogCommands,
} from "./commands";
import { useHelpRows } from "./helpRows";
import { computeMode } from "./mode";
import { buildPaletteContext, focusedModel, type PaletteContext, sessionHasComposer } from "./paletteContext";
import { closePalette, paletteStore, usePaletteStore } from "./paletteController";
import { rememberCommand } from "./recentCommands";
import {
  fetchSearch,
  findInSessionMatches,
  type HighlightPart,
  highlightParts,
  type InSessionMatch,
  messageMatchRows,
  messageSnippets,
  withoutQuotes,
} from "./search";

const CLASS = {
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
const SEARCH_TITLE = "Search sessions and commands";
const SEARCH_PLACEHOLDER = "search · / commands · ? help";
const SEARCH_FIRST_PLACEHOLDER = "search · / commands";
const SEARCH_DEBOUNCE_MS = 150;
const EMPTY_IN_SESSION: InSessionMatch[] = [];
const EMPTY_FINDABLE_IDS: ReadonlySet<string> = new Set();

// Live-row status dot: the search API's normalized state (hubcore.
// NormalizeState) mapped onto the StatusDot widget's CadenceState via the
// shared shell/sessionStatus.ts cadenceStateFor mapping.
// Pulsing alive/attention/danger dots read as "live" for
// active/awaiting/errored, the exact set the legacy pulsed
// (search.js:1007-1009); past rows are always "ended" (neutral). The state
// first goes through the rail's displayState, so a hit blocked on an
// approval (still "active" on the wire) gets the rail's needs-you dot.

// A single navigable row in the results list.
type PaletteItem =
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
type Section = "needs-you" | "live" | "past" | "messages" | "in-session" | "recent" | "handoff" | "commands";
type HeaderAction = { label: string; testId: string; onClick: () => void };
type Entry =
  | { type: "header"; section: Section; label: string; action?: HeaderAction }
  | { type: "row"; item: PaletteItem; index: number };

interface OlderSearchBoundary {
  query: string;
  boundaryPosition: ThreadItemPosition | null;
  boundaryItemId: string | null;
  initialOlderPageKey: string | null | undefined;
}

// Distinguishes recorded history items from standalone overlay items (live
// notices, streams, previews, and unrecorded tools) in `thread.turns`, across
// both versioned v6 and unversioned older-page merges. Live notices and streams
// stay visible in `inSessionMatches` without shifting the older-history seek
// boundary or prematurely settling a seek.
function isRecordedDisplayItem(thread: ThreadModel, item: ItemModel): boolean {
  if (item.overlayKey !== undefined) {
    const overlay = thread.overlay?.[item.overlayKey];
    return overlay?.kind === "tool" && overlay.historyKey !== undefined && item.transcriptKey === overlay.historyKey;
  }
  return !isOverlay(item.id);
}

function captureOlderSearchBoundary(
  thread: ThreadModel | undefined,
  query: string,
  olderPageKey: string | null | undefined,
): OlderSearchBoundary {
  let boundaryPosition: ThreadItemPosition | null = null;
  let boundaryItemId: string | null = null;
  if (thread) {
    for (const turn of thread.turns) {
      for (const item of turn.items) {
        if (!isRecordedDisplayItem(thread, item)) continue;
        if (boundaryItemId === null) boundaryItemId = item.id;
        if (item.position && (boundaryPosition === null || comparePositions(item.position, boundaryPosition) < 0)) {
          boundaryPosition = item.position;
        }
      }
    }
  }
  return { query, boundaryPosition, boundaryItemId, initialOlderPageKey: olderPageKey };
}

function firstItemIdIn(thread: ThreadModel, ids: ReadonlySet<string>, recordedOnly = false): string | null {
  if (ids.size === 0) return null;
  for (const turn of thread.turns) {
    for (const item of turn.items) {
      if (recordedOnly && !isRecordedDisplayItem(thread, item)) continue;
      if (ids.has(item.id)) return item.id;
    }
  }
  return null;
}

function isItemBefore(thread: ThreadModel, candidateId: string, referenceId: string): boolean {
  for (const turn of thread.turns) {
    for (const item of turn.items) {
      if (item.id === candidateId) return true;
      if (item.id === referenceId) return false;
    }
  }
  return false;
}

function findMatchBeforeBoundary(
  thread: ThreadModel,
  candidateIds: ReadonlySet<string>,
  boundary: OlderSearchBoundary,
  olderPageKey: string | null | undefined,
): string | null {
  if (candidateIds.size === 0) return null;
  if (boundary.boundaryPosition === null && boundary.boundaryItemId === null) {
    return olderPageKey !== boundary.initialOlderPageKey ? firstItemIdIn(thread, candidateIds, true) : null;
  }
  let sawBoundaryItem = false;
  let firstBeforeBoundaryItem: string | null = null;
  for (const turn of thread.turns) {
    for (const item of turn.items) {
      if (!isRecordedDisplayItem(thread, item)) continue;
      if (item.id === boundary.boundaryItemId) {
        sawBoundaryItem = true;
        if (firstBeforeBoundaryItem !== null) return firstBeforeBoundaryItem;
      }
      if (!candidateIds.has(item.id)) continue;
      if (boundary.boundaryPosition !== null && item.position !== undefined) {
        if (comparePositions(item.position, boundary.boundaryPosition) < 0) return item.id;
      } else if (boundary.boundaryItemId !== null && !sawBoundaryItem && firstBeforeBoundaryItem === null) {
        firstBeforeBoundaryItem = item.id;
      }
    }
  }
  return null;
}

interface ResultsView {
  entries: Entry[];
  items: PaletteItem[];
}

// commandErrorMessage extracts a rejected command Promise's message, falling
// back through the stringified error to the literal "command failed"
// (search.js:867-871).
//
// The hubLaunch prefix keeps a failed auto-resume from being read as a failed
// command - see protocol/errors.ts's sessionActionError, which shares this
// module's discriminator and covers the labelled session controls. The
// palette states the resume in lower case because it has no command label to
// give way to: it renders the rejection's own text, whatever that text is.
export function commandErrorMessage(err: unknown): string {
  if (isHubLaunchError(err)) {
    return `couldn't start this session: ${errorText(err) || "launch failed"}`;
  }
  if (err instanceof Error && err.message) return err.message;
  const msg = String(err ?? "").trim();
  return msg || "command failed";
}

// Search supplies a snapshot age, which can be stale for quiet sessions.
// Prefer the same timestamp and cadence as the rail for loaded sessions.
function SearchAge({ result }: { result: SearchResult }) {
  const host = useRemoteHost(result.ref);
  const updatedAt = useNavigationStore((state) => selectSessionSummary(result.ref, state)?.updated_at);
  const age = relativeAge(updatedAt, useRailNow()) ?? result.age;
  return host || age ? <span className={CLASS.age}>{[host, age].filter(Boolean).join(" · ")}</span> : null;
}

function Highlighted({
  parts,
  hideLead = false,
}: {
  parts: HighlightPart[];
  /** Hides a snippet's context before its first matched word on narrow rows. */
  hideLead?: boolean;
}) {
  return (
    <>
      {parts.map((part, i) => {
        const key = i;
        if (part.mark) {
          return (
            <mark key={key} className={CLASS.mark}>
              {part.text}
            </mark>
          );
        }
        if (hideLead && i === 0) {
          return (
            <span key={key} className={CLASS.snippetLead}>
              {part.text}
            </span>
          );
        }
        return <span key={key}>{part.text}</span>;
      })}
    </>
  );
}

// deferNeedsYouAction closes the palette, waits until the controller reports
// itself unblocked, then runs one intended needs-you action. The palette's own
// dialog is an aria-modal surface, and the controller observes modal
// transitions on a MutationObserver microtask, so acting immediately after
// closePalette cannot work. Both the needs-you result row and the
// next-needs-you command go through this one helper, so they share one
// deferral rule and one cancellation fence: a newer palette activation, a
// navigation generation change, any workspace write (including a host
// transition's host-scoped pane rewrite), an accepted route event, popstate,
// a newer modal, or unmount discards the intent before it acts.
function deferNeedsYouAction(
  controller: NeedsYouController,
  pendingSelection: { current: (() => void) | null },
  act: (snapshot: NeedsYouSnapshot) => void,
): void {
  pendingSelection.current?.();
  // A modal opening after this activation is a newer modal intent and
  // supersedes the deferred action. The controller counts opens and does not
  // count closes, so a dialog that was already open under the palette cannot
  // expire this intent when it closes.
  const modalOpenCount = controller.getSnapshot().modalOpenCount;
  let active = true;
  let unsubscribeController = () => {};
  let unsubscribeNavigation = () => {};
  let unsubscribeWorkspace = () => {};
  let unsubscribeRoute = () => {};
  let unsubscribePalette = () => {};
  const cleanup = () => {
    if (!active) return;
    active = false;
    unsubscribeController();
    unsubscribeNavigation();
    unsubscribeWorkspace();
    unsubscribeRoute();
    unsubscribePalette();
    window.removeEventListener("popstate", cancel);
    if (pendingSelection.current === cleanup) pendingSelection.current = null;
  };
  const cancel = () => cleanup();
  const generation = navigationStore.getState().clientGenerationID;
  unsubscribeNavigation = navigationStore.subscribe((state) => {
    if (state.clientGenerationID !== generation) cancel();
  });
  unsubscribeWorkspace = workspaceStore.subscribe(cancel);
  unsubscribeRoute = observeRouteHistory(cancel);
  // A new palette activation supersedes whatever this palette had deferred:
  // it is a newer modal intent, so it must not inherit the old intent.
  unsubscribePalette = paletteStore.subscribe((state) => {
    if (state.open) cancel();
  });
  window.addEventListener("popstate", cancel);
  const attempt = () => {
    if (!active) return;
    const snapshot = controller.getSnapshot();
    if (snapshot.modalOpenCount !== modalOpenCount) {
      cleanup();
      return;
    }
    if (snapshot.blocked) return;
    cleanup();
    act(snapshot);
  };
  unsubscribeController = controller.subscribe(attempt);
  pendingSelection.current = cleanup;
  closePalette();
  attempt();
}

export function CommandPalette() {
  const { controller, snapshot } = useNeedsYou();
  const open = usePaletteStore((s) => s.open);
  const query = usePaletteStore((s) => s.query);
  const searchFirst = usePaletteStore((s) => s.searchFirst);
  const openSeq = usePaletteStore((s) => s.openSeq);
  const pendingSelection = useRef<(() => void) | null>(null);
  useEffect(
    () => () => {
      pendingSelection.current?.();
      pendingSelection.current = null;
    },
    [],
  );
  const selectNeedsYou = (ref: string) => {
    // The rendered row can be a React commit behind the navigation store. Read
    // the controller's current choice before closing, so a page that went
    // stale since the last paint is refused with the palette still open.
    if (!controller.getSnapshot().choices.find((choice) => choice.summary.ref === ref)?.selectable) return;
    const { dismissNavigation } = paletteStore.getState();
    deferNeedsYouAction(controller, pendingSelection, (snapshot) => {
      const choice = snapshot.choices.find((item) => item.summary.ref === ref);
      if (choice?.selectable) controller.select(ref, dismissNavigation);
    });
  };
  const nextNeedsYou = () => {
    const { dismissNavigation } = paletteStore.getState();
    deferNeedsYouAction(controller, pendingSelection, () => {
      void controller.next(undefined, dismissNavigation);
    });
  };
  return (
    <Dialog
      open={open}
      onClose={closePalette}
      title={searchFirst ? SEARCH_TITLE : "Command palette"}
      panelClassName={CLASS.dialogPanel}
      bodyClassName={CLASS.dialogBody}
    >
      {open ? (
        <RailTickProvider>
          <PaletteHost
            key={openSeq}
            initialQuery={query}
            searchFirst={searchFirst}
            needsYouChoices={snapshot.choices}
            onNeedsYouSelect={selectNeedsYou}
            onNeedsYouNext={nextNeedsYou}
          />
        </RailTickProvider>
      ) : null}
    </Dialog>
  );
}

interface PaletteHostProps {
  initialQuery: string;
  searchFirst: boolean;
  needsYouChoices: readonly NeedsYouChoice[];
  onNeedsYouSelect: (ref: string) => void;
  onNeedsYouNext: () => void;
}

// The palette's context is fixed at open time - focus is trapped inside the
// overlay, so the focused session can't change while it's open. Mounting the
// standalone transcript reader only when a session is focused lets in-session
// search share the session's HistoryPaging owner without registering a reader
// for non-session screens.
function PaletteHost(props: PaletteHostProps) {
  const ctx = useMemo(() => buildPaletteContext(), []);
  if (ctx.sessionRef !== null) {
    return <PaletteWithSessionHistory {...props} ctx={ctx} sessionRef={ctx.sessionRef} />;
  }
  return <PaletteBody {...props} ctx={ctx} />;
}

function PaletteWithSessionHistory({
  sessionRef,
  ...props
}: PaletteHostProps & { ctx: PaletteContext; sessionRef: string }) {
  const readerId = useId();
  const reader = useMemo<TranscriptReader>(
    () => ({
      id: `palette:${readerId}`,
      alive: true,
      readable: true,
      membership: "standalone",
      subscribe: () => () => {},
    }),
    [readerId],
  );
  const sessionHistory = useTranscriptReader(sessionRef, reader);
  return <PaletteBody {...props} sessionHistory={sessionHistory} />;
}

function PaletteBody({
  ctx,
  sessionHistory,
  initialQuery,
  searchFirst,
  needsYouChoices,
  onNeedsYouSelect,
  onNeedsYouNext,
}: PaletteHostProps & {
  ctx: PaletteContext;
  sessionHistory?: UseTranscriptResult;
}) {
  // OverlayPanel keeps children mounted during its closing exit transition
  // (useShownWhileClosing), so reading open directly lets us cancel older-page
  // demand immediately on closePalette() instead of waiting for unmount.
  const paletteOpen = usePaletteStore((s) => s.open);
  const toasts = useToasts();
  const helpRows = useHelpRows();
  const catalogCommands = useCommandCatalog((state) => state.commands);
  const searchClient = useClient();
  const connectionState = useConnectionStore((state) => state.state);
  // UX fix: the empty-query view's needs-you list (Mod+J's palette-visible
  // counterpart, needsYouCycle.ts's own tree-order source of truth).
  const navigation = useNavigationStore();
  const inputRef = useRef<HTMLInputElement>(null);

  const [query, setQuery] = useState(initialQuery);
  const [selectedCommand, setSelectedCommand] = useState<Command | null>(null);
  const [preArgsFilter, setPreArgsFilter] = useState("/");
  const [error, setError] = useState<string | null>(null);
  const [activeIndex, setActiveIndex] = useState(0);
  const [showingHelp, setShowingHelp] = useState(false);
  const [searchResult, setSearchResult] = useState<{ query: string; resp: SearchResponse } | null>(null);
  const [searchFailedQuery, setSearchFailedQuery] = useState<string | null>(null);
  const [enumStatus, setEnumStatus] = useState<"idle" | "loading" | "loaded" | "error">("idle");
  const [enumItems, setEnumItems] = useState<CommandArgsEnumItem[]>([]);
  const [olderSearch, setOlderSearch] = useState<OlderSearchBoundary | null>(null);
  const [rawOlderMatch, setRawOlderMatch] = useState<{ query: string; itemId: string } | null>(null);
  const searchTokenRef = useRef(0);
  const requestedNeedsPages = useRef(new Set<string>());

  const activeHydrator = useOutlineHydrator(ctx.sessionRef ?? "");
  const activeThread = useHydratedThreadModel(
    sessionHistory?.model,
    ctx.sessionRef === null ? undefined : activeHydrator,
  );
  const displayViewport = useStore(transcriptDisplayStore, (state) => state.viewport);
  const displayLocal = useStore(transcriptDisplayStore, (state) => state.local[displayViewport]);
  const displayHub = useStore(transcriptDisplayStore, (state) => state.hub[displayViewport]);
  const displayConfig = useMemo(
    () => resolveEffectiveConfig({ local: displayLocal, hub: displayHub, layout: displayViewport }),
    [displayHub, displayLocal, displayViewport],
  );
  // A diagram renders asynchronously: its source can become visible mid-query,
  // so the In session derivations re-run at the same render version Find reads.
  const [mermaidVersion, setMermaidVersion] = useState(0);
  useEffect(() => subscribeMermaidRender(() => setMermaidVersion(mermaidRenderVersion())), []);
  const olderPageKey = sessionHistory?.olderPageKey;
  const hasOlder = Boolean(sessionHistory?.hasOlder);
  const olderLoading = Boolean(sessionHistory?.loadingOlder);
  const olderError = sessionHistory?.olderError ?? null;
  const retryError = sessionHistory?.olderRetryRequired ? olderError : null;
  const olderPermanent = Boolean(sessionHistory?.olderPermanent);
  const readerActive = sessionHistory?.readerActive ?? true;
  const findOlder = sessionHistory?.findOlder;
  const cancelFindOlder = sessionHistory?.cancelFindOlder;
  const historyEnded = olderPageKey === null;
  const activePluginNames = useMemo<ReadonlySet<string> | null | undefined>(
    () => (ctx.sessionRef === null ? undefined : sessionPluginNames(activeThread?.diagnostics)),
    [activeThread, ctx.sessionRef],
  );
  const visibleCatalog = useMemo(
    () => visibleCatalogCommands(catalogCommands, activePluginNames),
    [activePluginNames, catalogCommands],
  );
  const rawMode = computeMode({ query, hasSelectedCommand: selectedCommand !== null });
  const globalCommandIds = useMemo(() => appGlobalCommandsInScope(ctx).map((c) => c.id.toLowerCase()), [ctx]);
  // When opened from a touch Search magnifier, enter command-filter mode only
  // for bare "/" or registered slash command names/prefixes (never keyword-only
  // fuzzy matches such as "/home" -> /dashboard), keeping paths and "//" literal.
  const mode = useMemo(() => {
    if (!searchFirst || rawMode !== "command-filter") return rawMode;
    const stripped = query.replace(/^\//, "").trim().toLowerCase();
    if (stripped === "") return rawMode;
    const firstToken = stripped.split(/\s+/, 1)[0] ?? "";
    const hasArgs = stripped.length > firstToken.length;
    const matchesGlobal = globalCommandIds.some((id) => (hasArgs ? id === firstToken : id.startsWith(firstToken)));
    if (matchesGlobal || sessionScopedHandoffMatch(query, visibleCatalog)) return rawMode;
    return "search";
  }, [searchFirst, rawMode, query, globalCommandIds, visibleCatalog]);
  useEffect(() => {
    if (mode !== "search" || query.trim()) return;
    const needsYouCount = needsYouChoices.length;
    const initialDemand =
      needsYouCount === 0 && !!navigation.manifest?.data && selectSectionCanDemand("needs_you", navigation);
    const overflowDemand =
      needsYouCount > 0 && activeIndex === needsYouCount - 1 && selectSectionRemaining("needs_you", navigation) > 0;
    if (!initialDemand && !overflowDemand) return;
    const offset = selectNextSectionOffset("needs_you", navigation);
    const pageID = keyID({ kind: "section", section: "needs_you", offset, limit: 50 });
    if (requestedNeedsPages.current.has(pageID)) return;
    requestedNeedsPages.current.add(pageID);
    void navigationStore.getState().loadSection("needs_you", offset);
  }, [activeIndex, mode, navigation, needsYouChoices.length, query]);
  const ui: PaletteUi = {
    clearToSearch: () => {
      setSelectedCommand(null);
      setShowingHelp(false);
      setQuery("");
      inputRef.current?.focus();
    },
    showHelp: () => {
      setShowingHelp(true);
      inputRef.current?.focus();
    },
  };

  function runContext(): PaletteRunContext {
    return { ...ctx, toasts, ui, needsYou: { next: onNeedsYouNext } };
  }

  // Debounced search (§2.3): an empty query clears locally with no backend
  // call; otherwise a stale-drop token guards out-of-order responses, and the
  // response is keyed to the trimmed query that produced it so stale rows are
  // never shown or selected while a replacement query is pending.
  useEffect(() => {
    if (mode !== "search") {
      searchTokenRef.current += 1;
      return;
    }
    const q = query.trim();
    if (!q) {
      searchTokenRef.current += 1;
      setSearchResult(null);
      setSearchFailedQuery(null);
      return;
    }
    if (!searchClient || connectionState !== "ready") {
      searchTokenRef.current += 1;
      setSearchResult(null);
      setSearchFailedQuery(null);
      return;
    }
    const timer = setTimeout(() => {
      const token = ++searchTokenRef.current;
      fetchSearch(q, searchClient).then(
        (resp) => {
          if (searchTokenRef.current === token) {
            // Search can return only the controller's local sessions. Include
            // loaded host matches once, preserving server order and snippets.
            const state = navigationStore.getState();
            const label = hostLabeler(selectDisplaySources(state));
            const seen = new Set([...resp.live, ...resp.past].map((row) => row.ref));
            const live = [...resp.live];
            for (const row of selectGlobalRows(state)) {
              if (seen.has(row.ref) || !matchesSessionIdentity(q, row, label)) continue;
              seen.add(row.ref);
              live.push({
                ref: row.ref,
                id: row.session_id,
                title: row.title,
                project: row.project,
                state: row.state,
                age: relativeAge(row.updated_at, Date.now()) ?? "",
                askPending: row.ask_pending,
                approvalPending: row.approval_pending,
                awaitingAnswer: row.awaiting_answer,
              });
            }
            setSearchResult({ query: q, resp: { ...resp, live } });
            setSearchFailedQuery(null);
          }
        },
        () => {
          if (searchTokenRef.current === token) {
            setSearchResult(null);
            setSearchFailedQuery(q);
          }
        },
      );
    }, SEARCH_DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
      searchTokenRef.current += 1;
    };
  }, [connectionState, mode, query, searchClient]);

  // Load an enum command's option source once on entering args mode (§2.6): a
  // thenable shows Loading… then resolves to options or a "couldn't load"
  // error; a plain array resolves synchronously.
  // biome-ignore lint/correctness/useExhaustiveDependencies: runContext is recreated every render; the source loads once, keyed on the selected command's identity
  useEffect(() => {
    if (selectedCommand?.args?.kind !== "enum") {
      setEnumStatus("idle");
      setEnumItems([]);
      return;
    }
    let cancelled = false;
    let value: CommandArgsEnumItem[] | Promise<CommandArgsEnumItem[]>;
    try {
      value = selectedCommand.args.source(runContext());
    } catch {
      value = [];
    }
    if (typeof (value as Promise<CommandArgsEnumItem[]>).then === "function") {
      setEnumStatus("loading");
      setEnumItems([]);
      (value as Promise<CommandArgsEnumItem[]>).then(
        (list) => {
          if (!cancelled) {
            setEnumItems(list);
            setEnumStatus("loaded");
          }
        },
        () => {
          if (!cancelled) {
            setEnumItems([]);
            setEnumStatus("error");
          }
        },
      );
    } else {
      setEnumItems(value as CommandArgsEnumItem[]);
      setEnumStatus("loaded");
    }
    return () => {
      cancelled = true;
    };
  }, [selectedCommand]);

  // The results view (rows + parallel nav list), rebuilt only when its data
  // deps change - never on a bare activeIndex change, so arrow-key navigation
  // doesn't reset the selection (see the reset effect below).
  const trimmedQuery = query.trim();
  // biome-ignore lint/correctness/useExhaustiveDependencies: mermaidVersion invalidates the body's imperative render-state read
  const inSessionMatches = useMemo(() => {
    if (mode !== "search" || !trimmedQuery || !activeThread) return EMPTY_IN_SESSION;
    // activeThread already carries the session's resident bodies, so this
    // offers the same words Find can land on without a second hydration pass.
    return findInSessionMatches(activeThread, trimmedQuery, displayConfig);
  }, [mode, trimmedQuery, activeThread, displayConfig, mermaidVersion]);
  const inSessionItemIds = useMemo<ReadonlySet<string>>(
    () => (inSessionMatches.length > 0 ? new Set(inSessionMatches.map((match) => match.itemId)) : EMPTY_FINDABLE_IDS),
    [inSessionMatches],
  );

  const handoffToFind = useCallback(
    (sessionRef: string, landing: { query?: string; itemId?: string }) => {
      const { dismissNavigation } = paletteStore.getState();
      closePalette();
      dismissNavigation?.();
      showFindIn(sessionRef, ctx.sessionPaneId, landing);
    },
    [ctx.sessionPaneId],
  );
  const openFindInSession = useMemo(() => {
    const ref = ctx.sessionRef;
    if (ref === null) return undefined;
    return () => handoffToFind(ref, trimmedQuery ? { query: withoutQuotes(trimmedQuery) } : {});
  }, [ctx.sessionRef, trimmedQuery, handoffToFind]);

  const seekingOlder = paletteOpen && mode === "search" && olderSearch !== null && olderSearch.query === trimmedQuery;
  const olderPreviewMatchId = useMemo(() => {
    if (!seekingOlder || !activeThread) return null;
    return findMatchBeforeBoundary(activeThread, inSessionItemIds, olderSearch, olderPageKey);
  }, [seekingOlder, activeThread, inSessionItemIds, olderSearch, olderPageKey]);
  // Scan findableItemIds when preview matching found nothing, or while
  // seekingOlder has not found an older preview match yet, so clipped
  // job-notification raw disclosures stay reachable even when a newer reply
  // already matches.
  // biome-ignore lint/correctness/useExhaustiveDependencies: mermaidVersion invalidates the body's imperative render-state read
  const findableOnlyIds = useMemo(() => {
    if (mode !== "search" || !trimmedQuery || !activeThread) return EMPTY_FINDABLE_IDS;
    if (inSessionMatches.length > 0 && !(seekingOlder && olderPreviewMatchId === null)) return EMPTY_FINDABLE_IDS;
    const ids = findableItemIds(activeThread, displayConfig, withoutQuotes(trimmedQuery));
    if (inSessionItemIds.size === 0 || ids.size === 0) return ids;
    const rawOnly = new Set<string>();
    for (const id of ids) {
      if (!inSessionItemIds.has(id)) rawOnly.add(id);
    }
    return rawOnly;
  }, [
    mode,
    trimmedQuery,
    activeThread,
    displayConfig,
    mermaidVersion,
    inSessionMatches.length,
    inSessionItemIds,
    seekingOlder,
    olderPreviewMatchId,
  ]);
  const olderRawMatchId = useMemo(() => {
    if (!seekingOlder || !activeThread || olderPreviewMatchId !== null) return null;
    return findMatchBeforeBoundary(activeThread, findableOnlyIds, olderSearch, olderPageKey);
  }, [seekingOlder, activeThread, olderPreviewMatchId, findableOnlyIds, olderSearch, olderPageKey]);
  const olderSearchMatched = olderPreviewMatchId !== null || olderRawMatchId !== null;
  const olderSearchSettled = !seekingOlder || olderSearchMatched || historyEnded || retryError !== null;

  const findInSessionItemId = useMemo(() => {
    if (mode !== "search" || !trimmedQuery || !activeThread) return null;
    if (rawOlderMatch !== null && rawOlderMatch.query === trimmedQuery) {
      const stillLoaded = activeThread.turns.some((turn) =>
        turn.items.some((item) => item.id === rawOlderMatch.itemId),
      );
      if (stillLoaded && !inSessionItemIds.has(rawOlderMatch.itemId)) return rawOlderMatch.itemId;
    }
    if (inSessionMatches.length === 0 && findableOnlyIds.size > 0) {
      return firstItemIdIn(activeThread, findableOnlyIds);
    }
    return null;
  }, [mode, trimmedQuery, activeThread, rawOlderMatch, inSessionMatches.length, inSessionItemIds, findableOnlyIds]);
  const findInSessionBeforePreviews = useMemo(() => {
    const firstPreview = inSessionMatches[0];
    if (findInSessionItemId === null || firstPreview === undefined || !activeThread) return false;
    return isItemBefore(activeThread, findInSessionItemId, firstPreview.itemId);
  }, [activeThread, findInSessionItemId, inSessionMatches]);

  useEffect(() => {
    if (rawOlderMatch !== null && (!paletteOpen || mode !== "search" || rawOlderMatch.query !== trimmedQuery)) {
      setRawOlderMatch(null);
    }
  }, [rawOlderMatch, paletteOpen, mode, trimmedQuery]);

  useEffect(() => {
    if (olderSearch === null) return;
    if (!seekingOlder) {
      setOlderSearch(null);
      return;
    }
    if (olderSearchMatched) {
      if (olderRawMatchId !== null) setRawOlderMatch({ query: trimmedQuery, itemId: olderRawMatchId });
      setOlderSearch(null);
      return;
    }
    if (historyEnded || retryError !== null) {
      if (retryError !== null) setError(retryError);
      setOlderSearch(null);
    }
  }, [olderSearch, seekingOlder, olderSearchMatched, olderRawMatchId, trimmedQuery, historyEnded, retryError]);

  useOlderSearchDemand({
    active: seekingOlder,
    settled: olderSearchSettled,
    ready: readerActive,
    olderPageKey,
    olderLoading,
    olderPermanent,
    findOlder,
    cancelFindOlder,
  });

  const searchResp = searchResult !== null && searchResult.query === trimmedQuery ? searchResult.resp : null;
  const searchFailed = searchFailedQuery !== null && searchFailedQuery === trimmedQuery;
  const searchPending =
    mode === "search" &&
    trimmedQuery !== "" &&
    Boolean(searchClient) &&
    connectionState === "ready" &&
    searchResp === null &&
    !searchFailed;
  const sessionTitle = ctx.sessionRef && resolveThreadName(ctx.sessionRef, activeThread?.name, navigation);
  const view = useMemo<ResultsView>(
    () =>
      buildView({
        searchFirst,
        sessionTitle,
        mode,
        query,
        inSessionMatches,
        findInSessionItemId,
        findInSessionBeforePreviews,
        hasOlder,
        seekingOlder,
        olderPermanent,
        onOpenFindInSession: openFindInSession,
        ctx,
        searchResp,
        selectedCommand,
        enumItems,
        showingHelp,
        catalogCommands: visibleCatalog,
        needsYouChoices,
      }),
    [
      searchFirst,
      sessionTitle,
      mode,
      query,
      inSessionMatches,
      findInSessionItemId,
      findInSessionBeforePreviews,
      hasOlder,
      seekingOlder,
      olderPermanent,
      openFindInSession,
      ctx,
      searchResp,
      selectedCommand,
      enumItems,
      showingHelp,
      visibleCatalog,
      needsYouChoices,
    ],
  );

  // Reset the active row whenever the row list is rebuilt (§2.3/§2.4): an
  // empty query highlights the first row; a non-empty query highlights the
  // exact command, else the first non-command result, else nothing. An
  // arrow-picked command keeps its highlight when late rows land. Keyed on
  // the view memo, which only changes when the data deps do - never on a bare
  // activeIndex change.
  const previousViewRef = useRef(view);
  const previousQueryRef = useRef(query);
  const userMovedRef = useRef(false);
  useLayoutEffect(() => {
    const previousView = previousViewRef.current;
    const queryChanged = previousQueryRef.current !== query;
    previousViewRef.current = view;
    previousQueryRef.current = query;
    setActiveIndex((previous) => {
      const fallback = pickDefaultActiveIndex(view.items, query, mode, searchFirst, searchPending);
      if (queryChanged) {
        userMovedRef.current = false;
        return fallback;
      }
      // An older-history match settling while its own row was still highlighted
      // yields to the hit; a row the user picked mid-flight keeps its selection
      // by identity below instead.
      if (olderSearchMatched && previousView.items[previous]?.kind === "searchOlder") {
        userMovedRef.current = false;
        return fallback;
      }
      if (!userMovedRef.current) return fallback;
      const preserved = findPreservedActiveIndex(previousView.items, previous, view.items);
      if (preserved >= 0) return preserved;
      userMovedRef.current = false;
      return fallback;
    });
  }, [view, query, mode, searchFirst, searchPending, olderSearchMatched]);

  function move(dir: number) {
    if (view.items.length === 0) return;
    userMovedRef.current = true;
    setActiveIndex((prev) =>
      prev < 0 ? (dir > 0 ? 0 : view.items.length - 1) : (prev + dir + view.items.length) % view.items.length,
    );
  }

  function enterArgsMode(command: Command) {
    setPreArgsFilter(query.startsWith("/") ? query : "/");
    setSelectedCommand(command);
    setQuery("");
    setShowingHelp(false);
    inputRef.current?.focus();
  }

  function exitArgsMode() {
    setSelectedCommand(null);
    setQuery(preArgsFilter || "/");
    inputRef.current?.focus();
  }

  function commandCompletion(closeOnSuccess: boolean, rememberId: string) {
    const { dismissNavigation, openSeq } = paletteStore.getState();
    const url = window.location.href;
    const pane = workspaceStore.getState().focusedPaneId;
    return {
      closeOnSuccess,
      rememberId,
      openSeq,
      afterNavigation: () => {
        if (url !== window.location.href || pane !== workspaceStore.getState().focusedPaneId) dismissNavigation?.();
      },
    };
  }

  function finishSuccess(opts: ReturnType<typeof commandCompletion>) {
    if (paletteStore.getState().openSeq !== opts.openSeq) return;
    opts.afterNavigation();
    if (opts.rememberId) rememberCommand(opts.rememberId);
    if (opts.closeOnSuccess) closePalette();
  }

  function handleCommandResult(result: unknown, opts: ReturnType<typeof commandCompletion>) {
    if (isBlocked(result)) {
      setError(result.message);
      return;
    }
    if (result && typeof (result as Promise<unknown>).then === "function") {
      (result as Promise<unknown>).then(
        (value) => {
          if (isBlocked(value)) {
            setError(value.message);
            return;
          }
          finishSuccess(opts);
        },
        (err) => setError(commandErrorMessage(err)),
      );
      return;
    }
    finishSuccess(opts);
  }

  // activateCommand is the single entry point for "the user chose this row",
  // shared by Enter and click. An unavailable command stays selectable and
  // answers with its reason in the error strip rather than being unreachable:
  // a row you can see but cannot land on is as confusing as a missing one, and
  // silently running the NEXT command instead would be worse than either.
  //
  // Every command this can reach is app-global now (2026-08-20 decision:
  // filterCommands only ever returns scope "global" rows) - a session-scoped
  // command, built-in or plugin, is never in `view.items` as a "command" kind
  // at all, only ever as the ONE "handoff" row activateHandoff (below)
  // handles. There is therefore no unavailableReason to check here either:
  // that gate is a session-capability question, and app-global commands
  // carry no capability field to gate on (commands.ts's own Command.capability
  // doc comment).
  function activateCommand(command: ScopedCommand) {
    if (command.args) enterArgsMode(command);
    else runArgless(command);
  }

  // activateHandoff is the ONE row a session-scoped command's name prefix
  // resolves to (2026-08-14 decision: "the palette is where you go; the
  // composer is where you act on this session") - it never runs anything
  // itself. With a focused session, it hands the RAW text the user typed
  // (not a resolved/qualified invocation - sessionScopedHandoffMatch only
  // ever answers "does SOME session command's name prefix-match this", not
  // which one, so there is nothing more specific to qualify) to that
  // session's composer via the SAME per-ref insert/focus seams
  // SelectionQuote's "Quote in reply" and the old plugin-insert path both
  // used, then closes the palette - the composer's own inline slash menu
  // (mergeSlashCommands) is what actually resolves a qualified plugin
  // invocation from there, once the user keeps typing. With NO focused
  // session, there is nowhere to hand off to - the row explains that
  // instead (its own inline hint), and this shows the same reason in the
  // error strip a disabled command row used to.
  function activateHandoff() {
    if (!ctx.sessionRef) {
      setError("Focus a session first to run a session command.");
      return;
    }
    if (!sessionHasComposer(ctx.sessionRef)) {
      setError("This session is managed by another agent.");
      return;
    }
    const text = /\s$/.test(query) ? query : `${query} `;
    // "prefix": a slash command only parses at the draft's very start - see
    // the historical note on requestQuoteInsert's own "append" default,
    // right for SelectionQuote's "Quote in reply" but wrong here.
    requestQuoteInsert(ctx.sessionRef, text, "prefix", ctx.sessionPaneId);
    requestComposerFocus(ctx.sessionRef, ctx.sessionPaneId);
    closePalette();
  }

  function runArgless(command: Command) {
    const completion = commandCompletion(!command.stayOpen, rememberableId(command));
    let result: unknown;
    try {
      result = command.run?.(runContext());
    } catch {
      // A synchronous throw is swallowed before handling, mirroring the legacy
      // (search.js:828) - a command that throws still surfaces via its
      // rejected-Promise path if it has one.
    }
    handleCommandResult(result, completion);
  }

  function runWithArg(command: Command, arg: string | CommandArgsEnumItem) {
    if (!command.args) return;
    const completion = commandCompletion(true, "");
    let result: unknown;
    try {
      result =
        command.args.kind === "enum"
          ? command.args.run(runContext(), arg as CommandArgsEnumItem)
          : command.args.run(runContext(), arg as string);
    } catch {
      // Same swallow as runArgless.
    }
    handleCommandResult(result, completion);
  }

  function activateResult(item: PaletteItem, newTab: boolean) {
    if (item.kind === "needsYou") {
      // No new-tab semantics here (unlike live/past below) - this row isn't
      // a plain URL open, it's the same top-level/nested-aware seam Mod+J
      // uses, so a Mod+Enter on it just opens same-tab like a bare Enter.
      //
      // A row whose page is refreshing or failed is refused in place. Closing
      // the palette first would leave the deferred controller.select(ref) to
      // decline the same row with no explanation. The row itself states the
      // reason and becomes activatable when the controller publishes a current
      // page again. selectNeedsYou rechecks the controller's live snapshot
      // before closing, covering the paint-to-keypress window.
      if (!item.choice.selectable) return;
      onNeedsYouSelect(item.choice.summary.ref);
      return;
    }
    if (item.kind === "findInSession") {
      const { sessionRef } = runContext();
      if (sessionRef !== null) handoffToFind(sessionRef, { query: item.query, itemId: item.itemId });
      else closePalette();
      return;
    }
    if (item.kind === "insession") {
      // A message, thought or action the conversation shows is handed to its
      // own Find, which opens on these words, lands on that entry, opens what
      // hides it, and from there steps through the rest. A row Find cannot
      // land on (a call's plain text, a thought the view hides) stays a
      // listing and only closes the palette.
      const { sessionRef } = runContext();
      const words = withoutQuotes(query.trim());
      const focused = focusedModel(sessionRef);
      const landable =
        focused !== undefined &&
        activeThread?.ref === focused.ref &&
        activeThread.instanceId === focused.instanceId &&
        findableItemIds(activeThread, transcriptDisplayStore.getState().effective(), words).has(item.match.itemId);
      if (sessionRef !== null && landable) handoffToFind(sessionRef, { query: words, itemId: item.match.itemId });
      else closePalette();
      return;
    }
    if (item.kind === "searchOlder") {
      if (item.status === "unavailable") {
        if (olderError) setError(olderError);
        return;
      }
      if (item.status === "searching" || !hasOlder || !trimmedQuery) return;
      setError(null);
      setOlderSearch(captureOlderSearchBoundary(activeThread, trimmedQuery, olderPageKey));
      inputRef.current?.focus();
      return;
    }
    if (item.kind === "live" || item.kind === "past" || item.kind === "message") {
      const { dismissNavigation } = paletteStore.getState();
      closePalette();
      if (!newTab) dismissNavigation?.();
      // The AppWire SearchResult contract carries the qualified ref every row
      // uses to open a session. A bare-id URL does not route, and naming a
      // session differently from the rail can open it twice in two panes.
      const result = item.kind === "message" ? item.result : item.row.result;
      const url = `/s/${encodeURIComponent(result.ref)}`;
      // openInNewTab keeps the new tab from copying this tab's sessionStorage -
      // which carries the per-client mutation identity, and a shared identity
      // would let both tabs claim each other's durable sends.
      if (newTab) openInNewTab(url);
      else openSessionByRef(result.ref);
    }
    if (item.kind === "command") {
      // Search mode now shows app-global commands alongside session hits, so
      // those rows must run exactly like their command-filter counterparts.
      activateCommand(item.command);
    }
  }

  function enterPressed() {
    const item = view.items[activeIndex];
    if (mode === "search") {
      if (item) activateSearchItem(item, false);
      return;
    }
    if (mode === "command-filter") {
      // The highlighted row runs when the user arrowed or clicked to it, or
      // typed a name; a bare "/" falls through so Enter doesn't fire row 0.
      const picked = userMovedRef.current || query.replace(/^\/+/, "").trim() !== "";
      if (picked && item?.kind === "command") {
        activateCommand(item.command);
        return;
      }
      if (picked && item?.kind === "handoff") {
        activateHandoff();
        return;
      }
      const firstToken = query.replace(/^\//, "").trim().split(/\s+/)[0] ?? "";
      const exact = appGlobalCommandsInScope(ctx).find((command) => command.id === firstToken);
      if (exact) {
        activateCommand(exact);
        return;
      }
      // The typed name prefixes a session-scoped command (built-in or
      // plugin): hand off to the composer rather than falling through to a
      // raw send - see activateHandoff's own doc comment.
      if (sessionScopedHandoffMatch(query, visibleCatalog)) {
        activateHandoff();
        return;
      }
      // Slash fallthrough: forward the raw text to the session (TUI parity) -
      // reached only when NOTHING in the registry, global or session-scoped,
      // recognizes this text at all. The send's outcome is handled like the
      // composer handles it. A durable accept closes the palette: on the
      // Send-resumes face that accept is the PARKED row (the store drives the
      // resume and the dispatch tails drain it afterwards), so the palette
      // closes while the message is still on its way. A refusal - a draining
      // Stop, a restartRequired daemon, a non-local blocked shape - means the
      // text went NOWHERE, so its reason surfaces as a toast (the admission's
      // own refusal text among them) and the palette stays open with the typed
      // input instead of silently closing over a lost message.
      if (!searchFirst && firstToken !== "" && ctx.sessionRef) {
        void threadsStore
          .getState()
          .send(ctx.sessionRef, query)
          .then(
            () => closePalette(),
            (err) => {
              toasts.push("error", commandErrorMessage(err));
            },
          );
      }
      return;
    }
    // command-args
    if (!selectedCommand?.args) return;
    if (selectedCommand.args.kind === "enum") {
      if (item?.kind !== "arg") return;
      runWithArg(selectedCommand, item.item);
    } else {
      runWithArg(selectedCommand, query);
    }
  }

  function activateSearchItem(item: PaletteItem, newTab: boolean) {
    // The reset effect already puts the default highlight on what Enter should
    // act on, and move() makes an arrow pick explicit, so the highlighted row
    // is always the row Enter runs.
    activateResult(item, newTab);
  }

  function onKeyDown(e: KeyboardEvent<HTMLInputElement>) {
    if (isIMECompositionKeydown(e.nativeEvent)) {
      // Keep a composing Escape from bubbling to OverlayPanel's Escape-to-close
      // handler without preventing the browser's own IME cancellation default.
      if (e.key === "Escape") e.stopPropagation();
      return;
    }
    if (e.key === "ArrowDown") {
      e.preventDefault();
      move(1);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      move(-1);
    } else if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      if (mode === "search") {
        e.preventDefault();
        const item = view.items[activeIndex];
        if (item) activateSearchItem(item, true);
      }
    } else if (e.key === "Enter" && e.shiftKey) {
      if (mode === "search") {
        e.preventDefault();
        const item = view.items[activeIndex];
        if (item?.kind === "insession") activateResult(item, false);
      }
    } else if (e.key === "Enter") {
      e.preventDefault();
      enterPressed();
    } else if (e.key === "Escape" && selectedCommand) {
      // Esc from args mode backs OUT to command-filter, it does not close the
      // dialog (§2.1). stopPropagation keeps it from reaching OverlayPanel's
      // own Escape-to-close handler on the panel; every other Escape bubbles
      // there and closes.
      e.preventDefault();
      e.stopPropagation();
      exitArgsMode();
    }
  }

  const dangerNotice = error ?? (seekingOlder && olderPermanent ? olderError : null);
  const activeId = activeIndex >= 0 && activeIndex < view.items.length ? `palette-row-${activeIndex}` : undefined;
  const placeholder = selectedCommand?.args
    ? selectedCommand.args.placeholder
    : searchFirst
      ? SEARCH_FIRST_PLACEHOLDER
      : SEARCH_PLACEHOLDER;

  return (
    <div className={CLASS.palette}>
      {selectedCommand && (
        <Chip tone="accent" removeLabel="back to command list" onRemove={exitArgsMode} className={CLASS.commandChip}>
          {selectedCommand.title}
        </Chip>
      )}
      <Input
        ref={inputRef}
        autoFocus
        fill
        padding="roomy"
        role="combobox"
        aria-label={searchFirst ? SEARCH_TITLE : "Command palette"}
        aria-expanded="true"
        aria-controls="palette-results"
        aria-activedescendant={activeId}
        autoCapitalize="none"
        autoCorrect="off"
        spellCheck={false}
        enterKeyHint={mode === "search" ? "search" : "go"}
        placeholder={placeholder}
        value={query}
        onChange={(e) => {
          const next = e.target.value;
          if (next !== query) sessionHistory?.returnToLive?.();
          setQuery(next);
          // Typing anything leaves the help panel and resumes filtering
          // (§2.8) - EXCEPT a bare "?" in Cmd-K (FIX 2), which opens it: a
          // user hunting for the shortcut legend reasonably types the
          // conventional "?" gesture, and mode.ts's own leading-"/" rule
          // never routes a bare "?" into command-filter mode at all. Under
          // searchFirst (mobile Search), bare "?" stays a literal search query
          // while /help remains available from either entry point.
          setShowingHelp(!searchFirst && next.trim() === "?");
        }}
        onKeyDown={onKeyDown}
      />
      {dangerNotice && <InlineNotice tone="danger">{dangerNotice}</InlineNotice>}
      <div className={CLASS.results} id="palette-results" role="listbox" aria-label="Palette results">
        {renderResults({
          mode,
          query,
          view,
          showingHelp,
          helpRows,
          selectedCommand,
          enumStatus,
          searchFailed,
          activeIndex,
          onActivate: activateFromClick,
        })}
      </div>
    </div>
  );

  function activateFromClick(index: number) {
    userMovedRef.current = true;
    setActiveIndex(index);
    const item = view.items[index];
    if (!item) return;
    if (mode === "search") {
      activateResult(item, false);
      return;
    }
    if (mode === "command-filter" && item.kind === "command") {
      activateCommand(item.command);
      return;
    }
    if (mode === "command-filter" && item.kind === "handoff") {
      activateHandoff();
      return;
    }
    if (mode === "command-args" && item.kind === "arg" && selectedCommand) {
      runWithArg(selectedCommand, item.item);
    }
  }
}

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
function findPreservedActiveIndex(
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
function pickDefaultActiveIndex(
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
function buildView(args: {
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

function renderResults(args: {
  mode: ReturnType<typeof computeMode>;
  query: string;
  view: ResultsView;
  showingHelp: boolean;
  helpRows: ShortcutListItem[];
  selectedCommand: Command | null;
  enumStatus: "idle" | "loading" | "loaded" | "error";
  searchFailed: boolean;
  activeIndex: number;
  onActivate: (index: number) => void;
}) {
  const {
    mode,
    query,
    view,
    showingHelp,
    helpRows,
    selectedCommand,
    enumStatus,
    searchFailed,
    activeIndex,
    onActivate,
  } = args;

  if (showingHelp) {
    return (
      <>
        <div className={CLASS.sectionHeader} data-section="help">
          <Eyebrow>Keyboard shortcuts</Eyebrow>
        </div>
        <div className={CLASS.help}>
          <ShortcutList items={helpRows} />
        </div>
      </>
    );
  }

  if (view.entries.length > 0) {
    const rows = view.entries.map((entry) =>
      entry.type === "header" ? (
        <div className={CLASS.sectionHeader} key={`h-${entry.section}`} data-section={entry.section}>
          <Eyebrow>
            <span title={entry.label} className={styles.sectionLabel}>
              {entry.label}
            </span>
          </Eyebrow>
          {entry.action && (
            <Button variant="link" size="sm" data-testid={entry.action.testId} onClick={entry.action.onClick}>
              {entry.action.label}
            </Button>
          )}
        </div>
      ) : (
        <Row
          key={`r-${entry.index}`}
          item={entry.item}
          index={entry.index}
          query={query}
          active={entry.index === activeIndex}
          onActivate={onActivate}
        />
      ),
    );
    return mode === "search" && searchFailed ? (
      <>
        <InlineNotice tone="danger">Search failed</InlineNotice>
        {rows}
      </>
    ) : (
      <>
        {rows}
        {!view.items.length && <EmptyState size="compact" title="No matches" />}
      </>
    );
  }

  // No rows: the mode-specific placeholder.
  if (mode === "search") {
    if (searchFailed) return <InlineNotice tone="danger">Search failed</InlineNotice>;
    if (!query.trim()) return null;
    return <EmptyState size="compact" title="No matches" hint="Nothing in live, past, or this session." />;
  }
  if (mode === "command-filter") {
    return <EmptyState size="compact" title="No commands match" />;
  }
  // command-args
  if (selectedCommand?.args?.kind === "enum") {
    if (enumStatus === "loading") return <Skeleton lines={1} />;
    if (enumStatus === "error")
      return (
        <EmptyState
          size="compact"
          title="Couldn't load options"
          hint="Something went wrong. Close and reopen to retry."
        />
      );
    return <EmptyState size="compact" title="No matches" />;
  }
  // free-arg hint
  return (
    <EmptyState size="compact" title={query.trim() ? `press ↵ to run with: ${query}` : "type a value and press ↵"} />
  );
}

function Row({
  item,
  index,
  query,
  active,
  onActivate,
}: {
  item: PaletteItem;
  index: number;
  query: string;
  active: boolean;
  onActivate: (index: number) => void;
}) {
  // aria-disabled, never the disabled attribute: the row must stay focusable
  // and activatable so choosing it explains itself (activateCommand /
  // activateHandoff), or is refused in place by the needs-you guard in
  // activateResult, instead of swallowing the keystroke.
  const unavailable =
    (item.kind === "command" && item.command.unavailableReason !== undefined) ||
    (item.kind === "handoff" && (!item.hasFocusedSession || !item.composerAvailable)) ||
    (item.kind === "needsYou" && !item.choice.selectable) ||
    (item.kind === "searchOlder" && item.status === "unavailable");
  const nested = item.kind === "past" && item.row.nested;
  const indirect = item.kind === "past" && item.row.indirect;
  const className = [
    CLASS.row,
    nested && CLASS.rowNested,
    indirect && CLASS.rowIndirect,
    unavailable && CLASS.rowUnavailable,
  ]
    .filter(Boolean)
    .join(" ");
  return (
    <button
      type="button"
      id={`palette-row-${index}`}
      className={className}
      role="option"
      data-kind={item.kind}
      data-ref={item.kind === "needsYou" ? item.choice.summary.ref : undefined}
      data-refresh-state={item.kind === "needsYou" ? (item.choice.refreshState ?? undefined) : undefined}
      data-nested={nested || undefined}
      data-indirect={indirect || undefined}
      aria-selected={active}
      aria-disabled={unavailable || undefined}
      aria-busy={item.kind === "searchOlder" && item.status === "searching" ? "true" : undefined}
      onClick={() => onActivate(index)}
    >
      <RowContent item={item} query={query} />
    </button>
  );
}

function RowContent({ item, query }: { item: PaletteItem; query: string }) {
  if (item.kind === "command") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          /
        </span>
        <span className={CLASS.title}>{item.command.title}</span>
        <span className={CLASS.cmdId}>/{item.command.id}</span>
        {/* The reason takes the hint's place rather than sitting beside it:
            on a row the user cannot run, why is the only thing worth the
            width. */}
        {item.command.unavailableReason ? (
          <span className={CLASS.unavailable}>{item.command.unavailableReason}</span>
        ) : (
          item.command.hint && <span className={CLASS.hint}>{item.command.hint}</span>
        )}
      </>
    );
  }
  if (item.kind === "arg") {
    return (
      <>
        <span className={CLASS.title}>{item.item.label || item.item.id}</span>
        {item.item.hint && <span className={CLASS.hint}>{item.item.hint}</span>}
      </>
    );
  }
  if (item.kind === "handoff") {
    if (!item.hasFocusedSession) {
      return (
        <>
          <span className={CLASS.glyph} aria-hidden="true">
            /
          </span>
          <span className={CLASS.title}>Focus a session to run this command</span>
          <span className={CLASS.hint}>{item.query}</span>
        </>
      );
    }
    if (!item.composerAvailable) {
      return (
        <>
          <span className={CLASS.glyph} aria-hidden="true">
            /
          </span>
          <span className={CLASS.title}>This session is managed by another agent</span>
          <span className={CLASS.hint}>{item.query}</span>
        </>
      );
    }
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          /
        </span>
        <span className={CLASS.title}>Continue in the composer</span>
        <span className={CLASS.hint}>{item.query}</span>
      </>
    );
  }
  if (item.kind === "needsYou") {
    const refusal = needsYouRefusal(item.choice);
    const state = displayState(item.choice.summary);
    const askPending = item.choice.summary.ask_pending === true;
    const approvalPending = item.choice.summary.approval_pending === true;
    const awaitingAnswer = item.choice.summary.awaiting_answer === true;
    return (
      <>
        <StatusDot state={cadenceStateFor(state, { askPending, approvalPending, awaitingAnswer })} />
        <span className={CLASS.title}>{item.choice.summary.title}</span>
        {refusal ? <span className={CLASS.unavailable}>{refusal}</span> : <span className={CLASS.hint}>needs you</span>}
      </>
    );
  }
  if (item.kind === "findInSession") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↳
        </span>
        <span className={CLASS.title}>Find in session</span>
        <span className={CLASS.hint}>Open in session Find</span>
      </>
    );
  }
  if (item.kind === "insession") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↳
        </span>
        <span className={CLASS.snippet}>
          <Highlighted parts={item.match.snippet} hideLead />
        </span>
        <span className={CLASS.age}>turn {item.match.turn}</span>
      </>
    );
  }
  if (item.kind === "searchOlder") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↑
        </span>
        <span className={CLASS.title}>
          {item.status === "searching" ? "Searching older messages…" : "Search older messages in this session"}
        </span>
        {item.status === "unavailable" && <span className={CLASS.unavailable}>unavailable</span>}
      </>
    );
  }
  if (item.kind === "past" && item.row.nested) {
    // A matching subagent: indented under its group's anchor, labelled so the
    // family reads at a glance. Its state dot would always be the neutral
    // ended one, so the nesting glyph speaks instead.
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↳
        </span>
        <span className={CLASS.body}>
          <span className={CLASS.title}>
            <Highlighted parts={highlightParts(item.row.result.title, query)} />
          </span>
          {item.snippet && (
            <span className={CLASS.snippet}>
              <Highlighted parts={item.snippet} hideLead />
            </span>
          )}
        </span>
        <span className={CLASS.hint}>subagent</span>
        <SearchAge result={item.row.result} />
      </>
    );
  }
  // live / past / message: the title and project get <mark> around the query
  // match (§2.3, search.js:994-1013), and under the title a message snippet
  // shows the text that matched, when the hub sent one.
  const result = item.kind === "message" ? item.result : item.row.result;
  return (
    <>
      <StatusDot
        state={cadenceStateFor(displayState({ state: result.state, approval_pending: result.approvalPending }), {
          askPending: result.askPending === true,
          approvalPending: result.approvalPending === true,
          awaitingAnswer: result.awaitingAnswer === true,
        })}
      />
      <span className={CLASS.body}>
        <span className={CLASS.title}>
          <Highlighted parts={highlightParts(result.title, query)} />
        </span>
        {item.snippet && (
          <span className={CLASS.snippet}>
            <Highlighted parts={item.snippet} hideLead />
          </span>
        )}
      </span>
      <span className={CLASS.metadata}>
        <SearchAge result={result} />
        {result.project && (
          <span className={CLASS.project}>
            <Highlighted parts={highlightParts(result.project, query)} />
          </span>
        )}
      </span>
    </>
  );
}

// needsYouRefusal is the palette row's reason a needs-you choice cannot be
// activated, or undefined when it can. It reads the controller's structured
// refresh state, never the row's appearance. The copy matches #4846's
// NextNeedsYou.rowMeta; it stays local because that file is out of this
// follow-up's scope.
function needsYouRefusal(choice: NeedsYouChoice): string | undefined {
  if (choice.selectable) return undefined;
  if (choice.refreshState === "failed") return "Couldn't refresh";
  if (choice.refreshState === "refreshing") return "Refreshing";
  return undefined;
}
