// The desktop workspace host: dockview-react renders every open pane as a
// dockview panel, wired to useWorkspaceStore (shell/workspace.ts) as the
// single source of truth for which panes are open/focused - see that
// file's own header comment for why the store, not dockview, owns that
// list. This component is the ONE place that talks to the real dockview
// library; everything else in the app touches panes only through the
// registry/store's own React-shaped surface.

import type { DockviewApi } from "dockview-core";
import { DockviewReact, type DockviewReadyEvent, type IDockviewPanelProps } from "dockview-react";
import { Suspense, useEffect, useMemo, useRef, useState } from "react";
import { useShallow } from "zustand/react/shallow";
import "dockview-react/dist/styles/dockview.css";
import "./dockview-theme.css";
import { resolveThreadName } from "../panes/session/threadTitle";
import { returnFromAgentCascade } from "../panes/zoom/actions";
import { parseZoomParams, zoomIntentOf } from "../panes/zoom/intent";
import {
  conversationHandoffGeneration,
  registerConversationHostVisibility,
  restrictConversationHandoff,
} from "../stores/conversationClaimHandoff";
import { readStorageJSON, writeStorageJSON } from "../stores/localStoragePort";
import { useNavigationStore } from "../stores/navigation/store";
import { threadsStore, useThreadsStore } from "../stores/threads";
import { Skeleton } from "../widgets";
import { attentionPanelAnchor, attentionPanelApplied } from "./attentionPlacement";
import { ConversationHandoffBoundary } from "./ConversationHandoffBoundary";
import { chromeStore, useChromeStore } from "./chromeStore";
import styles from "./DockHost.module.css";
import { PaneTab } from "./PaneTab";
import { PopoutHeaderAction } from "./PopoutHeaderAction";
import { cancelPendingPopoutResize } from "./paneActions";
import { PaneDocumentContext } from "./paneDocument";
import { type PaneTitleCtx, paneFor } from "./paneRegistry";
import { PaneVisibilityContext } from "./paneVisibility";
import { refParam, sameParams } from "./routing";
import { openSchedulesPrimary, openTopLevelSession } from "./sessionPlacement";
import {
  cancelPaneFocus,
  type OpenPaneRecord,
  type PanePanelParams,
  type PaneSlot,
  presentedPanes,
  registerDockviewApi,
  useWorkspaceStore,
  workspaceStore,
} from "./workspace";

// .v2, not .v1: a layout saved before the one-pane-per-main-group rule can
// hold several panes in the main group, which the rule says is not a valid
// layout. Bumping the key means such a value is simply never read again -
// cheaper and more honest than migration code for a shape it was never tested
// against (Jesse: "do not care about current local storage").
const LAYOUT_STORAGE_KEY = "evener.workspace.layout.v2";
// Coalesces a whole user gesture (a drag-resize fires onDidLayoutChange
// many times a second; dockview's own doc comment on that event says as
// much: "may be worth debouncing outputs") into one localStorage write,
// A timer is fine for the SAVE side; only a test asserting the persisted
// payload needs fake timers, never a bare sleep.
const LAYOUT_SAVE_DEBOUNCE_MS = 400;

// Every open pane renders through this ONE dockview "component" key - the
// registry (paneFor) is what actually decides which real component and
// props a given pane's params dispatch to, so DockHost never needs a
// dockview component entry per pane type. `focused` tracks the panel's own
// isActive, kept live via onDidActiveChange rather than derived from
// useWorkspaceStore's focusedPaneId - both are kept in sync (see the focus-
// reconciliation effect below) but reading dockview's own truth here avoids
// a render-order dependency between this component and DockHost's effects.
//
// Documents keep dockview's `always` renderer so inactive reads stay mounted.
// Other panes retain their work under their existing pane lifetimes. A document
// still needs its real per-panel visibility: activation alone
// is insufficient when a group itself is hidden or restored. The pinned panel
// API supplies that truth and the provider carries it to document readers.
function PaneHost({ api, params }: IDockviewPanelProps<PanePanelParams>) {
  const [focused, setFocused] = useState(api.isActive);
  const [visible, setVisible] = useState(api.isVisible);
  // The document this pane lives in: the opener's, or the popout's Dockview
  // moved its DOM into. PaneScaffold publishes it on render and DockHost
  // republishes it at the move itself, so this follows a popout without the
  // pane re-rendering. Anything in this subtree that observes document
  // visibility must read this, not the module global.
  const paneDocument = useChromeStore((s) => s.paneDocuments.get(api.id) ?? document);
  useEffect(() => {
    // This boundary is deliberately above the lazy pane component. A panel can
    // lose activation (or be unmounted) while Suspense is still showing its
    // fallback, before PaneScaffold exists to cancel a toggle-open marker.
    if (!api.isActive) cancelPaneFocus(api.id);
    const disposable = api.onDidActiveChange((e) => {
      if (!e.isActive) cancelPaneFocus(api.id);
      setFocused(e.isActive);
    });
    const visibilityDisposable = api.onDidVisibilityChange((event) => {
      setVisible(event.isVisible);
    });
    return () => {
      disposable.dispose();
      visibilityDisposable.dispose();
      // A host teardown (the desktop-to-mobile breakpoint swap) unmounts every
      // panel while the workspace still considers this pane focused - its
      // pending marker must survive for the next host's scaffold to consume.
      // Any other unmount means the pane deactivated or closed, where a
      // pending marker is stale and must not focus a later remount.
      if (workspaceStore.getState().focusedPaneId !== api.id) cancelPaneFocus(api.id);
    };
  }, [api]);

  // Saved Dockview contents can lag the live pane after a phone journey.
  // Do not mount an obsolete reader while reconciliation pushes current params.
  const live = workspaceStore.getState().panes.find((pane) => pane.id === api.id);
  if (live?.type !== params.paneType || live.params !== params.paneParams) return <Skeleton />;

  // kata fmtz: fallback={null} used to mean a newly-opened pane's content
  // area painted completely blank - not just briefly, but for however long
  // its component's dynamic import took to resolve - while the surrounding
  // dockview chrome (tab, group) was already live, since THAT is drawn by
  // dockview itself, outside this Suspense boundary. Live-verified (real
  // browser, a genuine click, first open of a pane type not yet loaded this
  // page load) on both the spawn form and Settings. A loading placeholder
  // costs nothing on the already-fast path (every pane this app ships is
  // resolved well within a render most users never perceive as two steps),
  // and replaces a silent gap with visible progress on the slow one.
  const Component = paneFor(params.paneType).component;
  return (
    <PaneDocumentContext.Provider value={paneDocument}>
      <PaneVisibilityContext.Provider value={visible}>
        <Suspense fallback={<Skeleton />}>
          <ConversationHandoffBoundary
            generation={conversationHandoffGeneration("desktop")}
            paneId={api.id}
            renderedPane={params}
          >
            <Component params={params.paneParams} paneId={api.id} focused={focused} />
          </ConversationHandoffBoundary>
        </Suspense>
      </PaneVisibilityContext.Provider>
    </PaneDocumentContext.Provider>
  );
}

const PANE_COMPONENT_KEY = "pane";
// Cast at the one point a specifically-typed panel component enters
// dockview's own loosely-typed (Parameters = {[key: string]: any}) catalog -
// every panel this app ever creates goes through addPanel() below with a
// params object shaped exactly like PanePanelParams, so the cast reflects a
// real, enforced invariant rather than papering over a type mismatch.
const COMPONENTS = { [PANE_COMPONENT_KEY]: PaneHost as React.FunctionComponent<IDockviewPanelProps> };

function cancelPopoutResizeOnBeforeUnload(event: Event): void {
  cancelPendingPopoutResize(event.currentTarget as Window);
}

function readStoredLayout(): unknown {
  // Undefined covers malformed JSON and localStorage itself being unavailable.
  return readStorageJSON(LAYOUT_STORAGE_KEY);
}

// Serializes the live layout and writes it. Skips a null layout outright:
// layoutJSON() returns null with no dockview api registered, and persisting
// that would replace a perfectly good saved layout with the literal "null" -
// which readStoredLayout hands back as a defined value, sending the next boot
// down restoreLayout's structural-failure path (an empty workspace) rather
// than restoring anything.
function saveLayout(): void {
  try {
    const json = workspaceStore.getState().layoutJSON();
    if (json === null) return;
    writeStorageJSON(LAYOUT_STORAGE_KEY, json);
  } catch {
    // Only layoutJSON() can throw here; the storage write is best-effort in
    // the port. A layout-serialization failure must never be fatal to the
    // workspace itself, only to persistence across reloads.
  }
}

// Turns a pane's logical slot (workspace.ts's one placement rule) into the
// dockview addPanel `position` that realizes it.
//
//   main      -> to the LEFT of the secondary group when one exists, so the
//                main slot stays the top-left one it has always been (the case
//                after the main pane is closed and welcome relaunches, or after
//                a real pane displaces welcome). With no secondary group there
//                is nothing to anchor to and no position is needed: dockview
//                creates the one group itself.
//   secondary -> stack into the existing secondary group when there is one
//                ("within"), otherwise split to the RIGHT of the main pane,
//                which is what creates that group in the first place. This is
//                what makes a third pane join the second's group rather than
//                making a third column ("generally open in a group to the
//                right", singular).
function positionFor(
  api: DockviewApi,
  pane: OpenPaneRecord,
  previousSlots: Map<string, PaneSlot>,
): { position: { referencePanel: string; direction: "left" | "right" | "within" } } | Record<string, never> {
  const openIds = new Set(api.panels.map((p) => p.id));
  const others = workspaceStore.getState().panes.filter((p) => p.id !== pane.id && openIds.has(p.id));
  // A newly demoted main has not moved yet. Do not seat a new document in its
  // old group and strand that document there when slot reconciliation runs.
  const secondary = others.find((p) => p.slot === "secondary" && previousSlots.get(p.id) !== "main");
  if (pane.slot === "main") {
    return secondary ? { position: { referencePanel: secondary.id, direction: "left" } } : {};
  }
  if (secondary) return { position: { referencePanel: secondary.id, direction: "within" } };
  const main = others.find((p) => p.slot === "main");
  return main ? { position: { referencePanel: main.id, direction: "right" } } : {};
}

// The main slot is never left empty: with no main pane, welcome goes there.
// The one predicate both callers share - the boot sequence (nothing routed and
// nothing restored, or a saved layout that was itself empty) and the
// per-close relaunch (the user closed the single main pane). openPane's own
// placement rule is what actually puts it in the main slot: the slot is empty,
// so the next pane opened takes it.
function ensureMainPane(): void {
  const ws = workspaceStore.getState();
  if (ws.mainPane() !== null) return;
  const hasSurvivingFocus =
    ws.focusedPaneId !== null && presentedPanes(ws.panes).some((pane) => pane.id === ws.focusedPaneId);
  ws.openPane("welcome", {}, hasSurvivingFocus ? { keepExistingFocus: true, focusNew: false } : undefined);
}

// The MAIN group's header never shows (Jesse: "I despise having the tab bar
// on the 'main' section of the screen") - it holds exactly one pane by rule,
// so a tab there would only ever label something already unambiguous. Every
// OTHER group's header always shows, whatever its pane count. dockview
// supports this natively - each group's `header.hidden` is its own documented
// flag, and it round-trips through toJSON/fromJSON as `hideHeader` - so this
// needs no CSS of its own. Identity is not lost with the main tab gone: every
// pane draws its own PaneScaffold header, carrying the same title a tab would.
//
// THE MAIN PANE IS REPLACEABLE, NOT CLOSEABLE - deliberate (Jesse, round 3).
// Every per-group header affordance dockview offers (the native tab (x), the
// "Pop out" right-header action) lives inside the container this hides, so the
// main pane has none of them. That is the intended design, not an oversight to
// route around: you change what the main slot shows by opening something else
// into it (openPane's placement rule displaces a welcome placeholder; anything
// else stacks to the right), never by closing it. Do not add a close button
// here, and do not un-hide this header to get one back.
// DockHost.test.tsx pins both halves ("the main pane offers no way to close
// it") so this can't be quietly undone as a "missing button" bug fix.
//
// The rule used to be "hidden whenever a group holds <=1 panes" - symmetric,
// but wrong: it hid the SECONDARY group's header too the moment it held
// exactly one pane, taking the native tab (x) - the only close affordance
// that group's lone pane ever had - down with it. Nothing else closes it: no
// pane's own PaneScaffold draws a close action, and the main-group rule above
// bars adding one there by design (that leaves the secondary group as the one
// place a close control could live). The result was a one-way door (kata
// 65zj): open a file "beside", or a subagent's transcript, and there was no
// way back short of a reload or dragging the splitter to zero. The rule below
// is keyed on GROUP IDENTITY (is this the main group) instead of a pane
// count, which is the only thing that was ever supposed to determine it -
// the main group's one-pane-ness is a permanent invariant of its slot, not a
// transient count secondary happens to share sometimes. One exception keeps
// the count check in the rule itself: a RECOVERED layout (the saved main
// pane was skipped as unregistered) seats the store's main pane inside the
// old secondary group, which may hold several panes - hiding that group's
// header would strand them behind a hidden tab bar, the exact one-way door
// this function exists to prevent. In every normal state the two rules
// agree: the main pane's group holds it alone.
function syncGroupHeaders(api: DockviewApi): void {
  const mainPaneId = workspaceStore.getState().mainPane()?.id;
  for (const group of api.groups) {
    const hidden = group.panels.length === 1 && group.panels.some((p) => p.id === mainPaneId);
    if (group.model.header.hidden !== hidden) group.model.header.hidden = hidden;
  }
}

// Slot promotion is a layout change, not a pane lifetime change. Dockview's
// pinned panel api exposes moveTo({group, position}) specifically for this: it
// moves the existing panel and its mounted component instead of removing and
// re-adding an id. Only changed slots move; unchanged secondary groups belong
// to the user's split/drag geometry, even during another pane's promotion.
function syncPaneSlots(api: DockviewApi, panes: OpenPaneRecord[], previousSlots: Map<string, PaneSlot>): void {
  const main = panes.find((pane) => pane.slot === "main");
  if (!main) return;
  const mainPanel = api.getPanel(main.id);
  if (!mainPanel) return;

  if (previousSlots.get(main.id) === "secondary") {
    const previousMainId = [...previousSlots].find(([, slot]) => slot === "main")?.[0];
    const anchor = (previousMainId && api.getPanel(previousMainId)) || api.panels.find((panel) => panel.id !== main.id);
    if (anchor) mainPanel.api.moveTo({ group: anchor.group, position: "left", skipSetActive: true });
  }

  for (const pane of panes) {
    if (pane.slot !== "secondary" || previousSlots.get(pane.id) !== "main") continue;
    const panel = api.getPanel(pane.id);
    if (!panel) continue;
    const secondary = panes.find((other) => other.slot === "secondary" && previousSlots.get(other.id) === "secondary");
    const secondaryPanel = secondary && api.getPanel(secondary.id);
    if (secondaryPanel) {
      if (panel.group !== secondaryPanel.group) {
        panel.api.moveTo({ group: secondaryPanel.group, position: "center", skipSetActive: true });
      }
    } else {
      panel.api.moveTo({ group: mainPanel.group, position: "right", skipSetActive: true });
    }
  }
}

// Immediately after fromJSON, panel enumeration follows the restored grid's
// creation order, the same placement authority used by workspace.restoreLayout.
// Seed before route/live reconciliation so a host remount is not a promotion,
// but a phone-side slot change against stale saved geometry still is.
function restoredPaneSlots(api: DockviewApi): Map<string, PaneSlot> {
  return new Map(api.panels.map((panel, index) => [panel.id, index === 0 ? "main" : "secondary"]));
}

export function DockHost() {
  const [api, setApi] = useState<DockviewApi | null>(null);
  const livingPanes = useWorkspaceStore((s) => s.panes);
  const panes = useMemo(() => presentedPanes(livingPanes), [livingPanes]);
  const focusedPaneId = useWorkspaceStore((s) => s.focusedPaneId);
  const paneTitles = useChromeStore((s) => s.paneTitles);
  const titleRefs = useMemo(
    () => new Set(panes.map((pane) => refParam(pane.params)).filter((ref) => ref !== null)),
    [panes],
  );
  const liveNames = useThreadsStore(
    useShallow((s) => {
      const names = new Map<string, string | undefined>();
      for (const ref of titleRefs) names.set(ref, s.threads.get(ref)?.name);
      return names;
    }),
  );
  const navigation = useNavigationStore();
  // A pane can change type while retaining its exact params object. Track
  // both values pushed into the existing panel, without a deep-equal pass.
  const pushedParamsRef = useRef(new Map<string, PanePanelParams>());
  // Slots mutate in-place on promotion, while params/retype can replace records.
  // Store scalar placements by panel ID, not prior pane objects.
  const pushedSlotsRef = useRef(new Map<string, PaneSlot>());
  const syncingSlots = useRef(false);

  // Native-interaction wiring: mirrors dockview-native interactions
  // (closing a tab via its own (x), clicking a different tab) back into the
  // store so it stays the single source of truth regardless of which side
  // initiated a change. The restore-or-fallback boot sequence deliberately
  // does NOT live here (see handleReady below for why).
  useEffect(() => {
    if (!api) return;

    // Closing an inspection tab returns focus to its surviving origin; Dockview
    // synchronously activates a sibling panel during the same close, which must
    // not overwrite that return focus before React's focus effect activates the
    // origin panel.
    let returningToOriginId: string | null = null;
    const removeSub = api.onDidRemovePanel((panel) => {
      if (syncingSlots.current) return;
      const pane = workspaceStore.getState().panes.find((record) => record.id === panel.id);
      if (pane && zoomIntentOf(pane)?.inspection) {
        returnFromAgentCascade(panel.id);
        const targetId = workspaceStore.getState().focusedPaneId;
        returningToOriginId = targetId;
        queueMicrotask(() => {
          if (returningToOriginId === targetId) returningToOriginId = null;
        });
        return;
      }
      workspaceStore.getState().closePane(panel.id);
    });
    // Dockview moves a group's existing DOM into the popout window without
    // re-rendering its panes, so a scaffold's per-render publication would
    // leave the stored document on the opener until something else rendered.
    // Publish the ownership at the move itself, and again when the group is
    // docked back.
    const popoutAddSub = api.onDidAddPopoutGroup((popout) => {
      popout.window.addEventListener("beforeunload", cancelPopoutResizeOnBeforeUnload, {
        capture: true,
        once: true,
      });
      chromeStore.getState().setPaneDocumentsFor(
        popout.group.panels.map((panel) => panel.id),
        popout.window.document,
      );
    });
    const popoutRemoveSub = api.onDidRemovePopoutGroup((popout) => {
      // Explicit removals fire while the popout window is live; a native
      // window close may report a cleared handle here after its beforeunload
      // listener has already run.
      if (popout.window) {
        popout.window.removeEventListener("beforeunload", cancelPopoutResizeOnBeforeUnload, { capture: true });
        cancelPendingPopoutResize(popout.window);
      }
      chromeStore.getState().setPaneDocumentsFor(
        popout.group.panels.map((panel) => panel.id),
        document,
      );
    });
    // origin distinguishes a user clicking a tab from a change THIS
    // component itself just drove via panel.api.setActive() (the focus-
    // reconciliation effect below) - mirroring 'api'-origin events back in
    // unconditionally would let an intermediate step of a multi-panel
    // reconciliation (e.g. two panes opened in the same batch) briefly
    // overwrite the real target before the effect finishes. See this
    // task's report for the live dockview probe that found this.
    const activeSub = api.onDidActivePanelChange((e) => {
      if (!syncingSlots.current && e.origin === "user" && e.panel) {
        if (returningToOriginId !== null && e.panel.id !== returningToOriginId) return;
        workspaceStore.getState().focusPane(e.panel.id);
      }
    });

    let saveTimer: ReturnType<typeof setTimeout> | undefined;
    const layoutSub = api.onDidLayoutChange(() => {
      syncGroupHeaders(api);
      clearTimeout(saveTimer);
      saveTimer = setTimeout(() => {
        saveTimer = undefined;
        saveLayout();
      }, LAYOUT_SAVE_DEBOUNCE_MS);
    });

    return () => {
      // A pending save is FLUSHED, not dropped. The debounce exists to
      // coalesce a gesture's many onDidLayoutChange bursts into one write
      // (see LAYOUT_SAVE_DEBOUNCE_MS) - "fewer writes", never "maybe no
      // write at all". Cancelling the timer without writing loses whatever
      // the user last did in the 400ms before DockHost came down: this
      // component unmounts on any route the shell doesn't resolve to a pane
      // (AppShell's NotFound branch), so a splitter drag immediately
      // followed by such a navigation silently forgot the new geometry.
      //
      // Flushing SYNCHRONOUSLY here is what keeps the original hazard this
      // cleanup was written for - a stray timer firing against a torn-down
      // api after teardown - fixed: the write happens now, while the api is
      // still registered (registerDockviewApi(null) is below, deliberately
      // after), and the timer that could have fired later is gone either
      // way. React destroys a parent's effects before its children's, so
      // DockviewReact has not disposed its grid yet at this point;
      // saveLayout's own null guard covers the case regardless.
      if (saveTimer !== undefined) {
        clearTimeout(saveTimer);
        saveLayout();
      }
      removeSub.dispose();
      popoutAddSub.dispose();
      popoutRemoveSub.dispose();
      for (const popout of api.getPopouts()) {
        popout.window.removeEventListener("beforeunload", cancelPopoutResizeOnBeforeUnload, { capture: true });
        cancelPendingPopoutResize(popout.window);
      }
      activeSub.dispose();
      layoutSub.dispose();
      registerDockviewApi(null);
    };
  }, [api]);

  // Structural reconciliation: adds a dockview panel for every pane
  // workspace.ts doesn't have one for yet, pushes updated params into an
  // existing panel's when they change (e.g. a singleton pane reopened with
  // different params), and removes any dockview panel workspace.ts no
  // longer lists - idempotent both ways, so a panel removed by dockview
  // itself (native tab close, already mirrored into the store above) is
  // simply absent from BOTH sides by the time this runs again, never
  // double-removed. Read the initial title from a snapshot so a rename
  // runs only the title-sync effect, not structural reconciliation.
  useEffect(() => {
    if (!api) return;
    syncingSlots.current = true;
    const currentIds = new Set(api.panels.map((p) => p.id));
    const bootTitleCtx: PaneTitleCtx = {
      threadName: (ref) => resolveThreadName(ref, threadsStore.getState().threads.get(ref)?.name),
    };

    for (const pane of panes) {
      const panelParams: PanePanelParams = { paneType: pane.type, paneParams: pane.params };
      if (!currentIds.has(pane.id)) {
        const anchor = attentionPanelAnchor(pane);
        const sourcePanel = anchor ? api.getPanel(anchor.id) : undefined;
        api.addPanel({
          id: pane.id,
          component: PANE_COMPONENT_KEY,
          title: paneFor(pane.type).title(pane.params, bootTitleCtx),
          params: panelParams,
          renderer: pane.type === "doc" ? "always" : "onlyWhenVisible",
          ...(sourcePanel
            ? {
                position: {
                  referencePanel: sourcePanel.id,
                  direction: "within" as const,
                  index: sourcePanel.group.panels.indexOf(sourcePanel),
                },
              }
            : positionFor(api, pane, pushedSlotsRef.current)),
        });
        pushedParamsRef.current.set(pane.id, panelParams);
        pushedSlotsRef.current.set(pane.id, pane.slot);
      } else {
        const pushed = pushedParamsRef.current.get(pane.id);
        if (pushed?.paneType !== pane.type || pushed.paneParams !== pane.params) {
          // Dockview publishes onDidLayoutChange for parameter updates too,
          // so the existing debounce persists intent as well as geometry.
          const panel = api.getPanel(pane.id);
          if (pushed && (pushed.paneType !== pane.type || refParam(pushed.paneParams) !== refParam(pane.params))) {
            chromeStore.getState().setPaneTitleFor(pane.id, null);
            panel?.setTitle(paneFor(pane.type).title(pane.params, bootTitleCtx));
          }
          panel?.api.updateParameters(panelParams);
          pushedParamsRef.current.set(pane.id, panelParams);
        }
      }
      const panel = api.getPanel(pane.id);
      const renderer = pane.type === "doc" ? "always" : "onlyWhenVisible";
      if (panel && panel.api.renderer !== renderer) panel.api.setRenderer(renderer);
      attentionPanelApplied(pane);
    }

    const desiredIds = new Set(panes.map((p) => p.id));
    for (const panel of api.panels) {
      if (!desiredIds.has(panel.id)) {
        api.removePanel(panel);
        pushedParamsRef.current.delete(panel.id);
      }
    }

    // moveTo can activate a fallback group while moving its last panel, even
    // with skipSetActive. Those synchronous events are our own slot work,
    // not user selection, regardless of dockview's reported origin.
    syncPaneSlots(api, panes, pushedSlotsRef.current);
    syncingSlots.current = false;
    pushedSlotsRef.current = new Map(panes.map((pane) => [pane.id, pane.slot]));

    // Every add/remove above can change a group's pane count, so the tab-bar
    // rule is re-applied here rather than at each mutation site - one pass over
    // the current groups, idempotent, no bookkeeping.
    syncGroupHeaders(api);

    // The main slot never sits empty: closing the one main pane relaunches
    // welcome there rather than promoting something from the right-hand group
    // (Jesse's call). ensureMainPane is the same predicate the boot fallback
    // uses, so "the main slot is empty, put welcome in it" exists once.
    ensureMainPane();
  }, [api, panes]);

  // Focus reconciliation: pushes workspace.ts's focusedPaneId into dockview
  // whenever it doesn't already match (a fresh pane's own default-active
  // behavior on addPanel usually makes this a no-op for a brand new pane;
  // it's what actually moves focus for an existing one, e.g. a tree-rail
  // click in a later wave). `panes` is a dependency because a just-opened
  // pane's dockview panel may not exist until the structural effect above
  // creates it - same commit, declared first, so it already will have by
  // the time this one re-runs. Deliberately trigger-only: never read
  // inside this effect's own body.
  // biome-ignore lint/correctness/useExhaustiveDependencies: panes is a deliberate trigger-only dep for same-commit ordering, see above
  useEffect(() => {
    if (!api || !focusedPaneId) return;
    const panel = api.getPanel(focusedPaneId);
    const attached = panel?.view.content.element.isConnected;
    if (api.activePanel?.id !== focusedPaneId || !attached) {
      // Activating an already selected panel reattaches its content in Dockview,
      // resetting nested native scroll positions. Preserve an attached selection
      // with group activation, but reconnect a restored selection detached when
      // an inactive always-rendered document was restored after it.
      if (attached && panel?.group.activePanel?.id === focusedPaneId) panel.group.api.setActive();
      else panel?.api.setActive();
    }
  }, [api, focusedPaneId, panes]);

  const handoffGeneration = conversationHandoffGeneration("desktop");
  useEffect(() => {
    if (!api) return;
    const visible = () => new Set(api.panels.filter((panel) => panel.api.isVisible).map((panel) => panel.id));
    const unregister = registerConversationHostVisibility("desktop", visible);
    if (handoffGeneration === undefined) return unregister;
    const restrict = () => restrictConversationHandoff(handoffGeneration, visible());
    restrict();
    const subscription = api.onDidLayoutChange(restrict);
    return () => {
      unregister();
      subscription.dispose();
    };
  }, [api, handoffGeneration]);

  // Title sync: live-updates every open pane's dockview tab whenever its
  // computed title changes - the ONLY place PaneTitleCtx's threadName is
  // wired to a REACTIVE threads subscription, so a session pane's tab
  // tracks a rename without needing a page reload.
  // biome-ignore lint/correctness/useExhaustiveDependencies: paneTitles triggers live title updates, read from the store after structural reconciliation can clear an old scope's hint
  useEffect(() => {
    if (!api) return;
    for (const pane of panes) {
      const panel = api.getPanel(pane.id);
      if (!panel) continue; // not created yet on this pass - the structural effect (same commit) already gave it the right initial title
      let missingName = false;
      const ctx: PaneTitleCtx = {
        threadName: (ref) => {
          const name = resolveThreadName(ref, liveNames.get(ref), navigation);
          if (name === undefined && liveNames.get(ref) === undefined) missingName = true;
          return name;
        },
      };
      const registeredTitle = paneFor(pane.type).title(pane.params, ctx);
      const title = chromeStore.getState().paneTitles.get(pane.id) ?? registeredTitle;
      // An inactive restored pane has no reader to hydrate its name. Keep its
      // saved label until its thread is read or bounded navigation names it.
      if (missingName && title === registeredTitle) continue;
      if (panel.title !== title) panel.setTitle(title);
    }
  }, [api, panes, liveNames, navigation, paneTitles]);

  // Registers the api and runs the restore-or-fallback boot sequence
  // BEFORE exposing `api` to this component's own state (setApi, last) -
  // deliberately not inside a [api]-keyed effect. The structural
  // reconciliation effect above trusts `panes` and api.panels to agree on
  // the very first render where it sees a non-null api; restoreLayout()
  // mutates api.panels directly (fromJSON, bypassing addPanel/removePanel
  // entirely - the only way to restore split/group geometry) and workspace
  // state separately, and those two writes cannot land in the same React
  // commit. Doing both here, synchronously, before setApi() triggers the
  // first render that hands `api` to the reconciliation effect, means
  // `panes` is already caught up by the time that effect ever runs - no
  // render observes dockview's restored panels and a still-empty `panes`
  // together, which would otherwise read as "these panels are stale" and
  // remove everything restoreLayout() just created. Caught via a live
  // save-then-restore round-trip test, not spotted by inspection - see
  // this task's report.
  function handleReady(event: DockviewReadyEvent): void {
    const reconstructing = registerDockviewApi(event.api);
    if (reconstructing) {
      // Phone has kept the workspace alive and may have changed its panes,
      // slots and selection. Replaying these as cold routes would end their
      // lifetimes and focus the last secondary. Only dockview geometry needs
      // recovery; the existing reconciliation effects apply the live store.
      const stored = readStoredLayout();
      if (stored !== undefined) workspaceStore.getState().restoreLayout(stored, { preserveLivePanes: true });
      pushedSlotsRef.current = restoredPaneSlots(event.api);
      ensureMainPane();
      setApi(event.api);
      return;
    }

    // Capture the route intent by slot before restoreLayout replaces the
    // store's pane list. The routed main is reapplied through the primary
    // policy after restore; captured secondaries are the only panes reopened
    // additively, so a route can never land beside a stale saved primary.
    //
    // Both the restore attempt and the routed re-apply are unconditional:
    // restoreLayout() and the store operations are already safe when either
    // the saved layout or the routed intent is absent.
    //
    // Structural restore failure preserves live records and their retained
    // work. The routed re-apply still gives a deep link its primary slot.
    // An unregistered or invalid pane is skipped locally, removed from the
    // live api synchronously, and focus falls to a surviving pane.
    //
    // NOTE for whoever wires AppShell's routing glue to this store: React
    // runs child effects before parent effects within one commit, so THIS
    // handler (called from DockviewReact's own mount effect, a descendant
    // of AppShell) fires before any plain useEffect in AppShell ever could
    // - a deep-linked route opened via a normal AppShell useEffect would
    // race this exact sequence and land ALONGSIDE a spurious welcome tab,
    // not merged into place. AppShell must open its initial route's pane
    // during render (e.g. a useRef-guarded call in the component body, or
    // a useState lazy initializer) so it runs before ANY effect in the
    // tree - openPane's own same-params/singleton dedup makes that call
    // safe to repeat if StrictMode (or a future refactor) invokes it more
    // than once.
    // "welcome" is excluded here (kata eve5): it is the generic fallback for
    // "/" and any route that doesn't resolve to a real deep link, never a
    // deep link itself - and openPane's own placement rule guarantees no
    // saved layout ever CONTAINS one (it is displaced from the main slot
    // the instant any real pane opens, and nothing else ever restores one).
    // Re-opening it here therefore always resolves to "genuinely new" -
    // openPane's own final branch focuses that unconditionally, which is
    // correct for an actual deep link (see the routed-pane tests) but wrong
    // for the plain "/" fallback: it forced a fresh, focused welcome pane
    // into the secondary group on every ordinary reload, stealing focus off
    // whatever the saved layout had actually restored. ensureMainPane()
    // below remains the sole path that opens welcome for real - it only
    // fires when the main slot is genuinely empty (nothing routed AND
    // nothing restored, or a saved-but-empty layout), which is the one case
    // this exclusion must still cover.
    const routed = workspaceStore.getState().panes.filter((p) => p.type !== "welcome");
    const routedPrimary = routed.find((p) => p.slot === "main");
    const routedSecondary = routed.filter((p) => p.slot === "secondary");

    const stored = readStoredLayout();
    if (stored !== undefined) {
      workspaceStore.getState().restoreLayout(stored);
    }
    pushedSlotsRef.current = restoredPaneSlots(event.api);

    // Preserve saved inspection focus only when its ordinary route panels
    // survived. A missing owner or child still needs normal route placement.
    const restoredWorkspace = workspaceStore.getState();
    const restoredMain = restoredWorkspace.mainPane();
    const restoredFocus = restoredWorkspace.panes.find((pane) => pane.id === restoredWorkspace.focusedPaneId);
    const focusedInspection = restoredFocus?.type === "sessionZoom" ? parseZoomParams(restoredFocus.params) : null;
    const capturedRoutePresent =
      routedPrimary?.type === "session" &&
      restoredMain?.type === "session" &&
      refParam(restoredMain.params) === refParam(routedPrimary.params) &&
      routed.every((expected) =>
        restoredWorkspace.panes.some(
          (pane) =>
            pane.type === expected.type && pane.slot === expected.slot && sameParams(pane.params, expected.params),
        ),
      );
    const preservedInspection =
      capturedRoutePresent && restoredFocus?.slot === "secondary" && focusedInspection?.inspection
        ? restoredFocus
        : null;

    if (routedPrimary?.type === "settings") {
      workspaceStore.getState().replacePrimary("settings", routedPrimary.params);
    } else if (routedPrimary?.type === "schedules") {
      openSchedulesPrimary(routedPrimary.params);
    } else if (routedPrimary?.type === "spawn") {
      workspaceStore.getState().replacePrimary("spawn", routedPrimary.params);
    } else if (routedPrimary?.type === "session") {
      // A session pane with no ref is not a session to route to; the placement
      // helper would mint a main pane no chrome can render from. The ref it
      // matches on is read out of these same params. openTopLevelSession owns
      // the legacy cascade-retention rule (it keeps its route role and its
      // restored neighbors), so the boot re-apply and every later placement
      // of the same route agree.
      const ref = refParam(routedPrimary.params);
      if (ref !== null) openTopLevelSession(ref);
    }
    for (const pane of routedSecondary) {
      workspaceStore.getState().openPane(pane.type, pane.params, {
        slot: "secondary",
        keepExistingFocus: preservedInspection !== null,
      });
    }
    if (preservedInspection && workspaceStore.getState().panes.includes(preservedInspection)) {
      workspaceStore.getState().focusPane(preservedInspection.id);
    }

    // Backstop: a blank main slot with no chrome of its own to open a new pane
    // from is a dead end - covers both "nothing was ever routed AND nothing
    // was saved" and "a restore succeeded but the saved layout was itself
    // already empty" (every tab closed before the last save). The same
    // predicate the reconciliation effect applies per-close.
    ensureMainPane();

    setApi(event.api);
  }

  // Dockview activates a group from its content area only on focusin; after a
  // programmatic group switch (e.g. history.back()) leaves document.activeElement
  // inside the old group, clicking that group's content does not cross its
  // focusTracker boundary and leaves it stuck inactive. Activate the clicked
  // inactive group's active panel through the workspace store.
  function handleHostPointerDownCapture(event: React.PointerEvent<HTMLDivElement>) {
    if (!api) return;
    const content = (event.target as Element | null)?.closest?.(".dv-content-container") ?? null;
    if (!content) return;
    const groupEl = content.closest(".dv-groupview");
    if (!groupEl || groupEl.classList.contains("dv-active-group")) return;
    const group = api.groups.find((candidate) => candidate.element === groupEl);
    const active = group?.activePanel;
    if (active) workspaceStore.getState().focusPane(active.id);
  }

  return (
    <div className={styles.host} onPointerDownCapture={handleHostPointerDownCapture}>
      <DockviewReact
        components={COMPONENTS}
        defaultTabComponent={PaneTab}
        onReady={handleReady}
        className="dockview-theme-evener"
        rightHeaderActionsComponent={PopoutHeaderAction}
      />
    </div>
  );
}
