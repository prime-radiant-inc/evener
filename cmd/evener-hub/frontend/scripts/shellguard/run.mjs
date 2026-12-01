#!/usr/bin/env node
import { writeFile } from "node:fs/promises";
// shellguard - checks the real desktop AppShell (rail + workspace) at a
// desktop viewport and asserts the PAGE never grows taller than the viewport
// when the sidebar tree does: the rail's own .body is the scroll container,
// the document is not.
//
// This is intentionally a browser guard rather than a CSS/source assertion:
// it renders the production AppShell against a FakeClient with a scripted
// tall tree (src/dev/shellguard-entry.tsx) and measures real geometry, which
// is the only place a flex/overflow height chain actually exists - jsdom
// computes no cascade (kata tzqz). Deterministic: no hub, no credentials, no
// shared dev server.
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  applyViewport,
  clearViewportOverride,
  connectBrowser,
  connectPage,
  createStartupDeadline,
  evaluate,
  forcePseudoStates,
  navigateTo,
  openPage,
  waitForFonts,
  waitForHttp,
} from "../browserGuardCdp.mjs";
import { describeBrowserStartupFailure, startBrowserGuard, waitForBrowserReady } from "../browserGuardProcess.mjs";
import { Driver } from "../skillguard/run.mjs";
import { checkMovingControls } from "./click-regression.mjs";
import {
  DOCKVIEW_READY_LABEL,
  DOCKVIEW_READY_WAIT_EXPR,
  FLOATING_PANEL_LABEL,
  FLOATING_PANEL_WAIT_EXPR,
  waitForFloatingState,
} from "./floatingFixture.mjs";
import { checkSessionHoverCards } from "./sessionHoverCard.mjs";
import { checkSettingsGeometry } from "./settingsGeometry.mjs";
import { measureDelayedFloatingDock } from "./startup.mjs";
import { checkTopBarDrawerPlacement } from "./topBarDrawerPlacement.mjs";

const FRONTEND = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");

// A desktop window, tall enough to be a real screen and short enough that
// the scripted tree (12 projects x 10 sessions) overflows it several times
// over - the exact condition the bug needed.
const VIEWPORT = { width: 1400, height: 900 };
// An iPhone-sized window WITH mobile + touch emulation - without mobile the
// page is a fine-pointer desktop window; without touch, (pointer: coarse)
// never matches and the tap-target floors this guard exists to measure are
// styled out of the page.
const MOBILE_VIEWPORT = { width: 390, height: 844, mobile: true, touch: true };
const PHONE_PALETTE_VIEWPORT = { ...MOBILE_VIEWPORT, width: 400 };
const DUO_INNER_PORTRAIT = { ...MOBILE_VIEWPORT, width: 669, height: 951, fontSize: "xl" };
const DUO_OUTER_HOME_SCREEN = { ...MOBILE_VIEWPORT, width: 466, height: 678, safeRight: 84 };
const DUO_INNER_LANDSCAPE_HOME_SCREEN = { ...MOBILE_VIEWPORT, width: 951, height: 669, safeRight: 84 };

// Inside the 768-899px tablet band: StackHost keeps mobile/touch emulation
// while splitting the board column beside the conversation.
const TABLET_VIEWPORT = { width: 800, height: 1025, mobile: true, touch: true, platform: "Linux armv8l" };
// Desktop-site iPadOS identifies as a Mac with multiple touch points.
const IPAD_VIEWPORT = { width: 1032, height: 1244, touch: true, platform: "MacIntel" };

// A touch device the desktop layout still applies to (a tablet or a touch
// laptop). The rail renders docked and resizable here, so its width floor is
// the one that has to hold 44px tap targets.
const TOUCH_DESKTOP_VIEWPORT = { width: 1180, height: 820, mobile: false, touch: true };

// The unbooted-page seam (see navigateTo in browserGuardCdp.mjs): a network
// change can kill the dev-server module burst mid-boot while the page still
// fires its load event. shellguard.html boots through one entry module,
// src/dev/shellguard-entry.tsx, which assigns window.settledShell at module
// scope - a page whose load event fired without that global never booted.
const BOOT = {
  bootExpression: "typeof window.settledShell !== 'undefined'",
  bootLabel: "the shellguard entry global window.settledShell",
};

// One page load, one measurement: loads the harness as a new document in the
// shared tab, with empty localStorage, at `viewport`, waits for it to settle,
// and returns the parsed result of `expression`. Every measurement below is
// one call to this - the per-measure differences are the viewport and the
// expression or page action, nothing else.
async function measureOnPage(cdpEndpoint, sharedTabId, vitePort, viewport, expression) {
  const page = await connectPage(cdpEndpoint, sharedTabId);
  const { send } = page;
  const hosted = viewport.duoClient === "hosted app";
  const standalone = viewport.duoClient === "Home Screen";
  try {
    // Every measurement shares this tab, and the outgoing document can still
    // save its layout until the navigation replaces it, so clear storage as each
    // new document starts. The script ends with this CDP session.
    await send("Page.addScriptToEvaluateOnNewDocument", { source: "try { localStorage.clear(); } catch {}" });
    if (viewport.fontSize) {
      await send("Page.addScriptToEvaluateOnNewDocument", {
        source: `localStorage.setItem('evener.prefs.fontSize', ${JSON.stringify(viewport.fontSize)});
          Object.defineProperty(navigator, 'standalone', {value: ${standalone}});`,
      });
    }
    if (hosted) {
      await send("Page.addScriptToEvaluateOnNewDocument", {
        source: `
        Object.defineProperty(navigator, 'userAgent', {value: navigator.userAgent +
          ' EvenerNative/1 EvenerSessionHeader/1 EvenerWorkspaceControls/1 EvenerSessionsToolbar/1 EvenerPaneNavigation/1'});
        window.ReactNativeWebView = { postMessage() {} };
        window.evenerEdgeToolbar = false;
      `,
      });
    }
    await applyViewport(send, viewport);
    if (viewport.platform) {
      const { userAgent } = (await send("Browser.getVersion")).result;
      await send("Emulation.setUserAgentOverride", { userAgent, platform: viewport.platform });
    }
    await navigateTo(page, `http://127.0.0.1:${vitePort}/shellguard.html`, BOOT);
    await evaluate(send, "window.settledShell");
    await waitForFonts(send);
    await settleFiniteAnimations(send);
    const header = JSON.parse(
      await evaluate(
        send,
        `JSON.stringify((() => {
      const box = (el, container) => {
        if (!el || !container?.contains(el)) return null;
        const r = el.getBoundingClientRect();
        return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
      };
      const brand = document.querySelector('[data-testid="rail-brand"]');
      const finePointer = window.matchMedia("(hover: hover) and (pointer: fine)").matches;
      if (window.innerWidth < 768) {
        const dialog = document.querySelector('[role="dialog"]');
        const sheetHeader = dialog?.querySelector("header");
        const titleId = dialog?.getAttribute("aria-labelledby");
        const title = titleId ? document.getElementById(titleId) : sheetHeader?.querySelector("h2");
        const settings = sheetHeader?.querySelector('[data-testid="rail-settings"]');
        const hubs = sheetHeader?.querySelector('[aria-label="Hubs on this iPhone"]');
        const search = sheetHeader?.querySelector('[data-testid="rail-search"]');
        const hide = sheetHeader?.querySelector('[aria-label="Hide Sessions"]');
        const close = sheetHeader?.querySelector('[aria-label="Close"]');
        const filter = dialog?.querySelector('[data-testid="rail-filter"]');
        return {
          mode: "sheet",
          hasBrand: brand !== null,
          hasSearch: search !== null,
          hasClose: close !== null,
          hasFilter: filter !== null,
          isDesktop: false,
          finePointer,
          containerRight: dialog ? dialog.getBoundingClientRect().right : null,
          items: [
            hide,
            title,
            ...(${hosted} ? [hubs] : []),
            settings,
            ...(finePointer ? [search] : []),
          ].map((el) => box(el, sheetHeader)),
        };
      }
      const settings = document.querySelector('[data-testid="rail-settings"]');
      const search = document.querySelector('[data-testid="rail-search"]');
      const hide = brand?.querySelector('[aria-label="Hide sidebar"]');
      const wordmark = document.querySelector('[data-testid="rail-wordmark"]');
      const filter = document.querySelector('[data-testid="rail-filter"]');
      const isDesktop =
        window.innerWidth > 899 &&
        !window.matchMedia(
          "(pointer: coarse) and (hover: none) and (orientation: landscape) and (max-width: 1000px) and (max-height: 700px)",
        ).matches;
      return {
        mode: "brand",
        hasBrand: brand !== null,
        hasSearch: search !== null,
        hasFilter: filter !== null,
        isDesktop,
        finePointer,
        containerRight: null,
        items: [
          wordmark,
          settings,
          ...(isDesktop || finePointer ? [search] : []),
          ...(isDesktop ? [hide] : []),
        ].map((el) => box(el, brand)),
      };
    })())`,
      ),
    );
    // The rail's own right edge, and whether the wordmark is intact at the
    // floor width: the header is a flex row, so content wider than the rail
    // overflows it rather than widening it, and the brand box keeps the rail's
    // width while its children spill past the edge. Comparing against the
    // viewport (not the rail) is what hid a coarse-pointer overflow in #6153.
    const railBox = JSON.parse(
      await evaluate(
        send,
        `JSON.stringify((() => {
      const rail = document.querySelector('[data-testid="rail"]');
      const wordmark = document.querySelector('[data-testid="rail-wordmark"]');
      const clamp = document.querySelector('[data-testid="rail-resize-handle"]');
      if (!rail) return null;
      const r = rail.getBoundingClientRect();
      return {
        left: r.left,
        right: r.right,
        width: r.width,
        wordmarkClipped: wordmark ? wordmark.scrollWidth > wordmark.clientWidth + 1 : false,
        ariaValueMin: clamp ? Number(clamp.getAttribute("aria-valuemin")) : null,
      };
    })())`,
      ),
    );
    if (header.mode === "sheet" && header.hasBrand) {
      throw new Error(`rail header at ${viewport.width}px: unexpected rail-brand inside phone drawer`);
    }
    if (header.mode === "sheet" && header.hasClose) {
      throw new Error(`rail header at ${viewport.width}px: unexpected trailing Close button inside phone drawer`);
    }
    if (header.mode === "sheet" || !header.isDesktop) {
      if (header.hasSearch && !header.finePointer) {
        throw new Error(`rail header at ${viewport.width}px: unexpected duplicate rail-search button below 900px`);
      }
      if (!header.hasSearch && header.finePointer && !hosted) {
        throw new Error(`rail header at ${viewport.width}px: missing rail-search button on fine-pointer viewport`);
      }
      if (!header.hasFilter) {
        throw new Error(`rail header at ${viewport.width}px: missing inline rail-filter input below 900px`);
      }
    } else if (header.hasFilter) {
      throw new Error(`rail header at ${viewport.width}px: unexpected inline rail-filter input on desktop`);
    }
    const labels =
      header.mode === "sheet"
        ? [
            "Hide Sessions",
            "title",
            ...(hosted ? ["Hubs"] : []),
            "Settings",
            ...(header.finePointer ? ["Search"] : []),
          ]
        : [
            "wordmark",
            "Settings",
            ...(header.isDesktop || header.finePointer ? ["Search"] : []),
            ...(header.isDesktop ? ["Hide sidebar"] : []),
          ];
    const containerRight = header.mode === "sheet" ? header.containerRight : (railBox?.right ?? null);
    for (let i = 0; i < header.items.length; i++) {
      const box = header.items[i];
      if (!box || box.width <= 0 || box.height <= 0) {
        throw new Error(`rail header at ${viewport.width}px: missing visible ${labels[i]}`);
      }
      if (box.left < 0 || box.right > viewport.width)
        throw new Error(`rail header escapes ${viewport.width}px viewport`);
      // Per-element, not just the viewport: an item pushed past the rail's edge
      // paints over the workspace beside it.
      if (containerRight !== null && box.right > containerRight + 0.5) {
        throw new Error(
          `rail header at ${viewport.width}px (rail ${railBox?.width.toFixed(1) ?? "?"}px, min ${railBox?.ariaValueMin ?? null}): ` +
            `${labels[i]} ends at ${box.right.toFixed(1)}px, ` +
            `past the ${header.mode === "sheet" ? "drawer" : "rail"}'s ${containerRight.toFixed(1)}px edge`,
        );
      }
      if (header.mode === "sheet" && labels[i] !== "title" && (box.width < 44 || box.height < 44)) {
        throw new Error(
          `rail header at ${viewport.width}px: ${labels[i]} is ${box.width.toFixed(1)}x${box.height.toFixed(1)}px (< 44x44px tap floor)`,
        );
      }
      if (i > 0) {
        const previous = header.items[i - 1];
        if (
          previous.right > box.left ||
          Math.abs((previous.top + previous.bottom) / 2 - (box.top + box.bottom) / 2) > 1
        ) {
          throw new Error(
            `rail header at ${viewport.width}px: ${labels.slice(0, header.items.length).join(", ")} must align on one row in order`,
          );
        }
      }
    }
    if (viewport.fontSize) {
      console.log(`shellguard Duo ${viewport.duoClient} Sessions: ${JSON.stringify(header)}`);
    }
    // At the width floor the header must fit exactly: the floor is derived from
    // this content, so a clipped wordmark there means the two have drifted.
    if (railBox && railBox.ariaValueMin !== null && Math.abs(railBox.width - railBox.ariaValueMin) <= 0.5) {
      if (railBox.wordmarkClipped) {
        throw new Error(
          `rail header at its ${railBox.ariaValueMin}px minimum clips the wordmark (rail ${railBox.width.toFixed(1)}px)`,
        );
      }
    }
    return typeof expression === "function" ? await expression(page) : JSON.parse(await evaluate(send, expression));
  } finally {
    if (viewport.platform) await send("Emulation.setUserAgentOverride", { userAgent: "" });
    await clearViewportOverride(send);
    page.close();
  }
}

async function measureDockResize(page) {
  const driver = new Driver({});
  driver.page = page;
  await driver.waitPage(
    `(() => {
      const shell = document.querySelector('.dv-shell');
      const host = shell?.querySelector('.dv-floating-overlay-host');
      return host && host.children.length === 0 && shell.clientWidth > 0 &&
        Math.abs(parseFloat(host.style.width) - shell.clientWidth) <= 1;
    })()`,
    { label: "real Dockview empty floating host ready" },
  );
  await evaluate(
    driver.send,
    `(() => {
      const measure = () => ({
        viewport: { width: innerWidth, height: innerHeight },
        document: { width: document.documentElement.scrollWidth, height: document.documentElement.scrollHeight },
        scrollX,
      });
      window.shellguardDockResize = new Promise(resolve => {
        window.addEventListener('resize', () => {
          const host = document.querySelector('.dv-floating-overlay-host');
          const before = measure();
          const cachedHost = { width: host.style.width, height: host.style.height, children: host.children.length };
          resolve({ before, cachedHost });
        }, { once: true });
      });
    })()`,
  );
  await applyViewport(driver.send, { width: 1000, height: 700 });
  return evaluate(driver.send, "window.shellguardDockResize");
}

function assertDockResize(result) {
  const failures = [];
  const { viewport, document } = result.before;
  if (viewport.width !== 1000 || viewport.height !== 700) failures.push("Dockview native resize did not occur");
  if (result.cachedHost.children !== 0) failures.push("Dockview resize fixture has a populated floating host");
  if (document.width > viewport.width + 1 || document.height > viewport.height + 1) {
    failures.push(`Dockview native resize leaks cached dimensions into the document: ${JSON.stringify(result)}`);
  }
  return failures;
}

async function measureFloatingDock(page, stage = "first measurement") {
  const driver = new Driver({});
  driver.page = page;
  await waitForFloatingState(
    driver,
    // The install rides INSIDE the wait, on every poll: the witness a failed
    // wait attaches reads the store and api through this global, so a wait that
    // times out with the module still importable must not report them as
    // unreadable just because nothing had published them yet - and a transport
    // hiccup still retries the import rather than failing the guard outright.
    `(async () => {
      const { workspaceStore, getDockviewApi } = await import('/src/shell/workspace.ts');
      window.shellguardFloat = { workspaceStore, getDockviewApi };
      return getDockviewApi() != null;
    })()`,
    { label: "real floating fixture's restored workspace", stage },
  );
  // DockHost is a lazy chunk and settledShell waits only for the rail, so the
  // dock can still be booting here. A pane opened before DockHost's onReady is
  // re-minted under a new id when onReady restores the layout an earlier page
  // saved, and the id openPane returned then never gets a panel. DockHost
  // registers the api at the top of its synchronous onReady, so a non-null api
  // means that restore has finished.
  await waitForFloatingState(driver, DOCKVIEW_READY_WAIT_EXPR, {
    label: DOCKVIEW_READY_LABEL,
    stage,
  });
  const openPaneStart = Date.now();
  await evaluate(
    driver.send,
    "window.shellguardFloat.paneId = window.shellguardFloat.workspaceStore.getState().openPane('settings')",
  );
  // The wait covers the openPane -> addPanel hop, measured at single-digit
  // milliseconds on a green run, so a timeout here means the panel really never
  // appeared - or the page stopped answering, which waitPage swallows. Either
  // way the bare label says nothing about the state, so the wait attaches it
  // before rethrowing (#3747).
  await waitForFloatingState(driver, FLOATING_PANEL_WAIT_EXPR, {
    label: FLOATING_PANEL_LABEL,
    stage,
    openPaneMs: Date.now() - openPaneStart,
  });
  const initial = await evaluate(
    driver.send,
    `(() => {
      const { paneId, workspaceStore, getDockviewApi } = window.shellguardFloat;
      const api = getDockviewApi();
      api.addFloatingGroup(api.getPanel(paneId), { x: 40, y: 140, width: 480, height: 300 });
      window.measureShellguardFloat = () => {
        const host = document.querySelector('.dv-floating-overlay-host');
        const overlay = host?.querySelector('.dv-resize-container');
        const box = el => {
          const r = el?.getBoundingClientRect();
          return r ? { left: r.left, top: r.top, width: r.width, height: r.height } : null;
        };
        return { host: box(host), overlay: box(overlay), children: host?.children.length,
          focused: workspaceStore.getState().focusedPaneId, paneId };
      };
      window.shellguardFloatHits = [];
      document.addEventListener('pointerdown', event => {
        if (event.target.closest('.dv-floating-titlebar')) {
          window.shellguardFloatHits.push({ trusted: event.isTrusted, x: event.clientX });
        }
      }, true);
      return window.measureShellguardFloat();
    })()`,
  );
  if (!initial.overlay || initial.overlay.width <= 0 || initial.overlay.height <= 0) {
    throw new Error(`floating Dockview initial placement is not visible: ${JSON.stringify(initial)}`);
  }
  const handle = await driver.elementBox(".dv-floating-titlebar");
  if (!handle) throw new Error("floating Dockview drag handle missing");
  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: handle.x, y: handle.y });
  await driver.send("Input.dispatchMouseEvent", {
    type: "mousePressed",
    x: handle.x,
    y: handle.y,
    button: "left",
    clickCount: 1,
  });
  // The first movement establishes Dockview's grab offset. The second moves
  // the actual window 240px left, exposing its titlebar over the rail.
  await driver.send("Input.dispatchMouseEvent", {
    type: "mouseMoved",
    x: handle.x + 10,
    y: handle.y,
    button: "left",
    buttons: 1,
  });
  await driver.send("Input.dispatchMouseEvent", {
    type: "mouseMoved",
    x: handle.x - 230,
    y: handle.y,
    button: "left",
    buttons: 1,
  });
  await driver.send("Input.dispatchMouseEvent", {
    type: "mouseReleased",
    x: handle.x - 230,
    y: handle.y,
    button: "left",
    clickCount: 1,
  });
  const overhang = await evaluate(driver.send, "window.measureShellguardFloat()");
  const focusFromOverhang = async () => {
    const point = await evaluate(
      driver.send,
      `(() => {
        const { workspaceStore } = window.shellguardFloat;
        workspaceStore.getState().focusPane(workspaceStore.getState().mainPane().id);
        const r = document.querySelector('.dv-floating-titlebar').getBoundingClientRect();
        return { x: r.left + 40, y: r.top + r.height / 2 };
      })()`,
    );
    await driver.clickAt(point.x, point.y);
    return evaluate(driver.send, "window.measureShellguardFloat()");
  };
  const clicked = await focusFromOverhang();
  await applyViewport(driver.send, { width: 1000, height: 700 });
  await driver.waitPage(
    `(() => {
      const host = document.querySelector('.dv-floating-overlay-host');
      const shell = document.querySelector('.dv-shell');
      return Math.abs(host.getBoundingClientRect().width - shell.clientWidth) <= 1 && shell.clientHeight === 700;
    })()`,
    { label: "real populated Dockview layout after resize" },
  );
  const resized = await focusFromOverhang();
  const hits = await evaluate(driver.send, "window.shellguardFloatHits");
  return { initial, overhang, clicked, resized, hits };
}

function assertFloatingDock(result) {
  const failures = [];
  const { initial, overhang, clicked, resized, hits } = result;
  if (
    Math.abs(initial.overlay.left - initial.host.left - 40) > 1 ||
    Math.abs(initial.overlay.top - initial.host.top - 140) > 1 ||
    Math.abs(initial.overlay.width - 480) > 1 ||
    Math.abs(initial.overlay.height - 300) > 1
  ) {
    failures.push(`floating Dockview initial placement changed: ${JSON.stringify(initial)}`);
  }
  for (const [label, state] of Object.entries({ overhang, clicked, resized })) {
    if (
      state.children !== 1 ||
      !state.overlay ||
      state.overlay.left >= state.host.left - 100 ||
      Math.abs(state.overlay.width - 480) > 1 ||
      Math.abs(state.overlay.height - 300) > 1
    ) {
      failures.push(`floating Dockview ${label} lost its actual overhang or dimensions: ${JSON.stringify(state)}`);
    }
  }
  for (const state of [clicked, resized]) {
    if (state.focused !== state.paneId) failures.push("native overhanging titlebar click did not focus its pane");
  }
  if (hits.filter((hit) => hit.trusted && hit.x < initial.host.left - 100).length !== 2) {
    failures.push(`native floating titlebar input outside the workspace was clipped: ${JSON.stringify(hits)}`);
  }
  return failures;
}

// The rail's width floor is derived from its header content (stores/prefs.ts),
// and on a coarse pointer every icon button takes the 44px tap floor instead of
// its 32px square. This pins the consequence: at that floor the row still fits
// inside the rail and the wordmark is intact. #6153 shipped a floor that held
// for a mouse and overflowed by 20px on touch, which the viewport-based header
// check could not see.
function assertTouchRailMinimum(result) {
  const failures = [];
  if (!result?.applied) {
    failures.push("the rail's minimum width was not readable from the resize handle's aria-valuemin");
    return failures;
  }
  if (!result.coarse) {
    failures.push("the touch viewport did not report a coarse pointer, so the tap floor was never applied");
  }
  if (result.lastButtonRight === null) {
    failures.push("the rail header's action buttons did not render at the minimum width");
  } else if (result.lastButtonRight > result.railRight + 0.5) {
    failures.push(
      `at the ${result.min}px touch minimum the header's last action ends at ${result.lastButtonRight.toFixed(1)}px, ` +
        `past the rail's ${result.railRight.toFixed(1)}px edge`,
    );
  }
  if (result.wordmarkClipped) {
    failures.push(`the wordmark is clipped at the ${result.min}px touch minimum`);
  }
  return failures;
}

async function measureCollapsedChips(page) {
  const { send } = page;
  await evaluate(send, "window.overviewPane('other')");
  await waitForDom(
    send,
    'Boolean(document.querySelector(\'[data-testid="workspace-column"] [data-pane-scaffold="session:local:p0-s1"]\') && document.querySelector(\'[data-testid="workspace-column"] button[aria-label="Find in session"]\'))',
    "hydrated session pane in desktop workspace",
  );
  const createButtonClearance = await measureCreateButtonRowClearance(send, "desktop-rail");
  const expandedMark = await readSelectorRect(send, '[data-testid="rail-mark"]');
  await clickControl(send, '[data-testid="rail-brand"] button[aria-label="Hide sidebar"]');
  await waitForDom(
    send,
    '!document.querySelector(\'[data-testid="rail"]\') && Boolean(document.querySelector(\'[data-rail-chip] [data-rail-toggle]\') && document.querySelector(\'[data-overview-chip] [data-overview-toggle]\'))',
    "both desktop sidebars collapsed to corner controls",
  );
  await settleFiniteAnimations(send);
  const single = await evaluate(
    send,
    `(() => {
      const box = (el) => {
        if (!el) return null;
        const r = el.getBoundingClientRect();
        return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height };
      };
      const hit = (el) => {
        if (!el) return false;
        const r = el.getBoundingClientRect();
        const target = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
        return Boolean(target && (target === el || el.contains(target)));
      };
      const workspace = document.querySelector('[data-testid="workspace-column"]');
      const content = workspace?.parentElement ?? null;
      const body = workspace?.querySelector('[data-pane-scaffold="session:local:p0-s1"]') ?? null;
      const header = body?.previousElementSibling ?? null;
      const title = header?.querySelector('h2') ?? null;
      const actions = header?.querySelector('[data-testid="pane-actions"]') ?? null;
      const find = header?.querySelector('button[aria-label="Find in session"]') ?? null;
      const footer = workspace?.querySelector('[data-testid="pane-footer"]') ?? null;
      const statusbar = workspace?.querySelector('[data-testid="statusbar"]') ?? null;
      const showSidebar = document.querySelector('[data-rail-chip] [data-rail-toggle]')?.closest('button') ?? null;
      const collapsedMark = document.querySelector('[data-rail-chip] [data-testid="collapsed-rail-mark"]') ?? null;
      const showOverview = document.querySelector('[data-overview-chip] [data-overview-toggle]')?.closest('button') ?? null;
      const headerStyle = header ? getComputedStyle(header) : null;
      const bodyStyle = body ? getComputedStyle(body) : null;
      const footerStyle = footer ? getComputedStyle(footer) : null;
      return {
        viewport: { width: innerWidth, height: innerHeight, coarse: matchMedia('(any-pointer: coarse)').matches },
        content: box(content),
        workspace: box(workspace),
        header: box(header),
        headerBorderBottomWidth: headerStyle ? parseFloat(headerStyle.borderBottomWidth) : 0,
        title: box(title),
        actions: box(actions),
        find: box(find),
        body: box(body),
        bodyPadding: bodyStyle ? [parseFloat(bodyStyle.paddingLeft), parseFloat(bodyStyle.paddingRight)] : null,
        footer: box(footer),
        footerPadding: footerStyle ? [parseFloat(footerStyle.paddingLeft), parseFloat(footerStyle.paddingRight)] : null,
        statusbar: box(statusbar),
        collapsedMark: box(collapsedMark),
        showSidebar: box(showSidebar),
        showOverview: box(showOverview),
        showSidebarHit: hit(showSidebar),
        showOverviewHit: hit(showOverview),
      };
    })()`,
  );
  await evaluate(send, "window.overviewPane('duplicate')");
  await waitForDom(
    send,
    'Boolean(document.querySelector(\'[data-testid="workspace-column"] [data-pane-scaffold="session:local:p0-s0"]\') && document.querySelector(\'[data-testid="workspace-column"] .dv-split-view-container.dv-horizontal\'))',
    "horizontal split beside collapsed corner controls",
  );
  await settleFiniteAnimations(send);
  const split = await evaluate(
    send,
    `(() => {
      const box = (el) => {
        if (!el) return null;
        const r = el.getBoundingClientRect();
        return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height };
      };
      const workspace = document.querySelector('[data-testid="workspace-column"]');
      const leftBody = workspace?.querySelector('[data-pane-scaffold="session:local:p0-s1"]') ?? null;
      const leftHeader = leftBody?.previousElementSibling ?? null;
      const leftTitle = leftHeader?.querySelector('h2') ?? null;
      const rightBody = workspace?.querySelector('[data-pane-scaffold="session:local:p0-s0"]') ?? null;
      const rightHeader = rightBody?.previousElementSibling ?? null;
      const rightGroup = rightBody?.closest('.dv-groupview') ?? null;
      const rightTabBar = rightGroup?.querySelector(':scope > .dv-tabs-and-actions-container') ?? null;
      const popout = rightTabBar?.querySelector('button[aria-label="Pop out"]') ?? null;
      const showSidebar = document.querySelector('[data-rail-chip] [data-rail-toggle]')?.closest('button') ?? null;
      const showOverview = document.querySelector('[data-overview-chip] [data-overview-toggle]')?.closest('button') ?? null;
      const leftHeaderStyle = leftHeader ? getComputedStyle(leftHeader) : null;
      const rightHeaderStyle = rightHeader ? getComputedStyle(rightHeader) : null;
      return {
        leftTitle: box(leftTitle),
        leftHeaderPadding: leftHeaderStyle ? [parseFloat(leftHeaderStyle.paddingLeft), parseFloat(leftHeaderStyle.paddingRight)] : null,
        rightTabBar: box(rightTabBar),
        popout: box(popout),
        rightHeaderPadding: rightHeaderStyle ? [parseFloat(rightHeaderStyle.paddingLeft), parseFloat(rightHeaderStyle.paddingRight)] : null,
        showSidebar: box(showSidebar),
        showOverview: box(showOverview),
      };
    })()`,
  );
  await evaluate(
    send,
    `(async () => {
      const { navigate } = await import('/src/shell/routing.ts');
      navigate('/new');
    })()`,
  );
  await waitForDom(
    send,
    'Boolean(document.querySelector(\'[data-testid="workspace-column"] [data-pane-scaffold="spawn"]\'))',
    "headerless spawn launcher beside collapsed rail control",
  );
  await settleFiniteAnimations(send);
  const spawn = await evaluate(
    send,
    `(() => {
      const box = (el) => {
        if (!el) return null;
        const r = el.getBoundingClientRect();
        return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height };
      };
      const workspace = document.querySelector('[data-testid="workspace-column"]');
      const body = workspace?.querySelector('[data-pane-scaffold="spawn"]') ?? null;
      const pane = body?.closest('[data-pane-scaffold-root]') ?? null;
      const showSidebar = document.querySelector('[data-rail-chip] [data-rail-toggle]')?.closest('button') ?? null;
      const beforeStyle = pane ? getComputedStyle(pane, '::before') : null;
      return {
        body: box(body),
        showSidebar: box(showSidebar),
        beforeHeight: beforeStyle ? parseFloat(beforeStyle.height) : 0,
        headings: pane ? pane.querySelectorAll('h1, h2').length : 0,
      };
    })()`,
  );
  return { single, split, spawn, createButtonClearance, expandedMark };
}

function assertCollapsedChips(result, label) {
  const failures = [...assertCreateButtonRowClearance(result.createButtonClearance).map((f) => `${label}: ${f}`)];
  const { single, split, spawn, expandedMark } = result;
  const w = single.viewport.width;
  const expectedInset = single.viewport.coarse ? 60 : 56;
  // --speaker-avatar-size (24px) + --space-2 (8px) + --collapsed-rail-leading-extra (4px desktop / 8px coarse).
  const COLLAPSED_MARK_RESERVE_FINE = 36;
  const COLLAPSED_MARK_RESERVE_COARSE = 40;
  const expectedRailInset = expectedInset + (single.viewport.coarse ? COLLAPSED_MARK_RESERVE_COARSE : COLLAPSED_MARK_RESERVE_FINE);
  if (!single.content || !single.workspace || Math.abs(single.workspace.width - single.content.width) > 1) {
    failures.push(`${label}: workspaceColumn does not span .content: ${JSON.stringify({ content: single.content, workspace: single.workspace })}`);
  }
  for (const [name, box] of [
    ["workspaceColumn", single.workspace],
    ["header", single.header],
    ["body", single.body],
    ["footer", single.footer],
    ["statusbar", single.statusbar],
  ]) {
    if (!box || Math.abs(box.left) > 1 || Math.abs(box.right - w) > 1) {
      failures.push(`${label}: ${name} does not span full ${w}px viewport width: ${JSON.stringify(box)}`);
    }
  }
  if (single.headerBorderBottomWidth !== 1) {
    failures.push(`${label}: header bottom divider borderBottomWidth=${single.headerBorderBottomWidth}, want 1`);
  }
  if (JSON.stringify(single.bodyPadding) !== JSON.stringify([24, 24])) {
    failures.push(`${label}: pane body inline padding squeezed: ${JSON.stringify(single.bodyPadding)}`);
  }
  if (JSON.stringify(single.footerPadding) !== JSON.stringify([24, 24])) {
    failures.push(`${label}: pane footer inline padding squeezed: ${JSON.stringify(single.footerPadding)}`);
  }
  if (!single.collapsedMark || !single.showSidebar || !single.showOverview || !single.header || !single.title || !single.actions || !single.find) {
    failures.push(`${label}: missing collapsed header controls: ${JSON.stringify(single)}`);
    return failures;
  }
  const dividerTop = single.header.bottom - single.headerBorderBottomWidth;
  for (const [name, button] of [
    ["Evener mark", single.collapsedMark],
    ["Show sidebar", single.showSidebar],
    ["Show Overview", single.showOverview],
  ]) {
    if (button.top < single.header.top - 0.5 || button.bottom > dividerTop + 0.5) {
      failures.push(`${label}: ${name} escapes header band above divider (${single.header.top}..${dividerTop}): ${JSON.stringify(button)}`);
    }
    const headerCenter = (single.header.top + dividerTop) / 2;
    const buttonCenter = (button.top + button.bottom) / 2;
    if (Math.abs(buttonCenter - headerCenter) > 1.5) {
      failures.push(`${label}: ${name} center y=${buttonCenter.toFixed(1)} misaligned with header center y=${headerCenter.toFixed(1)}`);
    }
  }
  if (single.collapsedMark.right > single.showSidebar.left + 0.5) {
    failures.push(`${label}: collapsed Evener mark overlaps Show sidebar: ${JSON.stringify({ collapsedMark: single.collapsedMark, showSidebar: single.showSidebar })}`);
  }
  const collapsedMarkError = markDriftError(`${label}: collapsed Evener mark`, single.collapsedMark, expandedMark, { anchorLeft: MARK_ANCHOR_LEFT });
  if (collapsedMarkError) failures.push(collapsedMarkError);
  if (single.showSidebar.right > single.title.left + 0.5) {
    failures.push(`${label}: Show sidebar overlaps header title: ${JSON.stringify({ showSidebar: single.showSidebar, title: single.title })}`);
  }
  if (single.actions.right > single.showOverview.left + 0.5) {
    failures.push(`${label}: trailing header actions overlap Show Overview: ${JSON.stringify({ actions: single.actions, showOverview: single.showOverview })}`);
  }
  if (!single.showSidebarHit || !single.showOverviewHit) {
    failures.push(`${label}: collapsed corner control occluded (${JSON.stringify({ showSidebarHit: single.showSidebarHit, showOverviewHit: single.showOverviewHit })})`);
  }
  if (!split.leftTitle || !split.leftHeaderPadding || !split.rightTabBar || !split.popout || !split.rightHeaderPadding) {
    failures.push(`${label}: split fixture incomplete: ${JSON.stringify(split)}`);
    return failures;
  }
  if (split.showSidebar.right > split.leftTitle.left + 0.5 || Math.abs(split.leftHeaderPadding[0] - expectedRailInset) > 1) {
    failures.push(`${label}: left split header failed to reserve ${expectedRailInset}px rail inset: ${JSON.stringify(split)}`);
  }
  if (Math.abs(split.leftHeaderPadding[1] - 24) > 1) {
    failures.push(`${label}: non-right-edge split column retained overview inset: ${JSON.stringify(split.leftHeaderPadding)}`);
  }
  if (split.popout.right > split.showOverview.left + 0.5 || split.showOverview.bottom > split.rightTabBar.bottom + 0.5) {
    failures.push(`${label}: right split tab strip collides with Show Overview: ${JSON.stringify(split)}`);
  }
  if (JSON.stringify(split.rightHeaderPadding) !== JSON.stringify([24, 24])) {
    failures.push(`${label}: pane header beneath visible tab strip double-padded: ${JSON.stringify(split.rightHeaderPadding)}`);
  }
  if (!spawn?.body || !spawn.showSidebar) {
    failures.push(`${label}: headerless spawn launcher missing under collapsed sidebar: ${JSON.stringify(spawn)}`);
  } else {
    if (Math.abs(spawn.beforeHeight - expectedInset) > 1 || spawn.body.top < expectedInset - 0.5) {
      failures.push(`${label}: headerless spawn launcher lacks ${expectedInset}px top chrome band: ${JSON.stringify(spawn)}`);
    }
    if (spawn.showSidebar.bottom > spawn.body.top + 0.5) {
      failures.push(`${label}: Show sidebar overlaps headerless spawn body: ${JSON.stringify(spawn)}`);
    }
    if (Math.abs(spawn.body.left) > 1 || Math.abs(spawn.body.right - w) > 1) {
      failures.push(`${label}: headerless spawn body does not span full ${w}px width: ${JSON.stringify(spawn.body)}`);
    }
    if (spawn.headings > 1) {
      failures.push(`${label}: headerless spawn rendered ${spawn.headings} headings (want <= 1)`);
    }
  }
  return failures;
}

// The row's menu trigger, marked by scrollRailToEnd: the runner names the
// journey's nodes, the fixture owns how to find them.
const FOCUS_SCROLL_TRIGGER = "document.querySelector('[data-focus-scroll-trigger]')?.closest('button')";

// The rail row menu dismisses itself when a live insertion above its trigger
// pushes the trigger out of the rail body's client area, and the dismissal
// returns focus to that trigger. With preventScroll the rail keeps the offset
// it had; without it the browser scrolls the rail to reveal a trigger the
// reader could not see. That second half is what makes this a guard rather
// than a snapshot of today's call site (#6838).
async function measureFocusScroll(page) {
  const { send } = page;
  const prepared = await evaluate(send, "window.focusScrollFixture.scrollRailToEnd()");
  const requireFixture = (ok, message) => {
    if (!ok) throw new Error(message);
  };
  requireFixture(
    prepared.nearMax,
    `focus-scroll fixture: the rail did not reach its maximum (scrollTop ${prepared.scrollTop} of ` +
      `${prepared.maxScrollTop}, scrollHeight ${prepared.scrollHeight} in clientHeight ${prepared.clientHeight})`,
  );
  requireFixture(
    prepared.actionsRevealed,
    `focus-scroll fixture: rail row ${prepared.triggerRef}'s actions wrapper was not found to hold its reveal`,
  );
  requireFixture(
    prepared.triggerVisible,
    `focus-scroll fixture: rail row ${prepared.triggerRef}'s menu trigger is outside the rail body's client area at maximum scroll`,
  );
  // The fixture holds this row's actions revealed (the state the row's own
  // focus or hover puts them in), so the click reaches the trigger.
  await clickControl(send, "[data-focus-scroll-trigger]");
  await waitForDom(send, `${FOCUS_SCROLL_TRIGGER}?.getAttribute('aria-expanded') === 'true'`, "rail row menu opened");
  // The insertion IS the dismissal: the menu's own layout observer names the
  // now-hidden trigger and closes through its no-scroll path.
  const pushed = await evaluate(send, "window.focusScrollFixture.pushTriggerOut()");
  await waitForDom(
    send,
    `${FOCUS_SCROLL_TRIGGER}?.getAttribute('aria-expanded') === 'false'`,
    "layout dismissal of the rail row menu",
  );
  await settleFiniteAnimations(send);
  const after = await evaluate(send, "window.focusScrollFixture.readAfter()");
  return { triggerRef: prepared.triggerRef, pushed, after };
}

function assertFocusScroll(result) {
  const failures = [];
  const beforeScrollTop = result.pushed.scrollTopBefore;
  if (!result.pushed.triggerHidden) {
    failures.push(
      `focus scroll: the live insertion did not push rail row ${result.triggerRef}'s trigger out of the rail body's client area`,
    );
  }
  if (Math.abs(result.pushed.scrollTopAfterInsertion - beforeScrollTop) > 1) {
    failures.push(
      `focus scroll: the insertion itself moved the rail body's scrollTop from ${beforeScrollTop} ` +
        `to ${result.pushed.scrollTopAfterInsertion}, before any focus changed`,
    );
  }
  if (!result.after.triggerFocused) {
    failures.push(
      `focus scroll: after the layout dismissal document.activeElement is ${result.after.activeElement}, ` +
        `not rail row ${result.triggerRef}'s menu trigger ` +
        `(trigger connected ${result.after.triggerConnected}, visibility ${result.after.triggerVisibility})`,
    );
  }
  const moved = result.after.scrollTop - beforeScrollTop;
  if (Math.abs(moved) > 1) {
    failures.push(
      `focus scroll: the rail body's scrollTop moved from ${beforeScrollTop} to ${result.after.scrollTop} ` +
        `(${moved > 0 ? "+" : ""}${moved.toFixed(1)}px, the fixture inserted ${result.pushed.insertedHeight}px ` +
        `above the trigger) when the dismissal returned focus to the trigger`,
    );
  }
  return failures;
}

// The Three-lines rail keeps every session row's actions menu visible at rest
// on a fine-pointer desktop, matching the phone drawer. The mobile board check
// proves its own separate reveal rule, so this case proves the rail row's: the
// pointer parks outside every session row and no row is focused, the two
// states that would otherwise reveal a hover-gated menu.
async function measureFlatRowMenu(page) {
  const { send } = page;
  await evaluate(send, 'window.setRailStyle("flat")');
  await waitForDom(
    send,
    "Boolean(document.querySelector('[data-sidebar-rail] [data-testid=\"rail-row-status\"]'))",
    "Three-lines rail rows",
  );
  await settleFiniteAnimations(send);
  const park = { x: VIEWPORT.width - 40, y: VIEWPORT.height - 40 };
  await send("Input.dispatchMouseEvent", { type: "mouseMoved", ...park });
  // Clear the roving treeitem focus: a focused row reveals its menu through
  // the same rule a hovered one does, and blurring is the reader's own way
  // back to the at-rest state.
  await evaluate(
    send,
    `(() => {
    const active = document.activeElement;
    if (active instanceof HTMLElement) active.blur();
  })()`,
  );
  await evaluate(send, "new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))");
  const parked = await evaluate(
    send,
    `(() => {
      const rows = [...document.querySelectorAll('[data-sidebar-rail] [data-session-ref]')];
      const pointer = document.elementFromPoint(${park.x}, ${park.y});
      return {
        rows: rows.length,
        pointerOverRow: pointer?.closest?.('[data-session-ref]') != null,
        hoveredRows: rows.filter((row) => row.matches(':hover')).length,
        focusedRows: rows.filter((row) => row.getAttribute('data-row-focused') === 'true').length,
      };
    })()`,
  );
  const measured = JSON.parse(
    await evaluate(
      send,
      `JSON.stringify((() => {
        const rows = [...document.querySelectorAll('[data-sidebar-rail] [data-session-ref]')];
        const row = rows.find((candidate) =>
          candidate.getAttribute('data-row-focused') !== 'true' &&
          !candidate.matches(':hover') &&
          candidate.querySelector('button[aria-haspopup="menu"]') !== null) ?? null;
        const trigger = row?.querySelector('button[aria-haspopup="menu"]') ?? null;
        // Visibility inherits from the row's actions wrapper, while opacity
        // does not: read the effective opacity by walking the trigger's
        // ancestors up to the row.
        const effectiveOpacity = (element) => {
          for (let node = element; node && node !== row; node = node.parentElement) {
            const value = Number.parseFloat(getComputedStyle(node).opacity);
            if (value < 1) return value;
          }
          return 1;
        };
        const rect = trigger?.getBoundingClientRect() ?? null;
        const hit = rect && rect.width > 0 && rect.height > 0
          ? document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2)
          : null;
        return {
          rowRef: row?.dataset.sessionRef ?? null,
          flatRows: rows.filter((candidate) =>
            candidate.querySelector('[data-testid="rail-row-status"]') !== null).length,
          triggerVisibility: trigger ? getComputedStyle(trigger).visibility : null,
          triggerOpacity: trigger ? effectiveOpacity(trigger) : null,
          triggerWidth: rect?.width ?? null,
          triggerHeight: rect?.height ?? null,
          triggerHit: Boolean(trigger && hit && (hit === trigger || trigger.contains(hit))),
        };
      })())`,
    ),
  );
  return { ...parked, ...measured };
}

function assertFlatRowMenu(result) {
  const failures = [];
  if (result.rows === 0 || result.flatRows !== result.rows) {
    failures.push(
      `Three-lines rail menu: the rail did not switch every session row to the flat layout ` +
        `(${result.flatRows} of ${result.rows} rows carry the flat status line)`,
    );
  }
  if (result.pointerOverRow || result.hoveredRows !== 0) {
    failures.push(
      `Three-lines rail menu: the parked pointer still hovers a session row ` +
        `(pointerOverRow=${result.pointerOverRow}, hovered=${result.hoveredRows})`,
    );
  }
  if (result.focusedRows !== 0) {
    failures.push(`Three-lines rail menu: ${result.focusedRows} session rows are focused`);
  }
  if (result.rowRef === null) {
    failures.push("Three-lines rail menu: no unfocused session row carries a menu trigger");
    return failures;
  }
  if (result.triggerVisibility !== "visible" || !(result.triggerOpacity > 0.9)) {
    failures.push(
      `Three-lines rail menu: row ${result.rowRef}'s actions stay hidden without hover ` +
        `(visibility=${result.triggerVisibility}, opacity=${result.triggerOpacity})`,
    );
  }
  if (!result.triggerHit) {
    failures.push(
      `Three-lines rail menu: row ${result.rowRef}'s trigger is not hit-testable ` +
        `(${result.triggerWidth}x${result.triggerHeight}px)`,
    );
  }
  return failures;
}

function assertResult(result) {
  const failures = [];
  if (result.errors.length > 0) failures.push(`page errors: ${result.errors.join("; ")}`);
  if (result.viewport.width !== VIEWPORT.width || result.viewport.height !== VIEWPORT.height) {
    failures.push(
      `viewport is ${result.viewport.width}x${result.viewport.height}, expected ${VIEWPORT.width}x${VIEWPORT.height}`,
    );
  }

  // Harness sanity: the tall tree really rendered, so "no page overflow" is a
  // measurement of a loaded shell, not of an empty one that never drew the
  // rail (docs/developing-evener/testing.md's unfalsifiable-fixture trap).
  if (result.treeRows < 120) failures.push(`expected the tall tree in the page, found ${result.treeRows} rows`);
  if (!result.railNewSession?.present) failures.push("the rail's New session control did not render");
  if (!result.railNewSession?.primary) {
    failures.push("the rail's New session action lost its accent-filled primary treatment");
  }
  if (result.railNewSession?.secondary) {
    failures.push("the rail's New session action is a bordered secondary, not the list's floating primary");
  }
  if (result.primaryButtons > 1) {
    failures.push(
      `the shell route shows ${result.primaryButtons} filled primaries outside the rail's floating action, expected at most one`,
    );
  }

  // The property the bug broke: with a tree taller than the viewport, the
  // RAIL's own body must be the box that scrolls...
  if (result.railBody === null) {
    failures.push("the rail's scroll body is not in the measured tree");
  } else if (result.railBody.scrollHeight <= result.railBody.clientHeight + 1) {
    failures.push(
      `the rail body is not scrolling its content (scrollHeight ${result.railBody.scrollHeight}, clientHeight ${result.railBody.clientHeight})`,
    );
  }

  // ...and the DOCUMENT must not. The whole page scrolling is the bug: dead
  // space below the shell exactly the rail tree's overflow tall.
  if (result.document.scrollHeight > result.viewport.height + 1) {
    failures.push(
      `the document is ${result.document.scrollHeight}px tall in a ${result.viewport.height}px viewport - the sidebar's height is setting the page's height`,
    );
  }
  if (result.leaks.length > 0) {
    failures.push(
      `elements escape the viewport's bottom edge: ${result.leaks.map((l) => `${l.selector} bottom=${l.bottom.toFixed(1)}`).join("; ")}`,
    );
  }
  return failures;
}

function assertDeltaRenders(result) {
  const failures = [];
  const changed = result.changedRowID;
  const visibleRowIDs = result.visibleRowIDs ?? [];
  if (typeof changed !== "string" || changed.length === 0) failures.push("changed observer row ID was not retained");
  if (visibleRowIDs.length === 0) failures.push("visible observer row IDs were not retained before the delta");
  if (typeof changed === "string" && !visibleRowIDs.includes(changed)) {
    failures.push(`changed observer row ${changed} was not visible before the delta`);
  }
  if ((result.counts?.[changed] ?? 0) < 1) failures.push("changed navigation row did not render");
  for (const [id, count] of Object.entries(result.counts ?? {})) {
    if (id !== changed && count !== 0) failures.push(`unchanged row ${id} rendered ${count} time(s)`);
  }
  if (result.document.scrollHeight > result.viewport.height + 1) failures.push("delta caused document overflow");
  return failures;
}

function assertTapTargets(result) {
  const failures = [];
  // Harness sanity: the full tree really rendered before "no offenders" means
  // anything (docs/developing-evener/testing.md's unfalsifiable-fixture trap).
  if (result.measured < 120) {
    failures.push(`expected the session list's interactive elements in the page, measured only ${result.measured}`);
  }
  if (result.offenders.length > 0) {
    const counts = new Map();
    for (const o of result.offenders) counts.set(o.selector, (counts.get(o.selector) ?? 0) + 1);
    const summary = [...counts.entries()].map(([selector, count]) => `${count}x ${selector}`).join("; ");
    failures.push(
      `${result.offenders.length} interactive elements in the mobile session list are under the ${result.min}px tap floor: ${summary}`,
    );
  }
  return failures;
}

function assertPaneFooters(result) {
  const failures = [];
  if (result.panes.length !== 2) failures.push(`expected two pane fixtures, found ${result.panes.length}`);
  for (const [index, pane] of result.panes.entries()) {
    if (pane.box === null) {
      failures.push(`pane ${index + 1} did not render`);
      continue;
    }
    if (pane.edgeFooter === null) {
      failures.push(`pane ${index + 1} has no edge footer`);
      continue;
    }
    if (!pane.containsStatusbar || pane.statusbar === null) {
      failures.push(`pane ${index + 1} does not contain its status bar`);
      continue;
    }
    if (Math.abs(pane.box.left - pane.edgeFooter.left) > 1 || Math.abs(pane.box.right - pane.edgeFooter.right) > 1) {
      failures.push(`pane ${index + 1} edge footer does not span its own pane`);
    }
    if (
      Math.abs(pane.edgeFooter.left - pane.statusbar.left) > 1 ||
      Math.abs(pane.edgeFooter.right - pane.statusbar.right) > 1
    ) {
      failures.push(`pane ${index + 1} status bar does not span its edge footer`);
    }
    if (Math.abs(pane.box.bottom - pane.edgeFooter.bottom) > 1) {
      failures.push(`pane ${index + 1} edge footer is not docked to its pane bottom`);
    }
    if (pane.controls.length !== result.expectedControlsPerPane) {
      failures.push(
        `pane ${index + 1} rendered ${pane.controls.length} activity controls instead of ${result.expectedControlsPerPane}`,
      );
    }
    for (const control of pane.controls) {
      if (control.left < pane.statusbar.left - 1 || control.right > pane.statusbar.right + 1) {
        failures.push(
          `pane ${index + 1} activity control escapes its status bar ` +
            `(control ${control.left.toFixed(1)}..${control.right.toFixed(1)}, bar ${pane.statusbar.left.toFixed(1)}..${pane.statusbar.right.toFixed(1)})`,
        );
      }
    }
    if (pane.statusbarScrollWidth > pane.statusbarClientWidth + 1) {
      failures.push(
        `pane ${index + 1} status bar overflows horizontally (${pane.statusbarScrollWidth}px in ${pane.statusbarClientWidth}px)`,
      );
    }
  }
  if (result.panes.length === 2) {
    const [first, second] = result.panes;
    if (first.edgeFooter?.right > second.box.left + 1)
      failures.push("the first pane footer crosses into the second pane");
    if (second.edgeFooter?.left < first.box.right - 1)
      failures.push("the second pane footer crosses into the first pane");
  }
  return failures;
}

function assertMobileResult(result) {
  const failures = [];
  if (result.errors.length > 0) failures.push(`page errors: ${result.errors.join("; ")}`);
  if (result.viewport.width !== MOBILE_VIEWPORT.width || result.viewport.height !== MOBILE_VIEWPORT.height) {
    failures.push(
      `mobile viewport is ${result.viewport.width}x${result.viewport.height}, expected ${MOBILE_VIEWPORT.width}x${MOBILE_VIEWPORT.height}`,
    );
  }
  if (result.panel === null) {
    failures.push("mobile Sheet panel is not rendered");
  } else if (result.panel.overflowY !== "hidden") {
    failures.push(`mobile Sheet panel overflow-y is ${result.panel.overflowY}, expected hidden`);
  }
  if (result.panelBody === null) {
    failures.push("mobile Sheet body is not rendered");
  } else {
    if (result.panelBody.overflowY !== "auto") {
      failures.push(`mobile Sheet body overflow-y is ${result.panelBody.overflowY}, expected auto`);
    }
    if (result.panelBody.scrollHeight <= result.panelBody.clientHeight + 1) {
      failures.push(
        `mobile Sheet body is not scrolling its content (scrollHeight ${result.panelBody.scrollHeight}, clientHeight ${result.panelBody.clientHeight})`,
      );
    }
  }
  if (result.panel !== null && result.panel.scrollHeight > result.panel.clientHeight + 1) {
    failures.push(
      `mobile Sheet panel itself scrolls (scrollHeight ${result.panel.scrollHeight}, clientHeight ${result.panel.clientHeight})`,
    );
  }
  if (result.rail === null) failures.push("mobile rail is not rendered inside the Sheet");
  else if (result.rail.overflowY !== "visible")
    failures.push(`mobile rail overflow-y is ${result.rail.overflowY}, expected visible`);
  if (result.railBody === null) failures.push("mobile rail body is not rendered");
  else if (result.railBody.overflowY !== "visible") {
    failures.push(`mobile rail body overflow-y is ${result.railBody.overflowY}, expected visible`);
  }
  if (result.document.scrollHeight > MOBILE_VIEWPORT.height + 1) {
    failures.push(
      `mobile document is ${result.document.scrollHeight}px tall in a ${MOBILE_VIEWPORT.height}px viewport`,
    );
  }
  if (result.searchBox) {
    failures.push("mobile inline search box uses native type=search (renders duplicate clear button)");
  }
  if (!result.railFilter) {
    failures.push("mobile inline search box (type=text role=searchbox) is not rendered");
  }
  if (result.resume) failures.push("mobile Jump back in action is still rendered");
  if (result.hints) failures.push("mobile key-binding hints are still rendered");
  return failures;
}

const SIMULATED_KEYBOARD_INSET_PX = 300;
const LANDSCAPE_KEYBOARD_INSET_PX = 200;

async function measurePaletteWithKeyboardInset(send, dialogByTitleExpr, insetPx, { scrollOptionIntoView = false } = {}) {
  return evaluate(
    send,
    `(async () => {
      const dialogByTitle = ${dialogByTitleExpr};
      const root = document.documentElement;
      root.style.setProperty('--keyboard-inset', '${insetPx}px');
      try {
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        const palette = dialogByTitle("Command palette");
        const input = palette?.querySelector('[role="combobox"]');
        const results = palette?.querySelector('#palette-results');
        const option = palette?.querySelector('[role="option"]');
        if (${Boolean(scrollOptionIntoView)}) {
          option?.scrollIntoView({ block: 'nearest' });
          await new Promise((resolve) => requestAnimationFrame(resolve));
        }
        const pr = palette?.getBoundingClientRect();
        const ir = input?.getBoundingClientRect();
        const rr = results?.getBoundingClientRect();
        const or = option?.getBoundingClientRect();
        const inputTarget = ir ? document.elementFromPoint(ir.left + ir.width / 2, ir.top + ir.height / 2) : null;
        const optionTarget =
          or && or.width > 0 && or.height > 0
            ? document.elementFromPoint(or.left + or.width / 2, or.top + or.height / 2)
            : null;
        return {
          viewportHeight: innerHeight,
          palette: pr ? { top: pr.top, bottom: pr.bottom, left: pr.left, right: pr.right, height: pr.height } : null,
          inputHit: Boolean(input && inputTarget && (inputTarget === input || input.contains(inputTarget))),
          resultsHeight: rr ? rr.height : null,
          optionHeight: or ? or.height : null,
          optionHit: Boolean(option && optionTarget && (optionTarget === option || option.contains(optionTarget))),
        };
      } finally {
        root.style.removeProperty('--keyboard-inset');
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      }
    })()`,
  );
}

async function measurePhoneSearchPalette(page) {
  const { send } = page;
  const dialogByTitleExpr = `(title) => [...document.querySelectorAll('[role="dialog"]')].find((el) => {
    const id = el.getAttribute('aria-labelledby');
    return id && document.getElementById(id)?.textContent?.trim() === title;
  }) ?? null`;
  await waitForDom(
    send,
    `Boolean((${dialogByTitleExpr})("Sessions") && document.querySelector('[data-testid="rail-filter"]'))`,
    "phone Sessions drawer and inline filter mounted",
  );
  const phoneDrawerClearance = await measureCreateButtonRowClearance(send, "phone-drawer");
  await clickControl(send, '[data-testid="rail-filter"]');
  await pressKey(send, "k", "KeyK", 75, 2);
  await waitForDom(
    send,
    `Boolean((${dialogByTitleExpr})("Command palette"))`,
    "Command palette opened from phone Sessions drawer",
  );
  await settleFiniteAnimations(send);
  const hitProbe = `(() => {
    const dialogByTitle = ${dialogByTitleExpr};
    const sessions = dialogByTitle("Sessions");
    const palette = dialogByTitle("Command palette");
    const input = palette?.querySelector('[role="combobox"]');
    const toast = document.querySelector('[aria-label="Notifications"] [data-kind="error"]');
    const hitAt = (x, y) => {
      const target = document.elementFromPoint(x, y);
      const labelId = target?.getAttribute?.('aria-labelledby');
      const labelledTitle = labelId ? document.getElementById(labelId)?.textContent?.trim() ?? null : null;
      return {
        tag: target?.tagName ?? null,
        ariaLabel: target?.getAttribute?.('aria-label') ?? null,
        labelledTitle,
        inPalette: Boolean(palette && target && palette.contains(target)),
        inSessions: Boolean(sessions && target && sessions.contains(target)),
        isInput: Boolean(input && target && (target === input || input.contains(target))),
        inToast: Boolean(toast && target && toast.contains(target)),
      };
    };
    const ir = input?.getBoundingClientRect();
    const tr = toast?.getBoundingClientRect();
    return {
      viewport: { width: innerWidth, height: innerHeight },
      center: hitAt(innerWidth / 2, innerHeight / 2),
      input: ir ? { ...hitAt(ir.left + ir.width / 2, ir.top + ir.height / 2), focused: document.activeElement === input } : null,
      toast: tr ? { ...hitAt(tr.left + tr.width / 2, tr.top + tr.height / 2), x: tr.left + tr.width / 2, bottom: tr.bottom } : null,
    };
  })()`;
  const beforeToast = await evaluate(send, hitProbe);
  const keyboardPalette = await measurePaletteWithKeyboardInset(send, dialogByTitleExpr, SIMULATED_KEYBOARD_INSET_PX);
  async function measureToast() {
    await evaluate(
      send,
      "import('/src/widgets/toast/store.ts').then(({ pushToast }) => pushToast('error', 'Palette toast check'))",
    );
    await waitForDom(
      send,
      'Boolean(document.querySelector(\'[aria-label="Notifications"] [data-kind="error"]\'))',
      "Toast rendered",
    );
    await settleFiniteAnimations(send);
    return evaluate(send, hitProbe);
  }
  const withToast = await measureToast();
  await evaluate(
    send,
    "import('/src/widgets/toast/store.ts').then(({ resetToastStoreForTests }) => resetToastStoreForTests())",
  );
  await pressKey(send, "Escape", "Escape", 27);
  await waitForDom(send, `!(${dialogByTitleExpr})("Command palette")`, "Escape closes phone Command palette");
  await settleFiniteAnimations(send);
  const afterEscape = await evaluate(
    send,
    `(() => {
      const sessions = (${dialogByTitleExpr})("Sessions");
      const search = document.querySelector('[data-testid="rail-filter"]');
      const sr = search?.getBoundingClientRect();
      const hit = sr ? document.elementFromPoint(sr.left + sr.width / 2, sr.top + sr.height / 2) : null;
      return {
        sessionsOpen: Boolean(sessions),
        searchFocused: document.activeElement === search,
        searchHit: Boolean(search && hit && search.contains(hit)),
      };
    })()`,
  );
  await applyViewport(send, { ...MOBILE_VIEWPORT, width: 844, height: 390 });
  await waitForDom(
    send,
    'innerWidth === 844 && innerHeight === 390 && Boolean(document.querySelector("[data-mobile]"))',
    "regular iPhone landscape 844x390 mounted",
  );
  await settleFiniteAnimations(send);
  const landscapePhoneBoard = await evaluate(send, 'document.querySelector(\'[data-testid="board-column"]\') !== null');
  await pressKey(send, "k", "KeyK", 75, 2);
  await waitForDom(
    send,
    `Boolean((${dialogByTitleExpr})("Command palette"))`,
    "Command palette opened on 844x390 landscape phone",
  );
  await settleFiniteAnimations(send);
  const landscapeKeyboardPalette = await measurePaletteWithKeyboardInset(
    send,
    dialogByTitleExpr,
    LANDSCAPE_KEYBOARD_INSET_PX,
    { scrollOptionIntoView: true },
  );
  if (
    !landscapeKeyboardPalette?.palette ||
    landscapeKeyboardPalette.palette.top < -1 ||
    landscapeKeyboardPalette.palette.bottom > landscapeKeyboardPalette.viewportHeight - LANDSCAPE_KEYBOARD_INSET_PX + 1 ||
    landscapeKeyboardPalette.resultsHeight === null ||
    landscapeKeyboardPalette.resultsHeight < 43 ||
    landscapeKeyboardPalette.optionHeight === null ||
    landscapeKeyboardPalette.optionHeight < 43 ||
    !landscapeKeyboardPalette.optionHit
  ) {
    throw new Error(
      `844x390 landscape phone Command palette crushed results at 190px visible height above keyboard: ${JSON.stringify(landscapeKeyboardPalette)}`,
    );
  }
  await pressKey(send, "Escape", "Escape", 27);
  await waitForDom(
    send,
    `!(${dialogByTitleExpr})("Command palette")`,
    "Escape closes landscape phone Command palette",
  );
  await settleFiniteAnimations(send);
  await applyViewport(send, { ...MOBILE_VIEWPORT, width: 951, height: 669 });
  await waitForDom(
    send,
    'Boolean(document.querySelector("[data-mobile] [data-testid=\\"board-split\\"]"))',
    "Duo landscape tablet split mounted",
  );
  const landscape = await measureToast();
  await evaluate(send, "window.overviewPane('other')");
  await waitForDom(
    send,
    'Boolean(document.querySelector("[data-mobile] [data-pane-scaffold^=\\"session:\\"]") && document.querySelector("[data-mobile] [data-composer]"))',
    "Duo landscape session pane and composer mounted",
  );
  const tabletBoardClearance = await measureCreateButtonRowClearance(send, "tablet-board-951");
  const landscapeSession = await evaluate(
    send,
    `(() => {
      const topbar = document.querySelector('[data-testid="topbar"]');
      const pane = document.querySelector('[data-pane-scaffold^="session:"]')?.closest('[data-pane-scaffold-root]');
      const body = pane?.querySelector('[data-pane-scaffold^="session:"]');
      const paneHeader = body?.previousElementSibling ?? null;
      const paneFooter = pane?.querySelector('[data-testid="pane-footer"]') ?? null;
      const unfocusedRow = [...document.querySelectorAll('[data-testid="board-column"] [data-session-ref]')].find(
        (row) => row.getAttribute('data-row-focused') !== 'true' && row.querySelector('button[aria-haspopup="menu"]'),
      );
      const rowMenu = unfocusedRow?.querySelector('button[aria-haspopup="menu"]') ?? null;
      const rowMenuRect = rowMenu?.getBoundingClientRect() ?? null;
      const rowMenuStyle = rowMenu ? getComputedStyle(rowMenu) : null;
      const rowMenuHit =
        rowMenu && rowMenuRect && rowMenuRect.width > 0 && rowMenuRect.height > 0
          ? (() => {
              const target = document.elementFromPoint(
                rowMenuRect.left + rowMenuRect.width / 2,
                rowMenuRect.top + rowMenuRect.height / 2,
              );
              return Boolean(target && (target === rowMenu || rowMenu.contains(target)));
            })()
          : false;
      return {
        topbarHeight: topbar ? topbar.getBoundingClientRect().height : 0,
        paneHeaderDisplay: paneHeader ? getComputedStyle(paneHeader).display : null,
        paneFooterPosition: paneFooter ? getComputedStyle(paneFooter).position : null,
        rowMenuVisible: Boolean(
          rowMenuStyle && rowMenuStyle.visibility === 'visible' && parseFloat(rowMenuStyle.opacity) > 0.9,
        ),
        rowMenuHit,
      };
    })()`,
  );
  if (
    landscapeSession.topbarHeight <= 0 ||
    landscapeSession.paneHeaderDisplay !== "none" ||
    landscapeSession.paneFooterPosition !== "absolute" ||
    !landscapeSession.rowMenuVisible ||
    !landscapeSession.rowMenuHit
  ) {
    throw new Error(
      `951x669 Duo landscape Safari session did not hide PaneScaffold header, float composer, and keep unfocused board row actions visible/hittable: ${JSON.stringify(landscapeSession)}`,
    );
  }
  await clickControl(send, '[data-session-overview-ref="local:p0-s1"][data-pane-id]');
  await waitForOverviewOpen(send, "Duo landscape Safari 951x669 Overview open");
  const landscapeOverview = await measureOverview(send);
  const landscapeDesktopWorkspace = await evaluate(send, "Boolean(document.querySelector('[data-desktop-workspace]'))");
  await clickControl(send, `${OVERVIEW} button[aria-label="Hide Overview"]`);
  await waitForDom(send, `!document.querySelector(${JSON.stringify(OVERVIEW)})`, "Duo landscape Safari Overview closed");
  await send("Emulation.setTouchEmulationEnabled", { enabled: false });
  await send("Emulation.clearDeviceMetricsOverride");
  await applyViewport(send, { width: 951, height: 669, mobile: false });
  await waitForDom(
    send,
    'Boolean(document.querySelector("[data-desktop-workspace]"))',
    "desktop workspace mounted",
  );
  const desktop = await measureToast();
  return {
    ...beforeToast,
    toast: withToast.toast,
    keyboardPalette,
    afterEscape,
    phoneDrawerClearance,
    landscapePhoneBoard,
    tabletBoardClearance,
    landscapeOverview,
    landscapeDesktopWorkspace,
    landscape,
    desktop,
  };
}

function assertPhoneSearchPalette(result) {
  const failures = [
    ...assertCreateButtonRowClearance(result.phoneDrawerClearance),
    ...assertCreateButtonRowClearance(result.tabletBoardClearance),
  ];
  if (result.landscapePhoneBoard) {
    failures.push('iPhone landscape 844x390 unexpectedly mounted [data-testid="board-column"]');
  }
  const overview = result.landscapeOverview;
  const firstTabTop = overview?.categories?.[0]?.box?.top;
  if (
    result.landscapeDesktopWorkspace ||
    !overview ||
    overview.tablistScrollsX ||
    overview.categories.length !== 6 ||
    overview.categories.some(
      (c) =>
        c.box.left < -1 ||
        c.box.right > 951 + 1 ||
        Math.abs(c.box.top - firstTabTop) > 1 ||
        !c.label?.fullText ||
        c.label.clips.length > 0 ||
        c.label.inlineOverflow,
    )
  ) {
    failures.push(
      `Duo inner landscape Safari 951x669 Overview tabs clipped or wrong host: ${JSON.stringify({
        desktopWorkspace: result.landscapeDesktopWorkspace,
        tablistScrollsX: overview?.tablistScrollsX,
        categories: overview?.categories,
      })}`,
    );
  }
  if (
    result.viewport.width !== PHONE_PALETTE_VIEWPORT.width ||
    result.viewport.height !== PHONE_PALETTE_VIEWPORT.height
  ) {
    failures.push(
      `phone palette viewport is ${result.viewport.width}x${result.viewport.height}, expected ${PHONE_PALETTE_VIEWPORT.width}x${PHONE_PALETTE_VIEWPORT.height}`,
    );
  }
  if (!result.center.inPalette || result.center.inSessions) {
    failures.push(`phone Command palette center hit-test was occluded: ${JSON.stringify(result.center)}`);
  }
  if (!result.input?.isInput || !result.input.focused) {
    failures.push(`phone Command palette input is not hit-testable/focused: ${JSON.stringify(result.input)}`);
  }
  if (!result.toast?.inToast) {
    failures.push(`toast did not paint above Command palette: ${JSON.stringify(result.toast)}`);
  }
  for (const { toast, viewport } of [result, result.landscape]) {
    if (!toast || toast.bottom > viewport.height / 2 || Math.abs(toast.x - viewport.width / 2) > 1)
      failures.push(
        `phone toast outside the top center at ${viewport.width}x${viewport.height}: ${JSON.stringify(toast)}`,
      );
  }
  const { toast, viewport } = result.desktop;
  if (!toast || toast.bottom < viewport.height / 2 || toast.x < viewport.width / 2)
    failures.push(`desktop toast outside the lower right: ${JSON.stringify(toast)}`);
  if (!result.afterEscape.sessionsOpen || !result.afterEscape.searchFocused || !result.afterEscape.searchHit) {
    failures.push(
      `dismissing Command palette did not restore phone Sessions drawer/focus: ${JSON.stringify(result.afterEscape)}`,
    );
  }
  const kp = result.keyboardPalette;
  if (
    !kp?.palette ||
    kp.palette.top < -1 ||
    kp.palette.bottom > kp.viewportHeight - SIMULATED_KEYBOARD_INSET_PX + 1 ||
    !kp.inputHit ||
    (kp.optionHeight !== null && kp.optionHeight < 43)
  ) {
    failures.push(
      `phone Command palette overlapped --keyboard-inset or broke coarse tap floor: ${JSON.stringify(kp)}`,
    );
  }
  return failures;
}

async function assertTabletActionGeometry(send) {
  const result = await evaluate(
    send,
    `(async () => {
    const root = document.documentElement;
    root.style.setProperty('--dock-clearance', '34px');
    try {
      // ResizeObserver publishes the wide dock baseline after the inset is laid out.
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const scroll = window.focusScrollFixture.scrollRailToEnd();
      const last = document.querySelector('[data-focus-scroll-trigger]').closest('[role="treeitem"]').getBoundingClientRect();
      const createButton = document.querySelector('[data-testid="rail-new-session"]');
      const sendButton = document.querySelector('[data-composer] button[type="submit"]');
      const attachButton = document.querySelector('[data-testid="composer-attach"] svg').closest('button');
      const create = createButton.getBoundingClientRect(), send = sendButton.getBoundingClientRect();
      const scroller = createButton.parentElement.parentElement;
      scroller.scrollTop = Math.floor(scroll.maxScrollTop / 2);
      await new Promise(resolve => requestAnimationFrame(resolve));
      const midScrollTop = scroller.scrollTop;
      const midCreate = createButton.getBoundingClientRect();
      window.focusScrollFixture.scrollRailToEnd();
      function inkOffset(button, seat) {
        const svg = button.querySelector('svg'), box = svg.getBBox(), target = seat.getBoundingClientRect();
        const center = new DOMPoint(box.x + box.width / 2, box.y + box.height / 2).matrixTransform(svg.getScreenCTM());
        return Math.max(Math.abs(center.x - target.x - target.width / 2), Math.abs(center.y - target.y - target.height / 2));
      }
      const sendSeat = sendButton.firstElementChild;
      const labeled = [...sendButton.children].some(el => el !== sendSeat && el.getClientRects().length);
      return { newY: create.top + create.height / 2, midNewY: midCreate.top + midCreate.height / 2,
        sendY: send.top + send.height / 2, midScrollTop, maxScrollTop: scroll.maxScrollTop,
        newInkOffset: inkOffset(createButton, createButton), sendInkOffset: inkOffset(sendButton, labeled ? sendSeat : sendButton),
        attachInkOffset: inkOffset(attachButton, attachButton),
        atEnd: scroll.nearMax && scroll.scrollTop > 0, lastVisible: scroll.triggerVisible,
        lastBottom: last.bottom, actionTop: create.top };
    } finally {
      root.style.removeProperty('--dock-clearance');
    }
  })()`,
  );
  if (
    Math.abs(result.newY - result.sendY) > 1 ||
    Math.abs(result.midNewY - result.sendY) > 1 ||
    !(result.midScrollTop < result.maxScrollTop) ||
    !result.atEnd ||
    !result.lastVisible ||
    result.lastBottom > result.actionTop + 1
  ) {
    throw new Error(`tablet action alignment or final session clearance: ${JSON.stringify(result)}`);
  }
  if (result.newInkOffset > 1 || result.sendInkOffset > 1 || result.attachInkOffset > 1) {
    throw new Error(`tablet button glyph is off center: ${JSON.stringify(result)}`);
  }
  const settings = '[data-testid="rail-settings"]';
  await forcePseudoStates(send, [{ selector: settings, pseudoClasses: ["hover"] }]);
  const feedback = await evaluate(
    send,
    `(() => {
    const button = document.querySelector('${settings}');
    const { width, height } = button.getBoundingClientRect();
    const corner = getComputedStyle(button).borderTopLeftRadius;
    return { width, height, corner };
  })()`,
  );
  await forcePseudoStates(send, [{ selector: settings, pseudoClasses: [] }]);
  const circularCorner = feedback.corner.endsWith("%") ? 50 : feedback.width / 2;
  if (!feedback.width || feedback.width !== feedback.height || parseFloat(feedback.corner) < circularCorner) {
    throw new Error(`tablet Settings button feedback should stay circular: ${JSON.stringify(feedback)}`);
  }
  console.log(`shellguard tablet actions: ${JSON.stringify(result)}`);
}

async function measureWideIPad({ send }) {
  // Pin the motion preference the glass scene requires. iPhoneGlass skips
  // creating the scene under prefers-reduced-motion: reduce while the body
  // still reads glass mode as regular, so a host carrying the preference
  // would pass the clip assert and then hang the drawn wait on a healthy
  // build. The clear after the pass hands the shared tab back its host
  // media for the next measurement.
  await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-reduced-motion", value: "no-preference" }] });
  await evaluate(send, "window.overviewPane('other')");
  await waitForDom(
    send,
    "document.querySelector('[data-iphone-composer] [data-testid=composer-submit]')",
    "wide iPad composer",
  );
  await assertFocusedComposerClips(send);
  await assertDrawnGlassCanvasContained(send);
  await assertTabletActionGeometry(send);
  await send("Emulation.setEmulatedMedia", { features: [] });
}

// The drawn half of the glass containment contract (#7930). The SDK creates
// each surface's canvas inside the surface, then its own pipeline - the frame
// addSurface requests, the ResizeObserver's measure, the worker's paint -
// moves the canvas to a positioned previous sibling when the card clips,
// sizes it to the card plus its bleed, and flags the card
// data-iphone-glass-drawn. Nothing drives that pipeline, so the guard only
// waits for the drawn flag, then requires the canvas to be the card's previous
// sibling (the placement the SDK maintains for a clipped card: an unclipped
// card keeps the bleed-sized canvas in-card, widening the card's scrollable
// content - the escape #7928 fixed), to cover the card it drew, and to add
// no horizontal scroll range any user can reach.
async function assertDrawnGlassCanvasContained(send) {
  await waitForDom(
    send,
    "document.querySelector('[data-iphone-composer=\"focused\"] [data-prompt-card]')?.hasAttribute('data-iphone-glass-drawn')",
    "focused composer card painted by the liquid-glass worker",
  );
  await settleFiniteAnimations(send);
  const drawn = await evaluate(
    send,
    `(() => {
      const card = document.querySelector('[data-iphone-composer="focused"] [data-prompt-card]');
      if (!card) return { card: false };
      const prev = card.previousElementSibling;
      const canvas = prev && prev.matches('[data-lg-canvas]') ? prev : null;
      const rect = (el) => {
        const r = el.getBoundingClientRect();
        return { left: r.left, top: r.top, right: r.right, bottom: r.bottom };
      };
      return {
        card: true,
        surface: card.hasAttribute('data-lg-surface'),
        prevSiblingCanvas: Boolean(canvas),
        inCard: Boolean(card.querySelector('[data-lg-canvas]')),
        canvasRect: canvas ? rect(canvas) : null,
        cardRect: rect(card),
      };
    })()`,
  );
  if (!drawn.card) {
    throw new Error("the focused conversation card vanished after the liquid-glass worker painted");
  }
  if (!drawn.surface) {
    throw new Error(
      "the focused conversation card never registered as a liquid-glass surface - the drawn-canvas check would pass vacuously",
    );
  }
  if (!drawn.prevSiblingCanvas || drawn.inCard) {
    throw new Error(
      `the drawn liquid-glass canvas is hosted inside the conversation card (prevSiblingCanvas=${drawn.prevSiblingCanvas}, inCard=${drawn.inCard}) - the SDK hosts the canvas in-card only when the card does not clip, and the in-card canvas widens the card's scrollable content`,
    );
  }
  if (
    !drawn.canvasRect ||
    drawn.canvasRect.left > drawn.cardRect.left ||
    drawn.canvasRect.right < drawn.cardRect.right ||
    drawn.canvasRect.top > drawn.cardRect.top ||
    drawn.canvasRect.bottom < drawn.cardRect.bottom
  ) {
    throw new Error(
      `the drawn glass canvas does not cover the conversation card (canvas ${JSON.stringify(drawn.canvasRect)} card ${JSON.stringify(drawn.cardRect)}) - the SDK sizes the sibling canvas to the card plus its bleed, so a partial cover means the canvas is not this card's`,
    );
  }
  const added = await evaluate(
    send,
    `(() => {
      const card = document.querySelector('[data-iphone-composer="focused"] [data-prompt-card]');
      if (!card) return { card: false };
      const canvas = card.previousElementSibling && card.previousElementSibling.matches('[data-lg-canvas]') ? card.previousElementSibling : null;
      const describe = (el) => {
        let d = el.tagName.toLowerCase();
        const classes = String(el.className).trim().split(/s+/).filter(Boolean);
        if (classes.length) d += '.' + classes.slice(0, 3).join('.');
        for (const attr of ['data-prompt-card', 'data-iphone-composer', 'data-pane-scaffold-root', 'data-reading-scroll-host', 'role', 'data-testid']) {
          if (el.getAttribute(attr) !== null) d += '[' + attr + ']';
        }
        return d;
      };
      const read = () => {
        const levels = [];
        for (let el = card; el; el = el.parentElement) {
          levels.push({ descriptor: describe(el), overhang: el.scrollWidth - el.clientWidth, overflowX: getComputedStyle(el).overflowX });
        }
        return levels;
      };
      // Both reads run in one synchronous evaluation, with the canvas hidden
      // between them: renders ride rAF, so the SDK cannot react to the hide,
      // and the finally restores the inline display before any frame. The
      // difference is exactly what the canvas adds to each box.
      const shown = read();
      if (!canvas) return { card: true, canvas: false, levels: shown };
      const display = canvas.style.display;
      try {
        canvas.style.display = 'none';
        const hidden = read();
        return {
          card: true,
          canvas: true,
          levels: shown.map((level, i) => ({ ...level, added: level.overhang - hidden[i].overhang })),
        };
      } finally {
        canvas.style.display = display;
      }
    })()`,
  );
  if (!added.card) {
    throw new Error("the focused conversation card vanished before its overhang could be read");
  }
  if (!added.canvas) {
    throw new Error("the drawn glass canvas is gone from beside the conversation card");
  }
  for (let i = 0; i < added.levels.length; i++) {
    const level = added.levels[i];
    // The canvas's contribution only fails the guard where the box actually
    // scrolls: a visible box hands its growth up to the next scroller (which
    // this walk also measures) and a clipped box discards it, while the
    // document root is the viewport scroller whatever its computed overflow
    // says. The SDK sizes the sibling canvas to the card plus its bleed, so
    // its host boxes always report the bleed as overhang - invisible unless a
    // scroller adopts it.
    const scrolls =
      (i === added.levels.length - 1 && level.overflowX !== "clip") ||
      level.overflowX === "auto" ||
      level.overflowX === "scroll" ||
      level.overflowX === "hidden";
    if (level.added > 0 && scrolls) {
      throw new Error(
        `the drawn glass canvas added horizontal scroll range at ${level.descriptor} (overflow-x: ${level.overflowX}): +${level.added}px`,
      );
    }
  }
}

// The focused conversation card is the one surface the liquid-glass SDK draws:
// it attaches its canvas only while the composer is focused on an Apple touch
// device, and it picks the canvas's host from the card's own computed overflow
// - a card that does not clip gets the canvas as an in-card child whose
// bleed-sized box extends the card's scrollable content and any ancestor
// scroller's range. This pass already spoofs the Apple touch environment
// (IPAD_VIEWPORT's MacIntel platform + touch), so the shell's own
// connectIPhoneGlass wiring puts the page in regular glass mode. Focus the
// composer's editor, then read the real card's computed overflow and fail if
// either axis is not clip. The glass attribute is read too, so a guard
// environment that loses glass mode fails by name instead of passing
// vacuously.
async function assertFocusedComposerClips(send) {
  await evaluate(
    send,
    `(() => {
    document.querySelector('[data-composer] [role="textbox"]')?.focus();
  })()`,
  );
  await waitForDom(
    send,
    "document.querySelector('[data-iphone-composer=\"focused\"] [data-prompt-card]')",
    "focused composer card",
  );
  const clip = await evaluate(
    send,
    `(() => {
    const card = document.querySelector('[data-iphone-composer="focused"] [data-prompt-card]');
    if (!card) return { card: false };
    const style = getComputedStyle(card);
    return {
      card: true,
      glass: document.body.getAttribute('data-iphone-glass'),
      overflowX: style.overflowX,
      overflowY: style.overflowY,
      overflowClipMargin: style.overflowClipMargin,
    };
  })()`,
  );
  if (!clip.card) {
    throw new Error('wide iPad composer card is missing under [data-iphone-composer="focused"]');
  }
  if (clip.glass !== "regular") {
    throw new Error(
      `wide iPad pass is not in regular glass mode (data-iphone-glass=${clip.glass}) - the focused-card clip check would pass vacuously`,
    );
  }
  if (clip.overflowX !== "clip" || clip.overflowY !== "clip") {
    throw new Error(
      `the focused conversation card does not clip its overflow in glass mode (x: ${clip.overflowX}, y: ${clip.overflowY}, margin: ${clip.overflowClipMargin}) - the liquid-glass SDK would host its canvas inside the card and extend the card's scroll range`,
    );
  }
}

async function measureTabletSplit(page) {
  const { send } = page;
  await waitForDom(
    send,
    "Boolean(document.querySelector('[data-testid=\"board-column\"]') && document.querySelector('[data-testid=\"topbar-title\"]')?.textContent?.trim())",
    "tablet split initial topbar title settled",
  );
  await settleFiniteAnimations(send);
  const snapState = `(() => {
    const box = (el) => {
      if (!el) return null;
      const r = el.getBoundingClientRect();
      return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height };
    };
    const hit = (el) => {
      if (!el) return false;
      const r = el.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) return false;
      const target = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      return target !== null && el.contains(target);
    };
    const split = document.querySelector('[data-testid="board-split"]');
    const board = document.querySelector('[data-testid="board-column"]:not([inert])');
    const pane = document.querySelector('[data-testid="pane-column"]');
    const topbar = document.querySelector('[data-testid="topbar"]');
    const title = document.querySelector('[data-testid="topbar-title"]');
    const findInput = pane?.querySelector('[data-find-bar] input[type="search"]');
    const findStyle = findInput && getComputedStyle(findInput);
    const findRectWidth = findInput ? findInput.getBoundingClientRect().width : 0;
    const findText = findInput && document.createElement('canvas').getContext('2d');
    if (findText) findText.font = findStyle.font;
    const overview = document.querySelector('[data-session-overview-ref]')?.closest('button') ?? null;
    const brand = document.querySelector('[data-testid="rail-brand"]');
    const wordmark = document.querySelector('[data-testid="rail-wordmark"]');
    const settings = document.querySelector('[data-testid="rail-settings"]');
    const search = document.querySelector('[data-testid="rail-search"]');
    const filter = board?.querySelector('[data-testid="rail-filter"]') ?? null;
    const toggles = [...document.querySelectorAll('[data-testid="board-toggle"]')];
    const toggle = toggles[0] ?? null;
    const handle = board?.querySelector('[role="separator"]');
    const boardStyle = board && getComputedStyle(board);
    return {
      viewport: { width: innerWidth, height: innerHeight },
      document: { scrollWidth: document.documentElement.scrollWidth, scrollHeight: document.documentElement.scrollHeight },
      dataBoard: split?.getAttribute('data-board') ?? null,
      theme: document.documentElement.dataset.theme,
      board: box(board),
      boardStyle: boardStyle ? {
        background: boardStyle.backgroundColor,
        borderRightWidth: boardStyle.borderRightWidth,
        borderRightColor: boardStyle.borderRightColor,
        boxShadow: boardStyle.boxShadow,
      } : null,
      pane: box(pane),
      topbar: box(topbar),
      topbarInPane: Boolean(pane && topbar && pane.contains(topbar)),
      railMark: box(document.querySelector('[data-testid="rail-mark"]')),
      topbarMark: box(topbar?.querySelector('[data-testid="topbar-mark"]') ?? null),
      title: box(title),
      trailing: box(overview?.parentElement ?? null),
      overview: box(overview),
      overviewHit: hit(overview),
      find: findInput ? {
        width: findRectWidth,
        editableWidth:
          findRectWidth -
          parseFloat(findStyle.borderLeftWidth) -
          parseFloat(findStyle.borderRightWidth) -
          parseFloat(findStyle.paddingLeft) -
          parseFloat(findStyle.paddingRight),
        queryWidth: findText.measureText(findInput.value).width,
        clearAllowance: parseFloat(findStyle.fontSize),
        focused: document.activeElement === findInput,
        hit: hit(findInput),
        value: findInput.value,
      } : null,
      brand: box(brand),
      wordmark: box(wordmark),
      settings: box(settings),
      settingsHit: hit(settings),
      search: box(search),
      searchHit: hit(search),
      filter: box(filter),
      filterHit: hit(filter),
      toggleCount: toggles.length,
      toggle: box(toggle),
      toggleHit: hit(toggle),
      toggleInBoard: Boolean(board && toggle && board.contains(toggle)),
      toggleInBrand: Boolean(brand && toggle && brand.contains(toggle)),
      toggleInTopbar: Boolean(topbar && toggle && topbar.contains(toggle)),
      toggleExpanded: toggle?.getAttribute('aria-expanded'),
      resizeHandle: box(handle),
      resizeHandleHit: hit(handle),
      range: handle ? {
        min: Number(handle.getAttribute('aria-valuemin')), max: Number(handle.getAttribute('aria-valuemax')),
        now: Number(handle.getAttribute('aria-valuenow')),
      } : null,
    };
  })()`;
  const open = await evaluate(send, snapState);
  const scrolledBoard = await evaluate(
    send,
    `(() => {
    const board = document.querySelector('[data-testid="board-column"]');
    if (!board) return null;
    const scroller = [board, ...board.querySelectorAll('*')].find(
      el => el.scrollHeight > el.clientHeight + 1 && ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)
    );
    if (!scroller) return { scrolled: false };
    scroller.scrollTop = 200;
    const brand = document.querySelector('[data-testid="rail-brand"]');
    const toggle = document.querySelector('[data-testid="board-toggle"]');
    const handle = board.querySelector('[role="separator"]');
    const br = brand?.getBoundingClientRect();
    const tr = toggle?.getBoundingClientRect();
    const hr = handle?.getBoundingClientRect();
    const target = tr ? document.elementFromPoint(tr.left + tr.width / 2, tr.top + tr.height / 2) : null;
    return {
      scrolled: scroller.scrollTop > 0,
      scrollTop: scroller.scrollTop,
      brandTop: br?.top ?? null,
      toggleTop: tr?.top ?? null,
      toggleHit: Boolean(toggle && target && toggle.contains(target)),
      handleTop: hr?.top ?? null,
    };
  })()`,
  );
  const rowFocusSample = `(() => {
    const header = document.querySelector('[data-testid="rail-header"]');
    const row = document.activeElement?.closest('[role="treeitem"]');
    const rows = row?.closest('[role="tree"]')?.querySelectorAll('[role="treeitem"]');
    const rect = row?.getBoundingClientRect();
    const target = rect && document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2);
    return { headerBottom: header?.getBoundingClientRect().bottom, rowTop: rect?.top, rowBottom: rect?.bottom,
      index: rows ? [...rows].indexOf(row) : -1,
      hit: Boolean(row && target && row.contains(target)), coveredByHeader: Boolean(target && header?.contains(target)) };
  })()`;
  const startedAtVisibleRow = await evaluate(
    send,
    `(() => {
    const header = document.querySelector('[data-testid="rail-header"]');
    if (!header) return false;
    const bottom = header.getBoundingClientRect().bottom;
    for (const tree of document.querySelectorAll('[data-testid="board-column"] [role="tree"]')) {
      const rows = [...tree.querySelectorAll('[role="treeitem"]')];
      const index = rows.findIndex(row => row.getBoundingClientRect().top >= bottom);
      if (index <= 0 || rows[index].getBoundingClientRect().bottom >= innerHeight) continue;
      rows[index].focus({ preventScroll: true });
      return document.activeElement === rows[index];
    }
    return false;
  })()`,
  );
  const beforeArrowUp = await evaluate(send, rowFocusSample);
  const arrowUpRows = [];
  for (let step = 0; startedAtVisibleRow && step < Math.min(5, beforeArrowUp.index); step++) {
    await pressKey(send, "ArrowUp", "ArrowUp", 38);
    arrowUpRows.push(await evaluate(send, rowFocusSample));
  }
  await evaluate(
    send,
    `(() => {
    const board = document.querySelector('[data-testid="board-column"]');
    const scroller = board && [board, ...board.querySelectorAll('*')].find(
      el => el.scrollHeight > el.clientHeight + 1 && ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)
    );
    if (scroller) scroller.scrollTop = 0;
  })()`,
  );
  // The separator strip is only 8px wide, and the Board can still be moving
  // when a rect captured in an earlier round trip has gone stale, so each
  // drag press samples the live, hittable handle center in the round trip
  // before it goes down, and takes its destination from the same sample (a
  // number x drags to that viewport coordinate; a function x gets the sample
  // and returns one). The drag only counts once the Board's rendered width
  // moved off the baseline captured with that sample and matches the
  // published aria-valuenow; a press whose width never moved is retried
  // with a fresh sample, so a mover between the sample and the press cannot
  // fail the guard on the board it left behind. The advertised limits stay
  // asserted in assertTabletSplit, so the gate only distinguishes a
  // published resize from a missed press. The double-click reset below still
  // presses a rect from the snapshot it is resetting; its one-round-trip
  // window risks only its own loud width-restore assertion.
  async function dragDivider(x) {
    const missed = [];
    for (let i = 0; i < 3; i++) {
      const sample = await waitForValue(
        send,
        `(() => {
      const board = document.querySelector('[data-testid="board-column"]:not([inert]):not([data-motion])');
      const handle = board?.querySelector('[role="separator"]');
      if (!board || !handle) return null;
      const r = handle.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) return null;
      const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      if (!hit || !handle.contains(hit)) return null;
      return { cx: r.left + r.width / 2, cy: r.top + r.height / 2,
        boardWidth: board.getBoundingClientRect().width };
    })()`,
        "settled, hittable tablet divider",
      );
      const where = typeof x === "function" ? x(sample) : x;
      await send("Input.dispatchMouseEvent", { type: "mouseMoved", x: sample.cx, y: sample.cy });
      await send("Input.dispatchMouseEvent", {
        type: "mousePressed",
        x: sample.cx,
        y: sample.cy,
        button: "left",
        clickCount: 1,
      });
      await send("Input.dispatchMouseEvent", {
        type: "mouseMoved",
        x: where,
        y: sample.cy,
        button: "left",
        buttons: 1,
      });
      let armed = false;
      try {
        await waitForDom(
          send,
          `(() => {
        const board = document.querySelector('[data-testid="board-column"]:not([inert]):not([data-motion])');
        const width = board?.getBoundingClientRect().width;
        return width !== undefined && width !== ${sample.boardWidth}
          && width === Number(board?.querySelector('[role="separator"]')?.getAttribute('aria-valuenow'));
      })()`,
          "tablet drag moved and published its width before pointerup",
        );
        armed = true;
      } catch (error) {
        missed.push(
          JSON.stringify(
            await evaluate(
              send,
              `(() => {
        const board = document.querySelector('[data-testid="board-column"]:not([inert])');
        const handle = board?.querySelector('[role="separator"]');
        const r = handle?.getBoundingClientRect();
        return { baseline: ${sample.boardWidth}, width: board?.getBoundingClientRect().width,
          now: Number(handle?.getAttribute('aria-valuenow')), handle: r ? { left: r.left, width: r.width } : null };
      })()`,
            ),
          ),
        );
      }
      await send("Input.dispatchMouseEvent", {
        type: "mouseReleased",
        x: where,
        y: sample.cy,
        button: "left",
        clickCount: 1,
      });
      if (armed) return evaluate(send, snapState);
    }
    throw new Error(`tablet divider drag never moved the Board width: ${JSON.stringify(missed)}`);
  }
  let resized = null;
  if (open.resizeHandle && open.resizeHandle.width > 0 && open.resizeHandle.height > 0) {
    resized = await dragDivider((sample) => sample.cx + 60);
    const resetHandle = resized.resizeHandle ?? open.resizeHandle;
    const rx = resetHandle.left + resetHandle.width / 2;
    const ry = resetHandle.top + resetHandle.height / 2;
    await send("Input.dispatchMouseEvent", { type: "mousePressed", x: rx, y: ry, button: "left", clickCount: 2 });
    await send("Input.dispatchMouseEvent", { type: "mouseReleased", x: rx, y: ry, button: "left", clickCount: 2 });
  }
  await evaluate(send, "window.overviewPane('other')");
  await waitForDom(
    send,
    `(() => {
      const scaffold = document.querySelector('[data-pane-scaffold="session:local:p0-s1"]');
      if (!scaffold || !document.querySelector('[data-session-overview-ref="local:p0-s1"][data-pane-id]')) return false;
      const scroller = [scaffold, ...scaffold.querySelectorAll('*')].find(
        el => el.scrollHeight > el.clientHeight + 80 && ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)
      );
      return Boolean(scroller);
    })()`,
    "tablet split session pane mounted with scrollable transcript",
  );
  const paneScrollCapture = await evaluate(
    send,
    `(() => {
      const scaffold = document.querySelector('[data-pane-scaffold="session:local:p0-s1"]');
      const scroller = scaffold && [scaffold, ...scaffold.querySelectorAll('*')].find(
        el => el.scrollHeight > el.clientHeight + 80 && ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)
      );
      if (!scroller) return null;
      const target = Math.min(180, Math.floor((scroller.scrollHeight - scroller.clientHeight) / 2));
      scroller.scrollTop = target;
      scroller.dispatchEvent(new Event('scroll'));
      window.__tabletPaneScroller = scroller;
      return { scrollTop: scroller.scrollTop, maxScroll: scroller.scrollHeight - scroller.clientHeight };
    })()`,
  );
  const readPaneScroll = `(() => {
    const scaffold = document.querySelector('[data-pane-scaffold="session:local:p0-s1"]');
    const scroller = scaffold && [scaffold, ...scaffold.querySelectorAll('*')].find(
      el => el.scrollHeight > el.clientHeight + 80 && ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)
    );
    const saved = window.__tabletPaneScroller ?? null;
    return {
      sameNode: Boolean(saved && scroller && scroller === saved && saved.isConnected),
      scrollTop: scroller?.scrollTop ?? null,
      maxScroll: scroller ? scroller.scrollHeight - scroller.clientHeight : null,
    };
  })()`;
  const previousTitle = await evaluate(
    send,
    `(() => {
      const title = document.querySelector('[data-testid="topbar-title"]');
      if (!title) return null;
      const previous = title.textContent;
      title.textContent = "Long conversation title that exceeds a narrow tablet split header column by hundreds of pixels";
      return previous;
    })()`,
  );
  let sessionOpen;
  try {
    sessionOpen = await evaluate(send, snapState);
  } finally {
    if (previousTitle !== null) {
      await evaluate(
        send,
        `(() => {
          const title = document.querySelector('[data-testid="topbar-title"]');
          if (title) title.textContent = ${JSON.stringify(previousTitle)};
        })()`,
      );
    }
  }
  await assertTabletActionGeometry(send);
  await evaluate(send, `document.querySelector('[data-testid="board-toggle"]').focus({ preventScroll: true })`);
  await pressKey(send, "Enter", "Enter", 13);
  await waitForDom(
    send,
    "document.querySelector('[data-testid=\"board-split\"]')?.dataset.board === 'collapsed'",
    "tablet board collapsed",
  );
  await settleFiniteAnimations(send);
  const collapsed = await evaluate(send, snapState);
  const paneScrollCollapsed = await evaluate(send, readPaneScroll);
  const focusedToggle = `document.activeElement === document.querySelector('[data-testid="board-toggle"]')`;
  if (!(await evaluate(send, focusedToggle))) throw new Error("collapsing the tablet board lost keyboard focus");
  await pressKey(send, "Enter", "Enter", 13);
  await waitForDom(
    send,
    "document.querySelector('[data-testid=\"board-split\"]')?.dataset.board === 'visible'",
    "tablet board re-expanded",
  );
  await settleFiniteAnimations(send);
  const reopened = await evaluate(send, snapState);
  const paneScrollReopened = await evaluate(send, readPaneScroll);
  if (!(await evaluate(send, focusedToggle))) throw new Error("expanding the tablet board lost keyboard focus");
  await send("Emulation.setTouchEmulationEnabled", { enabled: false });
  await applyViewport(send, { width: 768, height: TABLET_VIEWPORT.height });
  // dragDivider samples the live, settled, hittable separator itself before
  // each press, so this wait only needs the viewport change to have taken.
  await waitForDom(
    send,
    `innerWidth === 768 && document.querySelector('[data-testid="board-column"] [role="separator"]')`,
    "tablet viewport 768 with the board divider mounted",
  );
  const pointer = await evaluate(
    send,
    `({ fine: matchMedia('(pointer: fine)').matches, hoverFine: matchMedia('(hover: hover) and (pointer: fine)').matches, coarse: matchMedia('(any-pointer: coarse)').matches })`,
  );
  const narrowest = await dragDivider(1);
  const wideDrag = await dragDivider(700);
  await evaluate(
    send,
    `document.querySelector('[data-testid="board-column"] [role="separator"]').focus({ preventScroll: true })`,
  );
  await pressKey(send, "Home", "Home", 36);
  const home = await evaluate(send, snapState);
  await pressKey(send, "End", "End", 35);
  await clickControl(send, '[data-testid="topbar"] button[aria-label="Search"]');
  await waitForDom(
    send,
    `document.activeElement?.matches('[role="combobox"][aria-label="Command palette"]')`,
    "Command palette opened from tablet split topbar Search",
  );
  const findQuery = "graph 5";
  await send("Input.insertText", { text: findQuery });
  await waitForDom(
    send,
    `Boolean(document.querySelector('[data-kind="insession"]'))`,
    "In-session result visible in Command palette",
  );
  await clickControl(send, '[data-kind="insession"]');
  await waitForDom(
    send,
    `document.activeElement?.matches('[data-find-bar] input[type="search"]')`,
    "Find query focus at maximum board width",
  );
  await waitForDom(
    send,
    `document.querySelector('[data-find-bar]:not([data-find-status="idle"])')`,
    "Find query result at maximum board width",
  );
  const widest = await evaluate(send, snapState);
  const largerText = [];
  for (const font of ["l", "xl"]) {
    await evaluate(send, `window.configureOverview('light', '${font}')`);
    await waitForFonts(send);
    largerText.push([font, await evaluate(send, snapState)]);
  }
  await evaluate(send, `window.configureOverview('light', 'm')`);
  await pressKey(send, "Escape", "Escape", 27);
  await applyViewport(send, { ...MOBILE_VIEWPORT, width: 400 });
  await waitForDom(
    send,
    `innerWidth === 400 && !document.querySelector('[data-testid="board-split"]')`,
    "400px uses the phone stack without the tablet board",
  );
  await settleFiniteAnimations(send);
  const paneScrollPhone = await evaluate(send, readPaneScroll);
  await checkNotesReadingPosition(send);
  const desktopDivider = '[data-testid="rail"] [data-testid="rail-resize-handle"]';
  const desktopReady = `innerWidth === 1024 && !document.querySelector('[data-stacked-pane-type]') && document.querySelector('${desktopDivider}')`;
  const desktopViewport = { ...TOUCH_DESKTOP_VIEWPORT, width: 1024, height: 768 };
  const desktopMeasure = `(() => {
    const divider = document.querySelector('${desktopDivider}');
    return { width: divider.closest('[data-testid="rail"]').getBoundingClientRect().width,
      max: Number(divider.getAttribute('aria-valuemax')) };
  })()`;
  await applyViewport(send, desktopViewport);
  await waitForDom(send, desktopReady, "1024px uses the docked desktop rail without the tablet board");
  await evaluate(send, `document.querySelector('${desktopDivider}').focus({ preventScroll: true })`);
  await pressKey(send, "End", "End", 35);
  const desktopBefore = await evaluate(send, desktopMeasure);
  await applyViewport(send, { ...TABLET_VIEWPORT, width: 768 });
  await waitForDom(
    send,
    `innerWidth === 768 && document.querySelector('[data-testid="board-column"]')`,
    "narrow tablet restores the board",
  );
  const narrowRestored = await evaluate(send, snapState);
  const roomyViewport = { ...TABLET_VIEWPORT, width: 899 };
  await applyViewport(send, roomyViewport);
  await waitForDom(send, `innerWidth === 899`, "wider tablet viewport");
  await settleFiniteAnimations(send);
  const roomy = await evaluate(send, snapState);
  await applyViewport(send, desktopViewport);
  await waitForDom(send, desktopReady, "desktop restores the docked sidebar");
  const desktopAfter = await evaluate(send, desktopMeasure);
  await evaluate(send, `document.querySelector('${desktopDivider}').focus({ preventScroll: true })`);
  for (let step = 0; step < 4; step++) await pressKey(send, "ArrowLeft", "ArrowLeft", 37);
  const desktopFits = await evaluate(send, desktopMeasure);
  await applyViewport(send, roomyViewport);
  await waitForDom(
    send,
    `innerWidth === 899 && document.querySelector('[data-testid="board-column"]')`,
    "wide tablet restores a fitting desktop width",
  );
  const roomyFits = await evaluate(send, snapState);
  return {
    open,
    scrolledBoard,
    resized,
    collapsed,
    reopened,
    sessionOpen,
    paneScrollCapture,
    paneScrollCollapsed,
    paneScrollReopened,
    paneScrollPhone,
    beforeArrowUp,
    arrowUpRows,
    pointer,
    narrowest,
    home,
    wideDrag,
    widest,
    findQuery,
    largerText,
    desktopBefore,
    narrowRestored,
    roomy,
    desktopAfter,
    desktopFits,
    roomyFits,
  };
}

async function checkNotesReadingPosition(send) {
  const port = "document.querySelector('[data-reading-scroll-host] > *')";
  const notes = "document.querySelector('[data-notes-panel-ref]')";
  // Start at the beginning, then scroll past the initial header. Real wheel
  // input tells the transcript to give up following its initial end.
  await evaluate(send, `${port}.scrollTop = 0`);
  await waitForDom(send, `${port}.scrollTop < 1 && ${notes}?.offsetHeight > 0`, "Notes resting at the beginning");
  const point = await evaluate(
    send,
    `(() => {
    const r = ${port}.getBoundingClientRect();
    return { x: r.x + r.width / 2, y: r.y + r.height / 2 };
  })()`,
  );
  const wheel = (deltaY) => send("Input.dispatchMouseEvent", { type: "mouseWheel", ...point, deltaX: 0, deltaY });
  await wheel(240);
  await waitForDom(send, `${notes}.offsetHeight === 0`, "Notes tucked away while reading");
  await evaluate(
    send,
    `window.__notesAnchor = [...${port}.querySelectorAll('p')].find(p => {
    const y = p.getBoundingClientRect().y;
    return y > innerHeight / 3 && y < innerHeight * 2 / 3;
  })`,
  );
  const geometry = `({ port: ${port}.getBoundingClientRect().y, line: window.__notesAnchor.getBoundingClientRect().y })`;
  const before = await evaluate(send, geometry);
  await wheel(-16);
  await waitForDom(send, `${notes}.offsetHeight > 0`, "Notes revealed on reversal");
  const after = await evaluate(send, geometry);
  if (Math.abs(after.port - before.port) > 1 || Math.abs(after.line - before.line - 16) > 1) {
    throw new Error(`Notes reveal displaced the reader beyond the 16px gesture: ${JSON.stringify({ before, after })}`);
  }
  await evaluate(send, `document.querySelector('[data-testid="topbar"] button[aria-label="Search"]').click()`);
  await waitForDom(
    send,
    `Boolean(document.querySelector('[role="combobox"][aria-label="Command palette"]'))`,
    "Command palette opened from the phone header",
  );
  await pressKey(send, "Escape", "Escape", 27);
  await waitForDom(
    send,
    `!document.querySelector('[role="combobox"][aria-label="Command palette"]')`,
    "Command palette dismissed from the phone header",
  );
  await evaluate(
    send,
    `import('/src/panes/session/find/findRequest.ts').then(({ requestFindInSession }) => requestFindInSession('local:p0-s1'))`,
  );
  const query = "document.querySelector('[data-find-bar] input')";
  await waitForDom(send, query, "Find opened on the phone session");
  const visible = await evaluate(
    send,
    `(() => {
    const input = ${query};
    const r = input.getBoundingClientRect();
    return document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2) === input;
  })()`,
  );
  if (!visible) throw new Error("The returning header covers the Find query");
  await pressKey(send, "Escape", "Escape", 27);
  await waitForDom(send, `!${query}`, "Find dismissed");
}

function assertTabletSplit(result) {
  const failures = [];
  const { open, scrolledBoard, resized, collapsed, reopened } = result;
  const centerY = (box) => (box.top + box.bottom) / 2;
  if (!open.board || !open.topbar || !open.title || !open.toggle) {
    failures.push(`tablet split open missing required nodes: ${JSON.stringify(open)}`);
    return failures;
  }
  {
    const wantPage = open.theme === "dark" ? "rgb(17, 18, 20)" : "rgb(246, 247, 249)";
    const wantEdge = open.theme === "dark" ? "rgb(51, 56, 66)" : "rgb(213, 217, 224)";
    if (open.boardStyle?.background !== wantPage) {
      failures.push(`tablet board ground ${open.boardStyle?.background}, want page ground ${wantPage} (${open.theme})`);
    }
    if (open.boardStyle.borderRightWidth !== "1px" || open.boardStyle.borderRightColor !== wantEdge) {
      failures.push(
        `tablet board hairline ${open.boardStyle.borderRightWidth} ${open.boardStyle.borderRightColor}, want 1px ${wantEdge} (${open.theme})`,
      );
    }
    if (open.boardStyle.boxShadow === "none") {
      failures.push(`tablet board casts no shadow, want the --shadow-rail cast (${open.theme})`);
    }
  }
  if (Math.abs(open.board.top) > 1 || Math.abs(open.board.bottom - TABLET_VIEWPORT.height) > 1) {
    failures.push(`tablet board does not span full height from y=0: ${JSON.stringify(open.board)}`);
  }
  if (!open.topbarInPane || open.topbar.left < open.board.right - 1 || Math.abs(open.topbar.top - open.board.top) > 1) {
    failures.push(
      `tablet topbar is not beside board at y=0: board=${JSON.stringify(open.board)} topbar=${JSON.stringify(open.topbar)}`,
    );
  }
  if (open.title.left < open.board.right - 1 || open.title.right > open.pane.right + 1 || open.title.width <= 0) {
    failures.push(
      `tablet title is not beside board: board=${JSON.stringify(open.board)} title=${JSON.stringify(open.title)}`,
    );
  }
  if (open.toggleCount !== 1 || !open.toggleInBoard || !open.toggleInBrand || open.toggleInTopbar) {
    failures.push(
      `tablet open toggle must sit inside rail brand only: ${JSON.stringify({ count: open.toggleCount, inBoard: open.toggleInBoard, inBrand: open.toggleInBrand, inTopbar: open.toggleInTopbar })}`,
    );
  }
  if (open.search !== null) {
    failures.push(`tablet board header rendered duplicate rail-search button: ${JSON.stringify(open.search)}`);
  }
  if (
    open.settings.right > open.toggle.left + 0.5 ||
    open.toggle.right > open.board.right + 0.5 ||
    Math.abs(centerY(open.settings) - centerY(open.toggle)) > 1.5
  ) {
    failures.push(
      `tablet open toggle misaligned or overlapping board header: settings=${JSON.stringify(open.settings)} toggle=${JSON.stringify(open.toggle)} board=${JSON.stringify(open.board)}`,
    );
  }
  if (!open.settingsHit || !open.filterHit || !open.toggleHit) {
    failures.push(
      `tablet open header control failed hit-test: ${JSON.stringify({ settings: open.settingsHit, filter: open.filterHit, toggle: open.toggleHit })}`,
    );
  }
  if (open.toggle.width < 44 || open.toggle.height < 44) {
    failures.push(`tablet toggle below 44px touch floor: ${JSON.stringify(open.toggle)}`);
  }
  if (
    !open.resizeHandle ||
    Math.abs(open.resizeHandle.right - open.board.right) > 2 ||
    open.resizeHandle.left < open.board.right - 20 ||
    !open.resizeHandleHit
  ) {
    failures.push(
      `tablet divider resize handle not hit-testable at board seam: board=${JSON.stringify(open.board)} handle=${JSON.stringify(open.resizeHandle)} hit=${open.resizeHandleHit}`,
    );
  }
  if (
    !scrolledBoard?.scrolled ||
    scrolledBoard.brandTop === null ||
    Math.abs(scrolledBoard.brandTop - open.brand.top) > 1 ||
    !scrolledBoard.toggleHit
  ) {
    failures.push(
      `tablet board header did not stay sticky on scroll: openBrand=${JSON.stringify(open.brand)} scrolled=${JSON.stringify(scrolledBoard)}`,
    );
  }
  if (scrolledBoard?.handleTop !== null && Math.abs(scrolledBoard.handleTop - open.resizeHandle.top) > 1) {
    failures.push(
      `tablet resize handle scrolled off seam top: open=${open.resizeHandle.top} scrolled=${scrolledBoard.handleTop}`,
    );
  }
  if (!resized?.board || resized.board.width <= open.board.width + 20 || !resized.toggleInBrand || !resized.toggleHit) {
    failures.push(
      `tablet divider drag did not widen board cleanly: before=${open.board.width} after=${resized?.board?.width}`,
    );
  }
  if (
    collapsed.board !== null ||
    collapsed.dataBoard !== "collapsed" ||
    collapsed.toggleCount !== 1 ||
    !collapsed.toggleInTopbar
  ) {
    failures.push(`tablet collapsed toggle must move into topbar leading edge: ${JSON.stringify(collapsed)}`);
  }
  const tabletMarkError = markDriftError("tablet collapsed Evener mark", collapsed.topbarMark, open.railMark, {
    anchorLeft: MARK_ANCHOR_LEFT,
  });
  if (tabletMarkError) failures.push(tabletMarkError);
  if (
    !collapsed.toggle ||
    !collapsed.topbarMark ||
    collapsed.toggle.left < collapsed.topbarMark.right - 0.5 ||
    collapsed.toggle.left > collapsed.topbarMark.right + 12 ||
    collapsed.toggle.right > collapsed.title.left + 0.5 ||
    !collapsed.toggleHit ||
    collapsed.title.height <= 0
  ) {
    failures.push(
      `tablet collapsed toggle overlaps or escapes leading conversation edge: ${JSON.stringify({ mark: collapsed.topbarMark, toggle: collapsed.toggle, title: collapsed.title, toggleHit: collapsed.toggleHit })}`,
    );
  }
  if (open.toggleExpanded !== "true" || collapsed.toggleExpanded !== "false" || reopened.toggleExpanded !== "true") {
    failures.push("tablet sidebar toggle does not report the open, collapsed and reopened states");
  }
  if (!reopened.board || reopened.dataBoard !== "visible" || !reopened.toggleInBrand || !reopened.toggleHit) {
    failures.push(`tablet re-expanded board did not return toggle to board header: ${JSON.stringify(reopened)}`);
  } else if (Math.abs(reopened.board.width - open.board.width) > 1) {
    failures.push(
      `tablet divider reset did not restore the initial width: ${reopened.board.width} vs ${open.board.width}`,
    );
  }
  if (
    !result.sessionOpen?.topbarInPane ||
    !result.sessionOpen.overview ||
    !result.sessionOpen.trailing ||
    !result.sessionOpen.overviewHit ||
    result.sessionOpen.topbar.left < result.sessionOpen.board.right - 1 ||
    result.sessionOpen.overview.right > result.sessionOpen.pane.right + 0.5 ||
    result.sessionOpen.overview.right > result.sessionOpen.trailing.right + 0.5
  ) {
    failures.push(`tablet session pane topbar/overview geometry failed: ${JSON.stringify(result.sessionOpen)}`);
  }
  const { paneScrollCapture, paneScrollCollapsed, paneScrollReopened, paneScrollPhone } = result;
  if (!paneScrollCapture || paneScrollCapture.scrollTop <= 0) {
    failures.push(`tablet session pane did not scroll before layout changes: ${JSON.stringify(paneScrollCapture)}`);
  }
  for (const [phase, sample] of [
    ["collapsed", paneScrollCollapsed],
    ["reopened", paneScrollReopened],
    ["phone", paneScrollPhone],
  ]) {
    if (!sample?.sameNode || sample.scrollTop === null || sample.scrollTop <= 0) {
      failures.push(
        `tablet ${phase} remounted the active session scroller or lost its reading position: ${JSON.stringify({ capture: paneScrollCapture, sample })}`,
      );
    }
  }
  const { beforeArrowUp, arrowUpRows, narrowest, widest, pointer, findQuery } = result;
  if (
    !beforeArrowUp.hit ||
    !arrowUpRows.length ||
    arrowUpRows.some((row, i) => row.index !== beforeArrowUp.index - i - 1 || !row.hit || row.coveredByHeader)
  ) {
    failures.push(
      `tablet ArrowUp focus is not visible around the board header: ${JSON.stringify({ beforeArrowUp, arrowUpRows })}`,
    );
  }
  for (const [label, sample, edge] of [
    ["minimum drag", narrowest, "min"],
    ["Home", result.home, "min"],
    ["maximum drag", result.wideDrag, "max"],
    ["End", widest, "max"],
  ]) {
    if (sample.board.width !== sample.range?.[edge] || sample.range.now !== sample.range[edge]) {
      failures.push(
        `tablet divider ${label} did not reach the advertised limit: ${JSON.stringify({ range: sample.range, width: sample.board.width })}`,
      );
    }
  }
  if (
    pointer.coarse ||
    (pointer.hoverFine ? narrowest.search === null || !narrowest.searchHit : narrowest.search !== null) ||
    !narrowest.settingsHit ||
    !narrowest.filterHit ||
    !narrowest.toggleHit ||
    narrowest.toggle?.right > narrowest.board.right
  ) {
    failures.push(
      `tablet minimum divider hides a header control: ${JSON.stringify({ pointer, board: narrowest.board, search: narrowest.search, searchHit: narrowest.searchHit, toggle: narrowest.toggle, toggleHit: narrowest.toggleHit, filterHit: narrowest.filterHit })}`,
    );
  }
  for (const [font, sample] of [["m", widest], ...result.largerText]) {
    const { board, pane, range, find } = sample;
    if (
      board.width !== range?.max ||
      !find?.focused ||
      !find.hit ||
      find.value !== findQuery ||
      find.editableWidth < find.queryWidth + find.clearAllowance
    ) {
      failures.push(
        `tablet maximum divider starves the focused Find query at font ${font}: ${JSON.stringify({ board, pane, range, find })}`,
      );
    }
  }
  const { desktopBefore, narrowRestored, roomy, desktopAfter, desktopFits, roomyFits } = result;
  if (
    desktopBefore.width !== desktopBefore.max ||
    narrowRestored.board.width !== widest.board.width ||
    roomy.pane.width !== narrowRestored.pane.width ||
    desktopAfter.width !== desktopBefore.width ||
    desktopFits.width >= roomy.range.max ||
    roomyFits.board.width !== desktopFits.width
  ) {
    failures.push(
      `tablet did not show the usable part of the saved desktop width: ${JSON.stringify({
        desktopBefore,
        narrow: narrowRestored.board.width,
        roomy: roomy.board.width,
        desktopAfter,
        desktopFits,
        roomyFits: roomyFits.board.width,
      })}`,
    );
  }
  for (const [label, sample] of [
    ["open", open],
    ["collapsed", collapsed],
  ]) {
    if (
      sample.document.scrollWidth > TABLET_VIEWPORT.width + 1 ||
      sample.document.scrollHeight > TABLET_VIEWPORT.height + 1
    ) {
      failures.push(`tablet ${label} document overflow: ${JSON.stringify(sample.document)}`);
    }
  }
  return failures;
}

const OVERVIEW_VIEWPORTS = [VIEWPORT, MOBILE_VIEWPORT, { width: 320, height: 844, mobile: true, touch: true }];
const OVERVIEW_THEMES = ["light", "dark"];
const OVERVIEW = '[data-testid="activity-sidebar"][aria-label="Overview"]';
const OVERVIEW_CHIP_HOST = "[data-overview-chip]";
const OVERVIEW_CHIP = `${OVERVIEW_CHIP_HOST} [data-overview-toggle]`;
const OVERVIEW_SELECTED_TAB = '[role="tab"][aria-selected="true"]';
const overviewTabSelector = (labelFilter) => `${OVERVIEW} [role="tab"]${labelFilter}`;
// The Overview sweep's tall task list renders this many live rows (40-row
// fixture, every fourth settled into the collapsed fold). The wait gate and
// the fixture-sanity assert below share it, so resizing the fixture cannot
// desync them into an unexplained wait timeout.
const TALL_TASK_ROWS = 30;
const RAIL_ACTION = '[data-session-actions-ref="local:p0-s0"]:not([data-pane-id])';
const LONG_VALUES = [
  `anthropic/${"modelidentifier".repeat(12)}`,
  "sessionidentifier".repeat(12),
  `feature/${"branchidentifier".repeat(12)}`,
  `/work/${"directorysegment".repeat(12)}/session`,
];
const LONG_LINK_URL = `https://artifacts.example.test/p/${"linksegment".repeat(8)}/final-suffix`;

const MARK_ANCHOR_LEFT = 16;

function readSelectorRect(send, selector) {
  return evaluate(
    send,
    `(() => {
      const r = document.querySelector(${JSON.stringify(selector)})?.getBoundingClientRect();
      return r ? { left: r.left, top: r.top, right: r.right, bottom: r.bottom } : null;
    })()`,
  );
}

function markDriftError(label, actual, baseline, { anchorLeft = null } = {}) {
  if (
    !actual ||
    !baseline ||
    (anchorLeft !== null && Math.abs(actual.left - anchorLeft) > 1) ||
    Math.abs(actual.left - baseline.left) > 1 ||
    Math.abs(actual.top - baseline.top) > 1
  ) {
    return `${label} (${JSON.stringify(actual)}) drifted from baseline (${JSON.stringify(baseline)})`;
  }
  return null;
}

async function waitForDom(send, expression, label) {
  // Presence predicates can return DOM nodes, which must not cross CDP by value.
  return waitForValue(send, `Boolean(${expression})`, label);
}

async function waitForValue(send, expression, label) {
  return evaluate(
    send,
    `(async () => {
    const deadline = performance.now() + 15000;
    let value;
    while (!(value = (${expression}))) {
      if (performance.now() > deadline) throw new Error(${JSON.stringify(label)} + ': ' + document.body.innerText.slice(-1500));
      await new Promise(resolve => requestAnimationFrame(resolve));
    }
    return value;
  })()`,
  );
}

// The guard's settle signal for animated surfaces (the menu popup fades out
// through usePresence): the browser's own animation-finished promises, never a
// fixed sleep.
async function settleFiniteAnimations(send) {
  await evaluate(
    send,
    `(async () => {
    const deadline = performance.now() + 15000;
    for (;;) {
      await new Promise(resolve => requestAnimationFrame(resolve));
      const animations = document.getAnimations().filter(a =>
        a.effect.getTiming().iterations !== Infinity && a.playState !== 'finished');
      if (!animations.length) return;
      const results = await Promise.allSettled(animations.map(a => a.finished));
      for (const result of results) {
        if (result.status === 'rejected' && result.reason?.name !== 'AbortError') throw result.reason;
      }
      if (performance.now() > deadline) throw new Error('finite animations did not settle');
    }
  })()`,
  );
}

async function settleOverview(send) {
  await waitForFonts(send);
  await settleFiniteAnimations(send);
  await waitForDom(
    send,
    `(() => {
    const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
    if (!aside) return true;
    const box = aside.getBoundingClientRect();
    // A sliding Overview that overflows the page gives Linux Chrome classic
    // scrollbars, which can outlive the slide and later vanish under a press.
    const page = document.documentElement;
    if (page.scrollWidth > innerWidth + 1 || page.scrollHeight > innerHeight + 1) {
      throw new Error('Overview entrance overflows the page: ' + JSON.stringify({
        scrollWidth: page.scrollWidth, scrollHeight: page.scrollHeight, aside: box.toJSON() }));
    }
    return box.right <= innerWidth + 1 && box.left >= -1;
  })()`,
    "Overview finishes its entrance",
  );
}

async function waitForOverviewOpen(send, label) {
  await waitForDom(send, `document.querySelector(${JSON.stringify(OVERVIEW)})`, label);
  await settleOverview(send);
}

async function waitForShowChipFocus(send) {
  await waitForDom(
    send,
    `document.activeElement === document.querySelector(${JSON.stringify(OVERVIEW_CHIP)})`,
    "desktop Overview returns focus to the Show chip",
  );
}

export async function clickControl(send, selector) {
  await waitForDom(send, `document.querySelector(${JSON.stringify(selector)})`, `mounted control ${selector}`);
  let point = await evaluate(
    send,
    `(async () => {
    const marker = document.querySelector(${JSON.stringify(selector)});
    const element = marker?.closest('button') ?? marker;
    if (!element) throw new Error('missing control: ' + ${JSON.stringify(selector)} + ' ' + JSON.stringify({
      state: window.overviewGuardState(),
      markers: Array.from(document.querySelectorAll('[data-session-actions-ref]'), e => e.outerHTML)
    }));
    element.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    await new Promise(resolve => requestAnimationFrame(resolve));
    const box = element.getBoundingClientRect();
    if (!box.width || !box.height) throw new Error('hidden control: ' + ${JSON.stringify(selector)});
    return { x: box.left + box.width / 2, y: box.top + box.height / 2 };
  })()`,
  );
  await send("Input.dispatchMouseEvent", { type: "mouseMoved", ...point });
  try {
    point = await waitForValue(
      send,
      `(() => {
      const marker = document.querySelector(${JSON.stringify(selector)});
      const element = marker?.closest('button') ?? marker;
      if (!element || getComputedStyle(element).visibility !== 'visible') return false;
      const box = element.getBoundingClientRect();
      const current = { x: box.left + box.width / 2, y: box.top + box.height / 2 };
      return box.width && box.height && element.contains(document.elementFromPoint(current.x, current.y)) && current;
    })()`,
      `hit-testable control ${selector}`,
    );
  } catch (error) {
    const witness = await evaluate(
      send,
      `(() => {
      const marker = document.querySelector(${JSON.stringify(selector)});
      const element = marker?.closest('button') ?? marker;
      const box = element?.getBoundingClientRect();
      return { point: ${JSON.stringify(point)}, box: box?.toJSON(),
        hit: document.elementFromPoint(${point.x}, ${point.y})?.outerHTML.slice(0, 500),
        currentHit: box && document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2)?.outerHTML.slice(0, 500),
        visibility: element && getComputedStyle(element).visibility, state: window.overviewGuardState() };
    })()`,
    );
    throw new Error(`${error.message} witness: ${JSON.stringify(witness)}`);
  }
  await send("Input.dispatchMouseEvent", { type: "mousePressed", ...point, button: "left", clickCount: 1 });
  await send("Input.dispatchMouseEvent", { type: "mouseReleased", ...point, button: "left", clickCount: 1 });
}

async function pressKey(send, key, code, keyCode, modifiers = 0) {
  for (const type of ["keyDown", "keyUp"]) {
    await send("Input.dispatchKeyEvent", {
      type,
      key,
      code,
      windowsVirtualKeyCode: keyCode,
      modifiers,
      ...(type === "keyDown" && key === "Enter" && modifiers === 0 ? { text: "\r" } : {}),
    });
  }
}

async function chooseOverviewMenu(send, selector) {
  await clickControl(send, selector);
  await waitForDom(
    send,
    `Array.from(document.querySelectorAll('[role="menuitem"]')).some(e => e.textContent.includes('Overview'))`,
    "Overview menu item",
  );
  await evaluate(
    send,
    `(() => {
    document.querySelector('[data-overview-guard-item]')?.removeAttribute('data-overview-guard-item');
    const item = Array.from(document.querySelectorAll('[role="menuitem"]')).find(e => e.textContent.includes('Overview'));
    item.dataset.overviewGuardItem = '';
  })()`,
  );
  await clickControl(send, "[data-overview-guard-item]");
  await waitForOverviewOpen(send, "opened Overview");
}

async function openDesktopOverview(send) {
  await clickControl(send, OVERVIEW_CHIP);
  await waitForOverviewOpen(send, "opened desktop Overview");
}

async function openPhoneOverview(send, selector, measure = false) {
  let headerFind;
  if (measure) {
    await waitForDom(send, `document.querySelector(${JSON.stringify(selector)})`, "mounted phone Overview trigger");
    headerFind = await evaluate(
      send,
      `(() => {
      const find = document.querySelector('[data-testid="topbar"] button[aria-label="Search"]');
      const overview = document.querySelector(${JSON.stringify(selector)})?.closest('button');
      if (!find || !overview) return { present: false };
      const tapMin = parseFloat(getComputedStyle(overview).getPropertyValue('--tap-min'));
      const findBox = find.getBoundingClientRect();
      const overviewBox = overview.getBoundingClientRect();
      const hit = (box, el) => el.contains(document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2));
      const fits = (box, el) =>
        box.width >= tapMin - 1 && box.height >= tapMin - 1 && box.left >= -1 && box.right <= innerWidth + 1 && hit(box, el);
      return {
        present: true,
        tapMin,
        findFits: fits(findBox, find),
        overviewFits: fits(overviewBox, overview),
        findBox: findBox.toJSON(),
        overviewBox: overviewBox.toJSON(),
      };
    })()`,
    );
    if (!headerFind.present || !headerFind.findFits || !headerFind.overviewFits) {
      throw new Error(`phone session header misses Find/Overview tap geometry: ${JSON.stringify(headerFind)}`);
    }
    await evaluate(
      send,
      `document.querySelector(${JSON.stringify(selector)}).closest('button').focus({ preventScroll: true })`,
    );
    await pressKey(send, "Enter", "Enter", 13);
  } else {
    await clickControl(send, selector);
  }
  await waitForOverviewOpen(send, "opened pane Overview");
  let inspection;
  if (measure) {
    inspection = await evaluate(
      send,
      `(() => {
      const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
      const rect = aside.getBoundingClientRect();
      const active = document.activeElement;
      const focus = active.getBoundingClientRect();
      const hit = document.elementFromPoint(focus.left + focus.width / 2, focus.top + focus.height / 2);
      const initialFocus = {
        visible: aside.contains(active) && active.matches(':focus-visible') && active.contains(hit),
        box: focus.toJSON(),
        aside: rect.toJSON(),
      };
      const tapMin = parseFloat(getComputedStyle(aside).getPropertyValue('--tap-min'));
      const tabs = [...aside.querySelectorAll('[role="tablist"] [role="tab"]')].map(element => {
        const box = element.getBoundingClientRect();
        const labelNode = element.firstElementChild?.firstElementChild ?? element.firstElementChild;
        return {
          label: labelNode?.textContent?.trim() ?? element.textContent?.trim() ?? '',
          selected: element.getAttribute('aria-selected') === 'true',
          fits: box.height >= tapMin - 1 && box.width >= tapMin - 1,
        };
      });
      return {
        headerFind: ${JSON.stringify(headerFind)},
        initialFocus,
        tabs,
        fits: rect.left >= -1 && rect.right <= innerWidth + 1 && rect.top >= -1 && rect.bottom <= innerHeight + 1,
      };
    })()`,
    );
    if (!inspection.initialFocus.visible) {
      throw new Error(`phone Overview starts with clipped keyboard focus: ${JSON.stringify(inspection.initialFocus)}`);
    }
    if (
      !inspection.fits ||
      JSON.stringify(inspection.tabs.map((tab) => tab.label)) !==
        JSON.stringify(["About", "Links", "Agents", "Jobs", "Watches", "Tasks"]) ||
      inspection.tabs.some((tab) => !tab.fits) ||
      !inspection.tabs[0]?.selected
    ) {
      throw new Error(`phone Overview misses its underline tablist geometry: ${JSON.stringify(inspection)}`);
    }
  }
  return inspection;
}

async function openRailOverview(send) {
  const visible = await evaluate(
    send,
    `(() => {
    const marker = document.querySelector(${JSON.stringify(RAIL_ACTION)});
    const button = marker?.closest('button');
    return { found: !!marker, width: button?.getBoundingClientRect().width,
      visibility: button && getComputedStyle(button).visibility,
      refs: Array.from(document.querySelectorAll('[data-session-actions-ref]')).slice(0, 3).map(e => e.outerHTML) };
  })()`,
  );
  console.log(`Overview rail trigger: ${JSON.stringify(visible)}`);
  if (!visible.width) await clickControl(send, 'button[aria-label="Sessions"]');
  await settleOverview(send);
  await chooseOverviewMenu(send, RAIL_ACTION);
  await waitForDom(
    send,
    `document.querySelector('[data-session-actions-ref="local:p0-s0"][data-pane-id]')`,
    "hydrated receiving Session",
  );
  await settleOverview(send);
  await clickControl(send, overviewTabSelector('[aria-label="About"]'));
  await waitForDom(
    send,
    `window.overviewGuardState().overview.tab === 'about' && document.querySelector(${JSON.stringify(OVERVIEW)})?.textContent.includes(${JSON.stringify(LONG_VALUES[1])})`,
    "hydrated About",
  );
  await settleOverview(send);
}

// Every text rect is compared with every inline clipping ancestor. Selection
// alone can include invisible text and document overflow alone misses ellipsis.
function fullTextMeasurement(element, expected) {
  if (!element) return { missing: true, expected };
  element.scrollIntoView({ block: "nearest", inline: "nearest" });
  const range = document.createRange();
  range.selectNodeContents(element);
  const textRects = Array.from(range.getClientRects(), (r) => ({
    left: r.left,
    right: r.right,
    top: r.top,
    bottom: r.bottom,
  }));
  const clips = [];
  const scrollContainers = [];
  const unselectable = [];
  for (let node = element; node; node = node.parentElement) {
    const style = getComputedStyle(node);
    const box = node.getBoundingClientRect();
    if (style.userSelect === "none") unselectable.push(node.tagName);
    if (
      ["hidden", "clip"].includes(style.overflowX) &&
      textRects.some((r) => r.left < box.left - 1 || r.right > box.right + 1)
    ) {
      clips.push({ tag: node.tagName, class: node.className, left: box.left, right: box.right });
    }
    if (["auto", "scroll"].includes(style.overflowX) && node.scrollWidth > node.clientWidth + 1) {
      const previous = node.scrollLeft;
      node.scrollLeft = node.scrollWidth;
      scrollContainers.push({
        clientWidth: node.clientWidth,
        scrollWidth: node.scrollWidth,
        reachable: node.scrollLeft,
      });
      node.scrollLeft = previous;
    }
  }
  const selection = window.getSelection();
  selection.removeAllRanges();
  selection.addRange(range);
  const selectable = selection.toString() === expected;
  selection.removeAllRanges();
  const surface = element.closest('[data-testid="activity-sidebar"]').getBoundingClientRect();
  const inlineOverflow = textRects.some((r) => r.left < surface.left - 1 || r.right > surface.right + 1);
  return {
    fullText: element.textContent === expected,
    selectable,
    clips,
    scrollContainers,
    unselectable,
    textRects,
    inlineOverflow,
  };
}

async function measureOverview(send) {
  return evaluate(
    send,
    `(async () => {
    const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
    if (!aside) throw new Error('Overview never rendered');
    const measure = ${fullTextMeasurement.toString()};
    const box = element => {
      const r = element.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
    };
    const mobile = matchMedia('(max-width: 899px)').matches;
    const tablist = aside.querySelector('[role="tablist"]');
    const tablistScrollsX = Boolean(tablist && tablist.scrollWidth > tablist.clientWidth + 1);
    const tabElements = Array.from(aside.querySelectorAll('[role="tab"]'));
    // Capture resting boxes before fullTextMeasurement calls scrollIntoView.
    const initialTabBoxes = tabElements.map(box);
    // A category is a label plus optional detail in the shared underline
    // tablist; each piece must show its whole text.
    const categories = tabElements.map((element, index) => {
      const lines = Array.from(element.firstElementChild?.children ?? element.children);
      return {
        text: lines.map(line => line.textContent).join('\\n'),
        checked: element.getAttribute('aria-selected'),
        box: initialTabBoxes[index],
        label: measure(lines[0], lines[0]?.textContent),
        detail: lines[1] ? measure(lines[1], lines[1].textContent) : null,
      };
    });
    const values = ${JSON.stringify(LONG_VALUES)}.map(expected => {
      const element = Array.from(aside.querySelectorAll('*')).find(e => e.textContent === expected &&
        !Array.from(e.children).some(child => child.textContent === expected));
      return measure(element, expected);
    });
    const close = aside.querySelector('button[aria-label="Hide Overview"]');
    const head = close?.parentElement ?? null;
    const scope = close?.nextElementSibling ?? null;
    const paneHeader = mobile
      ? null
      : Array.from(document.querySelectorAll('[data-pane-scaffold^="session:"]'))
          .find(e => !e.closest('[data-pane-footer-fixture]'))
          ?.previousElementSibling ?? null;
    const asideStyle = getComputedStyle(aside);
    const resizeHandle = aside.querySelector('[data-testid="overview-resize-handle"]');
    const surface = mobile ? null : Array.from(document.querySelectorAll('[data-testid="statusbar"]'))
      .find(e => !e.closest('[data-pane-footer-fixture]')) ?? null;
    const chips = surface ? Array.from(surface.querySelectorAll('[data-activity-tab]')) : [];
    return {
      theme: document.documentElement.dataset.theme, font: document.body.dataset.fontSize,
      sidebar: box(aside),
      sidebarStyle: {
        background: asideStyle.backgroundColor,
        borderLeftWidth: asideStyle.borderLeftWidth,
        borderLeftColor: asideStyle.borderLeftColor,
        boxShadow: asideStyle.boxShadow,
      },
      tablistScrollsX, categories, values,
      close: close && box(close),
      head: head && box(head),
      scope: scope && box(scope),
      paneHeader: paneHeader && box(paneHeader),
      resizeHandle: resizeHandle ? {
        role: resizeHandle.getAttribute('role'),
        min: Number(resizeHandle.getAttribute('aria-valuemin')),
        max: Number(resizeHandle.getAttribute('aria-valuemax')),
        now: Number(resizeHandle.getAttribute('aria-valuenow')),
        box: box(resizeHandle),
      } : null,
      tapMin: parseFloat(getComputedStyle(aside).getPropertyValue('--tap-min')),
      footerTabs: surface ? [chips.map(button => button.dataset.activityTab)] : [],
      document: { width: document.documentElement.scrollWidth, height: document.documentElement.scrollHeight },
      errors: window.__shellGuardErrors || [], state: window.overviewGuardState()
    };
  })()`,
  );
}

// Shared into the page evals below via .toString(), like fullTextMeasurement:
// every scroll container under the Overview, in document order. The viewport
// finders below want ActivityViewport's own body div - the first DIV in the
// list; a non-div scroller can sit earlier (the breadcrumb strip's
// overflow-x hidden pairs its overflow-y to computed auto), so they must keep
// the tagName filter, while the pre-screenshot reset walks the whole list.
function overviewScrollContainers(root) {
  return Array.from(root.querySelectorAll("*")).filter((el) =>
    ["auto", "scroll"].includes(getComputedStyle(el).overflowY),
  );
}

// The Tasks tab over a list taller than the viewport (the harness's
// evener/tasks/list fixture answers with 40 rows): the same page-height
// contract the rail scenario asserts, extended to the Overview's own tab
// bodies. The tab's scroll container must own the tall list, and the
// document must not grow: a tall task list scrolling the whole page frame
// is the bug this step exists to catch.
async function measureOverviewTasks(send) {
  await clickControl(send, overviewTabSelector('[aria-label^="Tasks"]'));
  await waitForDom(
    send,
    `document.querySelectorAll('[data-testid="task-row"]').length >= ${TALL_TASK_ROWS}`,
    "the Overview's tall task list rendered",
  );
  await settleOverview(send);
  return evaluate(
    send,
    `(() => {
    const overviewScrollContainers = ${overviewScrollContainers.toString()};
    const de = document.documentElement;
    const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
    const scroller = overviewScrollContainers(aside).find((el) => el.tagName === "DIV");
    const rows = document.querySelectorAll('[data-testid="task-row"]').length;
    const settled = document.querySelector('[data-testid="task-settled-group"]');
    const summary = settled?.querySelector(':scope > summary') ?? null;
    const label = summary?.querySelector('[data-testid="task-settled-group-summary"]') ?? null;
    const content = summary?.firstElementChild ?? null;
    const chevron = content?.querySelector('svg') ?? null;
    const center = (el) => {
      const box = el.getBoundingClientRect();
      return box.top + box.height / 2;
    };
    return {
      rows,
      settled:
        content && label && chevron
          ? {
              display: getComputedStyle(content).display,
              labelCenter: center(label),
              chevronCenter: center(chevron),
            }
          : null,
      scroller: scroller && {
        clientHeight: scroller.clientHeight,
        scrollHeight: scroller.scrollHeight,
        scrollTop: scroller.scrollTop,
      },
      document: { height: de.scrollHeight, width: de.scrollWidth },
    };
  })()`,
  );
}

function assertOverviewTasks(result, viewport) {
  const failures = [];
  // Fixture sanity: the tall list really rendered, so "no page overflow" is
  // a measurement of the loaded tab, not of an empty one that never fetched.
  if (result.rows < TALL_TASK_ROWS) {
    failures.push(`expected a tall task list in the Overview, found ${result.rows} rows`);
  }
  if (!result.settled) {
    failures.push("the completed-tasks disclosure has no measurable content row");
  } else {
    if (result.settled.display !== "flex") {
      failures.push(`the completed-tasks content row is ${result.settled.display}, not a flex row`);
    }
    if (Math.abs(result.settled.labelCenter - result.settled.chevronCenter) > 1) {
      failures.push(
        `the completed-tasks chevron is ${Math.abs(result.settled.labelCenter - result.settled.chevronCenter).toFixed(1)}px off its label center`,
      );
    }
  }
  // The list must actually overflow the tab, so the document check below is
  // a real measurement: a list shorter than the viewport would make it vacuous.
  if (!result.scroller || result.scroller.scrollHeight <= result.scroller.clientHeight + 1) {
    failures.push(`the Overview tab body is not scrolling its task list: ${JSON.stringify(result.scroller)}`);
  }
  if (result.document.height > viewport.height + 1) {
    failures.push(
      `the task list set the page's height: document ${result.document.height}px in a ${viewport.height}px viewport - ` +
        "the Overview's tab scroller, not the page frame, must own the tall list",
    );
  }
  if (result.document.width > viewport.width + 1) {
    failures.push(
      `the task list set the page's width: document ${result.document.width}px in a ${viewport.width}px viewport`,
    );
  }
  return failures;
}

function assertOverview(result, viewport, theme) {
  const failures = [];
  const labels = ["About", "Links\n1", "Agents\n100/100", "Jobs\n100/100", "Watches\n100/100", "Tasks\n100/100"];
  if (result.theme !== theme || result.font !== "xl") failures.push("XL/theme preferences did not apply");
  if (!viewport.mobile && Math.abs(result.sidebar.width - 320) > 1)
    failures.push(`desktop sidebar width ${result.sidebar.width}`);
  {
    const wantPage = theme === "dark" ? "rgb(17, 18, 20)" : "rgb(246, 247, 249)";
    const wantEdge = theme === "dark" ? "rgb(51, 56, 66)" : "rgb(213, 217, 224)";
    if (result.sidebarStyle.background !== wantPage)
      failures.push(`overview ground ${result.sidebarStyle.background}, want page ground ${wantPage} (${theme})`);
    if (
      result.sidebarStyle.borderLeftWidth !== (viewport.mobile ? "0px" : "1px") ||
      (!viewport.mobile && result.sidebarStyle.borderLeftColor !== wantEdge)
    )
      failures.push(
        `overview hairline ${result.sidebarStyle.borderLeftWidth} ${result.sidebarStyle.borderLeftColor} (${theme}, mobile=${viewport.mobile})`,
      );
    if ((result.sidebarStyle.boxShadow === "none") === !viewport.mobile)
      failures.push(`overview shadow ${result.sidebarStyle.boxShadow} (${theme}, mobile=${viewport.mobile})`);
  }
  if (result.sidebar.left < -1 || result.sidebar.right > viewport.width + 1) failures.push("sidebar escapes viewport");
  if (
    !result.close ||
    result.close.left < -1 ||
    result.close.right > viewport.width + 1 ||
    result.close.top < -1 ||
    result.close.bottom > viewport.height + 1
  )
    failures.push(`close control escapes viewport: ${JSON.stringify(result.close)}`);
  if (!viewport.mobile && result.close) {
    const innerSeamOffset = result.close.left - result.sidebar.left;
    const beforeScope =
      !result.scope || (result.close.left < result.scope.left && result.close.right <= result.scope.left + 0.5);
    if (innerSeamOffset < 0 || innerSeamOffset > 24 || !beforeScope) {
      failures.push(
        `desktop Hide Overview must sit at Overview's left inner seam before scope crumbs: sidebar=${JSON.stringify(result.sidebar)} close=${JSON.stringify(result.close)} scope=${JSON.stringify(result.scope)}`,
      );
    }
    if (!result.head || !result.paneHeader || Math.abs(result.head.bottom - result.paneHeader.bottom) > 2) {
      failures.push(
        `desktop Overview header border must align with PaneScaffold header border within 2px: head=${JSON.stringify(result.head)} paneHeader=${JSON.stringify(result.paneHeader)}`,
      );
    }
  }
  // Desktop activity retains its own pane footer. The trusted phone path
  // measures those rows at their replacement owner, the inspection sheet.
  if (
    !viewport.mobile &&
    (result.footerTabs.length !== 1 ||
      JSON.stringify(result.footerTabs[0]) !== JSON.stringify(["agents", "jobs", "watches", "tasks"]))
  )
    failures.push(`actual pane footer identities ${JSON.stringify(result.footerTabs)}`);
  if (JSON.stringify(result.categories.map((c) => c.text)) !== JSON.stringify(labels))
    failures.push(`categories/counts ${JSON.stringify(result.categories.map((c) => c.text))}`);
  if (
    result.categories
      .filter((c) => c.checked === "true")
      .map((c) => c.text)
      .join() !== "About"
  )
    failures.push("About is not exclusively selected");
  if (!viewport.mobile) {
    if (!result.resizeHandle || result.resizeHandle.role !== "separator") {
      failures.push(`desktop Overview missing resize handle: ${JSON.stringify(result.resizeHandle)}`);
    } else if (result.resizeHandle.min !== 280 || result.resizeHandle.max !== 640 || result.resizeHandle.now !== 320) {
      failures.push(`desktop Overview resize handle bounds unexpected: ${JSON.stringify(result.resizeHandle)}`);
    }
  } else if (result.resizeHandle !== null) {
    failures.push(`mobile Overview unexpectedly rendered a resize handle: ${JSON.stringify(result.resizeHandle)}`);
  }
  const firstTabTop = result.categories[0]?.box.top;
  for (const category of result.categories) {
    if (firstTabTop !== undefined && Math.abs(category.box.top - firstTabTop) > 1) {
      failures.push(
        `Overview category ${category.text} wrapped onto a second row: top=${category.box.top} vs firstTop=${firstTabTop}`,
      );
    }
    if (category.detail !== null) {
      const labelBottom = category.label?.textRects?.[0]?.bottom;
      const detailTop = category.detail?.textRects?.[0]?.top;
      if (labelBottom === undefined || detailTop === undefined || detailTop < labelBottom - 2) {
        failures.push(
          `Overview category ${category.text} is not two-level stacked: labelBottom=${labelBottom} detailTop=${detailTop}`,
        );
      }
    }
    for (const line of [category.label, category.detail]) {
      if (line === null) continue;
      if (
        !line.fullText ||
        line.clips.length ||
        line.inlineOverflow ||
        !line.textRects.length ||
        category.box.width > result.sidebar.width + 1
      )
        failures.push(`clipped category ${category.text}: ${JSON.stringify(line)}`);
    }
  }
  for (let i = 0; i < result.values.length; i++) {
    const value = result.values[i];
    if (
      !value.fullText ||
      !value.selectable ||
      value.inlineOverflow ||
      value.clips?.length ||
      value.unselectable?.length ||
      value.scrollContainers?.length ||
      !value.textRects?.length
    )
      failures.push(`unreadable ${["model", "session ID", "branch", "path"][i]}: ${JSON.stringify(value)}`);
  }
  if (viewport.mobile) {
    if (!(result.tapMin >= 44)) failures.push(`missing phone tap floor: ${result.tapMin}`);
    for (const control of [...result.categories.map((c) => c.box), result.close]) {
      if (!control || control.width < result.tapMin - 1 || control.height < result.tapMin - 1)
        failures.push(`sub-floor Overview target: ${JSON.stringify(control)}`);
    }
  }
  if (result.document.width > viewport.width + 1 || result.document.height > viewport.height + 1)
    failures.push(`page overflow ${JSON.stringify(result.document)}`);
  return failures;
}

async function trustedOverviewFlow(send, viewport, childGesture) {
  const pane = await evaluate(
    send,
    "window.overviewGuardState().panes.find(p => p.type === 'session' && p.params.ref === 'local:p0-s0').id",
  );
  const trigger = (id) => `[data-session-actions-ref="local:p0-s0"][data-pane-id="${id}"]`;
  const overviewTrigger = (id, ref = "local:p0-s0") => `[data-session-overview-ref="${ref}"][data-pane-id="${id}"]`;
  const expectedTabRole = "tab";
  const expectedSelectedAttr = "aria-selected";
  await evaluate(
    send,
    `document.querySelector(${JSON.stringify(OVERVIEW)}).querySelector(${JSON.stringify(OVERVIEW_SELECTED_TAB)}).focus()`,
  );
  for (const [key, code, keyCode, tab] of [
    ["End", "End", 35, "tasks"],
    ["Home", "Home", 36, "about"],
    ["ArrowRight", "ArrowRight", 39, "links"],
    ["ArrowRight", "ArrowRight", 39, "agents"],
    ["ArrowLeft", "ArrowLeft", 37, "links"],
    ["ArrowLeft", "ArrowLeft", 37, "about"],
  ]) {
    await pressKey(send, key, code, keyCode);
    await waitForDom(
      send,
      `window.overviewGuardState().overview.tab === ${JSON.stringify(tab)}`,
      `${key} selects ${tab}`,
    );
    const focus = await evaluate(
      send,
      `(() => {
      const active = document.activeElement;
      const style = getComputedStyle(active);
      return { checked: active.getAttribute(${JSON.stringify(expectedSelectedAttr)}), role: active.getAttribute('role'),
        visible: active.matches(':focus-visible'), outline: style.outlineStyle,
        width: parseFloat(style.outlineWidth), color: style.outlineColor };
    })()`,
    );
    if (
      focus.role !== expectedTabRole ||
      focus.checked !== "true" ||
      !focus.visible ||
      focus.outline === "none" ||
      focus.width < 1 ||
      focus.color === "rgba(0, 0, 0, 0)"
    )
      throw new Error(`${key} has no visible selected-${expectedTabRole} focus: ${JSON.stringify(focus)}`);
    if (tab === "links" && key === "ArrowRight") {
      await waitForDom(
        send,
        `document.querySelector(${JSON.stringify(`${OVERVIEW} [data-testid^="about-link-"]`)})`,
        "Links tab rendered saved link",
      );
      await evaluate(
        send,
        `document.querySelector(${JSON.stringify(`${OVERVIEW} [data-testid^="about-link-"]`)}).focus()`,
      );
      await waitForDom(
        send,
        `document.querySelector(${JSON.stringify(`${OVERVIEW} [data-testid="session-links-destination"]`)})`,
        "Links destination bar rendered on focus",
      );
      const linkUrlMeasure = await evaluate(
        send,
        `(() => {
          const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
          const measure = ${fullTextMeasurement.toString()};
          const bar = aside.querySelector('[data-testid="session-links-destination"] span');
          const result = measure(bar, ${JSON.stringify(LONG_LINK_URL)});
          aside.querySelector(${JSON.stringify(OVERVIEW_SELECTED_TAB)}).focus();
          return result;
        })()`,
      );
      if (
        !linkUrlMeasure.fullText ||
        !linkUrlMeasure.selectable ||
        linkUrlMeasure.inlineOverflow ||
        linkUrlMeasure.clips?.length ||
        linkUrlMeasure.unselectable?.length ||
        linkUrlMeasure.scrollContainers?.length ||
        !linkUrlMeasure.textRects?.length
      ) {
        throw new Error(`unreadable saved link URL on Links tab: ${JSON.stringify(linkUrlMeasure)}`);
      }
    }
  }
  await waitForDom(
    send,
    `document.querySelector(${JSON.stringify(OVERVIEW)})?.textContent.includes(${JSON.stringify(LONG_VALUES[1])})`,
    "About restored after keyboard selection",
  );
  if (!viewport.mobile) {
    // Exercise real desktop Overview resizing via keyboard and double-click reset:
    // widening fits all five XL 100/100 two-level tabs with zero horizontal scroll.
    await evaluate(
      send,
      `document.querySelector(${JSON.stringify(`${OVERVIEW} [data-testid="overview-resize-handle"]`)}).focus()`,
    );
    await pressKey(send, "End", "End", 35);
    await waitForDom(
      send,
      `Math.abs(document.querySelector(${JSON.stringify(OVERVIEW)}).getBoundingClientRect().width - 640) <= 1`,
      "desktop Overview widens to maximum width",
    );
    const widened = await evaluate(
      send,
      `(() => {
        const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
        const tablist = aside.querySelector('[role="tablist"]');
        return { width: aside.getBoundingClientRect().width, scrollsX: tablist.scrollWidth > tablist.clientWidth + 1 };
      })()`,
    );
    if (widened.scrollsX) {
      throw new Error(`widened desktop Overview tablist still scrolls horizontally: ${JSON.stringify(widened)}`);
    }
    await evaluate(
      send,
      `document.querySelector(${JSON.stringify(`${OVERVIEW} [data-testid="overview-resize-handle"]`)}).dispatchEvent(new MouseEvent('dblclick', { bubbles: true }))`,
    );
    await waitForDom(
      send,
      `Math.abs(document.querySelector(${JSON.stringify(OVERVIEW)}).getBoundingClientRect().width - 320) <= 1`,
      "desktop Overview double-click resets to default width",
    );
  }
  await settleOverview(send);
  const tabStops = await evaluate(
    send,
    `(() => {
    const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
    const controls = Array.from(aside.querySelectorAll('button, a[href], input, textarea, [tabindex]'))
      .filter(e => e.tabIndex >= 0 && !e.matches(':disabled') && e.getBoundingClientRect().width > 0 && getComputedStyle(e).visibility === 'visible');
    if (controls.length < 2) throw new Error('Overview has fewer than two tab stops');
    window.__overviewEnds = [controls[0], controls[controls.length - 1]];
    controls[0].focus();
    return controls.length;
  })()`,
  );
  if (viewport.mobile) {
    await pressKey(send, "Tab", "Tab", 9, 8);
    await waitForDom(
      send,
      "document.activeElement === window.__overviewEnds[1]",
      "phone Shift+Tab wraps first to last",
    );
    await pressKey(send, "Tab", "Tab", 9);
    await waitForDom(send, "document.activeElement === window.__overviewEnds[0]", "phone Tab wraps last to first");
    for (const modifiers of [0, 8]) {
      for (let i = 0; i < tabStops + 1; i++) {
        await pressKey(send, "Tab", "Tab", 9, modifiers);
        if (
          !(await evaluate(
            send,
            `document.querySelector(${JSON.stringify(OVERVIEW)}).contains(document.activeElement)`,
          ))
        )
          throw new Error(`phone ${modifiers ? "Shift+Tab" : "Tab"} escaped Overview at step ${i}`);
      }
    }
  } else {
    await evaluate(send, "window.__overviewEnds[1].focus()");
    let left = false;
    for (let i = 0; i < tabStops + 2; i++) {
      await pressKey(send, "Tab", "Tab", 9);
      if (
        !(await evaluate(send, `document.querySelector(${JSON.stringify(OVERVIEW)}).contains(document.activeElement)`))
      ) {
        left = true;
        break;
      }
    }
    if (!left) throw new Error("desktop Overview trapped Tab");
  }

  const dismiss = async (gesture, expectedPane, expectedButton = null) => {
    // Capture the exit on the first DOM commit that has both the leaving pane
    // and its Show chip. A separate CDP request is not deterministic here: the
    // 180 ms exit can finish first. The observer runs as a microtask after the
    // commit, while the pane is still mounted.
    await evaluate(
      send,
      `(() => {
        const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
        window.__overviewWorkspace = aside?.previousElementSibling ?? null;
        window.__overviewExitGeometry = null;
        window.__overviewExitObserver?.disconnect();
        const capture = () => {
          if (window.__overviewExitGeometry) return;
          const leaving = document.querySelector(${JSON.stringify(OVERVIEW)});
          const chip = document.querySelector(${JSON.stringify(OVERVIEW_CHIP)});
          if (!leaving || !chip) return;
          const box = chip.getBoundingClientRect();
          const workspace = window.__overviewWorkspace;
          window.__overviewExitGeometry = {
            position: getComputedStyle(leaving).position,
            workspaceWidth: workspace?.getBoundingClientRect().width ?? null,
            chip: box ? { left: box.left, right: box.right, top: box.top, bottom: box.bottom } : null,
            scrollWidth: document.documentElement.scrollWidth,
            clientWidth: document.documentElement.clientWidth,
          };
        };
        window.__overviewExitObserver = new MutationObserver(capture);
        window.__overviewExitObserver.observe(document.body, { childList: true, subtree: true });
        capture();
      })()`,
    );
    if (gesture === "close") await clickControl(send, `${OVERVIEW} button[aria-label="Hide Overview"]`);
    else {
      await evaluate(
        send,
        `document.querySelector(${JSON.stringify(OVERVIEW)}).querySelector(${JSON.stringify(OVERVIEW_SELECTED_TAB)}).focus()`,
      );
      await pressKey(send, "Escape", "Escape", 27);
    }
    await waitForDom(
      send,
      `!document.querySelector(${JSON.stringify(OVERVIEW)})`,
      `${gesture} completes Overview exit`,
    );
    const exiting = await evaluate(
      send,
      `(() => {
        window.__overviewExitObserver?.disconnect();
        window.__overviewExitObserver = null;
        return window.__overviewExitGeometry;
      })()`,
    );
    const closedWorkspace = await evaluate(send, `window.__overviewWorkspace?.getBoundingClientRect().width ?? null`);
    if (exiting) {
      if (!exiting.chip) throw new Error(`${gesture} removes the edge Show chip during Overview exit`);
      if (exiting.position !== "absolute")
        throw new Error(`${gesture} leaves the exiting Overview in the content row: ${JSON.stringify(exiting)}`);
      if (exiting.scrollWidth > exiting.clientWidth + 1)
        throw new Error(`${gesture} widens the document during Overview exit: ${JSON.stringify(exiting)}`);
      if (
        exiting.workspaceWidth === null ||
        closedWorkspace === null ||
        Math.abs(exiting.workspaceWidth - closedWorkspace) > 1
      )
        throw new Error(
          `${gesture} does not settle the workspace before Overview exit: ${JSON.stringify({ during: exiting.workspaceWidth, closed: closedWorkspace })}`,
        );
      const box = exiting.chip;
      if (box.left < -1 || box.right > viewport.width + 1 || box.top < -1 || box.bottom > viewport.height + 1)
        throw new Error(`${gesture} puts the edge Show chip off-shell during Overview exit: ${JSON.stringify(box)}`);
    } else if (!viewport.mobile && !(await evaluate(send, `matchMedia('(prefers-reduced-motion: reduce)').matches`))) {
      throw new Error(`${gesture} removed the Overview before its exit geometry could be measured`);
    }
    await waitForDom(
      send,
      `(() => {
      const active = document.activeElement;
      const marker = active.querySelector?.('[data-session-actions-ref="local:p0-s0"]');
      const style = getComputedStyle(active), box = active.getBoundingClientRect();
      return active.isConnected && box.width > 0 && box.height > 0 && style.visibility === 'visible' &&
        box.left >= -1 && box.right <= innerWidth + 1 && box.top >= -1 && box.bottom <= innerHeight + 1 &&
        (!${viewport.mobile} || marker?.dataset.paneId === ${JSON.stringify(expectedPane)} ||
          (${!!expectedButton} && active === window.__overviewExpectedButton)) &&
        (${expectedButton ? `active === window.__overviewExpectedButton` : "true"});
    })()`,
      `${gesture} returns to rendered original session control`,
    );
  };
  // The rail opener is removed when a phone's Sessions drawer closes.
  await dismiss("close", pane);
  // The closed desktop Overview mirrors the Sessions rail: the open sidebar's
  // header Hide control gives way to one Show chip docked at the right shell
  // edge. The phone keeps its in-sheet Hide control and has no edge chip.
  const edgeShow = await evaluate(
    send,
    `(() => {
    const chips = Array.from(document.querySelectorAll(${JSON.stringify(OVERVIEW_CHIP_HOST)}));
    const chip = chips[0]?.querySelector('[data-overview-toggle]') ?? null;
    if (!chip) return { chips: chips.length, box: null };
    const r = chip.getBoundingClientRect();
    return { chips: chips.length, box: { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height } };
  })()`,
  );
  if (viewport.mobile) {
    if (edgeShow.chips !== 0) throw new Error(`phone Overview offers an edge Show chip: ${JSON.stringify(edgeShow)}`);
  } else {
    const box = edgeShow.box;
    if (
      edgeShow.chips !== 1 ||
      !box ||
      box.width <= 0 ||
      box.height <= 0 ||
      box.left < -1 ||
      box.right > viewport.width + 1 ||
      box.top < -1 ||
      box.bottom > viewport.height + 1
    )
      throw new Error(`desktop Overview edge Show chip is missing or off-shell: ${JSON.stringify(edgeShow)}`);
    if (box.right < viewport.width - 64)
      throw new Error(`desktop Overview edge Show chip is not docked at the right edge: ${JSON.stringify(edgeShow)}`);
  }
  let inspection;
  if (viewport.mobile) {
    inspection = await openPhoneOverview(send, overviewTrigger(pane), true);
  } else {
    await openDesktopOverview(send);
  }
  await clickControl(send, overviewTabSelector('[aria-label="About"]'));
  if (viewport.mobile) {
    await evaluate(
      send,
      `void (window.__overviewExpectedButton = document.querySelector(${JSON.stringify(overviewTrigger(pane))}).closest('button'))`,
    );
    await dismiss("escape", pane, true);
  } else {
    await dismiss("escape", pane);
    await waitForShowChipFocus(send);
  }

  if (viewport.width === MOBILE_VIEWPORT.width && childGesture === "close") {
    await evaluate(
      send,
      `(() => {
      const button = window.__overviewExpectedButton;
      button.blur();
      // Keep the real click, but suppress Chromium's default mousedown focus.
      button.addEventListener('mousedown', event => event.preventDefault(), { once: true });
      button.addEventListener('click', event => {
        window.__overviewUnfocusedClick = event.isTrusted && document.activeElement !== button;
      }, { once: true });
    })()`,
    );
    await clickControl(send, overviewTrigger(pane));
    await waitForOverviewOpen(send, "pointer opens phone Overview");
    if (!(await evaluate(send, "window.__overviewUnfocusedClick")))
      throw new Error("phone Overview pointer fixture did not activate without default focus");
    await pressKey(send, "Escape", "Escape", 27);
    await waitForDom(send, `!document.querySelector(${JSON.stringify(OVERVIEW)})`, "Escape dismisses phone Overview");
    await waitForDom(
      send,
      "document.activeElement === window.__overviewExpectedButton",
      "phone Overview returns focus to its header after an unfocused pointer activation",
    );
  }

  const submitStatus = async (wrongFocusedPane = null) => {
    const editor =
      '[data-pane-scaffold="session:local:p0-s0"] ~ [data-testid="pane-footer"] [role="textbox"][aria-label="Message"]';
    await clickControl(send, editor);
    await evaluate(send, `void (window.__overviewExpectedButton = document.querySelector(${JSON.stringify(editor)}))`);
    if (wrongFocusedPane) {
      await evaluate(send, `window.overviewPane('focus', ${JSON.stringify(wrongFocusedPane)})`);
      await waitForDom(
        send,
        `window.overviewGuardState().focusedPaneId === ${JSON.stringify(wrongFocusedPane)} && document.activeElement === document.querySelector(${JSON.stringify(editor)})`,
        "other workspace pane focused with original composer active",
      );
    }
    await send("Input.insertText", { text: "/status" });
    await waitForDom(
      send,
      `document.querySelector(${JSON.stringify(editor)}).textContent.includes('/status')`,
      "real composer received status",
    );
    await pressKey(send, "Enter", "Enter", 13);
    await pressKey(send, "Enter", "Enter", 13, 2);
    await waitForDom(
      send,
      `window.overviewGuardState().overview.open && window.overviewGuardState().overview.tab === 'about' && window.overviewGuardState().overview.ref === 'local:p0-s0' && document.querySelector(${JSON.stringify(OVERVIEW)})?.textContent.includes(${JSON.stringify(LONG_VALUES[1])})`,
      "trusted status opens hydrated About for its own session",
    );
    await settleOverview(send);
    const state = await evaluate(send, "window.overviewGuardState()");
    if (
      state.panes.some((p) => p.type === "sessionDetails") ||
      state.calls.some((c) => c.method === "turn/start" || c.method === "thread/resume")
    )
      throw new Error("status opened Details or requested a provider turn");
  };
  await submitStatus();
  await dismiss("close", pane, true);
  if (!viewport.mobile) {
    const other = await evaluate(send, "window.overviewPane('other')");
    await settleOverview(send);
    // The edge chip opens the focused session, not whichever pane last owned
    // the header action.
    await openDesktopOverview(send);
    if ((await evaluate(send, "window.overviewGuardState().overview.ref")) !== "local:p0-s1")
      throw new Error("desktop edge Show chip did not open the focused session's Overview");
    await dismiss("escape", other);
    await waitForShowChipFocus(send);
    // Keep the original composer DOM-focused while another real pane owns the
    // workspace focus. The command must capture its own session, not that pane.
    await submitStatus(other);
    await dismiss("close", pane, true);
    await evaluate(send, `window.overviewPane('close', ${JSON.stringify(other)})`);
    const duplicate = await evaluate(send, "window.overviewPane('duplicate')");
    await settleOverview(send);
    for (const origin of [pane, duplicate]) {
      await evaluate(send, `window.overviewPane('focus', ${JSON.stringify(origin)})`);
      await openDesktopOverview(send);
      await clickControl(send, overviewTabSelector('[aria-label="About"]'));
      await dismiss("escape", origin);
      await waitForShowChipFocus(send);
    }
    await openDesktopOverview(send);
    await clickControl(send, overviewTabSelector('[aria-label="About"]'));
    await evaluate(send, `window.overviewPane('close', ${JSON.stringify(duplicate)})`);
    await settleOverview(send);
    await dismiss("close", pane);
    await waitForShowChipFocus(send);
  }
  if (viewport.mobile) {
    if (!(await evaluate(send, "window.overviewGuardState().overview.open")))
      await openPhoneOverview(send, overviewTrigger(pane));
    await clickControl(send, overviewTabSelector('[aria-label^="Agents"]'));
    await waitForDom(
      send,
      `Array.from(document.querySelectorAll(${JSON.stringify(`${OVERVIEW} button`)})).some(e => e.textContent.includes('Open Overview child'))`,
      "real child delegate row",
    );
    await evaluate(
      send,
      `(() => {
      const row = Array.from(document.querySelectorAll(${JSON.stringify(`${OVERVIEW} button`)})).find(e => e.textContent.includes('Open Overview child'));
      row.dataset.overviewGuardChild = '';
    })()`,
    );
    await clickControl(send, "[data-overview-guard-child]");
    try {
      await waitForDom(
        send,
        `window.overviewGuardState().overview.ref === 'local:overview-child' && !document.querySelector(${JSON.stringify(trigger(pane))})`,
        "child conversation takes phone focus",
      );
    } catch (error) {
      const witness = await evaluate(
        send,
        `(() => {
        const state = window.overviewGuardState();
        return { ...state, calls: state.calls.slice(-12), errors: window.__shellGuardErrors || [] };
      })()`,
      );
      throw new Error(`${error.message} child-open witness: ${JSON.stringify(witness)}`);
    }
    await settleOverview(send);
    await clickControl(send, overviewTabSelector('[aria-label="About"]'));
    await waitForDom(
      send,
      `document.querySelector(${JSON.stringify(OVERVIEW)})?.textContent.includes(${JSON.stringify(LONG_VALUES[1])})`,
      "child About hydrated",
    );
    // The read-only pane's ancestor breadcrumb is gone: the revealed child
    // conversation owns the return focus through its own actions control.
    const childPaneId = await evaluate(send, "window.overviewGuardState().focusedPaneId");
    const childActions = overviewTrigger(childPaneId, "local:overview-child");
    await evaluate(
      send,
      `void (window.__overviewExpectedButton = document.querySelector(${JSON.stringify(childActions)}).closest('button'))`,
    );
    await waitForDom(
      send,
      `window.__overviewExpectedButton?.isConnected === true && !window.__overviewExpectedButton.closest(${JSON.stringify(OVERVIEW)})`,
      "revealed child conversation owns its actions control",
    );
    const before = await evaluate(send, "window.overviewGuardState()");
    await dismiss(childGesture, pane, true);
    const after = await evaluate(send, "window.overviewGuardState()");
    if (after.focusedPaneId !== before.focusedPaneId || JSON.stringify(after.panes) !== JSON.stringify(before.panes))
      throw new Error("child dismissal navigated or changed panes");
    await clickControl(send, `button[aria-label="Back"]`);
    await waitForDom(
      send,
      `window.overviewGuardState().focusedPaneId === ${JSON.stringify(pane)} && document.querySelector(${JSON.stringify(trigger(pane))})`,
      "Back returns to the parent conversation from the revealed child",
    );
    await settleOverview(send);
  }
  return {
    tabStops,
    status: true,
    phoneTrap: !!viewport.mobile,
    childReturn: childGesture,
    originalPane: pane,
    inspection,
  };
}

async function measureActivityRowPadding(send, viewport) {
  const outer = await evaluate(
    send,
    `(() => {
    const overviewScrollContainers = ${overviewScrollContainers.toString()};
    const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
    const body = overviewScrollContainers(aside).find((el) => el.tagName === "DIV");
    if (!body) throw new Error('Overview scroll viewport missing');
    const style = getComputedStyle(body);
    return [style.paddingTop, style.paddingRight, style.paddingBottom, style.paddingLeft];
  })()`,
  );
  await evaluate(send, "window.activityRowFixture(true)");
  try {
    await waitForDom(
      send,
      `[...document.querySelectorAll('[data-row-case]')].length === 6 && !!document.querySelector('[data-row-case="task"] [data-testid="task-check"]')`,
      "production activity-row fixtures hydrated",
    );
    await waitForFonts(send);
    const rows = await evaluate(
      send,
      `Array.from(document.querySelectorAll('[data-row-case]')).map(container => {
      const kind = container.dataset.rowCase;
      const row = kind === 'watch' || kind === 'task' ? container.querySelector('summary') : container.firstElementChild;
      // The watch row's own box is the ListRow inside its disclosure summary;
      // the summary contributes no inset, but the glyph inset is measured from
      // the summary so it counts both boxes. The summary may interpose the
      // Disclosure content wrapper, so find the ListRow rather than assuming
      // it is the summary's first child.
      const rowBox = kind === 'watch' ? row.querySelector('div') : row;
      let glyph = row.firstElementChild;
      let nested = null;
      if (kind === 'task') {
        glyph = row.querySelector('[data-testid="task-check"]');
      } else if (kind === 'watch') {
        glyph = row.querySelector('[data-testid^="sidebar-watch-"]').parentElement;
        // The row box now lives on the ListRow inside the summary; the summary
        // itself must stay unpadded so the effective inset is the row's alone.
        nested = getComputedStyle(row);
      }
      const style = getComputedStyle(rowBox), box = row.getBoundingClientRect();
      const time = row.querySelector('time[data-activity-time]');
      const title = kind === 'task'
        ? time?.parentElement?.querySelector('[data-struck], [class*="rowName"], [class*="description"]')
        : row.querySelector('[title]');
      const timeBox = time?.getBoundingClientRect();
      const titleBox = title?.getBoundingClientRect();
      const titleClip = title && getComputedStyle(title).textOverflow === 'ellipsis' ? title : title?.parentElement;
      const titleClipBox = titleClip?.getBoundingClientRect();
      if (!time || !title || !titleClipBox) throw new Error(kind + ' row lacks a measurable title line or timestamp');
      return { kind, inset: glyph.getBoundingClientRect().left - box.left,
        padding: [style.paddingTop, style.paddingRight, style.paddingBottom, style.paddingLeft],
        nestedPadding: nested ? [nested.paddingTop, nested.paddingRight, nested.paddingBottom, nested.paddingLeft] : null,
        width: box.width, height: box.height,
        time: {
          dateTime: time.dateTime,
          meaning: time.dataset.meaning,
          top: timeBox.top,
          bottom: timeBox.bottom,
          left: timeBox.left,
          right: timeBox.right,
          titleTop: titleBox.top,
          titleBottom: titleBox.bottom,
          titleClipLeft: titleClipBox.left,
          titleClipRight: titleClipBox.right,
          titleClipWidth: titleClipBox.width,
          titleFullWidth: titleBox.width,
          rowLeft: box.left,
          rowRight: box.right,
        } };
    })`,
    );
    const failures = [];
    if (JSON.stringify(outer) !== JSON.stringify(["8px", "12px", "12px", "12px"]))
      failures.push(`Overview outer padding changed: ${JSON.stringify(outer)}`);
    const rhythm = await evaluate(
      send,
      `(() => {
        const stack = document.querySelector('[data-activity-row-fixture] > div');
        const tasks = document.querySelector('[data-row-case="task"] ul');
        if (!stack || !tasks) throw new Error('Activity/task list rhythm fixture missing');
        return { activity: getComputedStyle(stack).rowGap, tasks: getComputedStyle(tasks).rowGap };
      })()`,
    );
    if (rhythm.activity !== "4px" || rhythm.tasks !== rhythm.activity)
      failures.push(`Activity and task list gaps differ: ${JSON.stringify(rhythm)}`);
    for (const row of rows) {
      if (
        Math.abs(row.inset - 8) > 0.1 ||
        JSON.stringify(row.padding) !== JSON.stringify(["4px", "8px", "4px", "8px"])
      ) {
        failures.push(`${row.kind} row must have 8px glyph inset and 4px/8px padding: ${JSON.stringify(row)}`);
      }
      if (row.nestedPadding?.some((padding) => padding !== "0px"))
        failures.push(`watch summary adds padding: ${JSON.stringify(row.nestedPadding)}`);
      const { time } = row;
      const centerDelta = Math.abs((time.top + time.bottom) / 2 - (time.titleTop + time.titleBottom) / 2);
      if (centerDelta > 2.5) failures.push(`${row.kind} timestamp is not on the title line: ${JSON.stringify(row)}`);
      if (time.left < time.titleClipRight - 0.5 || time.left < time.rowLeft || time.right > time.rowRight)
        failures.push(`${row.kind} timestamp overlaps its title or escapes the row: ${JSON.stringify(row)}`);
      if (time.titleClipWidth < 24 || time.titleClipWidth <= time.right - time.left)
        failures.push(`${row.kind} timestamp leaves too little visible title: ${JSON.stringify(row)}`);
      if (time.titleFullWidth < 12) failures.push(`${row.kind} title has no readable text: ${JSON.stringify(row)}`);
      if (viewport.mobile && !row.kind.endsWith("passive") && (row.width < 44 || row.height < 44))
        failures.push(`${row.kind} touch target below 44px: ${JSON.stringify(row)}`);
    }
    await clickControl(send, '[data-row-case="agent-clickable"] button');
    await waitForDom(
      send,
      `document.querySelector('[data-activity-row-fixture]').dataset.activated === 'agent'`,
      "agent drill callback",
    );
    await evaluate(send, `document.querySelector('[data-row-case="job-clickable"] button').focus()`);
    await pressKey(send, "Enter", "Enter", 13);
    await waitForDom(
      send,
      `document.querySelector('[data-activity-row-fixture]').dataset.activated === 'job'`,
      "job keyboard activation",
    );
    for (const kind of ["watch", "task"]) {
      await clickControl(send, `[data-row-case="${kind}"] summary`);
      await waitForDom(
        send,
        `!!document.querySelector('[data-row-case="${kind}"] details[open]')`,
        `${kind} disclosure opens`,
      );
    }
    return { result: { outer, rhythm, rows }, failures };
  } finally {
    await evaluate(send, "window.activityRowFixture(false)");
  }
}

// Browser regressions may prepare real page input without replacing the flow.
export async function overviewOnPage(cdpEndpoint, vitePort, viewport, theme, childGesture, preparePage) {
  const browser = await connectBrowser(cdpEndpoint);
  let browserContextId;
  let page;
  try {
    // Clearing a shared origin races with outgoing fixtures' pagehide saves.
    // Each journey needs a genuinely fresh reader, not a saved closed child.
    ({ browserContextId } = (await browser.send("Target.createBrowserContext", { disposeOnDetach: true })).result);
    const { targetId } = (await browser.send("Target.createTarget", { url: "about:blank", browserContextId })).result;
    page = await connectPage(cdpEndpoint, targetId);
    const { send } = page;
    await applyViewport(send, viewport);
    await navigateTo(page, `http://127.0.0.1:${vitePort}/shellguard.html`, BOOT);
    await evaluate(send, "window.settledShell");
    await evaluate(send, `window.configureOverview(${JSON.stringify(theme)})`);
    await settleOverview(send);
    await openRailOverview(send);
    const fixture = preparePage && (await preparePage(send));
    const result = await measureOverview(send);
    if (process.env.EVENER_SCRATCH_DIR) {
      await evaluate(
        send,
        `(() => {
        const overviewScrollContainers = ${overviewScrollContainers.toString()};
        const aside = document.querySelector(${JSON.stringify(OVERVIEW)});
        for (const element of overviewScrollContainers(aside)) element.scrollTop = 0;
        const tablist = aside.querySelector('[role="tablist"]');
        if (tablist) tablist.scrollLeft = 0;
      })()`,
      );
      const screenshot = await send("Page.captureScreenshot", { format: "png" });
      await writeFile(
        path.join(process.env.EVENER_SCRATCH_DIR, `overview-${viewport.width}-${theme}.png`),
        Buffer.from(screenshot.result.data, "base64"),
      );
    }
    const failures = assertOverview(result, viewport, theme);
    result.tasksTab = await measureOverviewTasks(send);
    failures.push(...assertOverviewTasks(result.tasksTab, viewport));
    const padding = await measureActivityRowPadding(send, viewport);
    result.rowPadding = padding.result;
    failures.push(...padding.failures);
    try {
      result.keyboard = await trustedOverviewFlow(send, viewport, childGesture);
    } catch (error) {
      const witness = await evaluate(
        send,
        `(() => {
        const state = window.overviewGuardState();
        return { ...state, calls: state.calls.slice(-12), errors: window.__shellGuardErrors || [],
          mountedOverview: !!document.querySelector(${JSON.stringify(OVERVIEW)}) };
      })()`,
      );
      failures.push(`trusted interaction: ${error.message}; child witness: ${JSON.stringify(witness)}`);
    }
    await fixture?.afterInteraction;
    // The initial geometry snapshot predates trusted input. Read this same
    // page again even when an interaction failed, and report each event once.
    result.errors = await evaluate(send, "window.__shellGuardErrors || []");
    failures.push(...result.errors.map((error) => `page error: ${error}`));
    return { result, failures };
  } finally {
    try {
      if (page) {
        try {
          await clearViewportOverride(page.send);
        } finally {
          page.close();
        }
      }
    } finally {
      try {
        if (browserContextId) await browser.send("Target.disposeBrowserContext", { browserContextId });
      } finally {
        browser.close();
      }
    }
  }
}

async function measureDuoEdgeGutter(cdpEndpoint, sharedTabId, vitePort) {
  const readCenter = (selector) => `(() => {
    const el = document.querySelector(${JSON.stringify(selector)});
    if (!el) return null;
    const r = el.getBoundingClientRect();
    return {
      left: r.left,
      right: r.right,
      top: r.top,
      bottom: r.bottom,
      width: r.width,
      height: r.height,
      cx: r.left + r.width / 2,
      cy: r.top + r.height / 2,
      pressed: el.getAttribute('aria-pressed'),
    };
  })()`;

  const assertGutterCenter = (name, actual, expected, minLeft, maxRight) => {
    if (!actual || actual.width < 44 || actual.height < 44) {
      throw new Error(`Duo gutter ${name}: missing or under-44px control: ${JSON.stringify(actual)}`);
    }
    if (actual.left < minLeft - 0.5 || actual.right > maxRight + 0.5) {
      throw new Error(`Duo gutter ${name}: outside gutter [${minLeft}, ${maxRight}]: ${JSON.stringify(actual)}`);
    }
    if (expected) {
      const dx = Math.abs(actual.cx - expected.cx);
      const dy = Math.abs(actual.cy - expected.cy);
      if (dx > 1 || dy > 1) {
        throw new Error(
          `Duo gutter ${name}: center shifted (dx=${dx.toFixed(1)}, dy=${dy.toFixed(1)}) from ${JSON.stringify(expected)} to ${JSON.stringify(actual)}`,
        );
      }
    }
  };

  async function runViewport(viewport, edge, verify) {
    const page = await connectPage(cdpEndpoint, sharedTabId);
    const { send } = page;
    const safeLeft = edge === "left" ? `${viewport.safeRight}px` : "0px";
    const safeRight = edge === "right" ? `${viewport.safeRight}px` : "0px";
    const minLeft = edge === "left" ? 0 : viewport.width - viewport.safeRight;
    const maxRight = edge === "left" ? viewport.safeRight : viewport.width;
    try {
      await send("Page.addScriptToEvaluateOnNewDocument", {
        source: `try { localStorage.clear(); } catch {}
          Object.defineProperty(navigator, 'standalone', { configurable: true, value: true });
          const applySafeEdge = () => {
            if (document.documentElement) {
              document.documentElement.style.setProperty('--home-safe-left', ${JSON.stringify(safeLeft)});
              document.documentElement.style.setProperty('--home-safe-right', ${JSON.stringify(safeRight)});
            }
          };
          applySafeEdge();
          document.addEventListener('readystatechange', applySafeEdge);`,
      });
      await send("Emulation.setEmulatedMedia", { features: [{ name: "display-mode", value: "standalone" }] });
      await applyViewport(send, viewport);
      await navigateTo(page, `http://127.0.0.1:${vitePort}/shellguard.html`, BOOT);
      await evaluate(send, "window.settledShell");
      await evaluate(
        send,
        `document.documentElement.style.setProperty('--home-safe-left', ${JSON.stringify(safeLeft)});
         document.documentElement.style.setProperty('--home-safe-right', ${JSON.stringify(safeRight)});
         window.dispatchEvent(new Event('resize'));`,
      );
      await waitForFonts(send);
      await settleFiniteAnimations(send);
      return await verify(send, minLeft, maxRight);
    } finally {
      try {
        await send("Emulation.setEmulatedMedia", { features: [] });
      } finally {
        await clearViewportOverride(send);
        page.close();
      }
    }
  }

  // 1. Duo outer Home Screen (466x678, 84px right AND left gutter): Sessions
  // stays at one fixed center across open drawer, Welcome, Settings, session
  // workspace, Overview modal (both mid-transition and settled), and reopened
  // drawer; New session lives in the gutter without a dialog header or in-list
  // duplicate; Overview stays fixed across workspace and Overview modal with no
  // header Hide Overview duplicate.
  // Unlike overflowguard/run.mjs's clipping walker, this intentionally does NOT
  // stop at `position: fixed`: iOS WebKit visually clips a fixed gutter rail
  // inside a stacking context under an `overflow-x: clip` ancestor even when
  // Chromium still paints it.
  const assertUnclippedByAncestors = async (send, label, selector) => {
    const result = await evaluate(
      send,
      `(() => {
        const bar = document.querySelector(${JSON.stringify(selector)});
        if (!bar) return { found: false, hits: [] };
        const r = bar.getBoundingClientRect();
        const hits = [];
        for (let el = bar.parentElement; el && el !== document.documentElement; el = el.parentElement) {
          const ox = getComputedStyle(el).overflowX;
          if (ox !== "clip" && ox !== "hidden") continue;
          const er = el.getBoundingClientRect();
          if (r.left < er.left - 1 || r.right > er.right + 1) {
            hits.push({ tag: el.tagName, className: el.className, overflowX: ox, elRect: { left: er.left, right: er.right }, barRect: { left: r.left, right: r.right } });
          }
        }
        return { found: true, hits };
      })()`,
    );
    if (!result.found) {
      throw new Error(`${label} gutter toolbar not found for selector: ${selector}`);
    }
    if (result.hits.length > 0) {
      throw new Error(`${label} gutter toolbar is clipped by an ancestor: ${JSON.stringify(result.hits)}`);
    }
  };

  const outerByEdge = {};
  for (const edge of ["right", "left"]) {
    outerByEdge[edge] = await runViewport(DUO_OUTER_HOME_SCREEN, edge, async (send, minLeft, maxRight) => {
      const drawerToolbarSel = `[role="dialog"] [role="toolbar"][data-home-toolbar="${edge}"][aria-label="Sessions actions"]`;
      const drawerSessionsSel = `${drawerToolbarSel} button[aria-label^="Sessions"]`;
      const drawerNewSessionSel = `${drawerToolbarSel} button[aria-label="New session"]`;
      const workspaceToolbarSel = `[role="toolbar"][data-home-toolbar="${edge}"]:not([hidden])`;
      const workspaceSessionsSel = `${workspaceToolbarSel} button[aria-label^="Sessions"]`;
      const workspaceBackSel = `${workspaceToolbarSel} button[aria-label="Back"]`;
      const workspaceSearchSel = `${workspaceToolbarSel} button[aria-label="Search"]`;
      const workspaceOverviewSel = `${workspaceToolbarSel} button[aria-label="Overview"]`;
      const overviewToolbarSel = `[data-testid="activity-sidebar"] [role="toolbar"][data-home-toolbar="${edge}"][aria-label="Overview actions"]`;
      const overviewModalOverviewSel = `${overviewToolbarSel} button[aria-label="Overview"]`;
      const overviewModalSessionsSel = `${overviewToolbarSel} button[aria-label^="Sessions"]`;

      await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(drawerSessionsSel)}))`, `Duo ${edge} drawer gutter Sessions`);
      const drawerSessions = await evaluate(send, readCenter(drawerSessionsSel));
      const drawerNewSession = await evaluate(send, readCenter(drawerNewSessionSel));
      assertGutterCenter(`outer ${edge} drawer Sessions`, drawerSessions, null, minLeft, maxRight);
      assertGutterCenter(`outer ${edge} drawer New session`, drawerNewSession, null, minLeft, maxRight);
      const drawerLeaks = await evaluate(
        send,
        `({
          inListNewSession: Boolean(document.querySelector('[data-testid="rail-new-session"]')),
          hasDialogHeader: Boolean(document.querySelector('[role="dialog"] header')),
        })`,
      );
      if (drawerLeaks.inListNewSession || drawerLeaks.hasDialogHeader) {
        throw new Error(`Duo ${edge} drawer leaked in-list create or dialog header: ${JSON.stringify(drawerLeaks)}`);
      }
      const drawerMark = await readSelectorRect(send, '[role="dialog"] [data-testid="drawer-mark"]');
      // Swiping up in the compact drawer must keep the compact brand strip
      // pinned at its top inset, and a short filtered list must not overflow
      // by the strip's height.
      const scrollBehavior = await evaluate(
        send,
        `(async () => {
          const rail = document.querySelector('[role="dialog"] [data-testid="rail"]');
          const mark = document.querySelector('[role="dialog"] [data-testid="drawer-mark"]');
          const filter = document.querySelector('[role="dialog"] [data-testid="rail-filter"]');
          let scroller = rail?.parentElement ?? null;
          while (scroller && scroller !== document.body && !['auto', 'scroll'].includes(getComputedStyle(scroller).overflowY)) {
            scroller = scroller.parentElement;
          }
          if (!scroller || !mark || !filter) return { missing: true };
          const beforeTop = mark.getBoundingClientRect().top;
          scroller.scrollTop = scroller.scrollHeight;
          await new Promise(resolve => requestAnimationFrame(resolve));
          const scrolledTop = mark.getBoundingClientRect().top;
          const actualScrollTop = scroller.scrollTop;
          const fullClientHeight = scroller.clientHeight;
          scroller.scrollTop = 0;
          const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
          setter.call(filter, 'no-such-session-xyz');
          filter.dispatchEvent(new Event('input', { bubbles: true }));
          await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
          const shortScrollHeight = scroller.scrollHeight;
          const shortClientHeight = scroller.clientHeight;
          setter.call(filter, '');
          filter.dispatchEvent(new Event('input', { bubbles: true }));
          await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
          return { beforeTop, scrolledTop, actualScrollTop, fullClientHeight, shortScrollHeight, shortClientHeight };
        })()`,
      );
      if (
        scrollBehavior.missing ||
        scrollBehavior.actualScrollTop <= scrollBehavior.fullClientHeight ||
        Math.abs(scrollBehavior.scrolledTop - scrollBehavior.beforeTop) > 1 ||
        scrollBehavior.shortScrollHeight > scrollBehavior.shortClientHeight + 1
      ) {
        throw new Error(`Duo ${edge} compact drawer sticky/short-list scroll failed: ${JSON.stringify(scrollBehavior)}`);
      }

      await clickControl(send, drawerSessionsSel);
      await waitForDom(
        send,
        `!document.querySelector('[role="dialog"]') && Boolean(document.querySelector(${JSON.stringify(workspaceSessionsSel)}))`,
        `Duo ${edge} Welcome gutter`,
      );
      await settleFiniteAnimations(send);
      const welcomeMark = await readSelectorRect(send, '[data-testid="topbar-mark"]');
      const duoOuterMarkError = markDriftError(`Duo ${edge} drawer mark`, drawerMark, welcomeMark);
      if (duoOuterMarkError) throw new Error(duoOuterMarkError);
      const welcomeSessions = await evaluate(send, readCenter(workspaceSessionsSel));
      assertGutterCenter(`outer ${edge} Welcome Sessions`, welcomeSessions, drawerSessions, minLeft, maxRight);
      const welcomeSearch = await evaluate(send, readCenter(workspaceSearchSel));
      assertGutterCenter(`outer ${edge} Welcome Search`, welcomeSearch, null, minLeft, maxRight);

      await evaluate(send, "import('/src/shell/routing.ts').then(({ navigate }) => navigate('/settings'))");
      await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(workspaceBackSel)}))`, `Duo ${edge} Settings gutter Back`);
      await settleFiniteAnimations(send);
      const settingsSessions = await evaluate(send, readCenter(workspaceSessionsSel));
      assertGutterCenter(`outer ${edge} Settings Sessions`, settingsSessions, drawerSessions, minLeft, maxRight);
      const settingsSearch = await evaluate(send, readCenter(workspaceSearchSel));
      assertGutterCenter(`outer ${edge} Settings Search`, settingsSearch, welcomeSearch, minLeft, maxRight);

      await evaluate(send, "window.overviewPane('other')");
      await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(workspaceOverviewSel)}))`, `Duo ${edge} workspace gutter Overview`);
      await settleFiniteAnimations(send);
      const workspaceSessions = await evaluate(send, readCenter(workspaceSessionsSel));
      const workspaceOverview = await evaluate(send, readCenter(workspaceOverviewSel));
      const workspaceSearch = await evaluate(send, readCenter(workspaceSearchSel));
      assertGutterCenter(`outer ${edge} workspace Sessions`, workspaceSessions, drawerSessions, minLeft, maxRight);
      assertGutterCenter(`outer ${edge} workspace Overview`, workspaceOverview, null, minLeft, maxRight);
      assertGutterCenter(`outer ${edge} workspace Search`, workspaceSearch, null, minLeft, maxRight);

      // Clicking Search in Duo gutter opens Command palette clear of the reserved safe edge.
      await clickControl(send, workspaceSearchSel);
      await waitForDom(
        send,
        `Boolean(document.querySelector('[role="combobox"][aria-label="Command palette"]'))`,
        `Duo ${edge} workspace Search opens Command palette`,
      );
      await settleFiniteAnimations(send);
      const gutterPalette = await evaluate(
        send,
        `(() => {
          const input = document.querySelector('[role="combobox"][aria-label="Command palette"]');
          const dialog = input?.closest('[role="dialog"]');
          const r = dialog?.getBoundingClientRect();
          return r ? { left: r.left, right: r.right, top: r.top, bottom: r.bottom } : null;
        })()`,
      );
      const clearedLeft = edge === "left" ? DUO_OUTER_HOME_SCREEN.safeRight - 1 : -1;
      const clearedRight = edge === "right" ? DUO_OUTER_HOME_SCREEN.width - DUO_OUTER_HOME_SCREEN.safeRight + 1 : DUO_OUTER_HOME_SCREEN.width + 1;
      if (!gutterPalette || gutterPalette.left < clearedLeft || gutterPalette.right > clearedRight) {
        throw new Error(`Duo ${edge} Command palette encroached on reserved safe gutter: ${JSON.stringify(gutterPalette)}`);
      }
      await pressKey(send, "Escape", "Escape", 27);
      await waitForDom(send, `!document.querySelector('[role="combobox"][aria-label="Command palette"]')`, `Duo ${edge} workspace Command palette closed`);
      await settleFiniteAnimations(send);

      await clickControl(send, workspaceOverviewSel);
      await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(overviewModalOverviewSel)}))`, `Duo ${edge} Overview gutter`);
      const overviewImmediate = {
        overview: await evaluate(send, readCenter(overviewModalOverviewSel)),
        sessions: await evaluate(send, readCenter(overviewModalSessionsSel)),
      };
      assertGutterCenter(`outer ${edge} Overview modal Overview (immediate)`, overviewImmediate.overview, workspaceOverview, minLeft, maxRight);
      assertGutterCenter(`outer ${edge} Overview modal Sessions (immediate)`, overviewImmediate.sessions, drawerSessions, minLeft, maxRight);
      await settleFiniteAnimations(send);
      await assertUnclippedByAncestors(send, `Duo ${edge} Overview`, overviewToolbarSel);
      const overviewSettled = {
        overview: await evaluate(send, readCenter(overviewModalOverviewSel)),
        sessions: await evaluate(send, readCenter(overviewModalSessionsSel)),
        inHeaderClose: await evaluate(send, `Boolean(document.querySelector('[data-testid="activity-sidebar"] button[aria-label="Hide Overview"]'))`),
      };
      assertGutterCenter(`outer ${edge} Overview modal Overview (settled)`, overviewSettled.overview, workspaceOverview, minLeft, maxRight);
      assertGutterCenter(`outer ${edge} Overview modal Sessions (settled)`, overviewSettled.sessions, drawerSessions, minLeft, maxRight);
      if (overviewSettled.overview.pressed !== "true" || overviewSettled.inHeaderClose) {
        throw new Error(`Duo ${edge} Overview modal pressed/header contract failed: ${JSON.stringify(overviewSettled)}`);
      }

      // Opening Command palette (Cmd+K) while Duo Overview is open must paint
      // and hit-test the palette input and results above Overview.
      await evaluate(send, "import('/src/shell/palette/paletteController.ts').then(({ openPalette }) => openPalette())");
      await waitForDom(
        send,
        `Boolean(document.querySelector('[role="dialog"][aria-label="Command palette"] input, [role="dialog"] input[aria-label*="Search"], [role="dialog"] [role="combobox"]'))`,
        `Duo ${edge} Command palette over Overview`,
      );
      await settleFiniteAnimations(send);
      const paletteOverOverview = await evaluate(
        send,
        `(() => {
          const dialogs = [...document.querySelectorAll('[role="dialog"]')];
          const palette = dialogs.find((d) => d.getAttribute('data-testid') !== 'activity-sidebar') ?? null;
          const input = palette?.querySelector('input') ?? null;
          const option = palette?.querySelector('[role="option"]') ?? null;
          const hit = (el) => {
            if (!el) return false;
            const r = el.getBoundingClientRect();
            if (r.width <= 0 || r.height <= 0) return false;
            const top = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
            return Boolean(top && (top === el || el.contains(top) || (palette && palette.contains(top))));
          };
          return {
            hasPalette: Boolean(palette),
            inputHit: hit(input),
            optionHit: hit(option),
          };
        })()`,
      );
      if (!paletteOverOverview.hasPalette || !paletteOverOverview.inputHit || !paletteOverOverview.optionHit) {
        throw new Error(`Duo ${edge} Command palette occluded by Overview: ${JSON.stringify(paletteOverOverview)}`);
      }
      await pressKey(send, "Escape", "Escape", 27);
      await waitForDom(
        send,
        `[...document.querySelectorAll('[role="dialog"]')].every((d) => d.getAttribute('data-testid') === 'activity-sidebar')`,
        `Duo ${edge} Command palette closed over Overview`,
      );
      await settleFiniteAnimations(send);

      await clickControl(send, overviewModalSessionsSel);
      await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(drawerSessionsSel)}))`, `Duo ${edge} reopened drawer Sessions`);
      const reopenedImmediate = await evaluate(send, readCenter(drawerSessionsSel));
      assertGutterCenter(`outer ${edge} reopened drawer Sessions (immediate)`, reopenedImmediate, drawerSessions, minLeft, maxRight);
      await settleFiniteAnimations(send);
      const reopenedSettled = await evaluate(send, readCenter(drawerSessionsSel));
      assertGutterCenter(`outer ${edge} reopened drawer Sessions (settled)`, reopenedSettled, drawerSessions, minLeft, maxRight);

      return { drawerSessions, workspaceSessions, workspaceOverview, overviewSettled, reopenedSettled };
    });
  }

  // 2. Duo inner landscape Home Screen (951x669, 84px right gutter): Board stays
  // at one fixed center across open, collapsed, and Overview modal, keeps
  // aria-pressed accurate without duplicating inside rail-brand, and Overview
  // stays fixed between workspace and Overview modal.
  const landscape = await runViewport(DUO_INNER_LANDSCAPE_HOME_SCREEN, "right", async (send, minLeft, maxRight) => {
    const workspaceToolbarSel = '[role="toolbar"][data-home-toolbar="right"]:not([hidden])';
    const workspaceBoardSel = `${workspaceToolbarSel} button[aria-label^="Board"]`;
    const workspaceOverviewSel = `${workspaceToolbarSel} button[aria-label="Overview"]`;
    const overviewToolbarSel = '[data-testid="activity-sidebar"] [role="toolbar"][data-home-toolbar="right"]';
    const overviewBoardSel = `${overviewToolbarSel} button[aria-label^="Board"]`;
    const overviewOverviewSel = `${overviewToolbarSel} button[aria-label="Overview"]`;

    await evaluate(send, "window.overviewPane('other')");
    await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(workspaceOverviewSel)}))`, "Duo landscape gutter Overview");
    await settleFiniteAnimations(send);
    const boardOpen = await evaluate(send, readCenter(workspaceBoardSel));
    const landscapeRailMark = await readSelectorRect(send, '[data-testid="rail-mark"]');
    const workspaceOverview = await evaluate(send, readCenter(workspaceOverviewSel));
    const inRailBrand = await evaluate(send, `Boolean(document.querySelector('[data-testid="rail-brand"] [data-testid="board-toggle"]'))`);
    assertGutterCenter("landscape open Board", boardOpen, null, minLeft, maxRight);
    assertGutterCenter("landscape workspace Overview", workspaceOverview, null, minLeft, maxRight);
    if (inRailBrand || boardOpen.pressed !== "true") {
      throw new Error(`Duo landscape open Board contract failed: inRailBrand=${inRailBrand} board=${JSON.stringify(boardOpen)}`);
    }

    await clickControl(send, workspaceBoardSel);
    await waitForDom(send, `document.querySelector('[data-testid="board-split"]')?.getAttribute('data-board') === 'collapsed'`, "Duo landscape board collapsed");
    await settleFiniteAnimations(send);
    const boardCollapsed = await evaluate(send, readCenter(workspaceBoardSel));
    const landscapeCollapsedMark = await readSelectorRect(send, '[data-testid="topbar-mark"]');
    const landscapeMarkError = markDriftError("Duo landscape collapsed topbar mark", landscapeCollapsedMark, landscapeRailMark, {
      anchorLeft: MARK_ANCHOR_LEFT,
    });
    if (landscapeMarkError) throw new Error(landscapeMarkError);
    assertGutterCenter("landscape collapsed Board", boardCollapsed, boardOpen, minLeft, maxRight);
    if (boardCollapsed.pressed !== "false") {
      throw new Error(`Duo landscape collapsed Board aria-pressed=${boardCollapsed.pressed}, want false`);
    }

    await clickControl(send, workspaceOverviewSel);
    await waitForDom(send, `Boolean(document.querySelector(${JSON.stringify(overviewOverviewSel)}))`, "Duo landscape Overview gutter");
    await settleFiniteAnimations(send);
    await assertUnclippedByAncestors(send, "Duo landscape Overview", overviewToolbarSel);
    const overviewBoard = await evaluate(send, readCenter(overviewBoardSel));
    const overviewOverview = await evaluate(send, readCenter(overviewOverviewSel));
    assertGutterCenter("landscape Overview modal Board", overviewBoard, boardOpen, minLeft, maxRight);
    assertGutterCenter("landscape Overview modal Overview", overviewOverview, workspaceOverview, minLeft, maxRight);

    return { boardOpen, boardCollapsed, workspaceOverview, overviewBoard, overviewOverview };
  });

  console.log(`shellguard Duo Home Screen gutter: ${JSON.stringify({ outerRight: { sessions: outerByEdge.right.drawerSessions, overview: outerByEdge.right.workspaceOverview }, outerLeft: { sessions: outerByEdge.left.drawerSessions, overview: outerByEdge.left.workspaceOverview }, landscape: { board: landscape.boardOpen, overview: landscape.workspaceOverview } })}`);
}

async function measureCreateButtonRowClearance(send, label) {
  return evaluate(
    send,
    `(() => {
    const createButton = document.querySelector('[data-testid="rail-new-session"]');
    const rail = document.querySelector('[data-sidebar-rail]');
    if (!createButton || !rail) {
      return { label: ${JSON.stringify(label)}, missing: true, hasCreate: Boolean(createButton), hasRail: Boolean(rail) };
    }
    const dialog = rail.closest('[role="dialog"]');
    const scroller = dialog
      ? rail.parentElement
      : [...rail.children].find(el => ['auto', 'scroll'].includes(getComputedStyle(el).overflowY)) ?? null;
    if (!scroller) {
      return { label: ${JSON.stringify(label)}, missingScroller: true };
    }
    const insideScroller = scroller.contains(createButton);
    const hasDialogFooter = Boolean(dialog && dialog.querySelector('footer'));
    const maxScroll = Math.max(0, scroller.scrollHeight - scroller.clientHeight);
    const originalScrollTop = scroller.scrollTop;
    const scrollerRect = scroller.getBoundingClientRect();
    const initialCreateRect = createButton.getBoundingClientRect();
    const floatsInsideScroller =
      initialCreateRect.bottom <= scrollerRect.bottom + 1 &&
      initialCreateRect.top >= scrollerRect.top - 1 &&
      initialCreateRect.right <= scrollerRect.right + 1;
    const centerHit = document.elementFromPoint(
      initialCreateRect.left + initialCreateRect.width / 2,
      initialCreateRect.top + initialCreateRect.height / 2,
    );
    scroller.scrollTop = maxScroll;
    const endCreateRect = createButton.getBoundingClientRect();
    let checkedTriggers = 0;
    let lastTriggerBottom = null;
    for (const marker of scroller.querySelectorAll('[data-session-actions-ref]')) {
      const r = marker.closest('button')?.getBoundingClientRect();
      if (!r || r.width <= 0 || r.height <= 0) continue;
      checkedTriggers++;
      if (lastTriggerBottom === null || r.bottom > lastTriggerBottom) lastTriggerBottom = r.bottom;
    }
    scroller.scrollTop = originalScrollTop;
    return {
      label: ${JSON.stringify(label)},
      insideScroller,
      hasDialogFooter,
      floatsInsideScroller,
      createHitTestable: Boolean(centerHit && createButton.contains(centerHit)),
      checkedTriggers,
      lastTriggerBottom,
      endCreateTop: endCreateRect.top,
    };
  })()`,
  );
}

function assertCreateButtonRowClearance(sample) {
  const failures = [];
  if (sample.missing || sample.missingScroller) {
    failures.push(`${sample.label}: missing create button or rail scroller: ${JSON.stringify(sample)}`);
    return failures;
  }
  if (!sample.insideScroller) {
    failures.push(`${sample.label}: rail-new-session must float inside the scrollable list, not in an external footer`);
  }
  if (sample.hasDialogFooter) {
    failures.push(`${sample.label}: non-gutter mobile drawer rendered an external Sheet footer below the list`);
  }
  if (!sample.floatsInsideScroller) {
    failures.push(`${sample.label}: floating rail-new-session escaped its scroller bounds: ${JSON.stringify(sample)}`);
  }
  if (!sample.createHitTestable) {
    failures.push(`${sample.label}: rail-new-session center failed hit-test`);
  }
  if (sample.checkedTriggers === 0) {
    failures.push(`${sample.label}: zero visible session row '...' triggers measured`);
  }
  if (sample.lastTriggerBottom === null || sample.lastTriggerBottom > sample.endCreateTop + 1) {
    failures.push(
      `${sample.label}: final row trigger (bottom=${sample.lastTriggerBottom}) did not clear floating rail-new-session (top=${sample.endCreateTop}) at max scroll`,
    );
  }
  return failures;
}

async function main() {
  let guard;
  try {
    guard = await startBrowserGuard({
      frontend: FRONTEND,
      profilePrefix: "shellguard-chrome-",
      viteConfigFile: "scripts/shellguard/settingsGeometry.vite.config.mjs",
      // Headless hosts may have no pointer hardware. These Chromium settings
      // supply a hover-capable mouse, touch emulation still owns phone cases.
      chromeArgs: [
        "--blink-settings=availableHoverTypes=2,primaryHoverType=2,availablePointerTypes=4,primaryPointerType=4",
      ],
    });
  } catch (error) {
    throw new Error(describeBrowserStartupFailure({ error, subsystem: "launch" }));
  }
  const { vitePort, cleanup } = guard;
  let cdpEndpoint;

  try {
    const viteDeadline = createStartupDeadline();
    try {
      await waitForHttp(`http://127.0.0.1:${vitePort}/shellguard.html`, "vite dev server", guard.getViteLaunchError, {
        signal: viteDeadline.signal,
      });
    } catch (error) {
      throw new Error(describeBrowserStartupFailure({ error, subsystem: "vite", viteStderr: guard.getViteError() }));
    } finally {
      viteDeadline.clear();
    }
    cdpEndpoint = await waitForBrowserReady(guard);
    // The measurements share this tab, named by id: Chrome keeps listing a tab
    // for a moment after /json/close, so "the first listed page" can be the
    // click-geometry tab just closed, whose socket fails or never answers (#3895).
    const sharedTab = await openPage(cdpEndpoint, "about:blank");
    for (const duoClient of ["tab", "Home Screen", "hosted app"]) {
      await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, { ...DUO_INNER_PORTRAIT, duoClient }, "true");
    }
    await measureDuoEdgeGutter(cdpEndpoint, sharedTab.id, vitePort);
    console.log(`shellguard click geometry: ${JSON.stringify(await checkMovingControls(cdpEndpoint, clickControl))}`);
    const result = await measureOnPage(
      cdpEndpoint,
      sharedTab.id,
      vitePort,
      VIEWPORT,
      "(async () => { await window.applyShellNavigationDelta(); const renders = window.measureRailRenderCounts(); return JSON.stringify({ ...window.measureShell(), paneFooters: window.measurePaneFooters(), counts: renders.counts, changedRowID: renders.changedRowID, visibleRowIDs: renders.visibleRowIDs }); })()",
    );
    const dockResize = await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, VIEWPORT, measureDockResize);
    const floatingDock = await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, VIEWPORT, measureFloatingDock);
    // Both mobile measurements come from ONE page load of the emulated phone:
    // the sidebar geometry and the tap-floor audit need the same context.
    const mobile = await measureOnPage(
      cdpEndpoint,
      sharedTab.id,
      vitePort,
      MOBILE_VIEWPORT,
      'JSON.stringify({ sidebar: { ...window.measureMobileSidebar(), railFilter: document.querySelector(\'[role="dialog"] [data-testid="rail-filter"][role="searchbox"][type="text"]\') !== null }, tap: window.measureTapTargets() })',
    );
    const phoneSearchPalette = await measureOnPage(
      cdpEndpoint,
      sharedTab.id,
      vitePort,
      PHONE_PALETTE_VIEWPORT,
      measurePhoneSearchPalette,
    );
    // The header at the rail's own width floor on a coarse pointer. measureOnPage
    // already fails the whole case when the row overflows the rail, so this
    // measurement's job is to put the rail AT that floor and report what the
    // row and the wordmark did there.
    const touchMin = await measureOnPage(
      cdpEndpoint,
      sharedTab.id,
      vitePort,
      TOUCH_DESKTOP_VIEWPORT,
      `JSON.stringify((() => {
        const clamp = document.querySelector('[data-testid="rail-resize-handle"]');
        const rail = document.querySelector('[data-testid="rail"]');
        const wordmark = document.querySelector('[data-testid="rail-wordmark"]');
        const min = clamp ? Number(clamp.getAttribute("aria-valuemin")) : null;
        if (min === null || !rail) return { min, applied: false };
        rail.style.setProperty("--rail-width", min + "px");
        const rb = rail.getBoundingClientRect();
        const buttons = [...document.querySelectorAll('[data-testid="rail-brand"] button')];
        return {
          min,
          applied: true,
          coarse: matchMedia("(any-pointer: coarse)").matches,
          railWidth: rb.width,
          railRight: rb.right,
          lastButtonRight: buttons.length ? buttons[buttons.length - 1].getBoundingClientRect().right : null,
          wordmarkClipped: wordmark ? wordmark.scrollWidth > wordmark.clientWidth + 1 : null,
        };
      })())`,
    );
    // The focus-scroll guard (#6838): its own page load, because the fixture
    // scrolls the rail and inserts a block above the trigger - neither belongs
    // in the page the page-height measurement above reads.
    const focusScroll = await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, VIEWPORT, measureFocusScroll);
    const focusScrollFailures = assertFocusScroll(focusScroll);
    // The Three-lines rail's always-visible menu needs its own page: the case
    // flips the rail's layout pref at runtime, which the shared page above
    // must not inherit.
    const flatRailMenu = await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, VIEWPORT, measureFlatRowMenu);
    const flatRailMenuFailures = assertFlatRowMenu(flatRailMenu);
    const collapsedDesktop = await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, VIEWPORT, measureCollapsedChips);
    const collapsedTouchDesktop = await measureOnPage(
      cdpEndpoint,
      sharedTab.id,
      vitePort,
      TOUCH_DESKTOP_VIEWPORT,
      measureCollapsedChips,
    );
    const collapsedChipsFailures = [
      ...assertCollapsedChips(collapsedDesktop, "collapsed chips 1400px"),
      ...assertCollapsedChips(collapsedTouchDesktop, "collapsed chips 1180px touch"),
    ];
    const tabletSplit = await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, TABLET_VIEWPORT, measureTabletSplit);
    const tabletSplitFailures = assertTabletSplit(tabletSplit);
    await measureOnPage(cdpEndpoint, sharedTab.id, vitePort, IPAD_VIEWPORT, measureWideIPad);
    const {
      pointer,
      narrowest,
      widest,
      beforeArrowUp,
      arrowUpRows,
      largerText,
      roomy,
      desktopBefore,
      desktopAfter,
      roomyFits,
      paneScrollCapture,
      paneScrollCollapsed,
      paneScrollReopened,
      paneScrollPhone,
    } = tabletSplit;
    console.log(
      `shellguard tablet usability: ${JSON.stringify({
        pointer,
        min: narrowest.board.width,
        minToggleHit: narrowest.toggleHit,
        max: widest.board.width,
        pane: widest.pane.width,
        find: widest.find,
        beforeArrowUp,
        arrowUpRows,
        paneScroll: {
          capture: paneScrollCapture,
          collapsed: paneScrollCollapsed,
          reopened: paneScrollReopened,
          phone: paneScrollPhone,
        },
        largerText: largerText.map(([font, { find, pane }]) => ({ font, find, pane: pane.width })),
        savedWidth: { desktopBefore, roomy: roomy.board.width, desktopAfter, fittingTablet: roomyFits.board.width },
      })}`,
    );
    if (focusScrollFailures.length === 0) {
      console.log(
        `shellguard focus scroll: PASS - dismissed to rail row ${focusScroll.triggerRef}'s menu trigger ` +
          `with the row's actions reveal held by the fixture and the rail body's scrollTop unchanged at ` +
          `${focusScroll.pushed.scrollTopBefore}`,
      );
    }
    if (flatRailMenuFailures.length === 0) {
      console.log(
        `shellguard Three-lines rail menu: PASS - row ${flatRailMenu.rowRef}'s menu is visible and ` +
          `hit-testable with the pointer parked outside every session row`,
      );
    }
    if (collapsedChipsFailures.length === 0) {
      console.log(
        `shellguard collapsed chips: PASS - 1400px workspace=${collapsedDesktop.single.workspace.width}px/${collapsedDesktop.single.content.width}px ` +
          `sidebar=${collapsedDesktop.single.showSidebar.top}..${collapsedDesktop.single.showSidebar.bottom}px ` +
          `overview=${collapsedDesktop.single.showOverview.top}..${collapsedDesktop.single.showOverview.bottom}px ` +
          `in header=${collapsedDesktop.single.header.top}..${collapsedDesktop.single.header.bottom}px; ` +
          `1180px touch workspace=${collapsedTouchDesktop.single.workspace.width}px/${collapsedTouchDesktop.single.content.width}px ` +
          `sidebar=${collapsedTouchDesktop.single.showSidebar.top}..${collapsedTouchDesktop.single.showSidebar.bottom}px ` +
          `in header=${collapsedTouchDesktop.single.header.top}..${collapsedTouchDesktop.single.header.bottom}px`,
      );
    }
    if (tabletSplitFailures.length === 0) {
      console.log(
        `shellguard tablet split: PASS - board y=${tabletSplit.open.board.top}..${tabletSplit.open.board.bottom} ` +
          `w=${tabletSplit.open.board.width}px (resized=${tabletSplit.resized?.board?.width}px), ` +
          `topbar x=${tabletSplit.open.topbar.left}, handle x=${tabletSplit.open.resizeHandle.left}..${tabletSplit.open.resizeHandle.right}, ` +
          `open toggle in rail-brand x=${tabletSplit.open.toggle.left}, collapsed toggle in topbar x=${tabletSplit.collapsed.toggle.left}`,
      );
    }
    const failures = [
      ...assertResult(result),
      ...assertDeltaRenders(result),
      ...assertPaneFooters(result.paneFooters),
      ...assertDockResize(dockResize),
      ...assertFloatingDock(floatingDock),
      ...assertMobileResult(mobile.sidebar),
      ...assertTapTargets(mobile.tap),
      ...assertPhoneSearchPalette(phoneSearchPalette),
      ...assertTouchRailMinimum(touchMin),
      ...focusScrollFailures,
      ...flatRailMenuFailures,
      ...collapsedChipsFailures,
      ...tabletSplitFailures,
    ];
    for (const viewport of OVERVIEW_VIEWPORTS) {
      for (const theme of OVERVIEW_THEMES) {
        for (const childGesture of viewport.mobile ? ["close", "escape"] : [null]) {
          const label = `Overview ${viewport.width}px ${theme} XL${childGesture ? ` child ${childGesture}` : ""}`;
          try {
            const overview = await overviewOnPage(cdpEndpoint, vitePort, viewport, theme, childGesture);
            failures.push(...overview.failures.map((failure) => `${label}: ${failure}`));
            console.log(`${label}: ${JSON.stringify(overview.result)}`);
          } catch (error) {
            failures.push(`${label}: ${error.message}`);
          }
        }
      }
    }
    const delayedFloatingDock = await measureDelayedFloatingDock(
      cdpEndpoint,
      `http://127.0.0.1:${vitePort}/shellguard.html`,
      BOOT,
      VIEWPORT,
      measureFloatingDock,
    );
    failures.push(...assertFloatingDock(delayedFloatingDock));
    console.log(`shellguard delayed workspace: ${JSON.stringify(delayedFloatingDock)}`);
    failures.push(...(await checkSessionHoverCards(cdpEndpoint, vitePort)));
    failures.push(...(await checkSettingsGeometry(cdpEndpoint, vitePort)));
    failures.push(...(await checkTopBarDrawerPlacement(cdpEndpoint, vitePort)));
    if (failures.length === 0) {
      console.log(
        `shellguard ok: document ${result.document.scrollHeight}px in a ${result.viewport.height}px viewport, ` +
          `rail body scrolls (${result.railBody.scrollHeight}px in ${result.railBody.clientHeight}px), ` +
          `${result.treeRows} tree rows; mobile Sheet body scrolls (${mobile.sidebar.panelBody.scrollHeight}px in ${mobile.sidebar.panelBody.clientHeight}px); ` +
          `${mobile.tap.measured} mobile tap targets all >= ${mobile.tap.min}px; ` +
          `${result.paneFooters.panes.length} pane-local footers stay within their panes; Dockview native resize keeps the document bounded; ` +
          "floating placement, overhang and native input survive resize",
      );
      console.log(
        `shellguard render isolation: changed=${result.changedRowID} count=${result.counts[result.changedRowID] ?? 0}; ` +
          `visible=${result.visibleRowIDs.length}; counts=${JSON.stringify(result.counts)}; ` +
          `visibleRowIDs=${JSON.stringify(result.visibleRowIDs)}`,
      );
      console.log(
        `shellguard Dockview resize: ${JSON.stringify(dockResize)}; floating: ${JSON.stringify(floatingDock)}`,
      );
    } else {
      for (const failure of failures) console.error(`shellguard FAIL: ${failure}`);
      // The rail's ancestor chain is the evidence a height fix is aimed at:
      // print it on failure so the broken link is named, not inferred.
      console.error("rail ancestor chain (innermost first):");
      for (const link of result.chain ?? []) {
        console.error(`  ${link.selector} height=${link.height.toFixed(1)} ${JSON.stringify(link.computed)}`);
      }
      console.error(`railBody: ${JSON.stringify(result.railBody)}`);
      console.error(`mobile sidebar: ${JSON.stringify(mobile.sidebar)}`);
      console.error("sub-floor tap targets in the mobile session list:");
      for (const o of mobile.tap.offenders.slice(0, 20)) {
        console.error(`  ${o.selector} ${JSON.stringify(o.box)}`);
      }
      console.error(`experiments: ${JSON.stringify(result.experiments)}`);
      console.error("positioned elements under the rail:");
      for (const el of result.positioned ?? []) {
        console.error(`  ${el.selector} ${el.position} offsetParent=${el.offsetParent} ${JSON.stringify(el.box)}`);
      }
      console.error(
        `scrollingElement=${result.scrollingElement} html overflowY=${result.htmlOverflowY} ` +
          `body scrollHeight=${result.body.scrollHeight} box=${JSON.stringify(result.body.box)} overflowY=${result.body.overflowY}`,
      );
      for (const child of result.body.children) {
        console.error(`  body child ${child.selector} position=${child.position} ${JSON.stringify(child.box)}`);
      }
      process.exitCode = 1;
    }
  } finally {
    await cleanup();
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((error) => {
    console.error(error instanceof Error ? error.message : String(error));
    process.exitCode = 1;
  });
}
