// Imperative pane actions: open-beside and popout (wave 8). T1 ships these as
// compiling no-op stubs against their locked signatures so the six streams can
// import them behind a stable seam; wave-8 T6 fills the bodies (this file is in
// T6's manifest) and never re-touches a chokepoint to do it.
//
// Producers (T3's session file/image tool cards via openDocBeside, subagent
// "open transcript" rows via openBeside) code against these stubs; their
// reviewers read T6's landed bodies before merge (PIN-A). A stub MUST stay a
// safe no-op - never throw - so a producer that calls it mid-wave degrades to
// "nothing opens yet", not a crash.
import type { PaneTypeId } from "./paneRegistry";
import { getDockviewApi, workspaceStore } from "./workspace";
// Registers the read-only "transcript" pane type as a side effect. Producers
// open it via the bare openBeside({type:"transcript", ...}) below (PIN-A), not
// through a dedicated opener the way the "doc" pane self-registers via
// openDocBeside - so paneActions is the one module guaranteed to be loaded
// before any transcript open, and it pulls the registration in. The heavy pane
// component stays a lazy chunk (see panes/transcript/index.ts); only the tiny
// registration is eager here.
import "../panes/transcript";

// A logical pane to open: its registered type plus that type's own params bag
// (shape validated by the owning pane, same erased-params contract as
// workspace.ts's OpenPaneRecord).
export interface PaneRef {
  type: PaneTypeId;
  params: unknown;
}

// openBeside opens `pane` in the secondary group, to the right of the main
// pane. It is now a plain openPane() call: placement is workspace.ts's own
// single rule (the main slot holds one pane, everything else stacks to its
// right), so "beside" is what EVERY open does on desktop and this function no
// longer needs to ask for it. Kept as a named entry point because its callers
// (the session's file/image tool cards, subagent "open transcript" rows) mean
// something specific by it - "open this next to what I'm reading, don't
// replace it" - and that intent is worth naming even when the mechanism is now
// the default.
//
// Deduping is the store's own job: openPane already focuses an identical
// already-open pane (same type + deep-equal params) instead of opening a
// duplicate (floor §3.2). Mobile needs no special case either - StackHost has
// no groups at all and simply shows the focused pane full-screen.
export function openBeside(pane: PaneRef): void {
  workspaceStore.getState().openPane(pane.type, pane.params);
}

// popOutPane promotes an open panel to a dockview-native popout window (floor
// cross-cutting #10 - a new capability, no legacy port). Dockview owns popout
// entirely; this is the thin imperative entry point. A no-op when there is no
// dockview host (mobile) or the id names no open panel, so a caller can invoke
// it optimistically without first checking either.
//
// dockview's addPopoutGroup does window.open on its default same-origin
// `/popout.html`, waits for that window's `load`, then moves the group's DOM
// into its document.body and clones this window's stylesheets in (dockview-core
// 7.0.2 popoutWindow.js:82,128,135-136 + dom.js addStyles). Two constraints
// shape the wiring:
//   - the popoutUrl MUST be same-origin http(s): dockview's
//     assertSameOriginPopoutUrl (popoutWindow.js:19, enforced :83) rejects
//     about:blank / data: / blob:, so the target has to be a real served page.
//   - a bare SPA fallback at /popout.html would return index.html and boot a
//     SECOND full app instance inside the popout window.
// The hub serves a minimal blank same-origin shell at /popout.html for exactly
// this (cmd/evener-hub/webnext.go servePopoutShell); dockview clones the app's
// styles into it, so the shell itself carries no CSS or JS. The one caller is
// DockHost's PopoutHeaderAction - a per-group "Pop out" header action.
export function popOutPane(paneId: string): void {
  const api = getDockviewApi();
  if (!api) return;
  const panel = api.getPanel(paneId);
  if (!panel) return;
  void api.addPopoutGroup(panel, {
    // Dockview calls onDidOpen before navigating to the empty popout shell.
    onDidOpen: ({ window: popoutWindow }) => {
      popoutWindow.addEventListener("load", () => inheritAppearance(popoutWindow.document));
    },
    onWillClose: ({ window: popoutWindow }) => {
      cancelPendingPopoutResize(popoutWindow);
    },
  });
}

// dockview-core 7.0.2's onDidWindowResizeEnd debounces resize-end with a 100 ms
// timer whose disposable only removes the resize listener, so a timer queued
// just before close fires after PopoutWindow.close() has nulled its window and
// the size callback throws reading innerWidth. Close runs before Dockview
// disposes that listener, so firing one final resize while setTimeout is
// suppressed replaces the queued timer with a no-op: the listener clears the
// old one and the replacement never schedules. (dockview-core 8.11.1 cancels
// the timer on dispose.)
const cancelledPopoutResizeWindows = new WeakSet<Window>();

export function cancelPendingPopoutResize(popoutWindow: Window): void {
  if (cancelledPopoutResizeWindows.has(popoutWindow)) return;
  cancelledPopoutResizeWindows.add(popoutWindow);
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = (() => 0) as unknown as typeof window.setTimeout;
  try {
    const resize = popoutWindow.document.createEvent("Event");
    resize.initEvent("resize", false, false);
    popoutWindow.dispatchEvent(resize);
  } finally {
    window.setTimeout = originalSetTimeout;
  }
}

// Dockview copies stylesheets, but the theme lives on html and the type
// scale, phone density and transcript width are computed on body. Mirror
// only those attributes so each window keeps its own viewport and layout.
const bodyAppearance = ["data-font-size", "data-phone-density", "data-transcript-measure"];

function mirrorAttribute(source: Element, target: Element, name: string): void {
  const value = source.getAttribute(name);
  if (value === null) target.removeAttribute(name);
  else target.setAttribute(name, value);
}

export function inheritOpenerTheme(openerRoot: Element, popoutRoot: Element): void {
  mirrorAttribute(openerRoot, popoutRoot, "data-theme");
}

function inheritAppearance(target: Document): void {
  inheritOpenerTheme(document.documentElement, target.documentElement);
  if (target.body) {
    for (const name of bodyAppearance) mirrorAttribute(document.body, target.body, name);
  }
}

// Watching the resolved attributes also covers system color-scheme changes.
// Dockview owns the live window list, including removal on close.
const appearanceObserver = new MutationObserver(() => {
  const api = getDockviewApi();
  if (!api) return;
  for (const popout of api.getPopouts()) {
    if (!popout.window.closed) inheritAppearance(popout.window.document);
  }
});
appearanceObserver.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
appearanceObserver.observe(document.body, { attributes: true, attributeFilter: bodyAppearance });
