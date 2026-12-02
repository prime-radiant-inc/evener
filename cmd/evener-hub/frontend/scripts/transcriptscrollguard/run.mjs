#!/usr/bin/env node
// transcriptscrollguard - drives the REAL Session transcript in headless
// Chrome and verifies the jump-to-latest pill end to end: a dynamic,
// variable-height transcript overflows its scroll container; a real scroll
// away from the bottom reveals the pill via the NATIVE scroll event; large
// turns appended while away leave the virtualizer holding only estimates for
// them; clicking the pill scrolls to the TRUE bottom and the landing's own
// native scroll event clears the pill - held through the virtualizer's
// post-jump measurement corrections. Settled at the bottom, the transcript
// must then re-anchor to the true bottom when its content grows (#917) and
// when its scroll port shrinks under it (the pane header growing).
//
// This is the browser guard for the jump-to-bottom fix (PR #851): the jsdom
// suite covers the hook with stubbed geometry and manually dispatched scroll
// events, which cannot exercise real VirtualList scrolling, dynamic
// measurement, native scroll-event delivery, or post-jump corrections - the
// exact browser failure mode the fix targets (jsdom computes no layout -
// kata tzqz). Deterministic: no hub, no credentials, no shared dev server.
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  applyViewport,
  clearViewportOverride,
  connectOnlyPage,
  createStartupDeadline,
  evaluate,
  navigateTo,
  waitForFonts,
  waitForHttp,
} from "../browserGuardCdp.mjs";
import { describeBrowserStartupFailure, startBrowserGuard, waitForBrowserReady } from "../browserGuardProcess.mjs";
import { assertNativeViewportWheel } from "./nativeViewport.mjs";

const FRONTEND = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");

// A desktop window. The scripted transcript (42 turns, many of them tall,
// plus 3 appended turns of ~a viewport each) overflows it several times
// over - the exact condition the bug needed.
const VIEWPORT = { width: 1400, height: 900 };

// Bottom-gap tolerance: scrollTop/scrollHeight are subject to sub-pixel
// rounding, so "at the true bottom" is pinned within 1px, mirroring the
// tolerance the fix's own jsdom suite uses for the same assertion.
const BOTTOM_TOLERANCE_PX = 1;

// The unseen-reply open: the turn this browser last saw finished, and the turn
// after it, which carries one of the fixture's tall replies (every sixth turn),
// so its start and the transcript's end cannot share a viewport.
// The landing's tolerance: the hook places within 1.5px, and offsets round.
const UNSEEN_LANDING_TOLERANCE_PX = 2;
const UNSEEN_OPEN = { seen: "turn_35", opensAt: "turn_36" };

// #7682's compact-history pass: one cached cursor per successful page, in
// order. The fixture's three older pages are the same turn's earlier entries,
// the first two hidden-only (so they add no height), and the third the oldest,
// carrying the visible older reply. The dock's compact outer height bounds what
// counts as a compact port here.
const STALL_CURSORS = ["cursor_stall_a", "cursor_stall_b", "cursor_stall_c"];
// The reading-hold passes grow one element by exactly this much inside the
// reader's row. Growth above the reading line must move the port up by it;
// growth below must not move the port at all.
const GROWTH_PX = 120;
// ScrollTop/geometry readback rounds, so the compensated offset is pinned
// within 2px; the reading line itself is held within 1px.
const GROWTH_SCROLL_TOLERANCE_PX = 2;
const READING_DRIFT_TOLERANCE_PX = 1;
// #8025: a text-size change reflows every row while the scroll port keeps its
// exact size, so nothing in the viewport-reflow path fires. The reader's named
// entry must stay at the offset they took it at, in both directions, within
// the rounding of one row's measured edges.
const FONT_VIEWPORT = { width: 382, height: 678, touch: true };
const FONT_ANCHOR_TOP_PX = -23;
const FONT_ANCHOR_DRIFT_TOLERANCE_PX = 2;
// The reader mounted the way the phone mounts it: through the shell's focused
// pane slot, so focusing another pane unmounts it the way Settings does.
const PANE_FOCUS_URL = "transcriptscrollguard.html?paneHost=shell";
const SETTINGS_PANE_ID = "transcriptscrollguard-settings";
// The model's item count going into each request: 40 installed, then one 40-item
// hidden page merged before each next ask. The third page's 5 items (one visible
// reply, four hidden) make 125.
const STALL_ITEMS_BEFORE = [40, 80, 120];
const STALL_FINAL_ITEMS = 125;
const STALL_DOCK_HEIGHT_PX = 420;

// Every post-settle wait, with the setup each needs to reach its own read of the
// transcript: clickPillAndSettle needs a pill, which only exists once the reader
// is away from the bottom. Each `wait` is the harness's own name for that wait,
// so the label asserted below is the label the harness reports. A pane that
// unmounts under one of these must be named BY it, never surfaced as the
// internal "scroll element is not mounted" the reads used to throw.
const MID_PASS_UNMOUNT_WAITS = [
  { wait: "the scroll-away wait", call: "scrollAwayAndWaitForPill" },
  { wait: "the append wait", call: "appendLargeTurns" },
  { wait: "the pill-click wait", call: "clickPillAndSettle", setup: "await window.scrollAwayAndWaitForPill();" },
  { wait: "the content-growth wait", call: "growContentAndSettle" },
  { wait: "the scroll-port-shrink wait", call: "shrinkPortAndSettle" },
];

// The unbooted-page seam (see navigateTo in browserGuardCdp.mjs): a network
// change can kill the dev-server module burst mid-boot while the page still
// fires its load event. transcriptscrollguard.html boots through one entry
// module, src/dev/transcriptscrollguard-entry.tsx, which assigns
// window.waitForTranscriptSettled at module scope - a page whose load event
// fired without that global never booted.
const BOOT = {
  bootExpression: "typeof window.waitForTranscriptSettled !== 'undefined'",
  bootLabel: "the transcriptscrollguard entry global window.waitForTranscriptSettled",
};

// The open-with-history contract every transcript surface holds when a read
// answers with a page plus an olderCursor: the paging row mounted, the page
// actually overflowing its port (a collapsed pane would otherwise settle
// trivially at a 0px bottom gap and read as a pass), no older page auto-fetched
// on open, no jump pill at open, and the landing held at the true bottom across
// the settle. `paneFooter` is the live conversation's own DOM marker: the
// read-only surface is gone from the product, so every pass - the live Session
// and the session-ref transcript pane recovered as the conversation - must
// render the pane footer. A pass that landed on a footer-less view (a
// regression back to a read-only surface) is caught here instead of passing
// tautologically.
function assertPagedOpenContract(failures, label, m, { paneFooter = true } = {}) {
  if (m.errors.length > 0) failures.push(`page errors on ${label} paged open: ${m.errors.join("; ")}`);
  if (m.clientHeight <= 0) {
    failures.push(
      `${label} opened with no scroll-port height (clientHeight ${m.clientHeight}) - the pane did not render`,
    );
  } else if (m.scrollHeight <= m.overflowRequired) {
    failures.push(
      `${label} opened without overflowing its port (scrollHeight ${m.scrollHeight}, clientHeight ${m.clientHeight}, ` +
        `needs more than ${m.overflowRequired}) - the open contract was not exercised`,
    );
  }
  if (!m.pagingRow) failures.push(`${label} opened without the paging row mounted (no olderCursor?)`);
  if (m.listCalls !== 0) {
    failures.push(
      `opening ${label} with older history auto-loaded ${m.listCalls} older page(s); the automatic paging trigger ` +
        "must wait until the reader approaches the top of history",
    );
  }
  if (m.pill) failures.push(`${label} shows the jump pill right after opening a session with older history`);
  if (m.paneFooter !== paneFooter) {
    failures.push(
      `${label} rendered the wrong transcript surface (pane footer present: ${m.paneFooter}, expected ${paneFooter}) ` +
        "- the pass is not exercising the pane it names",
    );
  }
  if (Math.abs(m.bottomGap) > BOTTOM_TOLERANCE_PX) {
    failures.push(
      `${label} opened ${m.bottomGap}px off the true bottom after opening a session with older history ` +
        `(scrollTop ${m.scrollTop}, scrollHeight ${m.scrollHeight}, clientHeight ${m.clientHeight}) - the landing did ` +
        "not hold across the settle",
    );
  }
}

async function main() {
  let guard;
  try {
    guard = await startBrowserGuard({
      frontend: FRONTEND,
      profilePrefix: "transcriptscrollguard-chrome-",
    });
  } catch (error) {
    throw new Error(describeBrowserStartupFailure({ error, subsystem: "launch" }));
  }
  const { vitePort, cleanup } = guard;
  let cdpEndpoint;

  try {
    const viteDeadline = createStartupDeadline();
    try {
      await waitForHttp(
        `http://127.0.0.1:${vitePort}/transcriptscrollguard.html`,
        "vite dev server",
        guard.getViteLaunchError,
        { signal: viteDeadline.signal },
      );
    } catch (error) {
      throw new Error(describeBrowserStartupFailure({ error, subsystem: "vite", viteStderr: guard.getViteError() }));
    } finally {
      viteDeadline.clear();
    }
    cdpEndpoint = await waitForBrowserReady(guard);

    const page = await connectOnlyPage(cdpEndpoint);
    const { send } = page;
    const failures = [];
    let initial = null;
    let landed = null;
    try {
      await assertNativeViewportWheel(cdpEndpoint);
      await applyViewport(send, VIEWPORT);
      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?paged=1&deferRead=1`, BOOT);
      // Fonts FIRST, then settle: a late-arriving webfont changes row
      // geometry, so the settle loop must measure post-font geometry -
      // otherwise a font-driven shift could surface the pill before the
      // scroll-away phase and the pill assertions would pass for the wrong
      // reason.
      await waitForFonts(send);
      // An asynchronous cold-cache/read admission can outlive page boot and
      // fonts. Invoke the actual paged wait while hydration is held, prove it
      // remains pending through ordinary frames, then release the read.
      const deferredOpen = JSON.parse(
        await evaluate(
          send,
          `(async () => {
        let finished = false;
        let failure;
        let failed = false;
        const pending = window.waitForPagedOpenSettled().then(
          result => { finished = true; return result; },
          error => { finished = true; failed = true; failure = error; }
        );
        await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        if (finished) throw failure ?? new Error("paged wait finished before hydration admission");
        if (document.querySelector('[data-testid="transcript-virtual-list"] > div'))
          throw new Error("deferred fixture mounted before its read was released");
        window.releaseTranscriptRead();
        const result = await pending;
        if (failed) throw failure;
        return JSON.stringify(result);
      })()`,
        ),
      );
      assertPagedOpenContract(failures, "the deferred cold-read session", deferredOpen);

      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html`, BOOT);
      await waitForFonts(send);
      initial = JSON.parse(
        await evaluate(send, "(async () => JSON.stringify(await window.waitForTranscriptSettled()))()"),
      );

      // Harness sanity FIRST (docs/developing-evener/testing.md's
      // unfalsifiable-fixture trap): the transcript really overflowed by a
      // large margin before anything about the pill is asserted, and no page
      // error ever fired.
      if (initial.errors.length > 0) failures.push(`page errors: ${initial.errors.join("; ")}`);
      if (initial.clientHeight <= 0) {
        failures.push(
          `scroll container has no height (clientHeight ${initial.clientHeight}) - the harness did not render`,
        );
      } else if (initial.scrollHeight <= initial.overflowRequired) {
        failures.push(
          `transcript did not overflow several times over (scrollHeight ${initial.scrollHeight}, ` +
            `clientHeight ${initial.clientHeight}, needs more than ${initial.overflowRequired})`,
        );
      }
      if (initial.turns !== 42) failures.push(`expected 42 scripted turns in the model, found ${initial.turns}`);
      if (initial.pill)
        failures.push(
          `pill is visible at mount (text: ${JSON.stringify(initial.pillText)}) - the session should open at the bottom`,
        );

      if (failures.length === 0) {
        // A REAL scroll away (scrollTop assignment through CDP - the browser
        // dispatches the native scroll event). The pill must appear from
        // that event, not from a forced dispatch.
        const scrolled = JSON.parse(
          await evaluate(send, "(async () => JSON.stringify(await window.scrollAwayAndWaitForPill()))()"),
        );
        if (scrolled.errors.length > 0)
          failures.push(`page errors after scrolling away: ${scrolled.errors.join("; ")}`);
        if (!scrolled.pill) failures.push("pill did not appear after a real scroll away from the bottom");
        if (scrolled.bottomGap <= 4)
          failures.push(`scroll-away did not leave the bottom (bottomGap ${scrolled.bottomGap})`);

        // New large turns arrive while the reader is away (the production
        // shape: estimate-only rows below the fold).
        const appended = JSON.parse(
          await evaluate(send, "(async () => JSON.stringify(await window.appendLargeTurns()))()"),
        );
        if (appended.errors.length > 0)
          failures.push(`page errors after appending turns: ${appended.errors.join("; ")}`);
        if (appended.turns !== 45) failures.push(`expected 45 turns after the append, found ${appended.turns}`);
        if (!appended.pill) failures.push("pill disappeared when new turns arrived while scrolled away");

        // The behavior under test: click the pill, wait out native scroll
        // events and the virtualizer's post-jump corrections, and the
        // landing must hold at the TRUE bottom with the pill cleared.
        landed = JSON.parse(await evaluate(send, "(async () => JSON.stringify(await window.clickPillAndSettle()))()"));
        if (landed.errors.length > 0) failures.push(`page errors after the jump: ${landed.errors.join("; ")}`);
        if (!landed.settled) {
          const last = landed.tail[landed.tail.length - 1] ?? landed;
          failures.push(
            `jump-to-latest never settled: pill=${last.pill} bottomGap=${last.bottomGap} ` +
              `scrollTop=${last.scrollTop} scrollHeight=${last.scrollHeight} clientHeight=${last.clientHeight} (10s deadline)`,
          );
        } else {
          if (landed.pill) failures.push("pill is still visible after the jump landed at the bottom");
          if (Math.abs(landed.bottomGap) > BOTTOM_TOLERANCE_PX) {
            failures.push(
              `settled ${landed.bottomGap}px above the true bottom (scrollTop ${landed.scrollTop}, ` +
                `scrollHeight ${landed.scrollHeight}, clientHeight ${landed.clientHeight}) - ` +
                `the estimate-derived landing was never corrected to the true bottom`,
            );
          }
          // The settle must HOLD: every frame in the settled tail is at the
          // bottom, so no post-jump measurement correction drifted it short.
          const worst = landed.tail.reduce((max, sample) => Math.max(max, Math.abs(sample.bottomGap)), 0);
          if (worst > BOTTOM_TOLERANCE_PX) {
            failures.push(`the landing drifted off the bottom during the settled tail (worst bottomGap ${worst}px)`);
          }
        }

        // #917: content grows after the transcript has settled at the bottom,
        // with no item append and no scroll event (the late-webfont-swap shape
        // - scrollTop pinned while scrollHeight grows). The transcript must
        // re-anchor to the TRUE bottom and stay there, with no pill: a few
        // pixels short is exactly the stranding the issue measured.
        if (failures.length === 0) {
          const grew = JSON.parse(
            await evaluate(send, "(async () => JSON.stringify(await window.growContentAndSettle()))()"),
          );
          if (grew.errors.length > 0)
            failures.push(`page errors after post-mount content growth: ${grew.errors.join("; ")}`);
          if (grew.scrollHeight <= grew.beforeScrollHeight) {
            failures.push(
              `post-mount content growth never grew the transcript (scrollHeight ${grew.scrollHeight} vs ` +
                `${grew.beforeScrollHeight}) - the fixture did not reproduce a late content change`,
            );
          } else if (!grew.settled) {
            failures.push(
              `transcript never re-anchored to the true bottom after post-mount content growth: ` +
                `bottomGap=${grew.bottomGap} scrollTop=${grew.scrollTop} scrollHeight=${grew.scrollHeight} (8s deadline)`,
            );
          } else {
            if (grew.pill) failures.push("pill appeared after content grew while the reader was at the bottom");
            if (Math.abs(grew.bottomGap) > BOTTOM_TOLERANCE_PX) {
              failures.push(
                `stayed ${grew.bottomGap}px off the true bottom after post-mount content growth ` +
                  `(scrollTop ${grew.scrollTop}, scrollHeight ${grew.scrollHeight}, clientHeight ${grew.clientHeight})`,
              );
            }
            if (grew.scrollTop <= grew.beforeScrollTop) {
              failures.push("scrollTop never advanced to follow the grown content");
            }
          }
        }

        // The scroll port shrinks under a reader at the bottom (the pane
        // header's cadence trace appearing grows the header 4px), with no
        // scroll event and no content resize. The transcript must re-anchor
        // to the TRUE bottom: 4px short is inside isAtBottom's rounding
        // tolerance, so nothing else - not the pill, not the end-anchor -
        // would ever recover it.
        if (failures.length === 0) {
          const shrank = JSON.parse(
            await evaluate(send, "(async () => JSON.stringify(await window.shrinkPortAndSettle()))()"),
          );
          if (shrank.errors.length > 0)
            failures.push(`page errors after the scroll port shrank: ${shrank.errors.join("; ")}`);
          if (shrank.clientHeight >= shrank.beforeClientHeight) {
            failures.push(
              `the header growth never shrank the scroll port (clientHeight ${shrank.clientHeight} vs ` +
                `${shrank.beforeClientHeight}) - the fixture did not reproduce a port shrink`,
            );
          } else if (!shrank.settled) {
            failures.push(
              `transcript never re-anchored to the true bottom after its scroll port shrank: ` +
                `pill=${shrank.pill} bottomGap=${shrank.bottomGap} scrollTop=${shrank.scrollTop} ` +
                `scrollHeight=${shrank.scrollHeight} clientHeight=${shrank.clientHeight} (8s deadline)`,
            );
          }
        }
      }

      // The open-with-history shape: a page plus an olderCursor, so the paging
      // row is mounted and can auto-fill. This pass runs whatever the passes
      // above did - a failure there must not hide this regression coverage.
      // Before the fix the row's old sentinel fired on mount, and the prepend
      // stranded the reader a page short of the bottom.
      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?paged=1`, BOOT);
      await waitForFonts(send);
      const opened = JSON.parse(
        await evaluate(send, "(async () => JSON.stringify(await window.waitForPagedOpenSettled()))()"),
      );
      assertPagedOpenContract(failures, "the live session", opened);
      // Paging must still work: a real scroll to the top drives the near-top
      // trigger and fetches a page. Runs whatever the open assertions found, so
      // a failure there cannot hide this coverage. (One request per tick is
      // useTranscript.test.ts's to prove; a real scroll can legitimately fetch
      // more than one page here, since the helper keeps re-zeroing the port.)
      const scrolled = JSON.parse(
        await evaluate(send, "(async () => JSON.stringify(await window.scrollAwayAndWaitForPill()))()"),
      );
      if (scrolled.errors.length > 0) failures.push(`page errors while paging: ${scrolled.errors.join("; ")}`);
      if (scrolled.listCalls < 1) failures.push("scrolling to the top of a paged session fetched no older page");

      // The session-ref transcript pane has no read-only surface to render
      // anymore: it recovers as the live conversation, the same
      // ConversationBody the Session pane renders. This pass renders the
      // transcript pane for a session ref and holds the recovered conversation
      // to the SAME open contract (#2963's scroll coordinator is unchanged
      // machinery): the paging row mounted, no older page fetched on open, the
      // landing held at the true bottom across the settle, and the live
      // conversation's pane footer rendered.
      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?paged=1&readonly=1`, BOOT);
      await waitForFonts(send);
      const recoveredOpened = JSON.parse(
        await evaluate(send, "(async () => JSON.stringify(await window.waitForPagedOpenSettled()))()"),
      );
      assertPagedOpenContract(
        failures,
        "the session-ref transcript pane recovered as the live conversation",
        recoveredOpened,
      );
      // The landing is opt-in (#4845 slice 2), so the same watermark under the
      // web's default preference has to open at the live end. Without this
      // control the pass below would not tell the opt-in from a page that
      // always lands at the unseen reply. The reopen restores the turns earlier
      // passes appended, so it waits on the paged settle (at least the scripted
      // turns) rather than the plain open's exact count.
      await navigateTo(
        page,
        `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?seen=${UNSEEN_OPEN.seen}&openAtUnread=off`,
        BOOT,
      );
      await waitForFonts(send);
      const unseenDefault = JSON.parse(
        await evaluate(send, "(async () => JSON.stringify(await window.waitForPagedOpenSettled()))()"),
      );
      if (Math.abs(unseenDefault.bottomGap) > BOTTOM_TOLERANCE_PX) {
        failures.push(
          `with the open-at-unread preference off (the default) a session with an unseen reply opened ` +
            `${unseenDefault.bottomGap}px off the true bottom (scrollTop ${unseenDefault.scrollTop}) - the live ` +
            "end is the default opening",
        );
      }
      if (unseenDefault.pill)
        failures.push("with the open-at-unread preference off the jump pill is visible at the live end");

      // A session with a finished reply this browser has not shown opens at
      // that reply instead of the end: the turn at the top of the viewport
      // with the seen divider and the reply under it, the reader not following the end
      // (the jump pill on offer), and the landing held through the
      // measurement corrections of the estimate-only rows around it. jsdom
      // cannot see any of this: the landing is the divider's measured offset.
      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?seen=${UNSEEN_OPEN.seen}`, BOOT);
      await waitForFonts(send);
      const unseenOpen = JSON.parse(
        await evaluate(send, "(async () => JSON.stringify(await window.waitForUnseenOpenSettled()))()"),
      );
      if (unseenOpen.errors.length > 0)
        failures.push(`page errors opening at the unseen reply: ${unseenOpen.errors.join("; ")}`);
      if (unseenOpen.dividerTurnId !== UNSEEN_OPEN.opensAt)
        failures.push(
          `the seen divider sits in ${unseenOpen.dividerTurnId}, not the first unseen turn ${UNSEEN_OPEN.opensAt}`,
        );
      // The fixture's asks are a line or two, so the landing is the top of
      // the turn: the ask gives the reply its context, with the divider and
      // the reply's start just under it.
      if (!(Math.abs(unseenOpen.turnTop) <= UNSEEN_LANDING_TOLERANCE_PX))
        failures.push(
          `a session with an unseen reply opened with that turn ${unseenOpen.turnTop}px from the top of the ` +
            `viewport (scrollTop ${unseenOpen.scrollTop}, bottomGap ${unseenOpen.bottomGap})`,
        );
      if (!(unseenOpen.dividerTop > 0 && unseenOpen.dividerTop < unseenOpen.clientHeight / 2))
        failures.push(
          `the seen divider is ${unseenOpen.dividerTop}px from the viewport top, not in its upper half ` +
            `(clientHeight ${unseenOpen.clientHeight})`,
        );
      if (unseenOpen.bottomGap <= unseenOpen.clientHeight)
        failures.push(
          `the unseen reply did not leave the end out of view (bottomGap ${unseenOpen.bottomGap}) - ` +
            `the fixture cannot tell this open from the plain one`,
        );
      if (!unseenOpen.pill) failures.push("no jump pill on a session opened above its end at the unseen reply");

      // The dock leg's retained-reader guarantees now run on conversation
      // panes too: the harness's openTranscript calls open the live
      // conversation pane for session refs, so the dock group below proves
      // the same scroll retention against the conversations the entries open.
      // A pane that unmounts MID-PASS: each post-settle wait must report the
      // named state, not the internal error its reads used to throw. One page
      // load per wait, because unmounting the pane is the end of that page -
      // and every wait is driven, so no wait's change goes untested. Readiness
      // comes from waitForPagedOpenSettled, not waitForTranscriptSettled: these
      // pages re-open the session the append pass grew, and a re-opened pane's
      // model carries those appended turns, which is more than the scripted
      // count (measured: "the transcript never became ready to drive within
      // 15000ms - only 45 of 42 scripted turns reached the model"). The
      // paged-open wait only requires the scripted turns to have ARRIVED, so it
      // settles that model; the exact-scripted-count wait refuses it forever.
      // The table is hand-maintained, so a wait the harness no longer exposes is
      // named here rather than surfacing as an opaque page error below.
      const missing = JSON.parse(
        await evaluate(
          send,
          `JSON.stringify(${JSON.stringify(MID_PASS_UNMOUNT_WAITS.map(({ call }) => call))}` +
            `.filter(name => typeof window[name] !== "function"))`,
        ),
      );
      if (missing.length > 0) {
        failures.push(`the mid-pass unmount probe drives waits the harness does not expose: ${missing.join(", ")}`);
      }
      for (const { wait, call, setup } of MID_PASS_UNMOUNT_WAITS) {
        // A wait the harness no longer exposes was named above; calling it would
        // throw out of the page's evaluate and lose that failure with everything
        // collected before it.
        if (missing.includes(call)) continue;
        await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html`, BOOT);
        await waitForFonts(send);
        const unmounted = JSON.parse(
          await evaluate(
            send,
            `(async () => {
          await window.waitForPagedOpenSettled();
          ${setup ?? ""}
          const outcome = window.${call}().then(
            () => ({ rejected: false, code: null, wait: null, message: null }),
            error => ({
              rejected: true,
              code: error && typeof error.code === "string" ? error.code : null,
              wait: error && typeof error.wait === "string" ? error.wait : null,
              message: error && error.message ? error.message : String(error),
            }),
          );
          // Unmount while the wait is suspended at its first frame: waiting a
          // frame first would race appendLargeTurns' one-frame completion.
          window.unmountTranscriptScrollGuardPane();
          const gone = document.querySelector('[data-testid="transcript-virtual-list"] > div') === null;
          return JSON.stringify({ gone, ...(await outcome) });
        })()`,
          ),
        );
        if (!unmounted.gone) {
          failures.push(`unmounting the pane left the transcript mounted (the ${wait})`);
        } else if (!unmounted.rejected) {
          failures.push(`the ${wait} completed after its transcript pane unmounted`);
        } else if (unmounted.code !== "transcript-scroll-unmounted" || unmounted.wait !== wait) {
          failures.push(
            `a mid-pass unmount was not reported by the wait itself: expected transcript-scroll-unmounted ` +
              `during ${wait}, got code=${JSON.stringify(unmounted.code)} wait=${JSON.stringify(unmounted.wait)} ` +
              `(message: ${unmounted.message})`,
          );
        }
      }
      // #457: real automatic older demand, successful store prepend, then
      // measured quiescence with no scroll writes masking anchor drift.
      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?ended=1&paged=1&dock=1`, BOOT);
      await waitForFonts(send);
      const ended = JSON.parse(
        await evaluate(
          send,
          `(async () => {
        const opened = await window.waitForPagedOpenSettled();
        const beforeState = window.endedPageState();
        const port = document.querySelector('[data-testid="transcript-virtual-list"] > div');
        const footer = document.querySelector('[data-testid="pane-footer"]');
        port.scrollTop = 0; // The only scroll write in this prepend pass.
        await window.waitForEndedPage(false);
        await window.waitForPagedOpenSettled();
        const viewport = port.getBoundingClientRect();
        const row = [...port.querySelectorAll('[data-row-id]')].find(row => {
          const rect = row.getBoundingClientRect();
          return rect.bottom > viewport.top && rect.top < viewport.bottom;
        });
        if (!row) throw new Error('ended prepend has no viewport-intersecting keyed row');
        const rowId = row.getAttribute('data-row-id');
        const top = row.getBoundingClientRect().top - viewport.top;
        const held = window.endedPageState();
        window.releaseEndedOlderPage();
        await window.waitForEndedPage(true);
        const settled = await window.waitForPagedOpenSettled(260);
        const state = window.endedPageState();
        const currentPort = document.querySelector('[data-testid="transcript-virtual-list"] > div');
        const currentRow = [...port.querySelectorAll('[data-row-id]')].find(row => row.getAttribute('data-row-id') === rowId);
        const renderedIds = [...port.querySelectorAll('[data-row-id]')].map(r => r.getAttribute('data-row-id'));
        return JSON.stringify({ opened, beforeState, held, settled, state, rowId,
          samePort: port.isConnected && port === currentPort,
          sameRow: row.isConnected && row === currentRow,
          // A failed sameRow names which way the keyed row was lost: replaced by
          // a remounted node or gone from the window.
          rowEvidence: {
            rowConnected: row.isConnected,
            rowState: currentRow ? (currentRow === row ? "same" : "replaced") : "absent",
            renderedRows: renderedIds.length,
            firstRenderedId: renderedIds[0] ?? null,
            lastRenderedId: renderedIds[renderedIds.length - 1] ?? null,
            scrollTop: port.scrollTop,
          },
          sameFooter: footer && footer.isConnected && footer === document.querySelector('[data-testid="pane-footer"]'),
          drift: row.getBoundingClientRect().top - port.getBoundingClientRect().top - top });
      })()`,
        ),
      );
      console.log("ended automatic prepend geometry", ended);
      assertPagedOpenContract(failures, "the large ended dock session", ended.opened);
      if (ended.beforeState.status !== "ended" || ended.state.status !== "ended")
        failures.push("ended prepend did not exercise an ended model");
      if (
        ended.opened.turns !== 240 ||
        ended.settled.turns !== 260 ||
        !ended.state.olderMerged ||
        !ended.state.cursorCleared
      )
        failures.push("ended prepend did not merge all unique older IDs and clear the cursor");
      if (ended.held.listCalls !== 1 || ended.held.olderMerged || ended.held.cursorCleared)
        failures.push("ended prepend response was not held until automatic demand and anchor capture");
      if (!ended.samePort || !ended.sameRow || !ended.sameFooter || Math.abs(ended.drift) > BOTTOM_TOLERANCE_PX)
        failures.push(
          `ended prepend lost connected scrollport, keyed row, footer, or pixel anchor: ${JSON.stringify(ended)}`,
        );
      if (ended.settled.renderedRows <= 0 || ended.settled.renderedRows >= ended.state.turns)
        failures.push("large ended transcript was not windowed");
      if (!ended.opened.measuredLayout || !ended.settled.measuredLayout)
        failures.push("ended prepend settled without measured natural row geometry");
      if (ended.state.boundaryFallback || ended.state.errors.length > 0)
        failures.push(
          `ended prepend reached the workspace fallback or captured errors: ${JSON.stringify(ended.state)}`,
        );

      // #7682: a compact transcript whose older pages add hidden rows only. The
      // pass makes NO input of any kind - no scroll, resize, or loadOlder call -
      // so the automatic geometry trigger is the only possible requester. It
      // must keep demanding after each successful height-free page until the
      // oldest page's visible reply is in the viewport, then stop: one request
      // per cursor, nothing after exhaustion.
      const runStallPass = async (query) => {
        await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?${query}`, BOOT);
        await waitForFonts(send);
        return JSON.parse(
          await evaluate(send, "(async () => JSON.stringify(await window.waitForStallPagedSettled()))()"),
        );
      };
      // A stall pass is evidence only once it settled and measured: a moving or
      // unmeasured port fails the later assertions for the wrong reason, and a
      // page error must never be lost behind them.
      const assertStallSettled = (label, state) => {
        if (state.errors.length > 0) failures.push(`page errors on ${label}: ${state.errors.join("; ")}`);
        if (!state.settledStill) failures.push(`${label} never quiesced within 10s`);
        if (!state.measuredLayout) failures.push(`${label} settled without measured natural row geometry`);
      };
      const assertStallPass = (label, state) => {
        const series = state.calls.map((call) => call.cursor);
        const boundaries = state.calls.map((call) => call.geometryBefore ?? null);
        const first = boundaries[0] ?? null;
        const sameBoundary = (a, b) =>
          a !== null &&
          b !== null &&
          a.scrollTop === b.scrollTop &&
          a.scrollHeight === b.scrollHeight &&
          a.clientHeight === b.clientHeight;
        assertStallSettled(label, state);
        if (!(state.clientHeight > 0 && state.clientHeight < STALL_DOCK_HEIGHT_PX)) {
          failures.push(
            `${label} did not render a compact nonzero scroll port (clientHeight ${state.clientHeight}, ` +
              `scrollHeight ${state.scrollHeight}, dock height ${STALL_DOCK_HEIGHT_PX})`,
          );
        }
        if (JSON.stringify(series) !== JSON.stringify(STALL_CURSORS)) {
          failures.push(
            `${label} requested older pages ${JSON.stringify(series)}, expected exactly ` +
              `${JSON.stringify(STALL_CURSORS)} - the automatic trigger stopped after a successful page`,
          );
        } else {
          // Each page is requested from a real boundary: the port is readable
          // when the demand is made, the request carries the production
          // 40-item limit, and the model holds 40, then 80, then 120 items
          // going in - so each page landed before the next was asked for.
          const unreadable = boundaries.indexOf(null);
          if (unreadable >= 0) failures.push(`${label} requested page ${unreadable + 1} with no readable scroll port`);
          const limits = state.calls.map((call) => call.itemLimit);
          if (limits.some((limit) => limit !== 40))
            failures.push(`${label} requested older pages with item limits ${JSON.stringify(limits)}, expected 40`);
          const counts = state.calls.map((call) => call.itemsBefore);
          if (JSON.stringify(counts) !== JSON.stringify(STALL_ITEMS_BEFORE))
            failures.push(
              `${label} requested older pages holding ${JSON.stringify(counts)} items, expected ` +
                `${JSON.stringify(STALL_ITEMS_BEFORE)} - a page was asked for before the previous one landed`,
            );
          if (first === null || first.scrollHeight > first.clientHeight) {
            failures.push(
              `${label} did not open underfilled (scrollHeight ${first?.scrollHeight}, ` +
                `clientHeight ${first?.clientHeight}) - the short-page trigger was not exercised`,
            );
          }
          // The first two pages add hidden rows only and the pass supplies no
          // input of any kind, so each later request must be made from the port
          // exactly as it was: a scroll, a resize, or a page that moved the
          // height all show up here.
          for (let index = 1; index < boundaries.length; index += 1) {
            if (!sameBoundary(first, boundaries[index]))
              failures.push(
                `${label}'s page ${index + 1} was requested at ${JSON.stringify(boundaries[index])}, not the ` +
                  `unchanged ${JSON.stringify(first)} - an earlier page was not height-free or the port moved`,
              );
          }
          // The settled end is reached with the port still at the top: the third
          // page prepends the visible reply above the reader, so its height is
          // not asserted here - the merged count and the reply's visibility are.
          if (first !== null && state.scrollTop !== first.scrollTop)
            failures.push(
              `${label} settled at scrollTop ${state.scrollTop}, not the unmoved ${first.scrollTop} - ` +
                "something scrolled the transcript",
            );
          // The oldest page is the one that carries visible dialogue: the turn
          // must have merged all 125 items (40 + 40 + 40 + 5) for the reply the
          // assertion above sees to be the real one.
          if (state.itemCount !== STALL_FINAL_ITEMS) {
            failures.push(
              `${label} merged ${state.itemCount} turn items, expected ${STALL_FINAL_ITEMS} - ` +
                "its visible older dialogue did not land in the model",
            );
          }
        }
        if (state.cursor !== null) {
          failures.push(`${label} still holds older cursor ${state.cursor} after the oldest page`);
        }
        if (state.pagingRow) failures.push(`${label} still shows the paging row after the oldest page`);
        if (state.oldDialogue.anchorId !== "stall_old_agent" || !state.oldDialogue.visible) {
          failures.push(
            `${label}'s older reply is not visible in the scroll port: ${JSON.stringify(state.oldDialogue)}`,
          );
        }
      };

      const stallChat = await runStallPass("stall=chat&dock=1");
      console.log("compact chat paging", JSON.stringify(stallChat));
      assertStallPass("the compact Chat transcript", stallChat);

      const stallIntent = await runStallPass("stall=intent&dock=1");
      console.log("compact intent paging", JSON.stringify(stallIntent));
      assertStallPass("the compact Intent transcript", stallIntent);

      // The control: the same compact turn with all 40 items visible genuinely
      // overflows. The paging row mounts with cursor A and must make no request
      // until the reader approaches the top.
      const stallControl = await runStallPass("stall=chat&dock=1&fill=1");
      console.log("compact overflowing control", JSON.stringify(stallControl));
      // The zero-call credit only holds for a control that really settled: an
      // unmeasured or still-moving port could have failed to trigger for a
      // reason other than the overflow the control exists to prove.
      assertStallSettled("the compact overflowing control", stallControl);
      if (stallControl.clientHeight <= 0)
        failures.push(`the compact overflowing control rendered no scroll port (clientHeight 0)`);
      if (stallControl.scrollHeight <= stallControl.clientHeight)
        failures.push(
          `the compact overflowing control did not overflow (scrollHeight ${stallControl.scrollHeight}, ` +
            `clientHeight ${stallControl.clientHeight}) - it cannot tell the short-page trigger from the scroll rule`,
        );
      if (!stallControl.pagingRow)
        failures.push("the compact overflowing control mounted no paging row (olderCursor missing?)");
      if (stallControl.calls.length !== 0)
        failures.push(
          `the compact overflowing control auto-loaded ${stallControl.calls.length} older page(s) on open: ` +
            JSON.stringify(stallControl.calls.map((call) => call.cursor)),
        );
      if (stallControl.cursor !== STALL_CURSORS[0])
        failures.push(`the compact overflowing control lost its opening cursor (${stallControl.cursor})`);

      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?dock=1`, BOOT);
      await waitForFonts(send);
      const dock = JSON.parse(
        await evaluate(
          send,
          `(async () => {
        await window.waitForTranscriptSettled();
        const ports = () => [...document.querySelectorAll('[data-testid="transcript-virtual-list"] > div')];
        const root = ports()[0];
        const click = name => [...document.querySelectorAll('button')].find(button => button.textContent === name).click();
        const geometry = port => ({ top: port.scrollTop, height: port.clientHeight, total: port.scrollHeight });
        const visible = port => {
          const viewport = port.getBoundingClientRect();
          return [...port.querySelectorAll('[data-index]')].some(row => {
            const rect = row.getBoundingClientRect();
            return rect.bottom > viewport.top && rect.top < viewport.bottom;
          });
        };
        root.scrollTop = Math.max(0, root.scrollHeight - root.clientHeight - 700);
        await window.waitForTranscriptSettled();
        click('Open observer'); await window.waitForTranscriptSettled();
        click('Open grandchild'); await window.waitForTranscriptSettled();
        const secondary = ports().find(port => port !== root);
        secondary.scrollTop = Math.max(0, secondary.scrollHeight - secondary.clientHeight - 200);
        await window.waitForTranscriptSettled();
        const before = { root: geometry(root), secondary: geometry(secondary), visible: visible(root) && visible(secondary) };
        click('Focus root'); await window.waitForTranscriptSettled();
        const after = { root: geometry(root), secondary: geometry(secondary), visible: visible(root) && visible(secondary), connected: root.isConnected && secondary.isConnected };
        click('Focus observer'); await window.waitForTranscriptSettled();
        const observerSelected = [...document.querySelectorAll('.dv-tab.dv-active-tab')].some(tab => tab.textContent.includes('local:observer'));
        return JSON.stringify({ before, after, observerSelected, switchedRoot: geometry(root), switchedRootVisible: visible(root) });
      })()`,
        ),
      );
      console.log("dock focus geometry", dock);
      if (!dock.before.visible || !dock.after.visible || !dock.after.connected)
        failures.push("Dock group focus stranded mounted transcript content");
      for (const pane of ["root", "secondary"]) {
        if (
          Math.abs(dock.before[pane].top - dock.after[pane].top) > 1 ||
          dock.before[pane].height !== dock.after[pane].height
        )
          failures.push(`Dock group focus changed ${pane} viewport position`);
      }
      if (!dock.observerSelected) failures.push("Dock focus did not select the other retained transcript tab");
      if (!dock.switchedRootVisible || Math.abs(dock.switchedRoot.top - dock.before.root.top) > 1)
        failures.push("Selecting another secondary tab changed the retained root viewport");

      for (const [kind, run] of [
        ["follower", "runFollowingPrepend"],
        ["replacement", "runObsoletePrepend"],
      ]) {
        try {
          const url = `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?paged=1&prepend=${kind}`;
          await navigateTo(page, url, BOOT);
          await waitForFonts(send);
          const result = JSON.parse(await evaluate(send, `window.${run}().then(JSON.stringify)`));
          console.log(`${kind} prepend geometry`, JSON.stringify(result));
          assertPagedOpenContract(failures, `the ${kind} fixture`, result.opened);
          if (kind === "follower") {
            if (!result.accepted || result.settled.turns !== 54 || result.settled.listCalls !== 1)
              failures.push("follower did not accept exactly one advancing older page with unique prepended turns");
            const { parkedView, held, afterView, commitFrames } = result;
            if (parkedView?.viewCount !== 1 || parkedView?.followingBottom !== false || held.viewCount !== 1 ||
                held.followingBottom !== true || afterView?.viewCount !== 1 || afterView?.viewId !== held.viewId ||
                afterView?.followingBottom !== true)
              failures.push(`follower view did not maintain followingBottom across prepend: ${JSON.stringify(result)}`);
            const worst = Math.max(commitFrames.worstGap, Math.abs(result.settled.bottomGap));
            if (!result.samePort || !commitFrames.grew || commitFrames.measured === 0 || result.settled.pill || worst > BOTTOM_TOLERANCE_PX)
              failures.push(`follower lost the true end across measured prepend geometry: ${JSON.stringify(result)}`);
          } else {
            const { olderReplies, oldReadSettled } = result.completion;
            if (olderReplies !== 1 || oldReadSettled.loading || oldReadSettled.error !== null)
              failures.push(`obsolete older read did not settle: ${JSON.stringify(result.completion)}`);
            const unchanged = JSON.stringify(result.before) === JSON.stringify(result.after);
            if (!result.samePort || result.demandRearmed || !unchanged || result.frameWatch.observed < 20 || result.frameWatch.violations !== 0)
              failures.push(`late obsolete prepend changed replacement geometry or demand: ${JSON.stringify(result)}`);
          }
        } catch (error) {
          failures.push(`${kind} prepend: ${error instanceof Error ? error.message : String(error)}`);
        }
      }

      // The item-level reading-hold shapes: a diagram growing ABOVE the
      // visible paragraph inside one message body, an image gallery growing
      // BELOW it, and a split turn whose older page prepends rows above the
      // reader's place. Each must hold the reading line still.
      for (const [name, query, run] of [
        ["mermaid growth", "?growth=mermaid", "runMermaidGrowthAbove"],
        ["gallery growth", "?growth=gallery", "runGalleryGrowthBelow"],
        ["split-turn prepend", "?splitprepend=1", "runSplitTurnPrepend"],
      ]) {
        try {
          await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html${query}`, BOOT);
          await waitForFonts(send);
          const result = JSON.parse(await evaluate(send, `window.${run}().then(JSON.stringify)`));
          console.log(`${name} geometry`, JSON.stringify(result));
          if (result.errors.length > 0) failures.push(`page errors on ${name}: ${result.errors.join("; ")}`);
          if (name === "split-turn prepend") {
            if (result.itemsAdded !== 12)
              failures.push(`split-turn prepend did not merge the older page: ${JSON.stringify(result)}`);
            if (!(Math.abs(result.rowDrift) <= READING_DRIFT_TOLERANCE_PX))
              failures.push(`split-turn prepend moved the reading row ${result.rowDrift}px: ${JSON.stringify(result)}`);
            if (result.pillChanged)
              failures.push(`split-turn prepend was announced as new content: ${JSON.stringify(result)}`);
          } else {
            if (result.grew < GROWTH_PX - 1)
              failures.push(`${name} never grew its element (${result.grew}px): ${JSON.stringify(result)}`);
            if (!(Math.abs(result.paragraphDrift) <= READING_DRIFT_TOLERANCE_PX))
              failures.push(`${name} moved the reading paragraph ${result.paragraphDrift}px: ${JSON.stringify(result)}`);
            const expected = name === "mermaid growth" ? GROWTH_PX : 0;
            if (!(Math.abs(result.scrollTopDelta - expected) <= GROWTH_SCROLL_TOLERANCE_PX))
              failures.push(
                `${name} moved the port ${result.scrollTopDelta}px, expected ${expected}px: ${JSON.stringify(result)}`,
              );
          }
        } catch (error) {
          failures.push(`${name}: ${error instanceof Error ? error.message : String(error)}`);
        }
      }

      // #8025: the reader's place must survive a text-size change. A reader
      // scrolled back to turn_42_user, 23px above the port's top and with the
      // new-content pill showing, keeps that named entry at that offset when
      // the size goes m -> xl -> m -> xl -> m; a reader at the live end stays
      // at the bottom through the same changes. Measured at the phone viewport
      // the issue reproduced in, because a size change reflows text without
      // changing the port's size, which is the shape the virtualizer's
      // viewport-reflow rules cannot see.
      await applyViewport(send, FONT_VIEWPORT);
      await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html`, BOOT);
      await waitForFonts(send);
      // Two calls, one per reader shape: each carries several bounded settle
      // loops, and together they would exceed the CDP evaluate ceiling that
      // bounds any one of them.
      try {
        const fontHold = JSON.parse(
          await evaluate(send, "(async () => JSON.stringify(await window.runFontSizeAnchorHold()))()"),
        );
        console.log("text-size anchor hold", JSON.stringify(fontHold));
        if (fontHold.errors.length > 0)
          failures.push(`page errors during the text-size anchor hold: ${fontHold.errors.join("; ")}`);
        if (fontHold.before.clientHeight <= 0 || fontHold.before.scrollHeight <= fontHold.before.clientHeight) {
          failures.push(
            `the text-size pass did not render an overflowing transcript (clientHeight ${fontHold.before.clientHeight}, ` +
              `scrollHeight ${fontHold.before.scrollHeight})`,
          );
        }
        if (Math.abs(fontHold.before.anchorTop - FONT_ANCHOR_TOP_PX) > 1) {
          failures.push(
            `the text-size pass did not place the reader's entry at ${FONT_ANCHOR_TOP_PX}px ` +
              `(measured ${fontHold.before.anchorTop}px)`,
          );
        }
        if (!fontHold.before.pill) {
          failures.push("the text-size pass never left the live end (no new-content pill)");
        }
        for (const leg of ["enlarged", "shrunk", "reenlarged", "restored"]) {
          const sample = fontHold[leg];
          const drift = sample.anchorTop === null ? null : sample.anchorTop - fontHold.before.anchorTop;
          if (drift === null || Math.abs(drift) > FONT_ANCHOR_DRIFT_TOLERANCE_PX) {
            const moved = drift === null ? "out of the rendered window" : `${drift}px`;
            failures.push(
              `the ${leg} text-size change moved the reader's entry ${moved} ` +
                `(before ${fontHold.before.anchorTop}px, after ${sample.anchorTop}px, ` +
                `first entry now ${sample.firstRowAnchorId ?? "none"}, scrollTop ${fontHold.before.scrollTop} -> ` +
                `${sample.scrollTop}, scrollHeight ${fontHold.before.scrollHeight} -> ${sample.scrollHeight})`,
            );
          }
        }
      } catch (error) {
        failures.push(`the text-size anchor hold: ${error instanceof Error ? error.message : String(error)}`);
      }
      try {
        const fontEnd = JSON.parse(
          await evaluate(send, "(async () => JSON.stringify(await window.runFontSizeAnchorHoldAtLiveEnd()))()"),
        );
        console.log("text-size live-end hold", JSON.stringify(fontEnd));
        if (fontEnd.errors.length > 0)
          failures.push(`page errors during the text-size live-end hold: ${fontEnd.errors.join("; ")}`);
        for (const [leg, sample] of [
          ["enlargement", fontEnd.endEnlarged],
          ["shrink", fontEnd.endShrunk],
        ]) {
          if (sample.pill || Math.abs(sample.bottomGap) > BOTTOM_TOLERANCE_PX) {
            failures.push(
              `a text-size ${leg} left a reader at the live end ${sample.bottomGap}px off the true bottom ` +
                `(pill ${sample.pill}) - the live end must keep following`,
            );
          }
        }
      } catch (error) {
        failures.push(`the text-size live-end hold: ${error instanceof Error ? error.message : String(error)}`);
      }
      // #8025 on the route a phone actually takes to the size control: the
      // reader's pane unmounts while Settings is focused, the size changes
      // off-screen, and the same session comes back. The returning reader must
      // see the entry they were on, at the same offset, in both directions.
      try {
        await navigateTo(page, `http://127.0.0.1:${vitePort}/${PANE_FOCUS_URL}`, BOOT);
        await waitForFonts(send);
        const roundTrip = JSON.parse(
          await evaluate(send, "(async () => JSON.stringify(await window.runFontSizeAnchorHoldAcrossSettings()))()"),
        );
        console.log("text-size settings round trip", JSON.stringify(roundTrip));
        if (roundTrip.errors.length > 0)
          failures.push(`page errors during the text-size settings round trip: ${roundTrip.errors.join("; ")}`);
        if (roundTrip.before.pill !== true) {
          failures.push("the settings round-trip pass never left the live end (no new-content pill)");
        }
        if (Math.abs(roundTrip.before.anchorTop - FONT_ANCHOR_TOP_PX) > 1) {
          failures.push(
            `the settings round-trip pass did not place the reader's entry at ${FONT_ANCHOR_TOP_PX}px ` +
              `(measured ${roundTrip.before.anchorTop}px)`,
          );
        }
        for (const [name, away] of [
          ["first", roundTrip.toSettings],
          ["second", roundTrip.backToSettings],
        ]) {
          if (away.slot !== SETTINGS_PANE_ID || away.mounted) {
            failures.push(
              `the ${name} Settings focus left the reader mounted (slot ${away.slot}, mounted ${away.mounted}) - ` +
                `the round trip is not exercising an unmount`,
            );
          }
        }
        for (const [leg, away, sample, size] of [
          ["enlargement", roundTrip.enlargedWhileAway, roundTrip.afterEnlargement, "xl"],
          ["shrink", roundTrip.shrunkWhileAway, roundTrip.afterShrink, "m"],
        ]) {
          if (away.applied !== size || away.slot !== SETTINGS_PANE_ID) {
            failures.push(
              `the ${leg} was not applied while the reader was unmounted ` +
                `(applied ${away.applied}, slot ${away.slot})`,
            );
          }
          if (sample.size !== size) {
            failures.push(`the returning reader did not come back at text size ${size} (body says ${sample.size})`);
          }
          const drift = sample.anchorTop === null ? null : sample.anchorTop - roundTrip.before.anchorTop;
          const sameEntry = sample.firstRowAnchorId === roundTrip.before.firstRowAnchorId;
          if (drift === null || Math.abs(drift) > FONT_ANCHOR_DRIFT_TOLERANCE_PX || !sameEntry) {
            const moved = drift === null ? "out of the rendered window" : `${drift}px`;
            failures.push(
              `returning from Settings after a text-size ${leg} moved the reader's entry ${moved} ` +
                `(before ${roundTrip.before.anchorTop}px on ${roundTrip.before.firstRowAnchorId}, after ` +
                `${sample.anchorTop}px on ${sample.firstRowAnchorId ?? "none"}, scrollTop ` +
                `${roundTrip.before.scrollTop} -> ${sample.scrollTop}, scrollHeight ${roundTrip.before.scrollHeight} -> ` +
                `${sample.scrollHeight}, pill ${sample.pill})`,
            );
          }
        }
        const liveRoundTrip = JSON.parse(
          await evaluate(
            send,
            "(async () => JSON.stringify(await window.runFontSizeAnchorHoldAcrossSettingsAtLiveEnd()))()",
          ),
        );
        console.log("text-size live-end settings round trip", JSON.stringify(liveRoundTrip));
        if (liveRoundTrip.errors.length > 0)
          failures.push(
            `page errors during the text-size live-end settings round trip: ${liveRoundTrip.errors.join("; ")}`,
          );
        for (const [leg, away, sample] of [
          ["enlargement", liveRoundTrip.enlargedWhileAway, liveRoundTrip.afterEnlargement],
          ["shrink", liveRoundTrip.shrunkWhileAway, liveRoundTrip.afterShrink],
        ]) {
          if (away.slot !== SETTINGS_PANE_ID) {
            failures.push(`the live-end ${leg} ran with the reader still focused (slot ${away.slot})`);
          }
          if (sample.pill || Math.abs(sample.bottomGap) > BOTTOM_TOLERANCE_PX) {
            failures.push(
              `returning from Settings after a text-size ${leg} left a reader at the live end ` +
                `${sample.bottomGap}px off the true bottom (pill ${sample.pill}) - the live end must keep following`,
            );
          }
        }
      } catch (error) {
        failures.push(`the text-size settings round trip: ${error instanceof Error ? error.message : String(error)}`);
      }
      // The same reader through the REAL shell and the REAL Settings URL.
      try {
        await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?appShell=1`, BOOT);
        await waitForFonts(send);
        const route = JSON.parse(
          await evaluate(
            send,
            "(async () => JSON.stringify(await window.runFontSizeAnchorHoldAcrossSettingsRoute()))()",
          ),
        );
        console.log("text-size settings-route hold", JSON.stringify(route));
        // The live-end case needs a reader who arrived at the end, so it gets
        // its own fresh open rather than the settled one the anchored pass left.
        await navigateTo(page, `http://127.0.0.1:${vitePort}/transcriptscrollguard.html?appShell=1`, BOOT);
        await waitForFonts(send);
        const routeEnd = JSON.parse(
          await evaluate(
            send,
            "(async () => JSON.stringify(await window.runFontSizeAnchorHoldAcrossSettingsRouteAtLiveEnd()))()",
          ),
        );
        console.log("text-size live-end settings-route hold", JSON.stringify(routeEnd));
        if (route.errors.length > 0)
          failures.push(`page errors during the text-size settings-route hold: ${route.errors.join("; ")}`);
        if (route.before.pill !== true) {
          failures.push("the settings-route pass never left the live end (no new-content pill)");
        }
        if (Math.abs(route.before.anchorTop - FONT_ANCHOR_TOP_PX) > 1) {
          failures.push(
            `the settings-route pass did not place the reader's entry at ${FONT_ANCHOR_TOP_PX}px ` +
              `(measured ${route.before.anchorTop}px)`,
          );
        }
        for (const [name, away] of [
          ["first", route.toSettings],
          ["second", route.backToSettings],
        ]) {
          if (away.paneType !== "settings" || away.mounted) {
            failures.push(
              `the ${name} Settings route left the reader mounted (main ${away.paneType}, mounted ${away.mounted})`,
            );
          }
        }
        for (const [leg, away, sample, size] of [
          ["enlargement", route.enlargedWhileAway, route.afterEnlargement, "xl"],
          ["shrink", route.shrunkWhileAway, route.afterShrink, "m"],
        ]) {
          if (away.applied !== size) {
            failures.push(`the ${leg} was not applied while the reader was away (applied ${away.applied})`);
          }
          if (sample.size !== size) {
            failures.push(`the returning reader did not come back at text size ${size} (body says ${sample.size})`);
          }
          const drift = sample.anchorTop === null ? null : sample.anchorTop - route.before.anchorTop;
          const sameEntry = sample.firstRowAnchorId === route.before.firstRowAnchorId;
          if (drift === null || Math.abs(drift) > FONT_ANCHOR_DRIFT_TOLERANCE_PX || !sameEntry) {
            const moved = drift === null ? "out of the rendered window" : `${drift}px`;
            failures.push(
              `returning from the Settings route after a text-size ${leg} moved the reader's entry ${moved} ` +
                `(before ${route.before.anchorTop}px on ${route.before.firstRowAnchorId}, after ${sample.anchorTop}px on ` +
                `${sample.firstRowAnchorId ?? "none"}, scrollTop ${route.before.scrollTop} -> ${sample.scrollTop}, ` +
                `scrollHeight ${route.before.scrollHeight} -> ${sample.scrollHeight}, pill ${sample.pill})`,
            );
          }
        }
        if (routeEnd.errors.length > 0)
          failures.push(`page errors during the live-end settings-route hold: ${routeEnd.errors.join("; ")}`);
        for (const [leg, sample] of [
          ["enlargement", routeEnd.afterEnlargement],
          ["shrink", routeEnd.afterShrink],
        ]) {
          if (sample.pill || Math.abs(sample.bottomGap) > BOTTOM_TOLERANCE_PX) {
            failures.push(
              `returning from the Settings route after a text-size ${leg} left a reader at the live end ` +
                `${sample.bottomGap}px off the true bottom (pill ${sample.pill})`,
            );
          }
        }
      } catch (error) {
        failures.push(
          `the text-size settings-route hold: ${error instanceof Error ? error.message : String(error)}`,
        );
      }
      // Hand the shared viewport back to the desktop pass size for anything
      // appended after this scenario.
      await applyViewport(send, VIEWPORT);
    } finally {
      await clearViewportOverride(send);
      page.close();
    }

    if (failures.length === 0) {
      console.log(
        `transcriptscrollguard ok: transcript ${initial.scrollHeight}px in a ${initial.clientHeight}px scroll port ` +
          `(${initial.turns} turns); pill appeared on a native scroll away; jump settled at the true bottom ` +
          `(bottomGap ${landed.bottomGap}px, pill gone, held ${landed.tail.length} frames); ` +
          `post-mount content growth and a scroll-port shrink both re-anchored to the true bottom; ` +
          `a session opened with older history stayed at the bottom without auto-loading a page; ` +
          `a session with an unseen reply stayed at the end with the open-at-unread preference off and ` +
          `opened at that reply with it on; ` +
          `a large ended dock session merged older history and preserved its measured keyed-row geometry; ` +
          `the session-ref transcript pane recovered as the live conversation and did the same; deferred hydration waited for the mounted paged viewport; ` +
          `a Mermaid diagram growing above a visible paragraph kept that paragraph still with the port compensated by ` +
          `exactly the growth, an image gallery growing below visible text moved neither, and a split-turn prepend ` +
          `kept the reading row still without announcing the backfill as new; ` +
          `a compact Chat and a compact Intent transcript each demanded one 40-item older page per cursor with ` +
          `40, 80, and 120 items held from an unmoved port through two height-free advances, until the oldest ` +
          `page's visible reply and exhaustion, while a settled overflowing compact control made no request on open; ` +
          `all ${MID_PASS_UNMOUNT_WAITS.length} post-settle waits named a pane that unmounted under them; ` +
          `a reader scrolled back into history kept the same entry at the same offset through text-size changes ` +
          `in both directions while a reader at the live end stayed at the true bottom, and a reader who left the ` +
          `transcript for Settings and came back kept the same entry at the same offset through text-size changes ` +
          `in both directions while a live-end reader returned to the true bottom, on the real Settings route and ` +
          `on the pane-focus seam when the reader's pane survives the round trip`,
      );
    } else {
      for (const failure of failures) console.error(`transcriptscrollguard FAIL: ${failure}`);
      process.exitCode = 1;
    }
  } finally {
    await cleanup();
  }
}

main().catch((error) => {
  console.error(error instanceof Error ? error.message : String(error));
  process.exitCode = 1;
});
