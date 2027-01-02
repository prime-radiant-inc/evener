// The command palette overlay body (T3 fills T1's stub). Mounted once by
// AppShell beside <ToastRegion/>, it subscribes to the shared paletteStore and
// renders the three-mode search/command surface over Wave-5's action layer.
// The overlay chrome (scrim, focus trap, Escape, close button) is the shared
// Dialog widget; this component fills its body with the mode state machine,
// the keyboard-navigable results list, the inline error strip, and the help
// panel - all ported from search.js, adapted to React state instead of
// imperative innerHTML.

import type { SearchResponse } from "@evener/appwire-client";
import { resolveEffectiveConfig, sessionPluginNames } from "@evener/appwire-client";
import { hostLabeler, keyID } from "@evener/appwire-client/state/navigation";
import { type KeyboardEvent, useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useStore } from "zustand";
import { isIMECompositionKeydown } from "../../keybindings/dispatcher";
import { requestComposerFocus } from "../../panes/session/composer/composerFocus";
import { requestQuoteInsert } from "../../panes/session/composer/quoteInsert";
import { findableItemIds } from "../../panes/session/find/findHits";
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
} from "../../stores/navigation/selectors";
import { navigationStore, useNavigationStore } from "../../stores/navigation/store";
import { threadsStore, useOutlineHydrator } from "../../stores/threads";
import { transcriptDisplayStore } from "../../stores/transcriptDisplay";
import { Chip, Dialog, InlineNotice, Input, useToasts } from "../../widgets";
import { mermaidRenderVersion, subscribeMermaidRender } from "../../widgets/mermaid/renderState";
import { useClient } from "../clientContext";
import { useNeedsYou } from "../NeedsYouProvider";
import type { NeedsYouChoice } from "../needsYouActions";
import { openInNewTab } from "../openInNewTab";
import { RailTickProvider } from "../rail/railNow";
import { matchesSessionIdentity } from "../sessionIdentity";
import { openSessionByRef } from "../sessionPlacement";
import { workspaceStore } from "../workspace";
import { isBlocked } from "./blocked";
import {
  appGlobalCommandsInScope,
  type Command,
  type CommandArgsEnumItem,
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
import { PaletteResults } from "./PaletteResults";
import { commandErrorMessage, deferNeedsYouAction } from "./paletteActions";
import { buildPaletteContext, focusedModel, type PaletteContext, sessionHasComposer } from "./paletteContext";
import { closePalette, paletteStore, usePaletteStore } from "./paletteController";
import {
  CLASS,
  EMPTY_FINDABLE_IDS,
  EMPTY_IN_SESSION,
  type PaletteItem,
  type ResultsView,
  SEARCH_DEBOUNCE_MS,
  SEARCH_FIRST_PLACEHOLDER,
  SEARCH_PLACEHOLDER,
  SEARCH_TITLE,
} from "./paletteTypes";
import { buildView, findPreservedActiveIndex, pickDefaultActiveIndex } from "./paletteView";
import { rememberCommand } from "./recentCommands";
import { fetchSearch, findInSessionMatches, withoutQuotes } from "./search";
import { usePaletteOlderSearch } from "./usePaletteOlderSearch";

export { commandErrorMessage };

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

  const { seekingOlder, olderSearchMatched, findInSessionItemId, findInSessionBeforePreviews, startOlderSearch } =
    usePaletteOlderSearch({
      query: {
        paletteOpen,
        mode,
        trimmedQuery,
        onError: setError,
      },
      matches: {
        activeThread,
        displayConfig,
        mermaidVersion,
        inSessionMatches,
        inSessionItemIds,
      },
      paging: {
        olderPageKey,
        olderLoading,
        olderPermanent,
        readerActive,
        retryError,
        findOlder,
        cancelFindOlder,
      },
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
      startOlderSearch();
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
        <PaletteResults
          mode={mode}
          query={query}
          view={view}
          showingHelp={showingHelp}
          helpRows={helpRows}
          selectedCommand={selectedCommand}
          enumStatus={enumStatus}
          searchFailed={searchFailed}
          activeIndex={activeIndex}
          onActivate={activateFromClick}
        />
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
