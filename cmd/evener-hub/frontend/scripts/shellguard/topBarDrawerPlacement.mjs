// Real-geometry proof of the phone top bar's drawer placement: on the
// welcome pane the Sessions trigger sits at the visual leading edge beside a
// centered title (the bar row-reverses while the trigger keeps one mounted
// node), and a Back-owning pane keeps the trigger trailing. The source-text
// contract in StackHost.test.tsx cannot see the rendered box, so this guard
// measures it in the real shell.
import assert from "node:assert/strict";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  applyViewport,
  clearViewportOverride,
  closePage,
  connectPage,
  evaluate,
  navigateTo,
  openPage,
  retireDocumentStorage,
} from "../browserGuardCdp.mjs";
import { startBrowserGuard, waitForBrowserReady } from "../browserGuardProcess.mjs";

const MOBILE_VIEWPORT = { width: 390, height: 844, mobile: true, touch: true };

async function wait(send, predicate) {
  await evaluate(
    send,
    `(async () => {
    const deadline = performance.now() + 15000;
    while (!(${predicate})) {
      if (performance.now() > deadline) throw new Error('top bar placement did not settle');
      await new Promise(resolve => requestAnimationFrame(resolve));
    }
  })()`,
  );
}

async function settle(send) {
  await evaluate(
    send,
    `(async () => {
    const deadline = performance.now() + 15000;
    for (;;) {
      await new Promise(resolve => requestAnimationFrame(resolve));
      const running = document.getAnimations().filter(
        a => a.effect?.getTiming().iterations !== Infinity && a.playState !== 'finished',
      );
      if (running.length === 0) return;
      if (performance.now() > deadline) throw new Error('animations did not settle');
    }
  })()`,
  );
}

async function measureTopBar(send) {
  return evaluate(
    send,
    `(() => {
    const bar = document.querySelector('[data-testid="topbar"]');
    const sessions = bar?.querySelector('button[aria-label^="Sessions"]');
    const back = bar?.querySelector('button[aria-label="Back"]');
    const mark = bar?.querySelector('[data-testid="topbar-mark"]');
    const title = bar?.querySelector('[data-testid="topbar-title"]');
    if (bar === null || sessions === null || title === null) return null;
    const sessionsRect = sessions.getBoundingClientRect();
    const backRect = back?.getBoundingClientRect() ?? null;
    const markRect = mark?.getBoundingClientRect() ?? null;
    const titleRect = title.getBoundingClientRect();
    return {
      drawerLeads: bar.hasAttribute('data-drawer-leads'),
      isSession: bar.getAttribute('data-session') === 'true',
      sessions: { left: sessionsRect.left, right: sessionsRect.right, top: sessionsRect.top, bottom: sessionsRect.bottom },
      back: backRect ? { left: backRect.left, right: backRect.right, top: backRect.top, bottom: backRect.bottom } : null,
      mark: markRect ? { left: markRect.left, right: markRect.right, top: markRect.top, bottom: markRect.bottom } : null,
      title: { left: titleRect.left, right: titleRect.right },
      barWidth: bar.getBoundingClientRect().width,
    };
  })()`,
  );
}

async function measureHideSessions(send) {
  return evaluate(
    send,
    `(() => {
      const btn = document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]');
      const r = btn?.getBoundingClientRect();
      const drawerMark = document.querySelector('[role="dialog"] [data-testid="drawer-mark"]')?.getBoundingClientRect();
      return r
        ? {
            left: r.left,
            right: r.right,
            top: r.top,
            bottom: r.bottom,
            hasSvg: Boolean(btn.querySelector('svg')),
            drawerMark:
              drawerMark && drawerMark.width > 0 && drawerMark.height > 0
                ? { left: drawerMark.left, right: drawerMark.right, top: drawerMark.top, bottom: drawerMark.bottom }
                : null,
          }
        : null;
    })()`,
  );
}

const MARK_ANCHOR_LEFT = 16;

function assertMarkLeadsBar(result, label, leadKey) {
  const lead = result[leadKey];
  assert.ok(
    result.mark !== null &&
      lead !== null &&
      Math.abs(result.mark.left - MARK_ANCHOR_LEFT) <= 1 &&
      result.mark.right <= lead.left + 0.5 &&
      lead.right <= result.title.left + 0.5,
    `the ${label} topbar mark must anchor at x=${MARK_ANCHOR_LEFT} ahead of ${leadKey} and title (${JSON.stringify(result)})`,
  );
}

function assertDrawerMarkMatchesTopBar(hide, bar, label) {
  assert.ok(
    hide?.drawerMark &&
      bar.mark &&
      Math.abs(hide.drawerMark.left - bar.mark.left) <= 1 &&
      Math.abs(hide.drawerMark.top - bar.mark.top) <= 1,
    `${label} drawer mark (${JSON.stringify(hide?.drawerMark)}) must match topbar mark (${JSON.stringify(bar.mark)})`,
  );
}

export async function checkTopBarDrawerPlacement(endpoint, vitePort) {
  const failures = [];
  const target = await openPage(endpoint, "about:blank");
  const page = await connectPage(endpoint, target.id);
  const { send } = page;
  try {
    await retireDocumentStorage(send);
    await send("Page.addScriptToEvaluateOnNewDocument", { source: "try { localStorage.clear(); } catch {}" });
    await applyViewport(send, MOBILE_VIEWPORT);
    await navigateTo(page, `http://127.0.0.1:${vitePort}/shellguard.html`, {
      bootExpression: "typeof window.settledShell !== 'undefined'",
      bootLabel: "top bar placement fixture",
    });
    await evaluate(send, "window.settledShell");
    await wait(send, `document.querySelector('[data-testid="topbar-title"]')?.textContent === 'Welcome'`);
    // The welcome backstop auto-opens the Sessions drawer (the rail lives
    // inside it); close it first so the Welcome top bar's geometry is measurable.
    await settle(send);
    if (await evaluate(send, `!!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`)) {
      await evaluate(send, `document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]').click()`);
      await wait(send, `!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
    }
    const welcome = await measureTopBar(send);
    console.log(`top bar welcome 390px: ${JSON.stringify(welcome)}`);
    try {
      assert.notEqual(welcome, null, "the welcome top bar renders its title and trigger");
      if (welcome === null) throw new Error("unreachable");
      assert.equal(welcome.drawerLeads, true, "the Back-less welcome bar marks the trigger to lead");
      assert.ok(
        welcome.sessions.right <= welcome.title.left + 0.5,
        `the Sessions trigger sits left of the title (${welcome.sessions.right} > ${welcome.title.left})`,
      );
      assertMarkLeadsBar(welcome, "Welcome", "sessions");
      const titleCenter = (welcome.title.left + welcome.title.right) / 2;
      assert.ok(
        Math.abs(titleCenter - welcome.barWidth / 2) <= 0.5,
        `the Welcome title stays centered (${titleCenter} vs ${welcome.barWidth / 2})`,
      );
      await evaluate(send, `document.querySelector('[data-testid="topbar"] button[aria-label^="Sessions"]').click()`);
      await wait(send, `!!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
      const welcomeHide = await measureHideSessions(send);
      assert.ok(
        welcomeHide?.hasSvg &&
          Math.abs(welcomeHide.left - welcome.sessions.left) <= 1 &&
          Math.abs(welcomeHide.top - welcome.sessions.top) <= 1,
        `Welcome Hide Sessions (${JSON.stringify(welcomeHide)}) must align with top-left opener (${JSON.stringify(welcome.sessions)})`,
      );
      assertDrawerMarkMatchesTopBar(welcomeHide, welcome, "Welcome");
      await evaluate(send, `document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]').click()`);
      await wait(send, `!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
    } catch (error) {
      failures.push(`welcome: ${error.message}`);
    }
    await evaluate(
      send,
      `(async () => {
      const { navigate } = await import('/src/shell/routing.ts');
      navigate('/settings');
    })()`,
    );
    await wait(send, `!!document.querySelector('[data-testid="topbar"] button[aria-label="Back"]')`);
    const settings = await measureTopBar(send);
    console.log(`top bar settings 390px: ${JSON.stringify(settings)}`);
    try {
      assert.notEqual(settings, null, "the settings top bar renders its title and trigger");
      if (settings === null) throw new Error("unreachable");
      assert.equal(settings.drawerLeads, false, "a Back-owning pane keeps the bar in normal order");
      assertMarkLeadsBar(settings, "Settings", "back");
      assert.ok(
        settings.sessions.left >= settings.title.right - 0.5,
        `the Sessions trigger stays right of the title behind Back (${settings.sessions.left} < ${settings.title.right})`,
      );
      await evaluate(send, `document.querySelector('[data-testid="topbar"] button[aria-label^="Sessions"]').click()`);
      await wait(send, `!!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
      const settingsHide = await measureHideSessions(send);
      assert.ok(
        settingsHide?.hasSvg &&
          Math.abs(settingsHide.right - settings.sessions.right) <= 1 &&
          Math.abs(settingsHide.top - settings.sessions.top) <= 1,
        `Settings Hide Sessions (${JSON.stringify(settingsHide)}) must align with top-right opener (${JSON.stringify(settings.sessions)})`,
      );
      assertDrawerMarkMatchesTopBar(settingsHide, settings, "Settings");
      await evaluate(send, `document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]').click()`);
      await wait(send, `!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
    } catch (error) {
      failures.push(`settings: ${error.message}`);
    }
    await evaluate(send, "window.overviewPane('other')");
    await wait(send, `!!document.querySelector('[data-testid="topbar"][data-session="true"] button[aria-label^="Sessions"]')`);
    await settle(send);
    const session = await measureTopBar(send);
    console.log(`top bar session 390px: ${JSON.stringify(session)}`);
    try {
      assert.notEqual(session, null, "the session top bar renders its title and trigger");
      if (session === null) throw new Error("unreachable");
      assert.equal(session.isSession, true, "the session top bar marks data-session=true");
      assert.ok(
        session.sessions.right <= session.title.left + 0.5,
        `the session Sessions trigger sits left of the title (${session.sessions.right} > ${session.title.left})`,
      );
      assertMarkLeadsBar(session, "session", "sessions");
      await evaluate(send, `document.querySelector('[data-testid="topbar"] button[aria-label^="Sessions"]').click()`);
      await wait(send, `!!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
      const sessionHide = await measureHideSessions(send);
      assert.ok(
        sessionHide?.hasSvg &&
          Math.abs(sessionHide.left - session.sessions.left) <= 1 &&
          Math.abs(sessionHide.top - session.sessions.top) <= 1,
        `Session Hide Sessions (${JSON.stringify(sessionHide)}) must align with top-left opener (${JSON.stringify(session.sessions)})`,
      );
      assertDrawerMarkMatchesTopBar(sessionHide, session, "Session");
      await evaluate(send, `document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]').click()`);
      await wait(send, `!document.querySelector('[role="dialog"] button[aria-label="Hide Sessions"]')`);
      await settle(send);
    } catch (error) {
      failures.push(`session: ${error.message}`);
    }
    // Fine-pointer tablet-width window (820x800, no touch): controls use the
    // 44px tap floor under max-width: 899px, so the expanded Board mark and
    // collapsed topBar mark must keep the exact same (x=16, y=18) coordinates.
    await clearViewportOverride(send);
    await applyViewport(send, { width: 820, height: 800, mobile: false, touch: false });
    await wait(send, `!!document.querySelector('[data-testid="board-split"][data-board="visible"] [data-testid="rail-mark"]')`);
    await settle(send);
    try {
      const fineOpen = await evaluate(
        send,
        `(() => {
          const r = document.querySelector('[data-testid="rail-mark"]')?.getBoundingClientRect();
          return {
            coarse: matchMedia('(any-pointer: coarse)').matches,
            mark: r ? { left: r.left, right: r.right, top: r.top, bottom: r.bottom } : null,
          };
        })()`,
      );
      assert.equal(fineOpen.coarse, false, "820x800 desktop window must not match (any-pointer: coarse)");
      await evaluate(send, `document.querySelector('[data-testid="board-column"] [data-testid="board-toggle"]').click()`);
      await wait(send, `document.querySelector('[data-testid="board-split"]')?.getAttribute('data-board') === 'collapsed'`);
      await settle(send);
      const fineCollapsed = await evaluate(
        send,
        `(() => {
          const r = document.querySelector('[data-testid="topbar-mark"]')?.getBoundingClientRect();
          return r ? { left: r.left, right: r.right, top: r.top, bottom: r.bottom } : null;
        })()`,
      );
      console.log(`tablet split fine-pointer 820x800: ${JSON.stringify({ open: fineOpen.mark, collapsed: fineCollapsed })}`);
      assert.ok(
        fineOpen.mark &&
          fineCollapsed &&
          Math.abs(fineOpen.mark.left - MARK_ANCHOR_LEFT) <= 1 &&
          Math.abs(fineCollapsed.left - fineOpen.mark.left) <= 1 &&
          Math.abs(fineCollapsed.top - fineOpen.mark.top) <= 1,
        `820x800 fine-pointer collapsed mark (${JSON.stringify(fineCollapsed)}) must match Board rail mark (${JSON.stringify(fineOpen.mark)})`,
      );
    } catch (error) {
      failures.push(`fine-pointer tablet split: ${error.message}`);
    }
  } catch (error) {
    failures.push(`top bar placement: ${error.stack}`);
  } finally {
    page.close();
    await closePage(endpoint, target.id);
  }
  return failures;
}

async function main() {
  const frontend = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
  const guard = await startBrowserGuard({
    frontend,
    profilePrefix: "top-bar-placement-chrome-",
    viteConfigFile: "scripts/shellguard/settingsGeometry.vite.config.mjs",
  });
  try {
    const endpoint = await waitForBrowserReady(guard);
    const failures = await checkTopBarDrawerPlacement(endpoint, guard.vitePort);
    for (const failure of failures) console.error(failure);
    if (failures.length) process.exitCode = 1;
  } finally {
    await guard.cleanup();
  }
}
if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((error) => {
    console.error(error instanceof Error ? error.message : String(error));
    process.exitCode = 1;
  });
}
