#!/usr/bin/env node
import { writeFileSync } from "node:fs";
// overflowguard - asserts the transcript pane never scrolls sideways, at any
// pane width, with the real React tree rendered in a real browser.
//
// WHY THIS EXISTS, AND WHY IT IS NOT A layoutguard CASE
//
// layoutguard (../layoutguard) measures HAND-AUTHORED markup against the real
// tokens.css and component stylesheets. That is the right shape for "does this
// CSS rule still hold its box", and it is cheap - static files, no build.
//
// It is the WRONG shape for this bug. The transcript's sideways scroll came
// from a chevron whose painted box grew when rotated: a `▸` text glyph sat in
// a 6x18 line box, and `transform: rotate(90deg)` painted it 18px wide, 6px
// outside its own layout box on each side. A hand-authored harness would have
// hard-coded whichever markup was current when the case was written, so
// swapping the glyph back would leave the guard green while the app broke.
// The guard has to see what the app actually renders.
//
// So this boots the app's own Vite dev server, renders the REAL Session pane
// through the REAL reducer (src/dev/overflowharness-entry.tsx), and asserts a
// property no markup change can smuggle past: no scroll container inside the
// pane has content wider than itself.
//
// The property matters because of a CSS detail that is easy to miss.
// PaneScaffold's `.body` and VirtualList's `.root` both declare `overflow-y:
// auto` and nothing for overflow-x. Per spec, when one axis is not `visible`
// the other computes to `auto` rather than staying `visible` - so both are
// silently horizontal scroll containers too, and a few px of escape anywhere
// inside becomes a scrollbar across the whole pane that clips the first
// character of every line above it.
//
// USAGE:
//   npm run overflowguard              # the default width sweep
//   node scripts/overflowguard/run.mjs 390 1400
//   node scripts/overflowguard/run.mjs --footer-only 390 1400
//   node scripts/overflowguard/run.mjs --composer-only 390 1400
//   node scripts/overflowguard/run.mjs --composer-delay-only
//   node scripts/overflowguard/run.mjs --paging-only
// composer-only runs Send geometry, draft slots, exact content widths and trusted gestures.
// Default and composer-only also run delayed touch390/mouse1400 regressions.
// composer-delay-only runs just those two cases, footer-only stays footer-only.
// paging-only runs the atomic item paging probe; PAGING_REPEAT=N repeats it in
// one browser, which is how the intermittent cold-page failure was measured.
//
// STATUS: a local pre-merge check and part of `make test-web-browser` in CI,
// not wired into `make lint`, because it costs a Vite boot and a Chrome
// launch (~10s).
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  applyViewport,
  assertGuardOrigin,
  clearViewportOverride,
  connectOnlyPage,
  createStartupDeadline,
  devtoolsHttpURL,
  evaluate,
  navigateTo,
  realizedViewport,
  waitForFonts,
  waitForHttp,
} from "../browserGuardCdp.mjs";
import { describeBrowserStartupFailure, startBrowserGuard, waitForBrowserReady } from "../browserGuardProcess.mjs";
import { diagnoseRealizedViewport } from "../layoutguard/viewport.mjs";
import {
  assertComposerContainment,
  measureComposerPlacement,
  typeComposerDraft,
  verifyComposerGesture,
  verifyComposerOutsidePressClick,
  waitForComposerSettled,
} from "./composer.mjs";

const FRONTEND = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");

// 390 is a phone; 1400 is a wide desktop pane, where the turn hits its 76rem
// reading measure and STOPS growing - which is exactly where a few px of
// escape at the right edge shows up. A width sweep that skipped the wide end
// would have missed the original bug entirely.
const DEFAULT_WIDTHS = [320, 390, 700, 899, 900, 1024, 1400];
const GEOMETRY_TOLERANCE = 0.5;
// Mirrors COMPOSER_RESTING_CHROME_QUERY + SHORT_HEIGHT_QUERY in src/shell/useIsMobile.ts.
const COMPOSER_RESTING_CHROME_MIN_PX = 600;
const MODEL_TRIGGER_MIN_WIDTH_PX = 28;

function modelPickerFailure(measurement, context) {
  if (!measurement.modelTrigger?.visible || measurement.modelTrigger.clientWidth < MODEL_TRIGGER_MIN_WIDTH_PX) {
    return `${context} lost its model picker (${JSON.stringify(measurement.modelTrigger)})`;
  }
  return null;
}
const COMPOSER_SEND_STATES = [
  { theme: "dark", fontSize: "m" },
  { theme: "light", fontSize: "m" },
  { theme: "dark", fontSize: "xl" },
  { theme: "light", fontSize: "xl" },
];

// The unbooted-page seam (see navigateTo in browserGuardCdp.mjs): a network
// change can kill the dev-server module burst mid-boot while the page still
// fires its load event. Every page this guard measures is overflowharness.html
// in one fixture mode or another, booted through one entry module,
// src/dev/overflowharness-entry.tsx, which assigns window.settled at module
// scope - a page whose load event fired without that global never booted.
const BOOT = {
  bootExpression: "typeof window.settled !== 'undefined'",
  bootLabel: "the overflowharness entry global window.settled",
};

async function measureAt(cdpEndpoint, url, width) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width, height: 900, mobile: width < 900 });
    await send(
      "Emulation.setTouchEmulationEnabled",
      width < 900 ? { enabled: true, maxTouchPoints: 1 } : { enabled: false },
    );
    await navigateTo(page, url, BOOT);

    const host = await evaluate(send, "location.host");
    if (String(host).includes("9180")) throw new Error("refusing: this eval landed on the shared evener-hub port");
    const viewport = await realizedViewport(send);
    const realizedLayout = await evaluate(
      send,
      "JSON.stringify({ mobile: matchMedia('(max-width: 899px)').matches, viewportMeta: document.querySelector('meta[name=viewport]')?.content ?? null })",
    ).then((json) => JSON.parse(json));
    const expectedMobile = width < 900;
    const realizedWidths = [
      ["window.innerWidth", viewport.windowInnerWidth],
      ["document.documentElement.clientWidth", viewport.documentClientWidth],
      ["window.visualViewport.width", viewport.visualViewportWidth],
    ];
    const wrongWidth = realizedWidths.find(([, actual]) => actual !== width);
    if (wrongWidth) {
      throw new Error(
        `${width}px realized viewport mismatch: ${wrongWidth[0]}=${wrongWidth[1]}, expected ${width}; ` +
          `meta=${JSON.stringify(realizedLayout.viewportMeta)}`,
      );
    }
    if (realizedLayout.mobile !== expectedMobile) {
      throw new Error(
        `${width}px realized layout mode mismatch: mobile=${realizedLayout.mobile}, expected ${expectedMobile}; ` +
          `innerWidth=${viewport.windowInnerWidth}, meta=${JSON.stringify(realizedLayout.viewportMeta)}`,
      );
    }

    // Delegate cards update from layout effects and the virtualizer measures
    // rows post-mount, so await the real tree settling before measurement.
    await evaluate(send, "window.settled");
    // After the origin refusal above (it must precede every other eval) and
    // after the tree settles, because document.fonts.ready re-arms for each new
    // face and only a mounted tree has asked for the ones being measured.
    await waitForFonts(send);

    const exceptionSafety = await evaluate(
      send,
      `(async () => {
        const systemPrompt = [...document.querySelectorAll('[data-testid="system-notice-scaffold"]')].find((details) =>
          details.querySelector(':scope > summary')?.textContent?.startsWith('System prompt'),
        );
        const rawNotification = document.querySelector('[data-testid="notification-raw-disclosure"]');
        const details = [systemPrompt, rawNotification].filter(Boolean);
        const originalOpen = details.map((details) => details.open);
        const originalGetBoundingClientRect = HTMLElement.prototype.getBoundingClientRect;
        let threw = false;
        HTMLElement.prototype.getBoundingClientRect = function () {
          if (this.closest('[data-testid="system-notice-scaffold"], [data-testid="notification-raw-disclosure"]')) {
            throw new Error("forced disclosure geometry failure");
          }
          return originalGetBoundingClientRect.call(this);
        };
        try {
          await window.measure();
        } catch {
          threw = true;
        } finally {
          HTMLElement.prototype.getBoundingClientRect = originalGetBoundingClientRect;
        }
        return { found: details.length, threw, originalOpen, restoredOpen: details.map((details) => details.open) };
      })()`,
    );

    let measurementViewport = viewport;
    if (!realizedLayout.mobile) {
      await applyViewport(send, { width, height: 360, mobile: false });
      await waitForDynamicViewport(send);
      measurementViewport = await realizedViewport(send);
    }
    let detail = null;
    if (!url.includes("settings=1")) {
      try {
        detail = await evaluate(send, "window.inspectDetail()\n");
      } catch (error) {
        // Request the new named measurements before allowing an unchanged
        // harness fixture failure to obscure the intended RED boundary.
        const legacyMeasurement = JSON.parse(
          await evaluate(send, "window.measure().then((result) => JSON.stringify(result))"),
        );
        if (!Array.isArray(legacyMeasurement.editors)) {
          return {
            ...legacyMeasurement,
            exceptionSafety,
            detail: null,
            viewport: { ...measurementViewport, mobile: realizedLayout.mobile },
          };
        }
        throw error;
      }
    }
    const focus = detail ? await measureTrustedFocus(send) : null;
    const finalMeasurement =
      url.includes("settings=1") && width < 900
        ? await measureSettingsSelect(send)
        : JSON.parse(await evaluate(send, "window.measure().then((result) => JSON.stringify(result))"));
    // The footer and compose-controls probes describe the phone's one bottom
    // surface, the composer's ENGAGED control row: a phone mounts no status
    // bar, and the resting row's menu carries the status surface, so those
    // probes must not read the resting row. The measurement above kept the
    // Verbosity dialog open (the editor probes need it open), and measure()'s
    // own engagement declines to run under an open overlay - so on a phone,
    // close the dialog with a trusted Escape, wait out the close animation,
    // and take the footer/controls fields from a second, engaged
    // measurement. Desktop keeps the fields above: its status bar is the
    // footer the probes read, dialog or no dialog.
    let engagedFooter = null;
    let engagedCurrentWork = null;
    if (detail && realizedLayout.mobile) {
      await send("Input.dispatchKeyEvent", {
        type: "keyDown",
        key: "Escape",
        code: "Escape",
        windowsVirtualKeyCode: 27,
      });
      await send("Input.dispatchKeyEvent", { type: "keyUp", key: "Escape", code: "Escape", windowsVirtualKeyCode: 27 });
      const closed = await evaluate(
        send,
        `(async () => {
          for (let i = 0; i < 20; i++) {
            const open = [...document.querySelectorAll('[role="dialog"], [role="menu"]')].some((element) =>
              element.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }));
            if (!open) return true;
            await new Promise((resolve) => setTimeout(resolve, 50));
          }
          return false;
        })()`,
      );
      if (!closed) throw new Error("the Verbosity dialog did not close after Escape");
      // Pressure assertions inspect the content-expanded chrome. Empty focus
      // deliberately keeps the compact phone row.
      await typeComposerDraft(send, "footer pressure draft");
      await waitForComposerSettled(send);
      const engaged = JSON.parse(await evaluate(send, "window.measure().then((result) => JSON.stringify(result))"));
      engagedFooter = engaged.footer;
      engagedCurrentWork = engaged.currentWork;
    }
    let settingsLayouts = null;
    if (url.includes("settings=1")) {
      const initialLayout = realizedLayout.mobile ? "mobile" : "desktop";
      const otherLabel = realizedLayout.mobile ? "Desktop" : "Mobile";
      await evaluate(
        send,
        `(() => {
        const selector = [...document.querySelectorAll('[role="radiogroup"]')].find((group) =>
          (group.getAttribute("aria-label") ?? document.getElementById(group.getAttribute("aria-labelledby"))?.textContent) === "Device layout");
        const option = [...(selector?.querySelectorAll('[role="radio"]') ?? [])]
          .find((node) => node.textContent.trim() === ${JSON.stringify(otherLabel)});
        if (!option) throw new Error("device layout selector option is missing");
        option.click();
      })()`,
      );
      await waitForDynamicViewport(send);
      settingsLayouts = [
        { layout: initialLayout, measurement: finalMeasurement },
        {
          layout: initialLayout === "mobile" ? "desktop" : "mobile",
          measurement:
            width < 900
              ? await measureSettingsSelect(send)
              : JSON.parse(await evaluate(send, "window.measure().then((result) => JSON.stringify(result))")),
        },
      ];
    }
    return {
      ...finalMeasurement,
      footer: engagedFooter ?? finalMeasurement.footer,
      currentWork: engagedCurrentWork ?? finalMeasurement.currentWork,
      settingsLayouts,
      exceptionSafety,
      detail,
      focus,
      viewport: { ...measurementViewport, mobile: realizedLayout.mobile },
    };
  } finally {
    await send("Emulation.setTouchEmulationEnabled", { enabled: false }).catch(() => {});
    await clearViewportOverride(send);
    page.close();
  }
}

// Supplement the fixture's segmented-control measurements without replacing
// its card, editor, preview or scroll-container visibility/geometry checks.
async function measureSettingsSelect(send) {
  return JSON.parse(
    await evaluate(
      send,
      `(async () => {
    const measurement = await window.measure();
    const statusReason = document.querySelector('[role="status"][data-reason]')?.dataset.reason ?? null;
    for (const editor of measurement.editors) {
      const owner = document.querySelector('[data-testid="' + editor.ownerTestId + '"]');
      const root = owner?.querySelector('section[aria-label="Transcript detail editor"]');
      const labels = [...(root?.querySelectorAll('label') ?? [])].filter(label =>
        label.textContent.trim() === 'Transcript detail');
      const selects = labels.map(label => document.getElementById(label.htmlFor))
        .filter(control => control instanceof HTMLSelectElement && root.contains(control));
      const select = selects[0];
      editor.nativeSelect = { count: selects.length, statusReason };
      if (!select) continue;
      const rect = select.getBoundingClientRect();
      const rootRect = root.getBoundingClientRect();
      const rootStyle = getComputedStyle(root);
      const row = labels[0].parentElement;
      const rowRect = row.getBoundingClientRect();
      const style = getComputedStyle(row);
      const labelRect = labels[0].getBoundingClientRect();
      Object.assign(editor.nativeSelect, {
        left: rect.left, right: rect.right, width: rect.width, height: rect.height,
        rowLeft: rowRect.left, rowRight: rowRect.right, rowWidth: rowRect.width,
        editorLeft: rootRect.left + parseFloat(rootStyle.borderLeftWidth) + parseFloat(rootStyle.paddingLeft),
        editorRight: rootRect.right - parseFloat(rootStyle.borderRightWidth) - parseFloat(rootStyle.paddingRight),
        contentLeft: rowRect.left + parseFloat(style.borderLeftWidth) + parseFloat(style.paddingLeft),
        contentRight: rowRect.right - parseFloat(style.borderRightWidth) - parseFloat(style.paddingRight),
        clientWidth: select.clientWidth, scrollWidth: select.scrollWidth,
        labeled: [...select.labels].includes(labels[0]) && labelRect.width > 0 && labelRect.height > 0,
        disabled: select.matches(':disabled'), value: select.value,
        options: [...select.options].map(option => ({
          value: option.value, selected: option.selected, disabled: option.disabled,
        })),
      });
    }
    return JSON.stringify(measurement);
  })()`,
    ),
  );
}

async function measureComposerSend(cdpEndpoint, url, width) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width, height: 900, mobile: width < 900 });
    await send(
      "Emulation.setTouchEmulationEnabled",
      width < 900 ? { enabled: true, maxTouchPoints: 1 } : { enabled: false },
    );
    await navigateTo(page, url, BOOT);
    const host = await evaluate(send, "location.host");
    if (String(host).includes("9180")) throw new Error("refusing: this eval landed on the shared evener-hub port");
    await evaluate(send, "window.settled");
    await waitForFonts(send);

    await typeComposerDraft(send);
    const measurements = [];
    const states =
      width <= 390
        ? ["dark", "light"].flatMap((theme) => ["s", "m", "l", "xl"].map((fontSize) => ({ theme, fontSize })))
        : COMPOSER_SEND_STATES;
    for (const state of states) {
      measurements.push(
        await evaluate(
          send,
          `(async () => {
            document.documentElement.dataset.theme = ${JSON.stringify(state.theme)};
            document.body.dataset.fontSize = ${JSON.stringify(state.fontSize)};
            await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
            const buttons = [...document.querySelectorAll('button[data-testid="composer-submit"][aria-label="Send"]')];
            const button = buttons[0];
            const label = button
              ? [...button.querySelectorAll('span')].find((candidate) => candidate.textContent?.trim() === 'Send')
              : null;
            const box = button?.getBoundingClientRect();
            const iconBox = button?.querySelector('svg')?.getBoundingClientRect();
            const labelBox = label?.getBoundingClientRect();
            const style = button && getComputedStyle(button);
            return {
              theme: ${JSON.stringify(state.theme)},
              fontSize: ${JSON.stringify(state.fontSize)},
              matchingButtons: buttons.length,
              tag: button?.tagName.toLowerCase() ?? null,
              accessibleName: button?.getAttribute('aria-label') ?? null,
              width: box?.width ?? null,
              height: box?.height ?? null,
              labelDisplay: label ? getComputedStyle(label).display : null,
              leftPadding: iconBox && box ? iconBox.left - box.left - parseFloat(style.borderLeftWidth) : null,
              rightPadding: labelBox && box ? box.right - labelBox.right - parseFloat(style.borderRightWidth) : null,
              iconLabelGap: labelBox && iconBox ? labelBox.left - iconBox.right : null,
            };
          })()`,
        ),
      );
    }
    return measurements;
  } finally {
    await send("Emulation.setTouchEmulationEnabled", { enabled: false }).catch(() => {});
    await clearViewportOverride(send);
    page.close();
  }
}

// Keep the oracle outside window.measure(): read production DOM boxes and the
// browser's actual env() value, not the footer's own padding formula. Only the
// keyboard custom property is simulated, not an iOS Safari keyboard/viewport.
async function measureComposerFooter(
  cdpEndpoint,
  url,
  width,
  safeAreaSupported,
  { safeAreas: requestedSafeAreas, focusStates: requestedFocusStates, ...viewportOverrides } = {},
) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  const viewport = { width, height: 900, ...viewportOverrides };
  const mobile = viewport.width < 900;
  if (viewport.mobile === undefined) viewport.mobile = mobile;
  try {
    await applyViewport(send, viewport);
    await navigateTo(page, url, BOOT);
    await assertGuardOrigin(send, new URL(url).host);
    await evaluate(send, "window.settled");
    await waitForFonts(send);
    // Headless Chrome's page does not have window focus, so a programmatic
    // textbox focus would set activeElement without matching :focus (and the
    // phone footer's focus rule would never apply in the measurement).
    await send("Emulation.setFocusEmulationEnabled", { enabled: true });
    const viewportDiagnostic = diagnoseRealizedViewport(viewport, await realizedViewport(send));
    if (viewportDiagnostic) throw new Error(viewportDiagnostic);
    const measurements = [];
    const safeAreas = requestedSafeAreas ?? (mobile && safeAreaSupported ? [0, 34] : [0]);
    const focusStates = requestedFocusStates ?? (mobile ? ["none", "editor", "button"] : ["none"]);
    for (const safeArea of safeAreas) {
      // Verified against this Chrome's /json/protocol: the required `insets`
      // parameter references SafeAreaInsets, whose optional bottom is integer.
      if (safeAreaSupported) await send("Emulation.setSafeAreaInsetsOverride", { insets: { bottom: safeArea } });
      for (const keyboard of mobile ? [0, 12, 300] : [0]) {
        measurements.push(
          ...(await evaluate(
            send,
            `(async () => {
          document.documentElement.style.setProperty('--keyboard-inset', '${keyboard}px');
          const frame = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
          const pane = document.getElementById('oh-pane');
          const footer = pane?.querySelector('[data-testid="pane-footer"]');
          const textbox = pane?.querySelector('[data-composer] [role="textbox"]');
          const probe = document.createElement('div');
          probe.style.cssText = 'position:fixed;visibility:hidden;pointer-events:none;height:env(safe-area-inset-bottom, 0px)';
          document.body.append(probe);
          const actualSafeArea = probe.getBoundingClientRect().height;
          probe.remove();
          const measure = async (focus) => {
            if (focus === "editor") textbox?.focus();
            else if (focus === "button") {
              // Start from a non-editing composer, then focus a control the
              // resting row keeps. The editing state must not turn on for a
              // button alone, and the resting row must not expand for it.
              // The harness session runs a turn, so Stop takes Send's slot.
              textbox?.blur();
              await frame();
              pane?.querySelector('[data-testid="composer-stop"], [data-testid="composer-submit"]')?.focus();
            }
            else textbox?.blur();
            await frame();
            for (
              let i = 0;
              i < 60 && pane?.querySelector('[data-testid="composer-input-card"][data-animating]');
              i += 1
            ) {
              await new Promise((resolve) => requestAnimationFrame(resolve));
            }
            await frame();
            const form = pane?.querySelector('[data-testid="composer-form"]');
            const attach = form?.querySelector('[data-testid="composer-attach"]');
            const submit = form?.querySelector('[data-testid="composer-submit"]');
            const stop = form?.querySelector('[data-testid="composer-stop"]');
            const sessionMenu = form?.querySelector('[data-session-actions-ref]')?.closest('button');
            const paneActivity = pane?.querySelector('[data-activity-tab]');
            const cards = [...(footer?.querySelectorAll('[data-testid="composer-input-card"]') ?? [])]
              .filter((card) => card.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }));
            const lastBottom = cards.length ? Math.max(...cards.map((card) => card.getBoundingClientRect().bottom)) : null;
            const metadata = pane?.querySelector('[data-testid="composer-repo-location"]');
            const path = metadata?.querySelector('[data-testid="composer-repo-path"]');
            const modelTrigger = form?.querySelector('[data-testid="model-switch-trigger"]');
            const edgeFooter = pane?.querySelector('[data-testid="pane-edge-footer"]');
            const statusbar = pane?.querySelector('[data-testid="statusbar"]');
            const footerBottom = footer?.getBoundingClientRect().bottom ?? null;
            const visible = (element) => Boolean(element?.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }));
            const rect = (element) => {
              if (!element) return null;
              const box = element.getBoundingClientRect();
              return {
                top: box.top, right: box.right, bottom: box.bottom, left: box.left,
                width: box.width, height: box.height,
              };
            };
            const mobile =
              matchMedia('(max-width: 899px)').matches ||
              matchMedia('(pointer: coarse) and (hover: none) and (orientation: landscape) and (max-width: 1000px) and (max-height: 700px)').matches;
            return {
              safeArea: ${safeArea}, keyboard: ${keyboard}, actualSafeArea, focus,
              mobile,
              compactPhone: mobile && !(window.innerWidth >= ${COMPOSER_RESTING_CHROME_MIN_PX} && window.innerHeight >= ${COMPOSER_RESTING_CHROME_MIN_PX}),
              viewportWidth: window.innerWidth,
              viewportHeight: window.innerHeight,
              primaryTouch: matchMedia('(pointer: coarse) and (hover: none)').matches,
              paneBottom: pane?.getBoundingClientRect().bottom ?? null,
              cards: cards.length, footerBottom,
              lastBottom, gap: lastBottom === null || footerBottom === null ? null : footerBottom - lastBottom,
              totalFooterHeight: (footer?.getBoundingClientRect().height ?? 0) + (edgeFooter?.getBoundingClientRect().height ?? 0),
              editorMinLines: textbox?.style.minHeight ?? null,
              coverLayout: matchMedia('(min-width: 440px) and (max-width: 500px) and (max-aspect-ratio: 3 / 4)').matches,
              paddingBottom: footer ? Number.parseFloat(getComputedStyle(footer).paddingBottom) : null,
              edgeFooterCount: pane?.querySelectorAll('[data-testid="pane-edge-footer"]').length ?? 0,
              edgeFooterBottom: edgeFooter?.getBoundingClientRect().bottom ?? null,
              edgeFooterPaddingBottom: edgeFooter ? Number.parseFloat(getComputedStyle(edgeFooter).paddingBottom) : null,
              statusbarDisplay: statusbar ? getComputedStyle(statusbar).display : null,
              statusPaddingBottom: statusbar ? Number.parseFloat(getComputedStyle(statusbar).paddingBottom) : null,
              tapMin: statusbar ? Number.parseFloat(getComputedStyle(statusbar).getPropertyValue('--tap-min')) || 44 : null,
              statusbar: rect(statusbar),
              attach: rect(attach),
              attachVisible: visible(attach),
              submitVisible: visible(submit),
              stopVisible: visible(stop),
              // Send and Stop swap the same slot; measure whichever one the
              // row shows so the coarse landscape tap-floor check reads the
              // control the user actually presses.
              primaryAction: rect([submit, stop].find((button) => visible(button))),
              hasPaneActivity: Boolean(paneActivity),
              // The resting field must keep most of the card's width. A leading
              // slot reserving width it cannot fill starves the field while
              // looking like a rendering quirk rather than a clipped control.
              card: rect(cards[0]),
              foldedCompact: cards[0]?.getAttribute('data-folded-compact') === 'true',
              field: rect(form?.querySelector('[class*="field"]')),
              // The writing surface itself, not its wrapper: the folded
              // editor's Attach inset lives between the two, and a clipped
              // placeholder is invisible to a wrapper measurement.
              textbox: rect(textbox),
              textboxContent: textbox
                ? {
                    clientWidth: textbox.clientWidth,
                    scrollWidth: textbox.scrollWidth,
                    clientHeight: textbox.clientHeight,
                    scrollHeight: textbox.scrollHeight,
                    empty: textbox.dataset.empty === 'true',
                    placeholderTextWidth:
                      textbox.dataset.empty === 'true'
                        ? (() => {
                            const context = document.createElement('canvas').getContext('2d');
                            if (context === null) return null;
                            context.font = getComputedStyle(textbox).font;
                            return context.measureText(textbox.dataset.placeholder ?? '').width;
                          })()
                        : null,
                  }
                : null,
              sessionMenu: rect(sessionMenu),
              controls: rect(cards[0]?.querySelector('[data-testid="composer-controls"]')),
              modelTrigger: modelTrigger
                ? {
                    visible: visible(modelTrigger),
                    clientWidth: modelTrigger.clientWidth,
                    scrollWidth: modelTrigger.scrollWidth,
                  }
                : null,
              effortVisible: visible(form?.querySelector('[data-testid="status-row-effort"]')),
              pathBox: rect(path),
              statusChips: statusbar
                ? [...statusbar.querySelectorAll('[data-activity-tab]')].map((element) => rect(element))
                : [],
              metadataCount: pane?.querySelectorAll('[data-testid="composer-repo-location"]').length ?? 0,
              metadataVisible: visible(metadata),
              pathVisible: visible(path),
              path: path?.getAttribute('title') ?? null,
              metadataInEdgeFooter: Boolean(metadata?.closest('[data-testid="pane-edge-footer"]')),
            };
          };
          const states = ${JSON.stringify(focusStates)};
          const results = [];
          for (const state of states) results.push(await measure(state));
          return results;
        })()`,
          )),
        );
      }
    }
    return measurements;
  } finally {
    if (safeAreaSupported) await send("Emulation.setSafeAreaInsetsOverride", { insets: {} });
    await clearViewportOverride(send);
    page.close();
  }
}

function assertComposerFooter(measurement) {
  const failures = [];
  const mobile = measurement.viewportWidth < 900 || (measurement.primaryTouch && measurement.viewportWidth <= 1000);
  const requiredClearance = Math.max(0, measurement.safeArea - measurement.keyboard);
  if (measurement.mobile !== mobile) {
    failures.push("realized footer viewport mismatch");
  }
  if (measurement.actualSafeArea !== measurement.safeArea) {
    failures.push(`safe-area emulation=${measurement.actualSafeArea}px, expected ${measurement.safeArea}px`);
  }
  if (measurement.cards !== 1) failures.push(`visible composer cards=${measurement.cards}, expected 1`);
  // The phone pane keeps one bottom surface: no edge footer at all, so the
  // composer's own dock is the pane's bottom edge.
  if (mobile) {
    if (measurement.edgeFooterCount !== 0) failures.push("phone pane still renders an edge footer");
    if (measurement.statusbar !== null) failures.push("phone pane still renders a status bar");
    if (measurement.metadataCount !== 0 || measurement.metadataVisible)
      failures.push("phone renders working-path metadata; it belongs to the desktop footer");
    if (
      measurement.paneBottom === null ||
      measurement.footerBottom === null ||
      !nearlyEqual(measurement.footerBottom, measurement.paneBottom)
    ) {
      failures.push(`composer dock bottom=${measurement.footerBottom}px, pane bottom=${measurement.paneBottom}px`);
    }
    const expectedPadding = requiredClearance;
    if (measurement.paddingBottom === null || !nearlyEqual(measurement.paddingBottom, expectedPadding)) {
      failures.push(
        `composer dock padding=${measurement.paddingBottom}px, expected safe-area clearance=${requiredClearance}px`,
      );
    }
    const compactPhone = measurement.compactPhone;
    if (!measurement.submitVisible && !measurement.stopVisible)
      failures.push("phone resting row lost its Send/Stop actions control");
    if (!measurement.attachVisible) failures.push("phone folded row lost Attach");
    if (measurement.editorMinLines !== "1lh") failures.push("empty focus expanded the one-line editor");
    if (measurement.hasPaneActivity) failures.push("phone activity counters belong in the Overview sheet");
    for (const [label, box] of [
      ["Attach", measurement.attach],
      ["the session menu", measurement.sessionMenu],
      ["Send/Stop", measurement.primaryAction],
    ]) {
      if (box === null || box.width < 44 - GEOMETRY_TOLERANCE || box.height < 44 - GEOMETRY_TOLERANCE) {
        failures.push(
          `${label} is ${box === null ? "missing" : `${box.width.toFixed(1)}x${box.height.toFixed(1)}`}px, below the 44px tap floor`,
        );
      }
    }
    if (compactPhone && measurement.focus !== "editor") {
      if (measurement.modelTrigger?.visible)
        failures.push("resting narrow phone restored the model picker before focus");
      if (measurement.effortVisible) failures.push("resting narrow phone restored the effort picker before focus");
      if (measurement.card !== null && measurement.field !== null) {
        const fieldShare = measurement.field.width / measurement.card.width;
        if (fieldShare < 0.5) {
          failures.push(
            `resting field takes ${Math.round(fieldShare * 100)}% of the card (${JSON.stringify(measurement.field)} in ${JSON.stringify(measurement.card)})`,
          );
        }
        failures.push(...assertCompactFoldedRow(measurement));
      }
    } else if (compactPhone && measurement.focus === "editor") {
      if (measurement.foldedCompact) failures.push("editor-focused narrow phone stayed in compact mode");
      const pickerFailure = modelPickerFailure(measurement, "editor-focused narrow phone");
      if (pickerFailure) failures.push(pickerFailure);
      if (!measurement.effortVisible) failures.push("editor-focused narrow phone lost its effort picker");
      if (
        measurement.field === null ||
        measurement.controls === null ||
        measurement.field.bottom > measurement.controls.top + 1
      ) {
        failures.push(
          `editor-focused narrow phone did not stack field above controls (${JSON.stringify({ field: measurement.field, controls: measurement.controls })})`,
        );
      }
    } else {
      if (measurement.foldedCompact) failures.push("Duo/tablet composer incorrectly compacted its resting controls");
      const pickerFailure = modelPickerFailure(measurement, "Duo/tablet resting row");
      if (pickerFailure) failures.push(pickerFailure);
      if (measurement.field === null || measurement.controls === null || foldedOneRowCenters(measurement) !== null) {
        failures.push("Duo/tablet folded field and controls did not stay on one row");
      }
      const subThreshold = measurement.card !== null && measurement.card.width < 620;
      if (subThreshold && measurement.focus !== "editor") {
        if (measurement.effortVisible) failures.push("sub-620px tablet folded row kept its effort readout at rest");
      } else if (!measurement.effortVisible) {
        failures.push("Duo/tablet composer lost its effort picker");
      }
    }
    const expectUnclippedPlaceholder =
      compactPhone || measurement.card === null || measurement.card.width >= 620 || measurement.focus !== "editor";
    if (measurement.textbox === null || measurement.textboxContent === null) {
      failures.push("the folded writing surface is missing");
    } else if (expectUnclippedPlaceholder && measurement.textboxContent.empty) {
      if (
        measurement.textboxContent.scrollWidth > measurement.textboxContent.clientWidth + GEOMETRY_TOLERANCE ||
        measurement.textboxContent.scrollHeight > measurement.textboxContent.clientHeight + GEOMETRY_TOLERANCE
      ) {
        failures.push(
          `the empty placeholder clips on a ${measurement.textboxContent.clientWidth.toFixed(1)}x` +
            `${measurement.textboxContent.clientHeight.toFixed(1)}px writing surface ` +
            `(${measurement.textboxContent.scrollWidth.toFixed(1)}x${measurement.textboxContent.scrollHeight.toFixed(1)}px of placeholder, ` +
            `${measurement.textboxContent.placeholderTextWidth?.toFixed(1) ?? "unknown"}px of placeholder text)`,
        );
      }
    }
    return failures;
  }
  // overflowharness-entry.tsx supplies this fixture path, independent of the checkout.
  if (
    measurement.metadataCount !== 1 ||
    !measurement.metadataVisible ||
    !measurement.pathVisible ||
    !measurement.metadataInEdgeFooter ||
    measurement.path !== "/Users/jesse/prime-radiant/toil-suite/evener"
  ) {
    failures.push("desktop working-path metadata missing from the visible edge footer");
  }
  if (!nearlyEqual(measurement.paddingBottom, 12) || measurement.gap === null || !nearlyEqual(measurement.gap, 12)) {
    failures.push(
      `desktop bottom padding/gap=${measurement.paddingBottom}/${measurement.gap}px, expected unchanged 12px`,
    );
  }
  return failures;
}

function assertCompactFoldedRow(measurement) {
  const failures = [];
  if (!measurement.foldedCompact) failures.push("the empty phone did not compact its controls");
  if (measurement.field === null || measurement.controls === null) {
    failures.push("the folded field or control row is missing");
  } else {
    const centers = foldedOneRowCenters(measurement);
    if (centers !== null) {
      failures.push(
        `folded field and controls remain stacked (centres ${centers.fieldCenter}/${centers.controlsCenter}, card ${JSON.stringify(measurement.card)})`,
      );
    }
  }
  return failures;
}

function assertDuoLandscapeComposer(measurement) {
  const failures = [];
  if (!measurement.primaryTouch)
    failures.push("the wide touch landscape fixture did not realize its primary touch pointer");
  if (measurement.card === null || measurement.card.width >= 620) {
    failures.push("the fixture no longer exercises a folded card below the desktop one-line threshold");
  }
  if (measurement.foldedCompact) failures.push("Duo inner landscape incorrectly compacted its controls");
  if (!measurement.attachVisible) failures.push("the empty Duo landscape composer lost Attach");
  const pickerFailure = modelPickerFailure(measurement, "Duo inner landscape");
  if (pickerFailure) failures.push(pickerFailure);
  if (measurement.editorMinLines !== "1lh") failures.push("empty Duo landscape focus expanded the one-line field");
  if (measurement.field === null || measurement.controls === null || foldedOneRowCenters(measurement) !== null) {
    failures.push("Duo inner landscape folded field and controls did not stay on one row");
  }
  if (measurement.focus === "editor") {
    if (!measurement.effortVisible) failures.push("editor-focused Duo inner landscape lost its effort picker");
  } else if (measurement.effortVisible) {
    failures.push("sub-620px Duo inner landscape resting row kept its effort readout");
  }
  const action = measurement.primaryAction;
  if (action === null || action.width < 44 - GEOMETRY_TOLERANCE || action.height < 44 - GEOMETRY_TOLERANCE) {
    failures.push(
      `the icon-only landscape Send/Stop is ${action === null ? "missing" : `${action.width.toFixed(1)}x${action.height.toFixed(1)}`}px, below the 44px tap floor`,
    );
  }
  return failures;
}

function assertLandscapeEdgeFooter(measurement) {
  const failures = [];
  if (!nearlyEqual(measurement.edgeFooterPaddingBottom, measurement.safeArea)) {
    failures.push(
      `edge footer safe-area padding=${measurement.edgeFooterPaddingBottom}px, expected ${measurement.safeArea}px`,
    );
  }
  if (measurement.statusChips.length === 0 || measurement.paneBottom === null || measurement.statusbar === null) {
    failures.push("the landscape status bar, chips, or pane bottom are missing");
  } else {
    const statusbarClearance = measurement.paneBottom - measurement.statusbar.bottom;
    if (!nearlyEqual(statusbarClearance, measurement.safeArea)) {
      failures.push(`status bar leaves ${statusbarClearance}px below itself, expected ${measurement.safeArea}px`);
    }
    const highestChipTop = Math.min(...measurement.statusChips.map((chip) => chip.top));
    const lowestChipBottom = Math.max(...measurement.statusChips.map((chip) => chip.bottom));
    if (
      highestChipTop < measurement.statusbar.top - GEOMETRY_TOLERANCE ||
      lowestChipBottom > measurement.statusbar.bottom + GEOMETRY_TOLERANCE
    ) {
      failures.push("status chips escape the status bar's content box");
    }
  }
  return failures;
}

// The folded card's one-row geometry, shared by the compact phone fixture
// and the fine-pointer landscape one: the field and the control row must
// share a line. Returns null when they do (or when either box is missing,
// which the callers report in their own words), and the two measured centres
// otherwise.
function foldedOneRowCenters(measurement) {
  if (measurement.field === null || measurement.controls === null) return null;
  const fieldCenter = (measurement.field.top + measurement.field.bottom) / 2;
  const controlsCenter = (measurement.controls.top + measurement.controls.bottom) / 2;
  return nearlyEqual(fieldCenter, controlsCenter) ? null : { fieldCenter, controlsCenter };
}

function assertFinePointerLandscapeComposer(measurement) {
  const failures = [];
  if (measurement.primaryTouch) failures.push("the fine-pointer landscape fixture realized a touch pointer");
  if (measurement.card === null || measurement.card.width >= 620) {
    failures.push("the fine-pointer fixture no longer exercises a card below the desktop folded threshold");
  }
  if (measurement.foldedCompact) failures.push("a fine-pointer landscape desktop incorrectly compacted its controls");
  if (!measurement.modelTrigger?.visible) failures.push("the fine-pointer resting row lost its model picker");
  // The model trigger's fully-compressed geometry (zero padding, 1rem value
  // floor, chevron) is ~30px; below that the row is clipping the picker's
  // chevron and hit area instead of compressing its facts in priority order.
  if (measurement.modelTrigger !== null && measurement.modelTrigger.clientWidth < 28) {
    failures.push(`the model trigger is clipped to ${measurement.modelTrigger.clientWidth}px, below its usable floor`);
  }
  if (measurement.editorMinLines !== "1lh") failures.push("the fine-pointer folded field is not one line");
  // The resting row holds ONE line below the old stacked threshold (Jesse's
  // 2026-11-27 ruling): the field and the control row share the line and the
  // effort readout drops before the model label yields, instead of the card
  // growing a chrome-only second line. Editor focus does NOT resize the card
  // (Composer.tsx's own ruling), but it returns the dropped effort picker so
  // the writer can change effort before typing; content alone stacks the card.
  if (measurement.field === null || measurement.controls === null || foldedOneRowCenters(measurement) !== null) {
    failures.push("the fine-pointer folded field and controls did not stay on one row");
  }
  if (measurement.focus === "editor") {
    if (!measurement.effortVisible) {
      failures.push("the editor-focused sub-threshold row lost its effort picker");
    }
  } else if (measurement.effortVisible) {
    failures.push("the sub-threshold folded row kept its effort readout");
  }
  failures.push(...assertLandscapeEdgeFooter(measurement));
  return failures;
}

async function measureComposerAsk(cdpEndpoint, url, width) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  const mobile = width < 900;
  try {
    await applyViewport(send, { width, height: 900, mobile });
    await navigateTo(page, url, BOOT);
    await assertGuardOrigin(send, new URL(url).host);
    await evaluate(send, "window.settled");
    await waitForFonts(send);
    return JSON.parse(
      await evaluate(
        send,
        `(() => {
          const pane = document.getElementById('oh-pane');
          const mobile = matchMedia('(max-width: 899px)').matches;
          const compactPhone = mobile && !(window.innerWidth >= ${COMPOSER_RESTING_CHROME_MIN_PX} && window.innerHeight >= ${COMPOSER_RESTING_CHROME_MIN_PX});
          const chrome = compactPhone
            ? pane?.querySelector('[data-session-actions-ref]')?.closest('button')
            : pane?.querySelector('[data-testid="session-chrome-inline"]');
          const model = pane?.querySelector('[data-testid="model-switch-trigger"]');
          const askCount = pane?.querySelector('[data-testid="ask-dock-count"]');
          return JSON.stringify({
            mobile,
            askRendered: Boolean(askCount),
            chromeHeight: chrome ? chrome.getBoundingClientRect().height : null,
            chromeVisible: chrome ? chrome.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }) : false,
            modelVisible: model ? model.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }) : false,
          });
        })()`,
      ),
    );
  } finally {
    await clearViewportOverride(send);
    page.close();
  }
}

function assertComposerAsk(measurement, width) {
  const failures = [];
  const mobile = width < 900;
  const compactPhone = width < COMPOSER_RESTING_CHROME_MIN_PX;
  if (measurement.mobile !== mobile) failures.push("realized ask viewport mismatch");
  if (!measurement.askRendered) failures.push("pending ask never rendered its dock");
  if (!measurement.chromeVisible || measurement.modelVisible !== !compactPhone) {
    failures.push(`pending-ask state lost its chrome (${JSON.stringify(measurement)})`);
  }
  // The pending-question mount stands alone in the composer's vertical
  // column, so its chrome must keep an automatic basis: a width-oriented
  // rung there supplies a height basis instead and inflates the chrome far
  // past its natural control height, spending the transcript's space.
  if (measurement.chromeHeight === null || measurement.chromeHeight > 60) {
    failures.push(`pending-ask chrome height=${measurement.chromeHeight}px, expected the control row's own height`);
  }
  return failures;
}

async function measureDuoCompactStates(cdpEndpoint, url, profileDir) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  let phase = "viewport";
  try {
    await applyViewport(send, { width: 466, height: 678, mobile: true, deviceScaleFactor: 3 });
    await send("Emulation.setTouchEmulationEnabled", { enabled: true, maxTouchPoints: 1 });
    await send("Emulation.setFocusEmulationEnabled", { enabled: true });
    phase = "navigate";
    await navigateTo(page, url, BOOT);
    await assertGuardOrigin(send, new URL(url).host);
    phase = "settled";
    await evaluate(send, "window.settled");
    phase = "fonts";
    await waitForFonts(send);
    const viewport = diagnoseRealizedViewport({ width: 466, height: 678 }, await realizedViewport(send));
    if (viewport) throw new Error(viewport);
    phase = "focus";
    const focused = JSON.parse(
      await evaluate(send, "(async () => JSON.stringify(await window.measureDuoCompactStates('focus')))()"),
    );
    await typeComposerDraft(send, "A saved Duo draft");
    await evaluate(send, "document.activeElement?.blur()");
    phase = "draft";
    const draft = JSON.parse(await evaluate(send, "JSON.stringify(window.measureDuoDraftState())"));
    phase = "file-input";
    const tree = await send("DOM.getDocument");
    const input = await send("DOM.querySelector", {
      nodeId: tree.result.root.nodeId,
      selector: '#oh-pane input[type="file"]',
    });
    if (!input.result.nodeId) throw new Error("real composer file input is missing");
    const upload = path.join(profileDir, "duo-pixel.png");
    writeFileSync(
      upload,
      Buffer.from(
        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
        "base64",
      ),
    );
    await send("DOM.setFileInputFiles", { nodeId: input.result.nodeId, files: [upload] });
    phase = "rest-states";
    const rest = JSON.parse(
      await evaluate(send, "(async () => JSON.stringify(await window.measureDuoCompactStates('rest')))()"),
    );
    return { states: [...focused.states, draft, ...rest.states], approvalResolved: rest.approvalResolved };
  } catch (error) {
    const pageErrors = await evaluate(send, "JSON.stringify(window.__panelGuardErrors ?? [])").catch(() => "[]");
    throw new Error(`Duo ${phase}: ${error?.stack ?? error}\npage errors: ${pageErrors}`);
  } finally {
    await send("Emulation.setTouchEmulationEnabled", { enabled: false }).catch(() => {});
    await clearViewportOverride(send);
    page.close();
  }
}

function assertDuoCompactStates(result) {
  const failures = [];
  const states = new Map(result.states.map((state) => [state.state, state]));
  for (const name of ["empty", "focused", "draft", "attachment", "question", "approval"]) {
    if (!states.has(name)) failures.push(`missing real ${name} state`);
  }
  const empty = states.get("empty");
  const focused = states.get("focused");
  const draft = states.get("draft");
  const attachment = states.get("attachment");
  const question = states.get("question");
  const approval = states.get("approval");
  if (empty?.editorMinLines !== "1lh") failures.push(`empty editor=${empty?.editorMinLines}, expected one line`);
  if (empty && (empty.cardGap !== "0px" || empty.cardPaddingBlock !== "0px 0px")) {
    failures.push(`empty card retains gap/padding ${empty.cardGap}/${empty.cardPaddingBlock}`);
  }
  const emptyAttach = empty?.controls.find((control) => control.testId === "composer-attach");
  const emptyPrimary = empty?.controls.find((control) => control.testId === "composer-stop");
  if (emptyAttach && emptyPrimary && Math.abs(emptyAttach.bottom - emptyPrimary.bottom) > 1) {
    failures.push(`empty Attach/Stop bottoms=${emptyAttach.bottom}/${emptyPrimary.bottom}, expected one aligned row`);
  }
  if (focused && focused.footerPaddingBottom !== "0px") {
    failures.push(
      `focused footer clearance=${focused.footerPaddingBottom}, expected keyboard-adjusted safe-area clearance`,
    );
  }
  if (empty && empty.totalFooterHeight > 258.94) {
    failures.push(
      `empty/live footer=${empty.totalFooterHeight}px, exceeds the 258.94px budget (306.94px baseline minus 48px)`,
    );
  }
  if (empty && (empty.modelVisible || empty.effortVisible)) {
    failures.push(
      `empty Duo cover rendered model/effort before focus (${JSON.stringify({ modelVisible: empty.modelVisible, effortVisible: empty.effortVisible })})`,
    );
  }
  if (!focused?.editing || focused.editorMinLines !== "1lh") failures.push("focus did not retain the one-line editor");
  if (focused && (!focused.modelVisible || !focused.effortVisible)) {
    failures.push(
      `focused Duo cover did not reveal model and effort pickers (${JSON.stringify({ modelVisible: focused.modelVisible, effortVisible: focused.effortVisible })})`,
    );
  }
  if (focused && empty && focused.totalFooterHeight <= empty.totalFooterHeight) {
    failures.push(
      `focused Duo cover did not expand above resting pill (${empty.totalFooterHeight} -> ${focused.totalFooterHeight})`,
    );
  }
  if (draft?.editorMinLines !== "2lh" || draft.editing)
    failures.push("a blurred draft did not retain its two-line resting state");
  if (draft && (!draft.modelVisible || !draft.effortVisible)) {
    failures.push(
      `draft Duo cover lost model/effort pickers (${JSON.stringify({ modelVisible: draft.modelVisible, effortVisible: draft.effortVisible })})`,
    );
  }
  for (const name of ["attach", "menu", "primary"]) {
    const emptyBox = empty?.controlPositions?.[name];
    const draftBox = draft?.controlPositions?.[name];
    if (!emptyBox || !draftBox) {
      failures.push(`missing empty/draft ${name} geometry`);
      continue;
    }
    for (const property of ["left", "right", "top", "bottom"]) {
      if (Math.abs(emptyBox[property] - draftBox[property]) > 1) {
        failures.push(`${name} ${property} moves through expansion: ${emptyBox[property]} -> ${draftBox[property]}`);
      }
    }
  }
  if (
    !attachment?.attachment ||
    attachment.attachment.height < 80 ||
    attachment.totalFooterHeight <= empty.totalFooterHeight
  )
    failures.push("the real staged attachment did not retain its tile and footer space");
  if (attachment?.attachmentControls.some((control) => control.width < 44 || control.height < 44))
    failures.push("an attachment control fell below the touch floor");
  if (!question?.question || !question.questionInTranscript || !question.cardHidden)
    failures.push("the real question dock did not take over the transcript's answering surface");
  if (!approval?.approval || approval.approval.height <= 0) failures.push("the real approval card did not mount");
  if (!result.approvalResolved) failures.push("Allow did not resolve the real approval card");
  for (const state of result.states) {
    // shellguard measures the touch targets and counts in the actual Overview.
    if (state.counters.length !== 0) failures.push(`${state.state}: activity counters mounted in the phone pane`);
    for (const control of state.controls) {
      if (control.touchTarget && control.height > 0 && (control.width < 44 || control.height < 44))
        failures.push(`${state.state}: control ${control.name} fell below 44px`);
    }
    if (state.horizontalOverflow > 0.5)
      failures.push(`${state.state}: horizontal overflow=${state.horizontalOverflow}px`);
  }
  return failures;
}

async function verifyItemPaging(cdpEndpoint, url) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width: 1024, height: 900 });
    await navigateTo(page, url, BOOT);
    await evaluate(send, "window.settled");
    await waitForFonts(send);
    return await evaluate(send, "window.verifyItemPaging()\n");
  } finally {
    await clearViewportOverride(send);
    page.close();
  }
}

async function waitForDynamicViewport(send) {
  await evaluate(
    send,
    `new Promise((resolve, reject) => {
      const probe = document.createElement('div');
      probe.style.cssText = 'position:fixed;visibility:hidden;pointer-events:none;top:0;left:0;height:100dvh;width:1px';
      document.body.append(probe);
      let previous = null;
      let stable = 0;
      let frames = 0;
      const check = () => {
        const current = probe.getBoundingClientRect().height;
        if (current === window.innerHeight && current === previous) stable++;
        else stable = 0;
        if (stable >= 2) {
          probe.remove();
          resolve(current);
          return;
        }
        if (++frames >= 120) {
          probe.remove();
          reject(new Error('dynamic viewport height did not settle: probe=' + current + ', innerHeight=' + window.innerHeight));
          return;
        }
        previous = current;
        requestAnimationFrame(check);
      };
      requestAnimationFrame(check);
    })`,
  );
}

async function dispatchTrustedKey(send, key, code, windowsVirtualKeyCode) {
  await send("Input.dispatchKeyEvent", { type: "keyDown", key, code, windowsVirtualKeyCode });
  await send("Input.dispatchKeyEvent", { type: "keyUp", key, code, windowsVirtualKeyCode });
  await evaluate(send, "new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))");
}

async function measureTrustedFocus(send) {
  await evaluate(
    send,
    `(() => {
      const owner = document.querySelector('[data-testid="transcript-detail-control"]');
      const editor = owner?.querySelector('section[aria-label="Transcript detail editor"]');
      const segments = editor ? [...editor.querySelectorAll('[role="radio"]')] : [];
      segments[0]?.focus();
      if (!editor || segments.length !== 6) throw new Error('live Verbosity focus fixture is incomplete');
    })()`,
  );
  const readState = async () =>
    evaluate(
      send,
      `(() => {
        const owner = document.querySelector('[data-testid="transcript-detail-control"]');
        const editor = owner?.querySelector('section[aria-label="Transcript detail editor"]');
        const segments = editor ? [...editor.querySelectorAll('[role="radio"]')] : [];
        const track = editor?.querySelector('[role="radiogroup"]');
        const trackBox = track?.getBoundingClientRect();
        const labels = segments.map((segment) => segment.querySelector('span')?.textContent?.trim() ?? segment.getAttribute('aria-label') ?? '');
        const geometry = segments.map((segment) => {
          const box = segment.getBoundingClientRect();
          return { left: box.left, right: box.right, top: box.top, bottom: box.bottom, width: box.width, height: box.height, checked: segment.getAttribute('aria-checked') === 'true' };
        });
        const active = document.activeElement;
        const activeIndex = segments.indexOf(active);
        const focused = activeIndex >= 0 ? segments[activeIndex] : null;
        const box = focused?.getBoundingClientRect();
        const style = focused ? getComputedStyle(focused) : null;
        const outlineWidth = style ? Number.parseFloat(style.outlineWidth) || 0 : 0;
        const outlineOffset = style ? Number.parseFloat(style.outlineOffset) || 0 : 0;
        const inset = outlineWidth + outlineOffset;
        const painted = box ? { left: box.left - inset, right: box.right + inset, top: box.top - inset, bottom: box.bottom + inset } : null;
        let clipped = painted === null || painted.left < 0 || painted.right > window.innerWidth || painted.top < 0 || painted.bottom > window.innerHeight;
        const clippingAncestors = [];
        for (let ancestor = focused?.parentElement; ancestor && ancestor !== document.body; ancestor = ancestor.parentElement) {
          const ancestorStyle = getComputedStyle(ancestor);
          // A fixed-position ancestor's containing block is the viewport, so no
          // DOM ancestor above it can clip its subtree's paint - overflow
          // clipping only reaches descendants whose containing-block chain
          // passes through the clipper. The Verbosity dialog renders inline
          // under the composer card (no portal), so without this stop a card
          // that clips its own overflow reads as clipping the dialog that
          // floats over it. Verified in Chrome: elementFromPoint finds a
          // fixed descendant at a point far outside its overflow:clip
          // ancestor's box.
          if (ancestorStyle.position === 'fixed') break;
          const clipsX = ancestorStyle.overflowX !== 'visible';
          const clipsY = ancestorStyle.overflowY !== 'visible';
          if (clipsX || clipsY) {
            const ancestorBox = ancestor.getBoundingClientRect();
            const clipLeft = ancestorBox.left + ancestor.clientLeft;
            const clipTop = ancestorBox.top + ancestor.clientTop;
            const clipRight = clipLeft + ancestor.clientWidth;
            const clipBottom = clipTop + ancestor.clientHeight;
            const clippedX = clipsX && (painted.left < clipLeft || painted.right > clipRight);
            const clippedY = clipsY && (painted.top < clipTop || painted.bottom > clipBottom);
            clippingAncestors.push({
              tag: ancestor.tagName.toLowerCase(),
              testId: ancestor.dataset.testid ?? null,
              overflowX: ancestorStyle.overflowX,
              overflowY: ancestorStyle.overflowY,
              clip: { left: clipLeft, right: clipRight, top: clipTop, bottom: clipBottom },
              clippedX,
              clippedY,
            });
            clipped = clipped || clippedX || clippedY;
          }
        }
        return {
          ownerTestId: owner?.dataset.testid ?? null,
          labels,
          activeLabel: activeIndex >= 0 ? labels[activeIndex] : null,
          activeElementIsSegment: activeIndex >= 0,
          focusVisible: focused?.matches(':focus-visible') ?? false,
          outlineStyle: style?.outlineStyle ?? "none",
          outlineWidth,
          outlineOffset,
          painted,
          clipped,
          clippingAncestors,
          checkedLabels: segments.filter((segment) => segment.getAttribute('aria-checked') === 'true').map((segment) => segment.querySelector('span')?.textContent?.trim() ?? ''),
          track: trackBox ? { left: trackBox.left, right: trackBox.right, width: trackBox.width, clientWidth: track.clientWidth, scrollWidth: track.scrollWidth } : null,
          geometry,
        };
      })()`,
    );
  await dispatchTrustedKey(send, "Home", "Home", 36);
  const baseline = await readState();
  const first = await readState();
  for (let index = 0; index < 3; index++) await dispatchTrustedKey(send, "ArrowRight", "ArrowRight", 39);
  const middle = await readState();
  await dispatchTrustedKey(send, "End", "End", 35);
  const last = await readState();
  return { baseline, states: [first, middle, last] };
}

// Opening the actual Tasks activity sidebar constrains the main composer.
// The guard measures the narrower chrome, selected activity-tab state, and the same
// production Verbosity editor's containment and fieldset geometry.
async function verifyPanelCollapse(cdpEndpoint, url) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width: 900, height: 900 });
    await navigateTo(page, url, BOOT);
    await waitForFonts(page.send);
    const runtimeState = await send("Runtime.evaluate", {
      expression: `({ body: document.body.innerText, html: document.body.innerHTML.slice(0, 1000), errors: window.__panelGuardErrors ?? [] })`,
      returnByValue: true,
    });
    const out = await send("Runtime.evaluate", {
      expression: `(async () => {
        const until = async (read, label) => {
          for (let i = 0; i < 180; i++) {
            const value = read();
            if (value) return value;
            await new Promise((resolve) => requestAnimationFrame(resolve));
          }
          throw new Error('panel collapse fixture did not settle: ' + label + '; body=' + document.body.innerText.slice(0, 500));
        };
        const panel = await until(() => document.querySelector('[data-testid="activity-sidebar"]'), 'Tasks activity sidebar');
        const chrome = await until(
          () => document.querySelector('[data-testid="session-chrome-inline"]'),
          'inline session chrome',
        );
        await until(() => chrome.clientWidth > 0 && chrome.clientWidth < 640, 'narrowed chrome');
        // The dock-collapse probe uses the same production Advanced editor so
        // its named container-width/fieldset-column invariant is exercised at
        // the narrow main-pane width as well.
        const detail = await window.inspectDetail(true);
        const verbosityDialog = document.querySelector('[role="dialog"][aria-modal="true"]');
        const closeVerbosity = verbosityDialog?.querySelector('button[aria-label="Close"]');
        if (!closeVerbosity) throw new Error('Verbosity close button missing after dock-collapse measurement');
        closeVerbosity.click();
        await until(() => !document.querySelector('[role="dialog"][aria-modal="true"]'), 'Verbosity dialog close');
        const checked = await until(
          () =>
            [...document.querySelectorAll('[data-testid="activity-sidebar"] [role="tab"]')].find(
              (item) => item.getAttribute('aria-selected') === 'true' && item.textContent?.includes('Tasks'),
            ),
          'selected Tasks activity tab',
        );
        const pane = document.getElementById('oh-pane');
        const horizontallyOverflowing = [...pane.querySelectorAll('*')].filter((element) => {
          if (element.matches('[role="tablist"]')) return false;
          const style = getComputedStyle(element);
          return element.clientWidth > 1 && element.scrollWidth > element.clientWidth + 1 &&
            (style.overflowX === 'auto' || style.overflowX === 'scroll');
        });
        return {
          mainWidth: chrome.clientWidth,
          panelVisible: panel.getBoundingClientRect().width > 0,
          checkedText: checked.textContent,
          horizontalOverflowCount: horizontallyOverflowing.length,
          detail,
        };
      })()`,
      awaitPromise: true,
      returnByValue: true,
    });
    if (out.result.exceptionDetails) {
      throw new Error(
        `panel-collapse eval threw: ${JSON.stringify(out.result.exceptionDetails)} runtime=${JSON.stringify(runtimeState.result.result.value)}`,
      );
    }
    return out.result.result.value;
  } finally {
    await clearViewportOverride(send);
    page.close();
  }
}

// The phone's Overview is a local session's only branch surface: the footer
// RepoLocation line is desktop-only, so About resolves the branch through
// evener/git/head. This page mounts that Overview as the phone's full-screen
// overlay, on the local: fixture whose scoped git/head answer the harness
// registers only for this mode, and pins the branch row's geometry.
// Kept in step with the fixture's ABOUT_BRANCH in
// src/dev/overflowharness-entry.tsx; it is deliberately long enough to press
// the row's truncation.
const ABOUT_BRANCH = "feature/overflow-about-branch-that-must-not-widen-the-panel";
async function verifyAboutOverview(cdpEndpoint, url, width) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width, height: 900, mobile: true });
    await send("Emulation.setTouchEmulationEnabled", { enabled: true, maxTouchPoints: 1 });
    await navigateTo(page, url, BOOT);
    await evaluate(send, "window.settled");
    await waitForFonts(send);
    const out = await send("Runtime.evaluate", {
      expression: `(async () => {
        const until = async (read, label) => {
          for (let i = 0; i < 240; i++) {
            const value = read();
            if (value) return value;
            await new Promise((resolve) => requestAnimationFrame(resolve));
          }
          throw new Error('About Overview fixture did not settle: ' + label + '; body=' + document.body.innerText.slice(0, 400));
        };
        const sidebar = await until(
          () => document.querySelector('[data-testid="activity-sidebar"]'),
          'activity sidebar',
        );
        await until(
          () => [...sidebar.querySelectorAll('[role="tab"]')].find(
            (item) => item.getAttribute('aria-selected') === 'true' && item.textContent?.includes('About'),
          ),
          'selected About tab',
        );
        const branch = await until(
          () => document.querySelector('[data-testid="session-details-branch"]'),
          'About branch row',
        );
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        const sidebarBox = sidebar.getBoundingClientRect();
        const branchBox = branch.getBoundingClientRect();
        const horizontallyOverflowing = [sidebar, ...sidebar.querySelectorAll('*')].filter((element) => {
          if (element.matches('[role="tablist"]')) return false;
          const style = getComputedStyle(element);
          return element.clientWidth > 1 && element.scrollWidth > element.clientWidth + 1 &&
            (style.overflowX === 'auto' || style.overflowX === 'scroll');
        });
        return {
          viewportWidth: window.innerWidth,
          sidebarLeft: sidebarBox.left,
          sidebarRight: sidebarBox.right,
          sidebarWidth: sidebarBox.width,
          branchText: branch.textContent?.trim() ?? '',
          branchVisible: branch.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true }),
          branchContained: branchBox.left >= sidebarBox.left - 1 && branchBox.right <= sidebarBox.right + 1,
          horizontalOverflowCount: horizontallyOverflowing.length,
          overflowing: horizontallyOverflowing.slice(0, 5).map((element) => element.className || element.tagName),
          documentScrollWidth: document.documentElement.scrollWidth,
          bodyScrollWidth: document.body.scrollWidth,
        };
      })()`,
      awaitPromise: true,
      returnByValue: true,
    });
    if (out.result.exceptionDetails) {
      throw new Error(`About Overview eval threw: ${JSON.stringify(out.result.exceptionDetails)}`);
    }
    return out.result.result.value;
  } finally {
    await send("Emulation.setTouchEmulationEnabled", { enabled: false }).catch(() => {});
    await clearViewportOverride(send);
    page.close();
  }
}

async function verifyShortSessionMenu(cdpEndpoint, url) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width: 844, height: 390, mobile: true });
    await send("Emulation.setTouchEmulationEnabled", { enabled: true, maxTouchPoints: 1 });
    await navigateTo(page, url, BOOT);
    await evaluate(send, "window.settled");
    await waitForFonts(send);
    await waitForDynamicViewport(send);
    const initial = await evaluate(
      send,
      `(async () => {
        const trigger = document.querySelector('[data-session-actions-ref]')?.closest('button');
        if (!trigger) throw new Error('short-height Session actions trigger is missing');
        trigger.scrollIntoView({ block: 'nearest', inline: 'nearest' });
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        trigger.click();
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        const animations = document.getAnimations().filter(
          (animation) => animation.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY,
        );
        await Promise.all(animations.map((animation) => animation.finished.catch(() => undefined)));
        const menu = [...document.querySelectorAll('[role="menu"]')].find(
          (candidate) => candidate.getAttribute('aria-labelledby') === trigger.id,
        );
        if (!menu) throw new Error('short-height Session menu is missing');
        const box = menu.getBoundingClientRect();
        return {
          itemCount: menu.querySelectorAll('[role="menuitem"]').length,
          itemLabels: [...menu.querySelectorAll('[role="menuitem"]')].map((item) => item.textContent.trim()),
          top: box.top,
          bottom: box.bottom,
          clientHeight: menu.clientHeight,
          scrollHeight: menu.scrollHeight,
          overflowY: getComputedStyle(menu).overflowY,
          viewportWidth: window.innerWidth,
          viewportHeight: window.innerHeight,
        };
      })()`,
    );
    await dispatchTrustedKey(send, "End", "End", 35);
    const focused = await evaluate(
      send,
      `(() => {
        const trigger = document.querySelector('[data-session-actions-ref]')?.closest('button');
        const menu = [...document.querySelectorAll('[role="menu"]')].find(
          (candidate) => candidate.getAttribute('aria-labelledby') === trigger?.id,
        );
        if (!menu) throw new Error('short-height Session menu disappeared');
        const items = [...menu.querySelectorAll('[role="menuitem"]')].filter(
          (item) => item.getAttribute('aria-disabled') !== 'true',
        );
        const last = items.at(-1);
        if (!last) throw new Error('short-height Session menu has no enabled item');
        const menuBox = menu.getBoundingClientRect();
        const lastBox = last.getBoundingClientRect();
        const center = { x: (lastBox.left + lastBox.right) / 2, y: (lastBox.top + lastBox.bottom) / 2 };
        const hit = document.elementFromPoint(center.x, center.y);
        return {
          activeIsLast: document.activeElement === last,
          lastVisible: lastBox.top >= menuBox.top - 0.5 && lastBox.bottom <= menuBox.bottom + 0.5,
          lastHitTestable: hit === last || (hit instanceof Node && last.contains(hit)),
          scrollTop: menu.scrollTop,
        };
      })()`,
    );
    return { ...initial, ...focused };
  } finally {
    await send("Emulation.setTouchEmulationEnabled", { enabled: false }).catch(() => {});
    await clearViewportOverride(send);
    page.close();
  }
}

// One CDP leg shared by every settled-page inspection (chat focus, intent
// column, held steer column): connect, hold the guard's 1024x900 viewport,
// boot the fixture, wait out the harness's own settled promise and fonts,
// then run the inspection expression and return its result.
async function inspectOnSettledPage(cdpEndpoint, url, expression) {
  const page = await connectOnlyPage(cdpEndpoint);
  const { send } = page;
  try {
    await applyViewport(send, { width: 1024, height: 900, mobile: false });
    await navigateTo(page, url, BOOT);
    await evaluate(send, "window.settled");
    await waitForFonts(send);
    // Keep the async inspection reachable from the page global while CDP
    // awaits it. Linux Chrome may otherwise collect the bare returned Promise
    // between animation frames and reject Runtime.evaluate with -32000.
    return await evaluate(send, expression);
  } finally {
    await clearViewportOverride(send);
    page.close();
  }
}

async function verifyChatFocus(cdpEndpoint, url) {
  return inspectOnSettledPage(cdpEndpoint, url, "window.__overflowGuardChatFocus = window.inspectChatFocus()");
}

// The reload-shaped column regression: a settled transcript whose final turn
// ends in intent-bearing tool calls projects that trailing run as a top-level
// virtual-list row with no .turn wrapper, so it takes the full pane width
// while every turn above it is clamped to --session-measure and centered. The
// horizontal-overflow scan cannot see this (nothing escapes a scroller), so
// this compares the two boxes directly. 1024px: wide enough that the 44rem
// measure leaves visible margins on both sides.
async function verifyIntentColumn(cdpEndpoint, url) {
  return inspectOnSettledPage(cdpEndpoint, url, "window.__overflowGuardIntentColumn = window.inspectIntentColumn()");
}

// The trailing pending stack's column: Session renders the pending stack
// as the transcript's trailing virtual-list row, outside TurnBlock's .turn
// column, so like the top-level intent group it must read the reading measure
// itself or it spans the full pane while every turn above stays clamped and
// centered. Same 1024px leg as the intent column check: wide enough that the
// 44rem measure leaves visible margins on both sides.
async function verifyHeldSteerColumn(cdpEndpoint, url) {
  return inspectOnSettledPage(
    cdpEndpoint,
    url,
    "window.__overflowGuardHeldSteerColumn = window.inspectHeldSteerColumn()",
  );
}

// The first-reply skeleton's column: ColdStartSkeleton composes the shared
// measure recipe, so its longest bar must fill the column's content box (after
// .coldStart's own padding), and the column must fill its parent's content box
// at the Wide transcript measure. A hard-coded 42rem cap narrows the skeleton
// inside a wider column, and the horizontal-overflow scan cannot see it.
async function verifyColdStartSkeleton(cdpEndpoint, url) {
  return inspectOnSettledPage(
    cdpEndpoint,
    url,
    "window.__overflowGuardColdStartSkeleton = window.inspectColdStartSkeleton()",
  );
}

function assertFieldsets(detail, label) {
  const failures = [];
  if (!detail || !Number.isFinite(detail.rootRemPx) || detail.rootRemPx <= 0) {
    return [`${label} fieldset root rem measurement is missing`];
  }
  if (detail.fieldsetsFound !== 3) {
    return [`${label} Advanced rendered ${detail.fieldsetsFound ?? "unknown"} fieldsets, expected 3`];
  }
  const expectedColumns = detail.editorContainerWidth <= 34 * detail.rootRemPx ? 1 : 3;
  if (detail.fieldsetColumns !== expectedColumns) {
    failures.push(
      `${label} editor container is ${detail.editorContainerWidth}px (${detail.rootRemPx}px root rem), ` +
        `so fieldsets must use ${expectedColumns} column(s), found ${detail.fieldsetColumns ?? "unknown"}`,
    );
  }
  if (!detail.fieldsetsNonOverlapping) failures.push(`${label} fieldsets overlap`);
  if (expectedColumns === 1 && !detail.fieldsetStacked)
    failures.push(`${label} one-column fieldsets are not vertically stacked`);
  return failures;
}

function assertDetail(result, width) {
  const failures = [];
  failures.push(...assertEditors(result, width, "live"));
  const expectedFocusLabels = ["Chat", "Activity", "Custom"];
  const expectedSegmentLabels = ["Chat", "Intent", "Tools", "Activity", "Full", "Custom"];
  const focusStates = result.focus?.states;
  if (!result.focus?.baseline || !Array.isArray(focusStates) || focusStates.length !== expectedFocusLabels.length) {
    failures.push(
      `live editor trusted focus measurements found ${focusStates?.length ?? "none"}, expected first/middle/last`,
    );
  } else {
    const baseline = result.focus.baseline;
    for (const [index, focus] of focusStates.entries()) {
      if (focus.ownerTestId !== "transcript-detail-control") {
        failures.push(
          `trusted focus owner is ${JSON.stringify(focus.ownerTestId)}, expected transcript-detail-control`,
        );
      }
      if (JSON.stringify(focus.labels) !== JSON.stringify(expectedSegmentLabels)) {
        failures.push(
          `trusted focus labels are ${JSON.stringify(focus.labels)}, expected ${JSON.stringify(expectedSegmentLabels)}`,
        );
      }
      if (focus.activeLabel !== expectedFocusLabels[index] || !focus.activeElementIsSegment) {
        failures.push(
          `trusted keyboard focus reached ${JSON.stringify(focus.activeLabel)}, expected ${expectedFocusLabels[index]}`,
        );
      }
      if (!focus.focusVisible || focus.outlineWidth <= 0) {
        failures.push(
          `trusted focus for ${expectedFocusLabels[index]} has no positive :focus-visible outline: ${JSON.stringify(focus)}`,
        );
      }
      if (focus.outlineStyle === "none" || focus.outlineOffset <= 0) {
        failures.push(
          `trusted focus for ${expectedFocusLabels[index]} has no painted outline style/offset: ${JSON.stringify(focus)}`,
        );
      }
      const bounds = focus.painted;
      if (
        focus.clipped ||
        !bounds ||
        bounds.left < -GEOMETRY_TOLERANCE ||
        bounds.right > (result.viewport?.windowInnerWidth ?? 0) + GEOMETRY_TOLERANCE
      ) {
        failures.push(
          `painted focus outline for ${JSON.stringify(expectedFocusLabels[index])} is clipped: ${JSON.stringify(focus)}`,
        );
      }
      if (JSON.stringify(focus.checkedLabels) !== JSON.stringify([expectedFocusLabels[index]])) {
        failures.push(
          `trusted selection is ${JSON.stringify(focus.checkedLabels)}, expected ${expectedFocusLabels[index]}`,
        );
      }
      if (JSON.stringify(focus.labels) !== JSON.stringify(baseline.labels))
        failures.push("segment labels changed during keyboard focus transitions");
      if (
        !focus.track ||
        !baseline.track ||
        !nearlyEqual(focus.track.left, baseline.track.left) ||
        !nearlyEqual(focus.track.right, baseline.track.right) ||
        !nearlyEqual(focus.track.width, baseline.track.width) ||
        focus.track.clientWidth !== baseline.track.clientWidth ||
        focus.track.scrollWidth !== baseline.track.scrollWidth
      ) {
        failures.push(
          `track geometry changed during trusted focus transition to ${expectedFocusLabels[index]}: ` +
            `baseline=${JSON.stringify(baseline.track)}, current=${JSON.stringify(focus.track)}`,
        );
      }
      if (
        focus.geometry.length !== baseline.geometry.length ||
        focus.geometry.some((segment, segmentIndex) => {
          const before = baseline.geometry[segmentIndex];
          return (
            !before ||
            !nearlyEqual(segment.left, before.left) ||
            !nearlyEqual(segment.right, before.right) ||
            !nearlyEqual(segment.top, before.top) ||
            !nearlyEqual(segment.bottom, before.bottom) ||
            !nearlyEqual(segment.width, before.width) ||
            !nearlyEqual(segment.height, before.height)
          );
        })
      ) {
        failures.push(
          `segment geometry changed during trusted focus transition to ${expectedFocusLabels[index]}: ` +
            `baseline=${JSON.stringify(baseline.geometry)}, current=${JSON.stringify(focus.geometry)}`,
        );
      }
    }
  }
  if (!Array.isArray(result.scrollContainers) || result.scrollContainers.length === 0) {
    failures.push("live Verbosity scroll-container ancestor measurements are missing");
  }
  const overflowingAncestors = (result.scrollContainers ?? []).filter(
    (container) => container.scrollWidth > container.clientWidth + GEOMETRY_TOLERANCE,
  );
  if (overflowingAncestors.length > 0) {
    failures.push(`actual scroll container(s) overflow horizontally: ${JSON.stringify(overflowingAncestors)}`);
  }
  const detail = result.detail;
  if (!detail?.found || !detail.triggerReachable || !detail.triggerHitTestable)
    failures.push("Session actions trigger is not reachable or is occluded at its center hit point");
  if (!detail?.open) failures.push("Verbosity did not open its production Dialog/Sheet");
  if (!detail?.overlayContained)
    failures.push(`Verbosity Dialog/Sheet escapes the viewport: ${JSON.stringify(detail?.panel)}`);
  if ((detail?.horizontalOverflowCount ?? 1) !== 0) {
    failures.push(
      `Verbosity has ${detail?.horizontalOverflowCount ?? "unknown"} horizontal overflow element(s): ${JSON.stringify(detail?.overflowElements)}`,
    );
  }
  const mobile = result.viewport?.mobile === true;
  if (detail?.mobile !== mobile)
    failures.push(`Verbosity layout mode is ${detail?.mobile}, realized viewport mode is ${mobile}`);
  failures.push(...assertFieldsets(detail, `${width}px Verbosity`));
  // The count covers every control in the Verbosity panel; a control added or
  // lost without this update flips it, and the mismatch lists the inventory.
  const expectedTargets = 33;
  if ((detail?.targets?.length ?? 0) !== expectedTargets) {
    failures.push(
      `Verbosity mounted ${detail?.targets?.length ?? "unknown"} interactive targets, expected ${expectedTargets}: ${JSON.stringify(
        (detail?.targets ?? []).map((target) => ({ kind: target.kind, label: target.label })),
      )}`,
    );
  }
  if (!(detail?.targets ?? []).some((target) => target.kind === "menuitem" && target.label === "Verbosity…")) {
    failures.push("Verbosity menu item target measurement is missing");
  }
  if (
    !(detail?.targets ?? []).some(
      (target) => target.kind === "summary" && target.label.startsWith("Customize & advanced"),
    )
  ) {
    failures.push("Verbosity Advanced summary target measurement is missing");
  }
  const switchLabels = detail?.targets?.filter((target) => target.kind === "switch-label") ?? [];
  if (switchLabels.length !== 10)
    failures.push(`Verbosity mounted ${switchLabels.length} Switch label targets, expected 10`);
  if (!detail?.dialogCentered && !mobile) {
    failures.push(
      `Desktop Verbosity Dialog is not centered in the layout viewport: ${JSON.stringify({ panel: detail?.panel, viewport: result.viewport })}`,
    );
  }
  if (!detail?.sheetBottomAnchored && mobile) failures.push("Mobile Verbosity Sheet is not bottom-anchored");
  if (!result.trigger) failures.push("Session actions trigger geometry is missing");
  const overlayScroll = detail?.overlayScroll;
  if (
    !overlayScroll?.connected ||
    !overlayScroll.contained ||
    !overlayScroll.scrollable ||
    overlayScroll.scrollHeight <= overlayScroll.clientHeight ||
    overlayScroll.afterTop <= overlayScroll.beforeTop
  ) {
    failures.push(`Verbosity Dialog/Sheet failed internal-scroll containment: ${JSON.stringify(overlayScroll)}`);
  }
  if (mobile) {
    const undersized = (detail?.targets ?? []).filter((target) => target.height < 44 - 0.5);
    const undersizedEffective = (detail?.effectiveTargets ?? []).filter((target) => target.height < 44 - 0.5);
    if (undersized.length > 0) {
      failures.push(
        `Mobile Verbosity target(s) are below 44px: ${undersized.map((target) => `${target.kind}:${JSON.stringify(target.label)}=${target.height}`).join(", ")}`,
      );
    }
    if (undersizedEffective.length > 0) {
      failures.push(
        `Mobile Verbosity effective target(s) are below 44px: ${undersizedEffective.map((target) => `${target.kind}:${JSON.stringify(target.label)}=${target.height}`).join(", ")}`,
      );
    }
  }
  return failures;
}

function nearlyEqual(actual, expected, tolerance = GEOMETRY_TOLERANCE) {
  return Math.abs(actual - expected) <= tolerance;
}

// The column-alignment contract the intent-group and pending-stack checks
// share: the row was found, both turn edges were measured, and both of its
// edges sit within GEOMETRY_TOLERANCE of the turn's. Positional
// (found, left, right, turnLeft, turnRight); the per-check JSON field names
// stay at the call sites because MUTATIONS.md quotes the FAIL JSON verbatim
// as red-first evidence.
function columnMisaligned(found, left, right, turnLeft, turnRight) {
  return (
    !found || turnLeft === null || turnRight === null || !nearlyEqual(left, turnLeft) || !nearlyEqual(right, turnRight)
  );
}

function assertSettingsSelect(editor, width) {
  const failures = [];
  const select = editor.nativeSelect;
  const owner = editor.ownerTestId;
  if (select?.count !== 1) return [`${owner} has ${select?.count ?? "unknown"} labeled native Selects, expected 1`];
  if (!select.labeled) failures.push(`${owner} Select has no visible associated label`);
  const expectedValues = ["chat", "intent", "tools", "activity", "full", "custom"];
  if (JSON.stringify(select.options.map((option) => option.value)) !== JSON.stringify(expectedValues)) {
    failures.push(`${owner} Select option values are ${JSON.stringify(select.options)}`);
  }
  if (select.options.filter((option) => option.selected).length !== 1 || !expectedValues.includes(select.value)) {
    failures.push(`${owner} Select has no unique valid selection: ${JSON.stringify(select)}`);
  }
  if (select.options.some((option) => option.disabled)) failures.push(`${owner} Select disables a detail choice`);
  if (editor.segments.length !== 0) failures.push(`${owner} narrow Select also renders radio segments`);
  if (
    !nearlyEqual(select.width, select.right - select.left) ||
    !nearlyEqual(select.left, select.contentLeft) ||
    !nearlyEqual(select.right, select.contentRight) ||
    !nearlyEqual(select.rowWidth, select.rowRight - select.rowLeft) ||
    !nearlyEqual(select.rowLeft, select.editorLeft) ||
    !nearlyEqual(select.rowRight, select.editorRight)
  ) {
    failures.push(
      `${owner} Select must fill its FormRow content, and the row must fill the editor: ${JSON.stringify(select)}`,
    );
  }
  if (select.width < 44 - GEOMETRY_TOLERANCE || select.height < 44 - GEOMETRY_TOLERANCE) {
    failures.push(`${owner} Select is below the 44px tap floor: ${select.width}x${select.height}px`);
  }
  if (select.scrollWidth > select.clientWidth + GEOMETRY_TOLERANCE) {
    failures.push(`${owner} Select scrolls horizontally: ${select.scrollWidth}px in ${select.clientWidth}px`);
  }
  if (width === 320 || width === 390) {
    const expectedWidth = width === 320 ? 256 : 326;
    if (!nearlyEqual(select.rowWidth, expectedWidth)) {
      failures.push(`${owner} Select row is ${select.rowWidth}px, expected ${expectedWidth}px at ${width}px`);
    }
  }
  // This regular FakeClient fixture does not advertise transcript support.
  // Assert the disabled reason, rather than faking an enabled hub write.
  if (!select.disabled || select.statusReason !== "unsupported") {
    failures.push(`${owner} Select must be disabled for the unsupported fixture hub: ${JSON.stringify(select)}`);
  }
  return failures;
}

function assertEditors(result, width, surface) {
  const failures = [];
  const editors = result.editors;
  let expectedOwners;
  let expectedLayouts;
  if (surface === "settings") {
    expectedOwners = new Set(["transcript-display-card-desktop", "transcript-display-card-mobile"]);
    expectedLayouts = new Map([
      ["transcript-display-card-desktop", "desktop"],
      ["transcript-display-card-mobile", "mobile"],
    ]);
  } else {
    expectedOwners = new Set(["transcript-detail-control"]);
    expectedLayouts = new Map([["transcript-detail-control", width < 900 ? "mobile" : "desktop"]]);
  }
  if (!Array.isArray(editors)) return [`${surface} editor measurements are missing`];
  if (editors.length !== expectedOwners.size) {
    failures.push(`${surface} editor measurement count is ${editors.length}, expected ${expectedOwners.size}`);
  }
  if (new Set(editors.map((editor) => editor.ownerTestId)).size !== expectedOwners.size) {
    failures.push(
      `${surface} editor owners are not unique: ${JSON.stringify(editors.map((editor) => editor.ownerTestId))}`,
    );
  }
  for (const editor of editors) {
    if (!expectedOwners.has(editor.ownerTestId)) {
      failures.push(`${surface} editor has unexpected owner ${JSON.stringify(editor.ownerTestId)}`);
    }
    if (editor.surface !== surface)
      failures.push(`${surface} editor ${editor.ownerTestId} reports surface ${editor.surface}`);
    if (editor.layout !== expectedLayouts.get(editor.ownerTestId)) {
      failures.push(
        `${surface} editor ${editor.ownerTestId} reports layout ${editor.layout}, expected ${expectedLayouts.get(editor.ownerTestId)}`,
      );
    }
    if (surface === "settings" && width < 900) {
      failures.push(...assertSettingsSelect(editor, width));
      continue;
    }
    const track = editor.track;
    if (!track || !nearlyEqual(track.width, track.right - track.left)) {
      failures.push(`${surface} editor ${editor.ownerTestId} has inconsistent track geometry`);
      continue;
    }
    if (track.scrollWidth > track.clientWidth + GEOMETRY_TOLERANCE) {
      failures.push(
        `${surface} editor ${editor.ownerTestId} track scrolls horizontally: ${track.scrollWidth}px in ${track.clientWidth}px`,
      );
    }
    const expectedLabels = ["Chat", "Intent", "Tools", "Activity", "Full", "Custom"];
    if (!Array.isArray(editor.segments) || editor.segments.length !== expectedLabels.length) {
      failures.push(
        `${surface} editor ${editor.ownerTestId} has ${editor.segments?.length ?? "unknown"} segments, expected 6`,
      );
      continue;
    }
    const checked = editor.segments.filter((segment) => segment.checked);
    if (checked.length !== 1)
      failures.push(`${surface} editor ${editor.ownerTestId} has ${checked.length} selected segments, expected 1`);
    const segmentWidth = (track.width - 16) / expectedLabels.length;
    const rowTop = editor.segments[0]?.top;
    const rowBottom = editor.segments[0]?.bottom;
    let firstGap;
    for (const [index, segment] of editor.segments.entries()) {
      if (segment.label !== expectedLabels[index]) {
        failures.push(`${surface} editor ${editor.ownerTestId} segment ${index} is ${JSON.stringify(segment.label)}`);
      }
      if (index > 0) {
        const previous = editor.segments[index - 1];
        const gap = previous ? segment.localLeft - previous.localRight : Number.NaN;
        if (firstGap === undefined) firstGap = gap;
        if (
          !previous ||
          segment.localLeft < previous.localRight - GEOMETRY_TOLERANCE ||
          Math.abs(gap - firstGap) > GEOMETRY_TOLERANCE
        ) {
          failures.push(`${surface} editor ${editor.ownerTestId} segments are not monotonic with stable gaps`);
        }
      }
      if (!Number.isFinite(segment.localLeft) || !Number.isFinite(segment.localRight)) {
        failures.push(
          `${surface} editor ${editor.ownerTestId} segment ${JSON.stringify(segment.label)} has no local geometry`,
        );
      }
      if (!nearlyEqual(segment.width, segment.right - segment.left) || !nearlyEqual(segment.width, segmentWidth)) {
        failures.push(
          `${surface} editor ${editor.ownerTestId} segment ${JSON.stringify(segment.label)} has unstable width ${segment.width}px`,
        );
      }
      if (!nearlyEqual(segment.top, rowTop) || !nearlyEqual(segment.bottom, rowBottom)) {
        failures.push(`${surface} editor ${editor.ownerTestId} segments do not share one row: ${segment.label}`);
      }
      if (
        segment.left < track.left - GEOMETRY_TOLERANCE ||
        segment.right > track.right + GEOMETRY_TOLERANCE ||
        segment.localLeft < -GEOMETRY_TOLERANCE ||
        segment.localRight > track.width + GEOMETRY_TOLERANCE
      ) {
        failures.push(
          `${surface} editor ${editor.ownerTestId} segment ${JSON.stringify(segment.label)} escapes its track`,
        );
      }
      if (index === editor.segments.length - 1 && segment.localRight > track.width + GEOMETRY_TOLERANCE) {
        failures.push(
          `${surface} editor ${editor.ownerTestId} rightmost segment local edge ${segment.localRight.toFixed(1)}px exceeds ${track.width.toFixed(1)}px track`,
        );
      }
      const requiresTouchTarget = surface === "settings" ? width < 900 : editor.layout === "mobile";
      if (requiresTouchTarget && segment.height < 44 - GEOMETRY_TOLERANCE) {
        failures.push(
          `${surface} editor ${editor.ownerTestId} segment ${JSON.stringify(segment.label)} is below 44px: ${segment.height}px`,
        );
      }
    }
  }
  return failures;
}

function assertCanvases(result, width) {
  const failures = [];
  const expectedCanvasLayouts = new Map([
    ["transcript-display-preview-canvas-desktop", "desktop"],
    ["transcript-display-preview-canvas-mobile", "mobile"],
  ]);
  if (!Array.isArray(result.canvases) || result.canvases.length !== expectedCanvasLayouts.size) {
    return [`Settings canvas measurements found ${result.canvases?.length ?? "none"}, expected 2`];
  }
  if (new Set(result.canvases.map((canvas) => canvas.testId)).size !== expectedCanvasLayouts.size) {
    failures.push(
      `Settings canvas owners are not unique: ${JSON.stringify(result.canvases.map((canvas) => canvas.testId))}`,
    );
  }
  const mobile = result.canvases.find((canvas) => canvas.testId === "transcript-display-preview-canvas-mobile");
  if (!mobile) failures.push("mobile preview canvas measurement is missing");
  for (const canvas of result.canvases) {
    if (canvas.layout !== expectedCanvasLayouts.get(canvas.testId)) {
      failures.push(
        `${canvas.testId} reports layout ${canvas.layout}, expected ${expectedCanvasLayouts.get(canvas.testId)}`,
      );
    }
    if (canvas.width < 0 || canvas.availableWidth < 0)
      failures.push(`${canvas.testId} has negative available geometry`);
    if (
      canvas.scrollWidth > canvas.clientWidth + GEOMETRY_TOLERANCE ||
      canvas.scrollHeight > canvas.clientHeight + GEOMETRY_TOLERANCE
    ) {
      failures.push(
        `${canvas.testId} has inner scroll: ${canvas.scrollWidth}/${canvas.clientWidth}x${canvas.scrollHeight}/${canvas.clientHeight}`,
      );
    }
  }
  if (mobile) {
    const expected = Math.min(390, mobile.availableWidth);
    if (!nearlyEqual(mobile.width, expected)) {
      failures.push(
        `${mobile.testId} is ${mobile.width}px, expected min(390px, ${mobile.availableWidth}px) at ${width}px`,
      );
    }
    if (width === 320 && !nearlyEqual(mobile.width, 256))
      failures.push(`320px mobile preview is ${mobile.width}px, expected 256px`);
    if (width === 390 && !nearlyEqual(mobile.width, 326))
      failures.push(`390px mobile preview is ${mobile.width}px, expected 326px`);
  }
  return failures;
}

function assertSettings(result, width) {
  const failures = [];
  if (!Array.isArray(result.settingsLayouts) || result.settingsLayouts.length !== 2) {
    return ["Settings must measure both layouts through the device selector"];
  }
  for (const { layout, measurement } of result.settingsLayouts) {
    if (measurement.cardsFound !== 1 || measurement.previewsFound !== 1) {
      failures.push(
        `${layout} must show exactly one card and preview, found ${measurement.cardsFound}/${measurement.previewsFound}`,
      );
    }
    if (measurement.editors?.[0]?.layout !== layout) failures.push(`${layout} selector did not select its editor`);
  }
  // Each layout is measured separately, retaining geometry coverage for both.
  result = {
    ...result,
    cardOverflowCount: result.settingsLayouts.reduce((count, item) => count + item.measurement.cardOverflowCount, 0),
    previewOverflowCount: result.settingsLayouts.reduce(
      (count, item) => count + item.measurement.previewOverflowCount,
      0,
    ),
    previewInnerScrollCount: result.settingsLayouts.reduce(
      (count, item) => count + item.measurement.previewInnerScrollCount,
      0,
    ),
    scrollContainers: result.settingsLayouts.flatMap((item) => item.measurement.scrollContainers),
    editors: result.settingsLayouts.flatMap((item) => item.measurement.editors),
    canvases: result.settingsLayouts.flatMap((item) => item.measurement.canvases),
  };
  if (result.cardOverflowCount !== 0) failures.push(`Settings card overflow count is ${result.cardOverflowCount}`);
  if (result.previewOverflowCount !== 0)
    failures.push(`Settings preview overflow count is ${result.previewOverflowCount}`);
  if (result.previewInnerScrollCount !== 0) {
    failures.push(`Settings previews contain ${result.previewInnerScrollCount} inner scroll element(s)`);
  }
  if (!Array.isArray(result.scrollContainers) || result.scrollContainers.length === 0) {
    failures.push("Settings scroll-container ancestor measurements are missing");
  }
  const overflowingAncestors = (result.scrollContainers ?? []).filter(
    (container) => container.scrollWidth > container.clientWidth + GEOMETRY_TOLERANCE,
  );
  if (overflowingAncestors.length > 0) {
    failures.push(`Settings actual scroll container(s) overflow horizontally: ${JSON.stringify(overflowingAncestors)}`);
  }
  failures.push(...assertEditors(result, width, "settings"));
  failures.push(...assertCanvases(result, width));
  return failures;
}

async function runDuoCompactGuard(cdpEndpoint, vitePort, profileDir, verbose = false) {
  const result = await measureDuoCompactStates(
    cdpEndpoint,
    `http://127.0.0.1:${vitePort}/overflowharness.html?w=466&h=678`,
    profileDir,
  );
  const failures = assertDuoCompactStates(result);
  if (verbose) console.log(JSON.stringify(result, null, 2));
  if (failures.length > 0) {
    console.log(`466px Duo compact states ... FAIL - ${failures.join("; ")}`);
    return false;
  }
  const empty = result.states.find((state) => state.state === "empty");
  console.log(
    `466px Duo compact states ... PASS - empty footer=${empty.totalFooterHeight}px, real state transitions preserved`,
  );
  return true;
}

// The phone's Overview is a local session's only branch surface (the footer
// RepoLocation line is desktop-only), so this page pins the About tab's
// resolved branch row and the overlay's phone geometry. It is its own function
// so the mutation recipe in MUTATIONS.md can run just this page with
// --about-only instead of the whole sweep.
async function runAboutOverviewGuard(cdpEndpoint, vitePort) {
  const aboutOverview = await verifyAboutOverview(
    cdpEndpoint,
    `http://127.0.0.1:${vitePort}/overflowharness.html?w=390&panels=1&activity=about`,
    390,
  );
  const failures = [];
  if (aboutOverview.viewportWidth !== 390) {
    failures.push(`viewport=${aboutOverview.viewportWidth}, expected 390`);
  }
  if (aboutOverview.branchText !== ABOUT_BRANCH) {
    failures.push(`branch row=${JSON.stringify(aboutOverview.branchText)}, expected ${ABOUT_BRANCH}`);
  }
  if (!aboutOverview.branchVisible) failures.push("branch row is not visible");
  if (Math.abs(aboutOverview.sidebarWidth - 390) > GEOMETRY_TOLERANCE) {
    failures.push(`sidebar=${aboutOverview.sidebarWidth}px wide, expected the 390px overlay`);
  }
  if (aboutOverview.sidebarLeft < -1 || aboutOverview.sidebarRight > 390 + 1) {
    failures.push(
      `sidebar spans ${aboutOverview.sidebarLeft}-${aboutOverview.sidebarRight}, outside the 390px viewport`,
    );
  }
  if (aboutOverview.documentScrollWidth > 390 + 1 || aboutOverview.bodyScrollWidth > 390 + 1) {
    failures.push(
      `page scrolls horizontally: document=${aboutOverview.documentScrollWidth}, body=${aboutOverview.bodyScrollWidth}`,
    );
  }
  if (!aboutOverview.branchContained) {
    failures.push("branch row escapes the sidebar's horizontal bounds");
  }
  if (aboutOverview.horizontalOverflowCount !== 0) {
    failures.push(`horizontal scroll container(s) inside the pane: ${JSON.stringify(aboutOverview.overflowing)}`);
  }
  if (failures.length > 0) {
    console.log(`390px About Overview ... FAIL - ${failures.join("; ")}; ${JSON.stringify(aboutOverview)}`);
    return false;
  }
  console.log(
    `390px About Overview ... PASS - ${aboutOverview.branchText} resolved and contained in the ${aboutOverview.sidebarWidth}px overlay`,
  );
  return true;
}

// The atomic-item-paging row, shared by the full run and --paging-only so a
// focused reproduction cannot drift from the condition CI enforces.
function itemPagingPassed(paging) {
  return (
    paging.duplicateItemIds.length === 0 &&
    paging.missingItemIds.length === 0 &&
    paging.toolRows === 1 &&
    Math.abs(paging.anchorDelta) <= 1 &&
    paging.oldestLoadedItemId === "paging-item-0"
  );
}

async function main() {
  const footerOnly = process.argv.includes("--footer-only");
  const composerOnly = process.argv.includes("--composer-only");
  const composerDelayOnly = process.argv.includes("--composer-delay-only");
  const duoOnly = process.argv.includes("--duo-only");
  const aboutOnly = process.argv.includes("--about-only");
  const pagingOnly = process.argv.includes("--paging-only");
  if ([footerOnly, composerOnly, composerDelayOnly, duoOnly, aboutOnly, pagingOnly].filter(Boolean).length > 1)
    throw new Error("choose one focused mode");
  const widths = process.argv.slice(2).map(Number).filter(Boolean);
  const sweep = widths.length > 0 ? widths : DEFAULT_WIDTHS;

  let guard;
  try {
    guard = await startBrowserGuard({
      frontend: FRONTEND,
      profilePrefix: "overflowguard-chrome-",
      chromeArgs: ["--window-size=1800,1000"],
    });
  } catch (error) {
    // findChrome() throws from the first statement of startBrowserGuard,
    // before any of its state exists -- 'no Chrome installed' is the
    // commonest environment failure there is and it reached here unframed.
    throw new Error(describeBrowserStartupFailure({ error, subsystem: "launch" }));
  }
  const { vitePort, cleanup } = guard;
  let cdpEndpoint;

  let failed = 0;
  try {
    const viteDeadline = createStartupDeadline();
    try {
      await waitForHttp(
        `http://127.0.0.1:${vitePort}/overflowharness.html`,
        "vite dev server",
        guard.getViteLaunchError,
        { signal: viteDeadline.signal },
      );
    } catch (err) {
      throw new Error(
        describeBrowserStartupFailure({ error: err, subsystem: "vite", viteStderr: guard.getViteError() }),
      );
    } finally {
      viteDeadline.clear();
    }
    cdpEndpoint = await waitForBrowserReady(guard);

    if (duoOnly) return (await runDuoCompactGuard(cdpEndpoint, vitePort, guard.profileDir, true)) ? 0 : 1;
    if (aboutOnly) return (await runAboutOverviewGuard(cdpEndpoint, vitePort)) ? 0 : 1;
    if (pagingOnly) {
      const repeats = Number(process.env.PAGING_REPEAT ?? "1");
      let pagingFailed = 0;
      for (let repeat = 0; repeat < repeats; repeat += 1) {
        const paging = await verifyItemPaging(
          cdpEndpoint,
          `http://127.0.0.1:${vitePort}/overflowharness.html?paging=1`,
        );
        const pass = itemPagingPassed(paging);
        if (!pass) pagingFailed += 1;
        console.log(`atomic item paging run ${repeat + 1} ... ${pass ? "PASS" : "FAIL"} - ${JSON.stringify(paging)}`);
      }
      return pagingFailed > 0 ? 1 : 0;
    }

    const delayedComposer = async () => {
      // One adversarial transport case per input type, not another theme matrix.
      for (const width of [390, 1400]) {
        const label = `composer delayed double-tap dark ${width}px`;
        try {
          const result = await verifyComposerGesture(
            cdpEndpoint,
            `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}&theme=dark`,
            width,
            "double-tap",
            { driverDelayMs: 650 },
          );
          console.log(`${label} ... PASS - ${JSON.stringify(result)}`);
        } catch (error) {
          failed++;
          console.log(`${label} ... FAIL - ${error.message}`);
        }
      }
    };
    if (composerDelayOnly) {
      await delayedComposer();
      return failed > 0 ? 1 : 0;
    }

    const protocolResponse = await fetch(devtoolsHttpURL(cdpEndpoint, "/json/protocol"));
    if (!protocolResponse.ok) throw new Error(`browser protocol HTTP ${protocolResponse.status}`);
    const protocol = await protocolResponse.json();
    const safeAreaSupported =
      protocol.domains
        .find((domain) => domain.domain === "Emulation")
        ?.commands.some((command) => command.name === "setSafeAreaInsetsOverride") ?? false;
    if (!safeAreaSupported)
      console.log("composer ... LIMITATION - Chrome has no real safe-area override, nonzero safe-area cases skipped");

    if (!composerOnly) {
      if (!(await runDuoCompactGuard(cdpEndpoint, vitePort, guard.profileDir))) failed++;
      const duoLandscapeMeasurements = await measureComposerFooter(
        cdpEndpoint,
        `http://127.0.0.1:${vitePort}/overflowharness.html?w=572&h=669`,
        572,
        safeAreaSupported,
        {
          width: 951,
          height: 669,
          mobile: true,
          deviceScaleFactor: 3,
          touch: true,
          safeAreas: safeAreaSupported ? [34] : [0],
          focusStates: ["none", "editor"],
        },
      );
      for (const measurement of duoLandscapeMeasurements) {
        const failures = [...assertComposerFooter(measurement), ...assertDuoLandscapeComposer(measurement)];
        const label = `951x669 Duo landscape composer safe-area=${measurement.safeArea} focus=${measurement.focus}`;
        if (failures.length > 0) {
          failed++;
          console.log(`${label} ... FAIL - ${failures.join("; ")}; ${JSON.stringify(measurement)}`);
        } else {
          const shape = measurement.focus === "editor" ? "expanded editor and full controls" : "one folded row";
          console.log(
            `${label} ... PASS - ${shape}, Send/Stop=${measurement.primaryAction.width.toFixed(1)}x${measurement.primaryAction.height.toFixed(1)}px, footer gap=${measurement.gap}px, status clearance=${measurement.safeArea}px`,
          );
        }
      }
      // A 572px pane puts the card at 524px; a 469px pane puts it just above
      // the 420px field-floor yield - the band where the editor-focus effort
      // exemption must not pay for the restored picker out of the model
      // trigger's usable floor.
      for (const paneWidth of [572, 469]) {
        const finePointerLandscapeMeasurements = await measureComposerFooter(
          cdpEndpoint,
          `http://127.0.0.1:${vitePort}/overflowharness.html?w=${paneWidth}&h=669`,
          paneWidth,
          safeAreaSupported,
          {
            width: 951,
            height: 669,
            mobile: false,
            deviceScaleFactor: 3,
            touch: false,
            safeAreas: safeAreaSupported ? [34] : [0],
            focusStates: ["none", "editor"],
          },
        );
        for (const measurement of finePointerLandscapeMeasurements) {
          const failures = [...assertComposerFooter(measurement), ...assertFinePointerLandscapeComposer(measurement)];
          const label = `951x669 fine-pointer ${paneWidth}px-pane landscape composer safe-area=${measurement.safeArea} focus=${measurement.focus}`;
          if (failures.length > 0) {
            failed++;
            console.log(`${label} ... FAIL - ${failures.join("; ")}; ${JSON.stringify(measurement)}`);
          } else {
            console.log(
              `${label} ... PASS - one folded row, ${measurement.focus === "editor" ? "effort picker back for the writer" : "model visible and the effort readout dropped"}, footer gap=${measurement.gap}px, status clearance=${measurement.safeArea}px`,
            );
          }
        }
      }
      for (const width of [...new Set([320, 390, 430, 460, 540, 669, 760, 899, 900, 1400, ...sweep])]) {
        const measurements = await measureComposerFooter(
          cdpEndpoint,
          `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}`,
          width,
          safeAreaSupported,
        );
        for (const measurement of measurements) {
          const failures = assertComposerFooter(measurement);
          const label = `${width}px composer footer safe-area=${measurement.safeArea} keyboard=${measurement.keyboard}${measurement.focus !== "none" ? ` ${measurement.focus}` : ""}`;
          if (failures.length > 0) {
            failed++;
            console.log(`${label} ... FAIL - ${failures.join("; ")}; ${JSON.stringify(measurement)}`);
          } else {
            console.log(
              `${label} ... PASS - gap=${measurement.gap}px, total footer=${measurement.totalFooterHeight}px, editor=${measurement.editorMinLines}, writing=${measurement.textbox?.width?.toFixed(1) ?? "n/a"}px, metadata visible=${measurement.metadataVisible}`,
            );
          }
        }
      }
      for (const width of [390, 700, 900]) {
        const askMeasurement = await measureComposerAsk(
          cdpEndpoint,
          `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}&ask=1`,
          width,
        );
        const askFailures = assertComposerAsk(askMeasurement, width);
        if (askFailures.length > 0) {
          failed++;
          console.log(`${width}px pending-ask composer ... FAIL - ${askFailures.join("; ")}`);
        } else {
          console.log(
            `${width}px pending-ask composer ... PASS - ask dock rendered, standalone chrome ${askMeasurement.chromeHeight}px tall`,
          );
        }
      }
      if (footerOnly) return failed > 0 ? 1 : 0;
    }

    for (const width of [...new Set([...sweep.filter((candidate) => candidate <= 900), 900])]) {
      const sendMeasurements = await measureComposerSend(
        cdpEndpoint,
        `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}`,
        width,
      );
      const sendFailures = [];
      for (const measurement of sendMeasurements) {
        const label = `${measurement.theme}/${measurement.fontSize}`;
        if (
          measurement.matchingButtons !== 1 ||
          measurement.tag !== "button" ||
          measurement.accessibleName !== "Send"
        ) {
          sendFailures.push(`${label} accessible Send identity=${JSON.stringify(measurement)}`);
        }
        const shouldCollapseLabel = width <= 559;
        if ((measurement.labelDisplay === "none") !== shouldCollapseLabel) {
          sendFailures.push(
            `${label} Send label display=${measurement.labelDisplay}, expected ${shouldCollapseLabel ? "compact" : "visible"}`,
          );
        }
        if (
          width < 900 &&
          (measurement.width < 44 - GEOMETRY_TOLERANCE || measurement.height < 44 - GEOMETRY_TOLERANCE)
        ) {
          sendFailures.push(`${label} Send is ${measurement.width}x${measurement.height}px, expected at least 44x44px`);
        }
        if (!shouldCollapseLabel) {
          for (const spacing of ["leftPadding", "rightPadding", "iconLabelGap"]) {
            if (!(measurement[spacing] >= 8 - GEOMETRY_TOLERANCE)) {
              sendFailures.push(`${label} Send ${spacing}=${measurement[spacing]}px, expected at least 8px`);
            }
          }
        }
        if (width === 900 && !nearlyEqual(measurement.height, 24)) {
          sendFailures.push(`${label} narrow desktop Send is ${measurement.height}px tall, expected 24px`);
        }
      }
      if (sendFailures.length > 0) {
        failed++;
        console.log(`${width}px composer Send ... FAIL - ${sendFailures.join("; ")}`);
      } else {
        console.log(`${width}px composer Send ... PASS - ${JSON.stringify(sendMeasurements)}`);
      }
    }

    for (const theme of ["dark", "light"]) {
      for (const steer of [false, true]) {
        const cases = [
          ...sweep.map((viewportWidth) => ({ viewportWidth })),
          ...[399, 400, 420, 480, 600, 699].map((contentWidth) => ({ viewportWidth: 800, contentWidth })),
          { viewportWidth: 900, contentWidth: 480 },
          { viewportWidth: 900, contentWidth: 600 },
          { viewportWidth: 1400, contentWidth: 399 },
          ...(safeAreaSupported ? [{ viewportWidth: 390, safeArea: 34 }] : []),
        ];
        for (const scenario of cases) {
          const label = `composer slots ${theme} steer=${steer} ${JSON.stringify(scenario)}`;
          try {
            const result = await measureComposerPlacement(
              cdpEndpoint,
              `http://127.0.0.1:${vitePort}/overflowharness.html?w=${scenario.viewportWidth}&theme=${theme}${steer ? "&steer=1" : ""}`,
              { ...scenario, steer },
            );
            console.log(`${label} ... PASS - ${JSON.stringify(result)}`);
          } catch (error) {
            failed++;
            console.log(`${label} ... FAIL - ${error.message}`);
          }
        }
      }
      for (const width of sweep) {
        for (const gesture of ["double-tap", "split-press"]) {
          const label = `composer ${gesture} ${theme} ${width}px`;
          try {
            const result = await verifyComposerGesture(
              cdpEndpoint,
              `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}&theme=${theme}`,
              width,
              gesture,
            );
            console.log(`${label} ... PASS - ${JSON.stringify(result)}`);
          } catch (error) {
            failed++;
            console.log(`${label} ... FAIL - ${error.message}`);
          }
        }
      }
    }
    await delayedComposer();
    // The card is in flow: an outside press that folds it mid-press moves the
    // pressed control away before its click lands. Trusted input is the only
    // oracle for that; jsdom cannot hit-test at release.
    for (const width of [390, 1400]) {
      const label = `composer outside-press click ${width}px`;
      try {
        const result = await verifyComposerOutsidePressClick(
          cdpEndpoint,
          `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}`,
          width,
        );
        console.log(`${label} ... PASS - ${JSON.stringify(result)}`);
      } catch (error) {
        failed++;
        console.log(`${label} ... FAIL - ${error.message}`);
      }
    }
    if (composerOnly) return failed > 0 ? 1 : 0;

    const paging = await verifyItemPaging(cdpEndpoint, `http://127.0.0.1:${vitePort}/overflowharness.html?paging=1`);
    if (!itemPagingPassed(paging)) {
      failed++;
      console.log(`atomic item paging ... FAIL - ${JSON.stringify(paging)}`);
    } else {
      console.log(`atomic item paging ... PASS - ${JSON.stringify(paging)}`);
    }

    const shortMenu = await verifyShortSessionMenu(
      cdpEndpoint,
      `http://127.0.0.1:${vitePort}/overflowharness.html?w=844`,
    );
    const shortMenuFailures = [];
    if (shortMenu.viewportWidth !== 844 || shortMenu.viewportHeight !== 390) {
      shortMenuFailures.push(`realized viewport=${shortMenu.viewportWidth}x${shortMenu.viewportHeight}`);
    }
    const expectedMenuLabels = ["Verbosity…", "Rename", "Pin this session…", "Archive", "Shut down"];
    if (shortMenu.itemCount !== 6) shortMenuFailures.push(`items=${shortMenu.itemCount}, expected 6`);
    const menuLabels = shortMenu.itemLabels.filter((label) => label !== "Stop");
    if (JSON.stringify(menuLabels) !== JSON.stringify(expectedMenuLabels)) {
      shortMenuFailures.push(
        `labels=${JSON.stringify(shortMenu.itemLabels)}, expected ${JSON.stringify(expectedMenuLabels)}`,
      );
    }
    if (shortMenu.top < 8 - GEOMETRY_TOLERANCE || shortMenu.bottom > 390 - 8 + GEOMETRY_TOLERANCE) {
      shortMenuFailures.push(`bounds=${shortMenu.top}-${shortMenu.bottom}, expected within 8-382`);
    }
    if (
      shortMenu.scrollHeight > shortMenu.clientHeight ||
      (shortMenu.overflowY !== "auto" && shortMenu.overflowY !== "scroll")
    ) {
      shortMenuFailures.push(
        `vertical overflow=${shortMenu.scrollHeight}/${shortMenu.clientHeight}, overflow-y=${shortMenu.overflowY}`,
      );
    }
    if (!shortMenu.activeIsLast || !shortMenu.lastVisible || !shortMenu.lastHitTestable || shortMenu.scrollTop > 0) {
      shortMenuFailures.push(
        `End reachability=${JSON.stringify({
          activeIsLast: shortMenu.activeIsLast,
          lastVisible: shortMenu.lastVisible,
          lastHitTestable: shortMenu.lastHitTestable,
          scrollTop: shortMenu.scrollTop,
        })}`,
      );
    }
    if (shortMenuFailures.length > 0) {
      failed++;
      console.log(`short mobile menu ... FAIL - ${shortMenuFailures.join("; ")}`);
    } else {
      console.log("short mobile menu ... PASS - popup contained and last action keyboard/touch reachable");
    }

    const chatFocus = await verifyChatFocus(cdpEndpoint, `http://127.0.0.1:${vitePort}/overflowharness.html?w=1024`);
    if (
      !chatFocus.toolsRowFocused ||
      !chatFocus.groupFound ||
      chatFocus.groupOpen ||
      !chatFocus.summaryIsActive ||
      chatFocus.rationaleIsActive ||
      !chatFocus.summaryVisible
    ) {
      failed++;
      console.log(`Chat focus transition ... FAIL - ${JSON.stringify(chatFocus)}`);
    } else {
      console.log("Chat focus transition ... PASS - closed action summary visibly owns focus");
    }

    const intentColumn = await verifyIntentColumn(
      cdpEndpoint,
      `http://127.0.0.1:${vitePort}/overflowharness.html?intenttail=1&w=1024`,
    );
    if (
      columnMisaligned(
        intentColumn.groupFound,
        intentColumn.groupLeft,
        intentColumn.groupRight,
        intentColumn.turnLeft,
        intentColumn.turnRight,
      )
    ) {
      failed++;
      console.log(`intent group column ... FAIL - ${JSON.stringify(intentColumn)}`);
    } else {
      console.log("intent group column ... PASS - top-level intent group shares the turn content column");
    }

    const heldSteerColumn = await verifyHeldSteerColumn(
      cdpEndpoint,
      `http://127.0.0.1:${vitePort}/overflowharness.html?heldtail=1&w=1024`,
    );
    if (
      columnMisaligned(
        heldSteerColumn.stackFound,
        heldSteerColumn.stackLeft,
        heldSteerColumn.stackRight,
        heldSteerColumn.turnLeft,
        heldSteerColumn.turnRight,
      )
    ) {
      failed++;
      console.log(`held steer column ... FAIL - ${JSON.stringify(heldSteerColumn)}`);
    } else {
      console.log("held steer column ... PASS - trailing held-steer stack shares the turn content column");
      console.log(
        `  measured stack [${heldSteerColumn.stackLeft.toFixed(1)}, ${heldSteerColumn.stackRight.toFixed(1)}] ` +
          `against turn [${heldSteerColumn.turnLeft.toFixed(1)}, ${heldSteerColumn.turnRight.toFixed(1)}]`,
      );
    }

    const coldStartSkeleton = await verifyColdStartSkeleton(
      cdpEndpoint,
      `http://127.0.0.1:${vitePort}/overflowharness.html?coldstart=1&w=1024`,
    );
    // The Wide measure is 64rem at the page's 16px root. When the pane is
    // narrower than that, the column fills the pane instead.
    const wideMeasurePx = 64 * 16;
    const expectedColdStartWidth =
      coldStartSkeleton.parentContentWidth === null
        ? null
        : Math.min(coldStartSkeleton.parentContentWidth, wideMeasurePx);
    if (
      coldStartSkeleton.measure !== "wide" ||
      expectedColdStartWidth === null ||
      !nearlyEqual(coldStartSkeleton.barWidth, coldStartSkeleton.contentWidth, 1) ||
      !nearlyEqual(coldStartSkeleton.skeletonWidth, expectedColdStartWidth, 1)
    ) {
      failed++;
      console.log(`cold start skeleton ... FAIL - ${JSON.stringify(coldStartSkeleton)}`);
    } else {
      console.log(
        "cold start skeleton ... PASS - first-reply skeleton fills the wide reading column after its padding",
      );
      console.log(
        `  measured bar ${coldStartSkeleton.barWidth.toFixed(1)}px in column content ` +
          `${coldStartSkeleton.contentWidth.toFixed(1)}px, column ${coldStartSkeleton.skeletonWidth.toFixed(1)}px ` +
          `of ${expectedColdStartWidth.toFixed(1)}px at ${coldStartSkeleton.measure}`,
      );
    }

    const panelCollapse = await verifyPanelCollapse(
      cdpEndpoint,
      `http://127.0.0.1:${vitePort}/overflowharness.html?w=900&panels=1&activity=tasks`,
    );
    const panelFieldsetFailures = assertFieldsets(panelCollapse.detail, "1024 narrow dock");
    if (
      panelCollapse.mainWidth >= 640 ||
      !panelCollapse.panelVisible ||
      !panelCollapse.checkedText?.startsWith("Tasks") ||
      panelCollapse.horizontalOverflowCount !== 0 ||
      !panelCollapse.detail?.triggerReachable ||
      !panelCollapse.detail?.triggerHitTestable ||
      !panelCollapse.detail?.open ||
      panelCollapse.detail.horizontalOverflowCount !== 0 ||
      !panelCollapse.detail.overlayContained ||
      panelFieldsetFailures.length > 0
    ) {
      failed++;
      console.log(`panel collapse ... FAIL - ${JSON.stringify(panelCollapse)}`);
    } else {
      console.log(
        `panel collapse ... PASS - ${panelCollapse.mainWidth}px main pane, Tasks activity sidebar and selected tab visible, ` +
          `reachable Verbosity Dialog, no horizontal overflow`,
      );
    }

    if (!(await runAboutOverviewGuard(cdpEndpoint, vitePort))) failed++;

    for (const width of sweep) {
      const result = await measureAt(
        cdpEndpoint,
        `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}`,
        width,
      );
      let widthFailed = false;
      // Every sweep page must exercise the DEFAULT Reading column. A fixture
      // that persists Wide would silently widen every page measured after it.
      if (result.measure !== "reading") {
        widthFailed = true;
        console.log(
          `${width}px ... FAIL - page reported measure ${JSON.stringify(result.measure)}, ` +
            `expected the default reading column`,
        );
      }
      if (
        result.exceptionSafety.found !== 2 ||
        !result.exceptionSafety.threw ||
        JSON.stringify(result.exceptionSafety.originalOpen) !== JSON.stringify(result.exceptionSafety.restoredOpen)
      ) {
        widthFailed = true;
        console.log(
          `${width}px ... FAIL - disclosure exception safety: ` +
            `found=${result.exceptionSafety.found}, threw=${result.exceptionSafety.threw}, ` +
            `original=${JSON.stringify(result.exceptionSafety.originalOpen)}, ` +
            `restored=${JSON.stringify(result.exceptionSafety.restoredOpen)}`,
        );
      }
      if (result.disclosures.length !== 2) {
        widthFailed = true;
        console.log(
          `${width}px ... FAIL - disclosure browser contract found ${result.disclosures.length} of 2 fixtures`,
        );
      }
      // The footer checks below are only worth what the predicate behind them
      // is worth, so the predicate is exercised against its own fixture first
      // (kata bsq9). A fact under a display:none ancestor must read as missing;
      // an intentionally visually-hidden one must not.
      // One expectation per clause of the shared predicate
      // (src/dev/guardVisibility.ts). spawnguard uses the same function and has
      // no fixture of its own, so this is the only place either guard proves
      // what "visible" means.
      const probe = result.visibility;
      const expected = {
        rendered: true,
        ancestorHidden: false,
        visuallyHidden: true,
        visibilityHiddenAncestor: false,
        zeroArea: false,
      };
      const wrong = Object.entries(expected).filter(([name, want]) => probe[name] !== want);
      if (wrong.length > 0) {
        widthFailed = true;
        console.log(
          `${width}px ... FAIL - the shared visible() predicate behind the footer checks is broken: ` +
            wrong.map(([name, want]) => `${name}=${probe[name]} (expected ${want})`).join(", "),
        );
      }
      if (width >= 900) {
        if (!result.footer.effortVisible || !result.footer.contextVisible || !result.footer.queueVisible) {
          widthFailed = true;
          console.log(
            `${width}px ... FAIL - pressured footer facts missing: ` +
              `effort=${result.footer.effortVisible}, context=${result.footer.contextVisible}, queue=${result.footer.queueVisible}`,
          );
        }
        if (result.footer.queueLabel !== "12 queued") {
          widthFailed = true;
          console.log(
            `${width}px ... FAIL - pressured footer queue label is ${JSON.stringify(result.footer.queueLabel)}`,
          );
        }
        if (result.footer.statusScrollWidth > result.footer.statusClientWidth + 1) {
          widthFailed = true;
          console.log(
            `${width}px ... FAIL - footer status facts are internally clipped: ` +
              `${result.footer.statusScrollWidth}px in ${result.footer.statusClientWidth}px: ` +
              JSON.stringify(result.footer.geometry),
          );
        }
        if (result.footer.modelClientWidth <= 0) {
          widthFailed = true;
          console.log(
            `${width}px ... FAIL - pressured footer model has zero visible width: ` +
              JSON.stringify(result.footer.geometry),
          );
        }
      }
      try {
        assertComposerContainment(result.currentWork, width < 900);
      } catch (error) {
        widthFailed = true;
        console.log(`${width}px ... FAIL - ${error.message}: ${JSON.stringify(result.currentWork)}`);
      }
      if (
        width === 390 &&
        (!result.subagentCard.found ||
          !result.subagentCard.contained ||
          !result.subagentCard.quoteWrapped ||
          !result.subagentCard.statsContained)
      ) {
        widthFailed = true;
        console.log(`${width}px ... FAIL - narrow long-token subagent card: ${JSON.stringify(result.subagentCard)}`);
      }
      for (const disclosure of result.disclosures) {
        if (!disclosure.openDuringOverflowScan) {
          widthFailed = true;
          console.log(`${width}px ... FAIL - ${disclosure.kind} body was closed during horizontal-overflow scan`);
        }
        if (disclosure.restoredOpen !== disclosure.originalOpen) {
          widthFailed = true;
          console.log(`${width}px ... FAIL - ${disclosure.kind} disclosure state was not restored after scan`);
        }
        if (disclosure.kind === "raw-notification" && disclosure.bodyTextLength < 12000) {
          widthFailed = true;
          console.log(
            `${width}px ... FAIL - raw-notification overflow fixture body is only ${disclosure.bodyTextLength} characters`,
          );
        }
        const fullWidth =
          disclosure.summaryWidth >= disclosure.expectedWidth - 1 &&
          disclosure.bodyWidth >= disclosure.expectedWidth - 1;
        const stacked = disclosure.bodyTop >= disclosure.summaryBottom - 1;
        const aligned = Math.abs(disclosure.summaryLeft - disclosure.bodyLeft) <= 1;
        // The raw notification is a native <details> whose UA marker is its
        // only expand affordance; the system prompt is a Disclosure widget,
        // which draws its own chevron.
        const nativeAffordance =
          disclosure.kind !== "raw-notification" ||
          (disclosure.summaryDisplay === "list-item" && disclosure.markerDisplay !== "none");
        if (!nativeAffordance || !fullWidth || !stacked || !aligned) {
          widthFailed = true;
          console.log(
            `${width}px ... FAIL - ${disclosure.kind} disclosure affordance/layout: ` +
              `summary=${disclosure.summaryDisplay}, marker=${disclosure.markerDisplay}, ` +
              `summary/body=${disclosure.summaryWidth.toFixed(1)}/${disclosure.bodyWidth.toFixed(1)}px, ` +
              `expected=${disclosure.expectedWidth.toFixed(1)}px, stacked=${stacked}, aligned=${aligned}`,
          );
        }
      }
      // Never silent about what was excluded: a 1px-wide box is a
      // visually-hidden clip container (the standard screen-reader recipe),
      // not a pane anyone can scroll - but it is reported, not dropped.
      if (result.ignored.length > 0) {
        console.log(
          `${width}px ... ignored ${result.ignored.length} visually-hidden clip box(es) (clientWidth <= 1px)`,
        );
      }
      if (result.scrollers.length === 0) {
        if (!widthFailed)
          console.log(`${width}px ... PASS - disclosures stay stacked and nothing scrolls horizontally`);
      } else {
        widthFailed = true;
        console.log(`${width}px ... FAIL - ${result.scrollers.length} horizontal scroll container(s):`);
        for (const s of result.scrollers) {
          console.log(
            `    ${s.tag}.${s.cls}  content ${s.scrollWidth}px in a ${s.clientWidth}px box (+${s.overflowPx}px)`,
          );
          // Deepest first: the innermost escapee is the element actually too
          // wide; its ancestors are only carrying that width upward.
          for (const e of s.escapees) {
            console.log(`      escapes by ${e.overflowPx.toFixed(1)}px: ${e.tag}.${e.cls}`);
          }
        }
      }
      if (widthFailed) failed++;

      const detailFailures = assertDetail(result, width);
      if (detailFailures.length > 0) {
        failed++;
        console.log(`${width}px Verbosity ... FAIL - ${detailFailures.join("; ")}`);
      } else {
        console.log(
          `${width}px Verbosity ... PASS - Session actions reachable, ${result.detail.mobile ? "Sheet" : "Dialog"} contained, ` +
            `no horizontal scroll${result.detail.mobile ? ", 44px targets" : ""}; ` +
            `final panel=${JSON.stringify(result.detail.panel)}, model=${result.footer.modelClientWidth}px` +
            `, root rem=${result.detail.rootRemPx}px, editor=${result.detail.editorContainerWidth}px/${result.detail.fieldsetColumns} fieldset columns` +
            `${result.detail.mobile ? "" : `, internal scroll=${result.detail.overlayScroll.afterTop}/${result.detail.overlayScroll.scrollHeight} in ${result.detail.overlayScroll.clientHeight}px`}`,
        );
      }
    }

    // The settings page has no composer, so it is measured once per width,
    // independently of the composer sweep above.
    for (const width of sweep) {
      const settings = await measureAt(
        cdpEndpoint,
        `http://127.0.0.1:${vitePort}/overflowharness.html?w=${width}&settings=1`,
        width,
      );
      const settingsFailures = assertSettings(settings, width);
      if (settingsFailures.length > 0) {
        failed++;
        console.log(`${width}px Settings ... FAIL - ${settingsFailures.join("; ")}`);
      } else {
        console.log(`${width}px Settings ... PASS - both layouts select one editor and previews have no inner scroll`);
      }
    }
  } finally {
    // A rejecting teardown is a FAILING RUN, not a warning: cleanup only
    // rejects when it has given up on an escaped Chrome helper, which means
    // this run left a live process and its private profile directory behind on
    // the machine. That leak (roughly 1 run in 3) is issue #119; until it is
    // fixed, going red is the signal that keeps it visible, and downgrading it
    // to a warning would only make the guard quietly lossy.
    await cleanup();
  }
  return failed > 0 ? 1 : 0;
}

main().then(
  (status) => {
    if (process.exitCode === undefined) process.exitCode = status;
  },
  (err) => {
    console.error(err.message);
    if (process.exitCode === undefined) process.exitCode = 2;
  },
);
