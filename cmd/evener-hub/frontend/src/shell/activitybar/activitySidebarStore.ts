// Sidebar intent belongs to the inspected public session, independently of
// collection lifetimes. Storage contains only reader choices, never rows or
// continuation state; the activity store still owns all reads and recovery.

import { useStore } from "zustand";
import { createStore } from "zustand/vanilla";
import { zoomPaneCoversConversation } from "../../panes/zoom/cascadeCoverage";
import { keepRecentEntries, readStorageJSON, removeStorageRaw, writeStorageJSON } from "../../stores/localStoragePort";
import { canHoldFocus } from "../../widgets/focusscope/rehome";
import { focusedActivityScopeRef, useFocusedActivityScopeRef } from "../focusedSession";
import { refParam } from "../routing";
import type { ActivityTab } from "../statusbar/statusScope";
import { isMobileViewport } from "../useIsMobile";
import { currentSessionRef, jobLogOwnerRef, presentedPanes, workspaceStore } from "../workspace";

export const ACTIVITY_VIEW_STORAGE_KEY = "evener.activity-sidebar.v1";
export const ACTIVITY_VIEW_LIMIT = 100;
const TABS: readonly ActivityTab[] = ["about", "links", "agents", "jobs", "watches", "tasks"];
let hydrated = false;
let saveTimer: ReturnType<typeof setTimeout> | undefined;
let taskRevealSeq = 0;
const SAVE_DELAY_MS = 400;

export interface TaskRevealRequest {
  ref: string;
  taskId: number;
  seq: number;
}

export interface ActivityScrollAnchor {
  id: string;
  offset: number;
}

export interface ActivityCategoryView {
  anchor?: ActivityScrollAnchor;
  scrollTop?: number;
}

interface ActivitySessionView {
  open: boolean;
  tab: ActivityTab;
  categories: Partial<Record<ActivityTab, ActivityCategoryView>>;
}

function parseView(raw: unknown): ActivitySessionView | undefined {
  if (!raw || typeof raw !== "object" || !("open" in raw) || typeof raw.open !== "boolean") return;
  if (!("tab" in raw) || !TABS.includes(raw.tab as ActivityTab)) return;
  const categories: ActivitySessionView["categories"] = {};
  if ("categories" in raw && raw.categories && typeof raw.categories === "object") {
    for (const tab of TABS) {
      const value = (raw.categories as Record<string, unknown>)[tab];
      if (!value || typeof value !== "object") continue;
      const view: ActivityCategoryView = {};
      if (
        "scrollTop" in value &&
        typeof value.scrollTop === "number" &&
        Number.isFinite(value.scrollTop) &&
        value.scrollTop >= 0
      )
        view.scrollTop = value.scrollTop;
      if ("anchor" in value && value.anchor && typeof value.anchor === "object") {
        const anchor = value.anchor;
        if (
          "id" in anchor &&
          typeof anchor.id === "string" &&
          anchor.id !== "" &&
          "offset" in anchor &&
          typeof anchor.offset === "number" &&
          Number.isFinite(anchor.offset)
        )
          view.anchor = { id: anchor.id, offset: anchor.offset };
      }
      categories[tab] = view;
    }
  }
  return { open: raw.open, tab: raw.tab as ActivityTab, categories };
}

function readViews(): Map<string, ActivitySessionView> {
  const views = new Map<string, ActivitySessionView>();
  // Private/full storage or a corrupt blob reads as no views at all, so the
  // live controls keep working.
  const raw: unknown = readStorageJSON(ACTIVITY_VIEW_STORAGE_KEY);
  if (raw && typeof raw === "object" && !Array.isArray(raw)) {
    for (const [ref, value] of keepRecentEntries(Object.entries(raw), ACTIVITY_VIEW_LIMIT)) {
      const view = parseView(value);
      if (view) views.set(ref, view);
    }
  }
  return views;
}

function rememberView(views: ReadonlyMap<string, ActivitySessionView>, ref: string, view: ActivitySessionView) {
  const next = new Map(views);
  next.delete(ref);
  next.set(ref, view);
  return new Map(keepRecentEntries([...next], ACTIVITY_VIEW_LIMIT));
}

function saveViews(views: ReadonlyMap<string, ActivitySessionView>): void {
  clearTimeout(saveTimer);
  saveTimer = undefined;
  // This is best-effort UI intent, like the workspace layout.
  writeStorageJSON(ACTIVITY_VIEW_STORAGE_KEY, Object.fromEntries(views));
}

function flushViews(): void {
  if (saveTimer === undefined) return;
  saveViews(activitySidebarStore.getState().views);
}

function scheduleSave(): void {
  clearTimeout(saveTimer);
  saveTimer = setTimeout(flushViews, SAVE_DELAY_MS);
}

// Page departure must retain the latest gesture even before its trailing save.
if (typeof window !== "undefined") window.addEventListener("pagehide", flushViews);

export interface ActivitySidebarState {
  open: boolean;
  tab: ActivityTab;
  ref: string | null;
  /** A column or session opened without a matching focused pane. While open,
   * ref always owns the inspection, even when focus moves elsewhere. */
  explicitScopeRef: string | null;
  taskReveal: TaskRevealRequest | null;
  noteFocus: { ref: string } | null;
  showNotes(ref: string, opener?: HTMLElement, sourcePaneId?: string): void;
  views: ReadonlyMap<string, ActivitySessionView>;
  dismissed?: { ref: string; tab: ActivityTab };
  switchSibling(from: string, to: string, navigate: () => void): void;
  selectOwner(ref: string): void;
  openWith(tab?: ActivityTab, opener?: HTMLElement): void;
  openFor(ref: string, tab?: ActivityTab, opener?: HTMLElement, sourcePaneId?: string): void;
  revealTask(ref: string, taskId: number, opener?: HTMLElement, sourcePaneId?: string): void;
  clearTaskReveal(seq: number): void;
  close(): void;
  setTab(tab: ActivityTab): void;
  toggle(): void;
  retarget(ref: string | null, inherit?: boolean, sameTree?: boolean): void;
  retainOpenView(ref: string): void;
  setCategoryView(ref: string, tab: ActivityTab, patch: Partial<ActivityCategoryView>): void;
}

let activitySidebarOpener: HTMLElement | null = null;
let activitySidebarOpenerPaneId: string | null = null;
let activitySidebarOpenerRef: string | null = null;

function captureActivitySidebarOpener(opener?: HTMLElement): void {
  const active = opener ?? document.activeElement;
  if (active instanceof HTMLElement && active.closest('[data-testid="activity-sidebar"]')) return;
  activitySidebarOpener = active instanceof HTMLElement && active !== document.body ? active : null;
  activitySidebarOpenerPaneId = workspaceStore.getState().focusedPaneId;
  activitySidebarOpenerRef = activitySidebarStore.getState().ref;
}

export const activitySidebarStore = createStore<ActivitySidebarState>()((set, get) => {
  function update(patch: Partial<Pick<ActivitySessionView, "open" | "tab">>) {
    const state = get();
    const { open, tab } = { ...state, ...patch };
    if (state.ref === null) return set({ open, tab });
    const view = { ...state.views.get(state.ref), open, tab, categories: state.views.get(state.ref)?.categories ?? {} };
    const views = rememberView(state.views, state.ref, view);
    saveViews(views);
    set({ open, tab, views });
  }
  return {
    open: false,
    tab: "about",
    ref: null,
    explicitScopeRef: null,
    noteFocus: null,
    taskReveal: null,
    views: new Map(),
    switchSibling(from, to, navigate) {
      // Replacing a zoom path can briefly retarget the inspector to the root.
      // Carry the comparison tab across that intermediate workspace update.
      const before = get();
      const tab = before.open || before.ref === from ? before.tab : before.views.get(from)?.tab;
      navigate();
      if (!tab) return;
      const state = get();
      if (state.ref === to) {
        update({ tab });
      } else {
        // Mobile routing may mount the destination after this handler.
        const previous = state.views.get(to);
        const views = rememberView(state.views, to, { open: false, categories: previous?.categories ?? {}, tab });
        set({ views });
        saveViews(views);
      }
    },
    selectOwner: (ref) => {
      const state = get();
      if (isMobileViewport()) return;
      if (!state.open) {
        // An explicit target while closed chooses what the single desktop
        // Overview button opens next. Never open it just by moving focus.
        const tab = state.ref === ref ? state.tab : (state.views.get(ref)?.tab ?? "about");
        if (state.dismissed?.ref !== ref || state.dismissed.tab !== tab) set({ dismissed: { ref, tab } });
        return;
      }
      if (state.ref === ref) return;
      // Deliberate navigation keeps the inspector open but restores the
      // destination's own tab, including after an earlier dismissal.
      state.retarget(ref, true, true);
      set({ explicitScopeRef: focusedActivityScopeRef() === ref ? null : ref, taskReveal: null, noteFocus: null });
    },
    openWith: (tab, opener) => {
      captureActivitySidebarOpener(opener);
      set({ dismissed: undefined });
      update({ open: true, tab: tab ?? get().tab });
    },
    openFor: (ref, tab, opener, sourcePaneId) => {
      const workspace = workspaceStore.getState();
      const presented = presentedPanes(workspace.panes);
      const source = presented.find((candidate) => candidate.id === sourcePaneId);
      if (
        source &&
        ((source.type === "sessionZoom" && zoomPaneCoversConversation(source, ref)) || jobLogOwnerRef(source) === ref)
      ) {
        // For a column or job log, the initiating reader keeps
        // focus — an ordinary pane for the same conversation must not
        // steal it — and the requested scope holds explicitly whenever the
        // focused leaf does not already describe it.
        set({ explicitScopeRef: focusedActivityScopeRef() === ref ? null : ref });
        if (get().ref !== ref) get().retarget(ref);
        get().openWith(tab, opener);
        return;
      }
      const panes = presented.filter((candidate) => candidate.type === "session" && refParam(candidate.params) === ref);
      const pane = panes.find((candidate) => candidate.id === workspace.focusedPaneId) ?? panes[0];
      if (pane) {
        // A focus-based request releases any held column scope and saves
        // against its own conversation, even when focus does not move.
        set({ explicitScopeRef: null });
        workspaceStore.getState().focusPane(pane.id);
        if (get().ref !== ref) get().retarget(ref);
      } else {
        // No pane carries the conversation (a cascade column, or a session
        // nothing has opened): focus cannot carry the request, so hold the
        // requested scope explicitly and the sidebar describes it rather
        // than the focused leaf.
        get().retarget(ref);
        set({ explicitScopeRef: ref });
      }
      get().openWith(tab, opener);
    },
    showNotes: (ref, opener, sourcePaneId) => {
      get().openFor(ref, "about", opener, sourcePaneId);
      set({ noteFocus: { ref } });
    },
    revealTask: (ref, taskId, opener, sourcePaneId) => {
      taskRevealSeq += 1;
      set({ taskReveal: { ref, taskId, seq: taskRevealSeq } });
      get().openFor(ref, "tasks", opener, sourcePaneId);
    },
    clearTaskReveal: (seq) => {
      if (get().taskReveal?.seq === seq) set({ taskReveal: null });
    },
    close: () => {
      const { ref, tab } = get();
      if (ref && !isMobileViewport()) set({ dismissed: { ref, tab } });
      update({ open: false });
      // The inspection ended: release any held column scope and leave
      // preference saves with the focused conversation.
      set({ explicitScopeRef: null, taskReveal: null, noteFocus: null });
      const focused = focusedActivityScopeRef();
      if (get().ref !== focused) {
        get().retarget(focused);
        // retarget restores the focused scope's saved view, which can carry
        // open: true from an earlier inspection of the same conversation.
        // The dismissal must survive that restoration, and records as the
        // focused conversation's explicit close choice.
        if (get().open) update({ open: false });
      }
    },
    setTab: (tab) => update({ tab }),
    toggle: () => {
      if (get().open) {
        get().close();
        return;
      }
      captureActivitySidebarOpener();
      update({ open: true });
    },
    retarget(ref, inherit = true, sameTree = false) {
      const state = get();
      if (ref === state.ref) return;
      flushViews();
      if (ref === null) return set({ ref });
      const views = hydrated ? state.views : readViews();
      hydrated = true;
      // A fresh scope inherits the current tab only while an inspection is
      // already open (such as drilling into a child); a newly inspected
      // session after dismissal starts on About. A visited session restores
      // its own category and explicit close choice.
      const open = inherit && state.open;
      const saved = views.get(ref);
      const prior = saved ?? { open, tab: open ? state.tab : "about", categories: {} };
      const view = sameTree && open ? { ...prior, open: true } : prior;
      set({ ref, open: view.open, tab: view.tab, views: rememberView(views, ref, view) });
      if (view.open && !state.open) captureActivitySidebarOpener();
    },
    retainOpenView(ref) {
      const state = get();
      const view = state.views.get(ref);
      if (!view || !state.open || state.ref !== ref) return;
      // A committed view records inherited child inspection intent.
      // Global focus can also move while the sidebar is not mounted.
      const savedViews = readViews();
      const saved = savedViews.get(ref);
      if (saved?.open === view.open && saved.tab === view.tab) {
        // Revisiting a committed view must retain its recency across reload.
        if ([...savedViews.keys()].at(-1) !== ref) scheduleSave();
        return;
      }
      saveViews(state.views);
    },
    setCategoryView(ref, tab, patch) {
      const state = get();
      const previous = state.views.get(ref) ?? { open: false, tab, categories: {} };
      const before = previous.categories[tab];
      const category = { ...before, ...patch };
      if (
        category.scrollTop === before?.scrollTop &&
        category.anchor?.id === before?.anchor?.id &&
        category.anchor?.offset === before?.anchor?.offset
      )
        return;
      const view = {
        ...previous,
        categories: { ...previous.categories, [tab]: category },
      };
      const views = rememberView(state.views, ref, view);
      set({ views });
      scheduleSave();
    },
  };
});

workspaceStore.subscribe((state, previous) => {
  const main = state.panes.find((p) => p.slot === "main");
  const previousMain = previous.panes.find((p) => p.slot === "main");
  const sameRoot = main?.id === previousMain?.id;
  const sidebar = activitySidebarStore.getState();
  if (sidebar.dismissed && (!sameRoot || refParam(main?.params) !== refParam(previousMain?.params))) {
    activitySidebarStore.setState({ dismissed: undefined });
  }
  // Pointer-down, keyboard focus and opening a companion file don't choose
  // an inspector. Only a new main conversation or the departure of its
  // inspected pane should implicitly replace an open desktop owner.
  if (!isMobileViewport() && sameRoot && refParam(main?.params) === refParam(previousMain?.params)) {
    // Focus can update the target of the closed control, but must never
    // reopen a previously inspected conversation by itself.
    if (!sidebar.open && sidebar.ref) {
      const ref = currentSessionRef(state);
      if (ref !== sidebar.ref) {
        activitySidebarStore.setState({
          ref,
          tab: (ref && sidebar.views.get(ref)?.tab) || "about",
          explicitScopeRef: null,
        });
      }
      return;
    }
    const owner = sidebar.ref;
    if (!owner || state.panes === previous.panes) return;
    const owns = (p: (typeof state.panes)[number]) =>
      (p.type === "sessionZoom" && zoomPaneCoversConversation(p, owner)) ||
      (p.type === "session" && refParam(p.params) === owner) ||
      jobLogOwnerRef(p) === owner;
    if (!previous.panes.some(owns) || state.panes.some(owns)) return;
    const parent = refParam(main?.params);
    if (parent) {
      sidebar.selectOwner(parent);
      return;
    }
  }
  const ref = currentSessionRef(state);
  if (ref === currentSessionRef(previous) && sameRoot) return;
  activitySidebarStore.setState({ explicitScopeRef: null });
  sidebar.retarget(ref, sameRoot);
});

export function activitySidebarReturnFocusTarget(tab: ActivityTab): HTMLElement | null {
  const visible = (element: HTMLElement | null): element is HTMLElement => element !== null && canHoldFocus(element);
  if (visible(activitySidebarOpener)) return activitySidebarOpener;
  const actions = Array.from(document.querySelectorAll<HTMLElement>("[data-session-actions-ref]"))
    .filter((marker) => marker.dataset.sessionActionsRef === activitySidebarOpenerRef)
    .flatMap((marker) => {
      const button = marker.closest<HTMLButtonElement>("button");
      return visible(button) ? [{ button, paneId: marker.dataset.paneId }] : [];
    });
  const chips = Array.from(document.querySelectorAll<HTMLElement>("[data-activity-tab]")).filter(
    (chip) => chip.dataset.activityTab === tab && chip.dataset.sessionRef === activitySidebarOpenerRef && visible(chip),
  );
  return (
    actions.find((action) => action.paneId === activitySidebarOpenerPaneId)?.button ??
    chips.find((chip) => chip.dataset.paneId === activitySidebarOpenerPaneId) ??
    actions[0]?.button ??
    chips[0] ??
    Array.from(document.querySelectorAll<HTMLElement>("[data-session-navigation-ref]")).find(
      (control) =>
        control.dataset.sessionNavigationRef === activitySidebarOpenerRef &&
        !control.closest('[data-testid="activity-sidebar"]') &&
        visible(control),
    ) ??
    // Drilling moved focus to a pane the opener scoping cannot see, and the
    // read-only pane that used to render the opener's navigation link is
    // gone: the revealed conversation owns the return focus through its own
    // actions control.
    Array.from(document.querySelectorAll<HTMLElement>("[data-session-actions-ref]"))
      .find((marker) => {
        const button = marker.closest<HTMLButtonElement>("button");
        return visible(button) && marker.dataset.paneId === workspaceStore.getState().focusedPaneId;
      })
      ?.closest<HTMLButtonElement>("button") ??
    null
  );
}

/** Focus the visible return target if Overview is still closed. */
export function restoreActivitySidebarReturnFocus(): void {
  if (!activitySidebarStore.getState().open) {
    activitySidebarReturnFocusTarget(activitySidebarStore.getState().tab)?.focus();
  }
}

/** Defer return focus until the next animation frame so mobile overlays reveal
 * their underlying pane first, storing the pending frame id for cancellation. */
export function scheduleActivitySidebarReturnFocus(frameRef: { current: number | null }): void {
  if (frameRef.current !== null) cancelAnimationFrame(frameRef.current);
  frameRef.current = requestAnimationFrame(() => {
    frameRef.current = null;
    restoreActivitySidebarReturnFocus();
  });
}

export function useActivitySidebarStore<T>(selector: (state: ActivitySidebarState) => T): T {
  return useStore(activitySidebarStore, selector);
}

/** Explicitly opened inspections stay with their owner. The closed control
 * follows the active pane so opening it still targets the current reader. */
function ownerRef(state: ActivitySidebarState): string | null {
  return state.open ? state.ref : state.explicitScopeRef;
}

export function activitySidebarScopeRef(): string | null {
  return ownerRef(activitySidebarStore.getState()) ?? focusedActivityScopeRef();
}

export function useActivitySidebarScopeRef(): string | null {
  const owner = useActivitySidebarStore(ownerRef);
  const focused = useFocusedActivityScopeRef();
  return owner ?? focused;
}

export function useActivitySidebarOpenFor(ref: string): boolean {
  const open = useActivitySidebarStore((state) => state.open);
  const scopeRef = useActivitySidebarScopeRef();
  return open && scopeRef === ref;
}

/** The imperative twin for non-React call sites. */
export function activitySidebarOpenFor(ref: string): boolean {
  return activitySidebarStore.getState().open && activitySidebarScopeRef() === ref;
}

// resetActivitySidebarStoreForTests restores the initial state between tests -
// mirrors chromeStore's resetChromeStoreForTests precedent. No production code
// should ever call this.
export function resetActivitySidebarStoreForTests({ preserveStorage = false } = {}): void {
  activitySidebarOpener = null;
  activitySidebarOpenerPaneId = null;
  activitySidebarOpenerRef = null;
  if (!preserveStorage) {
    removeStorageRaw(ACTIVITY_VIEW_STORAGE_KEY);
  }
  clearTimeout(saveTimer);
  saveTimer = undefined;
  hydrated = false;
  taskRevealSeq = 0;
  activitySidebarStore.setState({
    dismissed: undefined,
    open: false,
    tab: "about",
    ref: null,
    explicitScopeRef: null,
    noteFocus: null,
    taskReveal: null,
    views: new Map(),
  });
}
