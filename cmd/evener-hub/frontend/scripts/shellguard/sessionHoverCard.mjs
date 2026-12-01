// Production AppShell/Rail geometry and interaction checks. The oracle uses
// measured DOM boxes and literal spacing from the approved sidebar contract,
// never the production placement helper.
import assert from "node:assert/strict";
import { writeFile } from "node:fs/promises";
import path from "node:path";
import {
  applyViewport,
  clearViewportOverride,
  closePage,
  connectPage,
  evaluate,
  navigateTo,
  openPage,
  waitForFonts,
} from "../browserGuardCdp.mjs";
import { witnessFailure } from "../browserGuardWitness.mjs";
import { Driver } from "../skillguard/run.mjs";

const DEFAULT_REF = "local:p0-s0";
const titleSelector = (ref = DEFAULT_REF) => `[data-session-ref="${ref}"] [data-testid="rail-row-title"]`;
const CASES = [
  { width: 1400, height: 900, sidebar: 200, theme: "dark" },
  { width: 1400, height: 900, sidebar: 560, theme: "light" },
  { width: 1400, height: 900, sidebar: 200, theme: "dark", shortViewport: true, summary: true, ref: "local:p0-s2" },
  { width: 1400, height: 861, sidebar: 200, theme: "dark", shortViewport: true, ref: "local:p0-s2" },
  { width: 1400, height: 500, sidebar: 200, theme: "dark", shortViewport: true, tightViewport: true },
  { width: 1400, height: 620, sidebar: 200, theme: "dark", shortViewport: true, ref: "local:p0-s2" },
  { width: 844, height: 390, mobile: true, touch: true, tightViewport: true, theme: "dark", ref: "local:p0-s2" },
  { width: 390, height: 844, mobile: true, touch: true, theme: "dark" },
];

async function settleCard(driver) {
  await driver.waitPage("window.__sessionHoverGuard.card() !== null", { label: "session context card revealed" });
  await settleAnimations(driver);
}

async function settleAnimations(driver) {
  await evaluate(
    driver.send,
    `(async () => {
    const results = await Promise.allSettled(
      document.getAnimations()
        .filter(a => a.effect.getTiming().iterations !== Infinity)
        .map(a => a.finished),
    );
    for (const result of results) {
      if (result.status === 'rejected' && result.reason?.name !== 'AbortError') throw result.reason;
    }
  })()`,
  );
}

async function moveToTitle(driver, selector = titleSelector()) {
  const point = await driver.elementBox(selector);
  if (!point) throw new Error("session title is not visible");
  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: point.x, y: point.y });
}

async function measureCard(driver) {
  return evaluate(
    driver.send,
    `(() => {
    const state = window.__sessionHoverGuard;
    const card = state.card();
    if (!card) throw new Error('session context card is absent');
    // The hidden unread label rides beside the title (stacked rows: inside the
    // title span), and its separator space would otherwise glue onto the
    // extracted title. Strip it from clones, then read the button's own leading
    // text - the title - falling back to its first element when the title
    // lives in a span. Read and unread rows yield the same title text.
    const withoutUnreadLabel = (element) => {
      const clone = element.cloneNode(true);
      for (const label of clone.querySelectorAll('[data-testid="rail-row-unread-label"]')) label.remove();
      return clone;
    };
    const titleText = (button) => {
      const clone = withoutUnreadLabel(button);
      const ownText = Array.from(clone.childNodes)
        .filter((node) => node.nodeType === Node.TEXT_NODE)
        .map((node) => node.textContent)
        .join('')
        .trim();
      return ownText || clone.firstElementChild?.textContent?.trim() || '';
    };
    return { sidebar: state.box(state.rail), row: state.box(state.row), before: state.before,
      card: state.box(card), bodyPortal: card.parentElement === document.body,
      pointerEvents: getComputedStyle(card).pointerEvents,
      associated: state.row.getAttribute('aria-describedby')?.split(/\\s+/).includes(card.id),
      title: titleText(state.title), content: withoutUnreadLabel(card).textContent, id: card.id,
      viewport: { width: innerWidth, height: innerHeight },
      focusUnchanged: document.activeElement === state.initialFocus,
      panes: window.overviewGuardState().panes, errors: window.__shellGuardErrors || [] };
  })()`,
  );
}

function assertCard(result, beside) {
  const { card, sidebar, row, viewport } = result;
  if (card.width <= 0 || card.height <= 0) throw new Error("session card has no visible box");
  if (card.left < 7 || card.right > viewport.width - 7 || card.top < 7 || card.bottom > viewport.height - 7) {
    throw new Error(`card escapes viewport clearance: ${JSON.stringify(result)}`);
  }
  if (!result.bodyPortal || result.pointerEvents !== "none" || !result.associated) {
    throw new Error(`card portal, hit testing or row description changed: ${JSON.stringify(result)}`);
  }
  for (const edge of ["left", "right", "top", "bottom"]) {
    if (Math.abs(row[edge] - result.before[edge]) > 1) throw new Error(`card opening moved its row's ${edge}`);
  }
  if (!result.content.includes(result.title) || result.errors.length) {
    throw new Error(`session context lost content or raised page errors: ${JSON.stringify(result)}`);
  }
  if (beside) {
    if (Math.abs(card.left - sidebar.right - 12) > 1) {
      throw new Error(
        `card must float 12px beyond sidebar, measured ${card.left - sidebar.right}px: ${JSON.stringify(result)}`,
      );
    }
    const centeredTop = (row.top + row.bottom - card.height) / 2;
    const expectedTop = Math.max(8, Math.min(centeredTop, viewport.height - card.height - 8));
    if (Math.abs(card.top - expectedTop) > 1)
      throw new Error(`card is not row-centered or edge-shifted: ${JSON.stringify(result)}`);
  } else {
    const centeredLeft = (row.left + row.right - card.width) / 2;
    const expectedLeft = Math.max(8, Math.min(centeredLeft, viewport.width - card.width - 8));
    if (Math.abs(card.left - expectedLeft) > 1)
      throw new Error(`narrow card is not centered on its row: ${JSON.stringify(result)}`);
    const above = row.top - card.height - 12;
    const below = row.bottom + 12;
    let expectedTop;
    if (above >= 8) {
      expectedTop = above;
    } else if (below + card.height <= viewport.height - 8) {
      expectedTop = below;
    } else {
      expectedTop = Math.max(8, Math.min(above, viewport.height - card.height - 8));
    }
    if (Math.abs(card.top - expectedTop) > 1)
      throw new Error(`narrow card did not use 12px above/below fallback: ${JSON.stringify(result)}`);
  }
}

async function saveCard(driver, label, clip) {
  if (!process.env.EVENER_SCRATCH_DIR) return;
  const screenshot = await driver.send("Page.captureScreenshot", { format: "png", clip });
  await writeFile(
    path.join(process.env.EVENER_SCRATCH_DIR, `session-hovercard-${label}.png`),
    Buffer.from(screenshot.result.data, "base64"),
  );
}

async function resizeSidebarWithCard(driver, width) {
  const before = await measureCard(driver);
  const handle = await driver.elementBox('[data-testid="rail-resize-handle"]');
  if (!handle) throw new Error("sidebar resize handle is absent");
  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", ...handle });
  await driver.send("Input.dispatchMouseEvent", { type: "mousePressed", ...handle, button: "left", clickCount: 1 });
  await driver.send("Input.dispatchMouseEvent", {
    type: "mouseMoved",
    x: width,
    y: handle.y,
    button: "left",
    buttons: 1,
  });
  await driver.waitPage(`window.__sessionHoverGuard.rail.getBoundingClientRect().width === ${width}`, {
    label: "live sidebar drag changes its width",
  });
  await driver.waitPage(
    `(() => {
    const state = window.__sessionHoverGuard;
    const card = state.card();
    return card && Math.abs(card.getBoundingClientRect().left - state.rail.getBoundingClientRect().right - 12) <= 1;
  })()`,
    { label: "open keyboard card follows live sidebar drag with 12px gap" },
  );
  await evaluate(
    driver.send,
    "window.__sessionHoverGuard.before = window.__sessionHoverGuard.box(window.__sessionHoverGuard.row)",
  );
  const during = await measureCard(driver);
  assertCard(during, true);
  await driver.send("Input.dispatchMouseEvent", {
    type: "mouseReleased",
    x: width,
    y: handle.y,
    button: "left",
    clickCount: 1,
  });
  await driver.waitPage(
    `document.querySelector('[data-testid="rail-resize-handle"]').getAttribute('aria-valuenow') === '${width}'`,
    {
      label: "sidebar drag commits its width",
    },
  );
  const after = await measureCard(driver);
  assertCard(after, true);
  if (
    during.id !== before.id ||
    after.id !== before.id ||
    JSON.stringify(after.panes) !== JSON.stringify(before.panes) ||
    !(await evaluate(driver.send, "document.activeElement === window.__sessionHoverGuard.row"))
  ) {
    throw new Error("sidebar drag replaced the context card, moved row focus or activated a session");
  }
  return { before, during, after };
}

async function desktopJourney(driver, viewport) {
  const beforePanes = await evaluate(driver.send, "window.overviewGuardState().panes");
  const readsBeforeHover = await evaluate(
    driver.send,
    "(window.shellGuardCalls() ?? []).filter((m) => m === 'thread/read').length",
  );
  const metadataReadsBeforeHover = await evaluate(
    driver.send,
    "(window.shellGuardCalls() ?? []).filter((m) => m === 'evener/thread/metadata/read').length",
  );
  await moveToTitle(driver);
  await settleCard(driver);
  await driver.waitPage(
    `Boolean(window.__sessionHoverGuard.card()?.querySelector('[data-testid="session-details-context"]'))`,
    { label: "desktop unopened hover card hydrates via evener/thread/metadata/read" },
  );
  await settleCard(driver);
  const initial = await measureCard(driver);
  assertCard(initial, true);
  if (!initial.focusUnchanged || JSON.stringify(initial.panes) !== JSON.stringify(beforePanes))
    throw new Error("hover reveal took focus or activated a session");
  const readsAfterHover = await evaluate(
    driver.send,
    "(window.shellGuardCalls() ?? []).filter((m) => m === 'thread/read').length",
  );
  const metadataReadsAfterHover = await evaluate(
    driver.send,
    "(window.shellGuardCalls() ?? []).filter((m) => m === 'evener/thread/metadata/read').length",
  );
  if (readsAfterHover !== readsBeforeHover) {
    throw new Error(`hovering an unopened session issued ${readsAfterHover - readsBeforeHover} thread/read call(s)`);
  }
  if (metadataReadsAfterHover <= metadataReadsBeforeHover) {
    throw new Error("hovering an unopened session did not hydrate via evener/thread/metadata/read");
  }
  await saveCard(driver, `${viewport.sidebar}-${viewport.theme}`);
  const longTitle = "Session context with a longer title that wraps onto several lines. ".repeat(2);
  await evaluate(driver.send, `window.applyShellNavigationDelta(${JSON.stringify(longTitle)})`);
  await driver.waitPage(`window.__sessionHoverGuard.card()?.textContent.includes(${JSON.stringify(longTitle)})`, {
    label: "visible card receives changed session context",
  });
  await settleCard(driver);
  const changed = await measureCard(driver);
  assertCard(changed, true);
  if (changed.id !== initial.id || changed.card.height <= initial.card.height + 20) {
    throw new Error(`changed context did not resize the same open card: ${JSON.stringify({ initial, changed })}`);
  }
  await evaluate(driver.send, "window.__sessionHoverGuard.scroller.scrollTop += 30");
  await driver.waitPage("window.__sessionHoverGuard.card() === null", { label: "scroll dismisses context card" });
  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: 900, y: 20 });
  await evaluate(
    driver.send,
    `(async () => {
    const state = window.__sessionHoverGuard;
    await state.scrollSettled(() => state.title.scrollIntoView({ block: 'center' }));
    state.before = state.box(state.row);
  })()`,
  );
  await moveToTitle(driver);
  await settleCard(driver);
  assertCard(await measureCard(driver), true);
  await applyViewport(driver.send, { width: 1200, height: 760 });
  await driver.waitPage("window.__sessionHoverGuard.card() === null", { label: "resize dismisses context card" });
  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: 900, y: 20 });
  await evaluate(
    driver.send,
    "window.__sessionHoverGuard.before = window.__sessionHoverGuard.box(window.__sessionHoverGuard.row)",
  );
  await moveToTitle(driver);
  await settleCard(driver);
  assertCard(await measureCard(driver), true);

  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", x: 900, y: 20 });
  await evaluate(driver.send, "window.__sessionHoverGuard.row.focus()");
  for (const type of ["keyDown", "keyUp"]) {
    await driver.send("Input.dispatchKeyEvent", {
      type,
      key: "ArrowDown",
      code: "ArrowDown",
      windowsVirtualKeyCode: 40,
    });
  }
  await driver.waitPage(
    `document.activeElement?.getAttribute('role') === 'treeitem' &&
    document.activeElement !== window.__sessionHoverGuard.row && document.activeElement.hasAttribute('aria-describedby')`,
    { label: "real tree keyboard navigation reveals the next row's context" },
  );
  await evaluate(
    driver.send,
    `(() => {
    const state = window.__sessionHoverGuard;
    state.row = document.activeElement;
    state.title = state.row.querySelector('[data-testid="rail-row-title"]');
    state.before = state.box(state.row);
  })()`,
  );
  await settleCard(driver);
  assertCard(await measureCard(driver), true);
  const resized = await resizeSidebarWithCard(driver, viewport.sidebar === 200 ? 560 : 200);
  await resizeSidebarWithCard(driver, viewport.sidebar);
  await evaluate(driver.send, "document.activeElement.blur()");
  await driver.waitPage("window.__sessionHoverGuard.card() === null", { label: "keyboard blur dismisses context" });

  await evaluate(
    driver.send,
    `(async () => {
    const state = window.__sessionHoverGuard;
    state.title = Array.from(state.rail.querySelectorAll('[data-testid="rail-row-title"]')).at(-2);
    state.row = state.title.closest('[role="treeitem"]');
    await state.scrollSettled(() => {
      state.row.scrollIntoView({ block: 'end' });
      // Keep scroll headroom for the fractional row box on a whole-pixel scroller.
      state.scroller.scrollTop += 1;
    });
  })()`,
  );
  await driver.waitPage(`window.__sessionHoverGuard.row.getBoundingClientRect().bottom <= innerHeight`, {
    label: "bottom session row is fully visible",
  });
  await evaluate(
    driver.send,
    "window.__sessionHoverGuard.before = window.__sessionHoverGuard.box(window.__sessionHoverGuard.row)",
  );
  const lastPoint = await evaluate(
    driver.send,
    `(() => {
    const r = window.__sessionHoverGuard.title.getBoundingClientRect();
    return { x: r.left + r.width / 2, y: r.top + r.height / 2 };
  })()`,
  );
  await driver.send("Input.dispatchMouseEvent", { type: "mouseMoved", ...lastPoint });
  await settleCard(driver);
  const bottom = await measureCard(driver);
  assertCard(bottom, true);
  if (Math.abs(bottom.card.bottom - bottom.viewport.height + 8) > 1) {
    throw new Error(`bottom collision fixture did not preserve edge clearance: ${JSON.stringify(bottom)}`);
  }
  return { gap: initial.card.left - initial.sidebar.right, initial, changed, resized, bottom };
}

function summaryGeometry(surface) {
  const fact = (id) => surface.querySelector(`[data-testid="${id}"]`);
  const dd = fact("session-progress-subagents")?.closest("dd");
  const ctx = document.createElement("canvas").getContext("2d");
  // Range boxes include text behind an ellipsis or line clamp. Compare each
  // fragment with its clipping ancestors, and account for each font's descent.
  const fragments = (el) => {
    const result = [];
    if (!el?.checkVisibility({ opacityProperty: true, visibilityProperty: true })) return result;
    const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
    for (let text = walker.nextNode(); text; text = walker.nextNode()) {
      if (!text.data.trim()) continue;
      const style = getComputedStyle(text.parentElement);
      ctx.font = `${style.fontWeight} ${style.fontSize} ${style.fontFamily}`;
      const descent = ctx.measureText(text.data).fontBoundingBoxDescent;
      const range = document.createRange();
      range.selectNodeContents(text);
      for (const r of range.getClientRects()) {
        let visible = r.width > 0 && r.height > 0 && r.left >= 0 && r.top >= 0;
        visible &&= r.right <= innerWidth && r.bottom <= innerHeight;
        for (let p = text.parentElement; p && visible; p = p.parentElement) {
          const b = p.getBoundingClientRect();
          const s = getComputedStyle(p);
          if (s.overflowX !== "visible" && (r.left < b.left - 1 || r.right > b.right + 1)) visible = false;
          if (s.overflowY !== "visible" && (r.top < b.top - 1 || r.bottom > b.bottom + 1)) visible = false;
        }
        result.push({ left: r.left, right: r.right, baseline: r.bottom - descent, visible });
      }
    }
    return result;
  };
  const detail = (key) => fact(`session-details-${key}`);
  const git = [detail("repo"), detail("branch")];
  const times = ["created", "updated", "work-time"].map(detail);
  const timeBoxes = times.filter((el) => el?.checkVisibility()).map((el) => el.getBoundingClientRect());
  timeBoxes.sort((a, b) => a.top - b.top);
  const row = (el) => el?.closest("dd")?.parentElement;
  const scrolls = (el) => ["auto", "scroll"].includes(getComputedStyle(el).overflowX);
  const panel = surface.querySelector('[role="tabpanel"]') ?? surface;
  const tabs = panel === surface ? null : surface.querySelector('[role="tablist"]');
  const owners = [document.documentElement, document.body, surface, panel];
  const { x, y, width, height } = surface.getBoundingClientRect();
  return {
    clip: { x, y, width, height: Math.ceil(height), scale: 1 },
    extraHeight: panel.scrollHeight - panel.clientHeight,
    scrollX: [...owners, ...Array.from(surface.querySelectorAll("*")).filter(scrolls)]
      .filter((el) => el !== tabs && el.scrollWidth > el.clientWidth + 1)
      .map((el) => el.getAttribute("role") || el.tagName),
    label: fragments(dd?.previousElementSibling),
    counts: fragments(dd),
    numbers: dd?.textContent.match(/\d+/g)?.map(Number),
    git: git.map(fragments),
    adjacent: row(git[0])?.nextElementSibling === row(git[1]),
    gitGap: git.every(Boolean) ? git[1].getBoundingClientRect().top - git[0].getBoundingClientRect().bottom : null,
    timeGaps: timeBoxes.slice(1).map((box, i) => box.top - timeBoxes[i].bottom),
    timeGroup: times.every((el) => el && el.closest("section") === times[0].closest("section")),
  };
}

async function summaryJourney(driver, viewport) {
  const measure = (surface) => evaluate(driver.send, `(${summaryGeometry.toString()})(${surface})`);
  const hover = await measure("window.__sessionHoverGuard.card()");
  await saveCard(driver, "summary-hover", hover.clip);
  await driver.click(titleSelector(viewport.ref));
  const toggle = "[data-overview-chip] [data-overview-toggle]";
  await driver.waitPage(`Boolean(document.querySelector('${toggle}'))`, { label: "selected session Overview toggle" });
  await driver.click(toggle);
  const aside = "document.querySelector('[data-testid=\"activity-sidebar\"]')";
  await driver.waitPage(`Boolean(${aside}?.querySelector('[data-testid="session-details-context"]'))`, {
    label: "hydrated About",
  });
  await settleAnimations(driver);
  // Motion updates the drawer's transform outside document.getAnimations().
  await driver.waitPage(`${aside}?.getBoundingClientRect().right <= document.documentElement.clientWidth`, {
    label: "Overview finishes sliding into the viewport",
  });
  const about = await measure(aside);
  if (process.env.EVENER_SCRATCH_DIR) {
    const height = viewport.height + about.extraHeight;
    if (about.extraHeight) await applyViewport(driver.send, { width: viewport.width, height });
    await saveCard(driver, "summary-about", { ...about.clip, height: about.clip.height + about.extraHeight });
  }
  for (const [name, g] of Object.entries({ hover, about })) {
    const witness = `${name} summary geometry: ${JSON.stringify({ hover, about })}`;
    assert.ok(name === "hover" ? g.clip.width <= 320 : Math.abs(g.clip.width - 280) <= 1, witness);
    assert.deepEqual(g.scrollX, [], witness);
    assert.deepEqual(g.numbers, [5, 116], witness);
    const visible = (part) => part.length > 0 && part.every((r) => r.visible);
    assert.ok([g.label, g.counts, ...g.git].every(visible), witness);
    const baselines = [...g.label, ...g.counts].map((r) => r.baseline);
    assert.ok(Math.max(...baselines) - Math.min(...baselines) <= 1, witness);
    assert.ok(Math.max(...g.label.map((r) => r.right)) <= Math.min(...g.counts.map((r) => r.left)), witness);
    assert.ok(g.adjacent && g.gitGap !== null && g.gitGap >= -1 && g.gitGap <= 16, witness);
    assert.ok(g.timeGroup && g.timeGaps.length === 2 && g.timeGaps.every((gap) => gap >= -1 && gap <= 16), witness);
  }
  return { hover, about };
}

async function shortViewportJourney(driver, viewport) {
  await moveToTitle(driver, titleSelector(viewport.ref));
  await settleCard(driver);
  const hydratedCheck = viewport.tightViewport
    ? `Boolean(card?.querySelector('[data-testid="session-details-context"]'))`
    : `Boolean(card?.querySelector('[data-testid="session-details-goal"]') && card?.querySelector('[data-testid="session-details-context"]'))`;
  await driver.waitPage(
    `(() => {
    const card = window.__sessionHoverGuard.card();
    return ${hydratedCheck};
  })()`,
    { label: "populated hover card hydrates in short viewport" },
  );
  await settleCard(driver);
  const measured = await measureCard(driver);
  assertCard(measured, true);
  const facts = await evaluate(
    driver.send,
    `(() => {
    const card = window.__sessionHoverGuard.card();
    const branch = card.querySelector('[data-testid="session-details-branch"]');
    const model = card.querySelector('[data-testid="session-details-model"]');
    const effort = card.querySelector('[data-testid="session-details-effort"]');
    const modelLabelEl = model?.firstElementChild;
    const modelBox = model?.getBoundingClientRect();
    const effortBox = effort?.getBoundingClientRect();
    const updatedRow = card.querySelector('[data-testid="session-details-updated"]');
    // A clamped preview's box height is its line count times its line height,
    // so this reads the rung the card chose without naming the class.
    const noteLines = (value) => {
      if (!value) return null;
      const box = value.getBoundingClientRect();
      const lineHeight = Number.parseFloat(getComputedStyle(value).lineHeight);
      if (!(box.height > 0) || !Number.isFinite(lineHeight) || lineHeight <= 0) return null;
      return Math.round(box.height / lineHeight);
    };
    const notes = card.querySelector('[aria-label="Notes"]');
    const humanNote = card.querySelector('[data-testid="rail-context-human-note"]');
    const agentNote = card.querySelector('[data-testid="rail-context-agent-note"]');
    return {
      hasStatus: Boolean(card.querySelector('[data-testid="rail-context-status"]')),
      hasGoal: Boolean(card.querySelector('[data-testid="session-details-goal"]')),
      hasContext: Boolean(card.querySelector('[data-testid="session-details-context"]')),
      hasTasks: Boolean(card.querySelector('[data-testid="rail-context-tasks"]')),
      hasNotes: Boolean(notes),
      hasHumanNote: Boolean(humanNote),
      hasAgentNote: Boolean(agentNote),
      humanNoteLines: noteLines(humanNote),
      agentNoteLines: noteLines(agentNote),
      humanNoteBottom: humanNote?.getBoundingClientRect().bottom ?? null,
      agentNoteBottom: agentNote?.getBoundingClientRect().bottom ?? null,
      hasRepo: Boolean(card.querySelector('[data-testid="session-details-repo"]')),
      hasBranch: Boolean(branch),
      branchClipped: Boolean(branch && branch.scrollHeight > branch.clientHeight + 1),
      hasModel: Boolean(model),
      hasEffort: Boolean(effort),
      hasUpdated: Boolean(updatedRow?.textContent?.trim()),
      modelBottom: modelBox?.bottom ?? Infinity,
      updatedBottom: updatedRow?.getBoundingClientRect().bottom ?? Infinity,
      modelClipped: Boolean(model && (model.scrollHeight > model.clientHeight + 1 || (modelLabelEl && modelLabelEl.scrollHeight > modelLabelEl.clientHeight + 1))),
      effortVisible: Boolean(
        effortBox &&
          modelBox &&
          effortBox.width > 0 &&
          effortBox.height > 0 &&
          effortBox.bottom <= modelBox.bottom + 1 &&
          effortBox.right <= modelBox.right + 1,
      ),
      scrollHeight: card.scrollHeight,
      clientHeight: card.clientHeight,
    };
  })()`,
  );
  await saveCard(driver, `short-${viewport.height}-${viewport.theme}`);
  const summary = viewport.summary ? await summaryJourney(driver, viewport) : undefined;
  if (
    !facts.hasStatus ||
    !facts.hasContext ||
    !facts.hasModel ||
    (!viewport.tightViewport && (!facts.hasGoal || !facts.hasTasks))
  ) {
    throw new Error(`short-viewport hover card dropped primary facts: ${JSON.stringify(facts)}`);
  }
  // A short desktop card trades the Git pair for note previews. With no
  // previews, or on a taller card, both rows stay.
  const expectsGitPair = measured.viewport.height > 860 || !facts.hasNotes;
  if (facts.hasRepo !== expectsGitPair || facts.hasBranch !== expectsGitPair) {
    throw new Error(`hover card showed the wrong Git rows: ${JSON.stringify(facts)}`);
  }
  if (viewport.ref === "local:p0-s2") {
    if (!facts.hasNotes || !facts.hasHumanNote || !facts.hasAgentNote) {
      throw new Error(`short-viewport hover card dropped a note preview: ${JSON.stringify(facts)}`);
    }
    if (facts.humanNoteBottom > measured.viewport.height - 7 || facts.agentNoteBottom > measured.viewport.height - 7) {
      throw new Error(`short-viewport hover card pushed a note preview off-screen: ${JSON.stringify(facts)}`);
    }
    // The card halves each preview's clamp on a short viewport; the geometry
    // above then has to hold with both previews rendered.
    if (
      measured.viewport.height <= 860 &&
      (facts.humanNoteLines === null ||
        facts.agentNoteLines === null ||
        facts.humanNoteLines > 1 ||
        facts.agentNoteLines > 1)
    ) {
      throw new Error(`short-viewport hover card did not halve a note clamp: ${JSON.stringify(facts)}`);
    }
    // Above the short cutoff the card shows each preview at its full clamp.
    if (measured.viewport.height > 860 && (facts.humanNoteLines !== 2 || facts.agentNoteLines !== 2)) {
      throw new Error(`full-height hover card did not show both previews at two lines: ${JSON.stringify(facts)}`);
    }
  }
  if (viewport.ref === "local:p0-s2") {
    if (facts.branchClipped) {
      throw new Error(`desktop hover card clipped branch suffix: ${JSON.stringify(facts)}`);
    }
    if (facts.modelClipped || !facts.hasEffort || !facts.effortVisible) {
      throw new Error(`short-viewport hover card clipped model version or effort: ${JSON.stringify(facts)}`);
    }
    if (!facts.hasUpdated || Math.max(facts.modelBottom, facts.updatedBottom) > measured.viewport.height - 7) {
      throw new Error(`populated hover card pushed Model or Updated off-screen: ${JSON.stringify(facts)}`);
    }
  }
  if (facts.scrollHeight > facts.clientHeight + 1) {
    throw new Error(`short-viewport hover card clipped content: ${JSON.stringify(facts)}`);
  }
  return { gap: measured.card.left - measured.sidebar.right, measured, facts, summary };
}

async function landscapeTouchJourney(driver, viewport) {
  const point = await driver.elementBox(titleSelector(viewport.ref));
  if (!point) throw new Error("landscape phone session title is not visible");
  await driver.send("Input.dispatchTouchEvent", {
    type: "touchStart",
    touchPoints: [{ x: point.x, y: point.y }],
  });
  await settleCard(driver);
  await driver.waitPage(
    `Boolean(window.__sessionHoverGuard.card()?.querySelector('[data-testid="session-details-context"]'))`,
    { label: "landscape phone long-press hover card hydrates context" },
  );
  await settleCard(driver);
  await driver.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await settleCard(driver);
  const measured = await measureCard(driver);
  const beside = measured.sidebar.right + 12 + measured.card.width <= measured.viewport.width - 8;
  assertCard(measured, beside);
  const facts = await evaluate(
    driver.send,
    `(() => {
    const card = window.__sessionHoverGuard.card();
    const status = card.querySelector('[data-testid="rail-context-status"]');
    const titleEl = card.querySelector('[aria-label="Summary"]')?.firstElementChild;
    const titleBox = titleEl?.getBoundingClientRect();
    const model = card.querySelector('[data-testid="session-details-model"]');
    const effort = card.querySelector('[data-testid="session-details-effort"]');
    const modelLabelEl = model?.firstElementChild;
    const modelBox = model?.getBoundingClientRect();
    const effortBox = effort?.getBoundingClientRect();
    const updatedRow = card.querySelector('[data-testid="session-details-updated"]');
    return {
      hasStatus: Boolean(status),
      titleHeight: titleBox?.height ?? 0,
      titleClipped: Boolean(titleEl && titleEl.scrollHeight > titleEl.clientHeight + 1),
      hasContext: Boolean(card.querySelector('[data-testid="session-details-context"]')),
      hasRepo: Boolean(card.querySelector('[data-testid="session-details-repo"]')),
      hasBranch: Boolean(card.querySelector('[data-testid="session-details-branch"]')),
      hasModel: Boolean(model),
      hasEffort: Boolean(effort),
      modelClipped: Boolean(model && (model.scrollHeight > model.clientHeight + 1 || (modelLabelEl && modelLabelEl.scrollHeight > modelLabelEl.clientHeight + 1))),
      effortVisible: Boolean(
        effortBox &&
          modelBox &&
          effortBox.width > 0 &&
          effortBox.height > 0 &&
          effortBox.bottom <= modelBox.bottom + 1 &&
          effortBox.right <= modelBox.right + 1,
      ),
      hasUpdated: Boolean(updatedRow?.textContent?.trim()),
      modelBottom: modelBox?.bottom ?? Infinity,
      updatedBottom: updatedRow?.getBoundingClientRect().bottom ?? Infinity,
      statusHeight: status?.getBoundingClientRect().height ?? 0,
      scrollHeight: card.scrollHeight,
      clientHeight: card.clientHeight,
    };
  })()`,
  );
  if (!facts.hasStatus || !facts.hasContext || !facts.hasRepo || !facts.hasBranch || !facts.hasModel || !facts.hasUpdated) {
    throw new Error(`landscape phone hover card dropped primary facts: ${JSON.stringify(facts)}`);
  }
  if (facts.titleClipped || facts.titleHeight < 48) {
    throw new Error(`landscape phone hover card clipped long session title: ${JSON.stringify(facts)}`);
  }
  if (facts.modelClipped || !facts.hasEffort || !facts.effortVisible) {
    throw new Error(`landscape phone hover card clipped model version or effort: ${JSON.stringify(facts)}`);
  }
  if (facts.modelBottom > measured.viewport.height - 7 || facts.updatedBottom > measured.viewport.height - 7) {
    throw new Error(`landscape phone hover card pushed bottom facts off-screen: ${JSON.stringify(facts)}`);
  }
  if (facts.scrollHeight > facts.clientHeight + 1) {
    throw new Error(`landscape phone hover card clipped content: ${JSON.stringify(facts)}`);
  }
  await saveCard(driver, `landscape-${viewport.width}x${viewport.height}-${viewport.theme}`);
  return { measured, facts };
}

async function touchJourney(driver) {
  const point = await driver.elementBox(titleSelector());
  if (!point) throw new Error("touch session title is not visible");
  const beforePanes = await evaluate(driver.send, "window.overviewGuardState().panes");
  await evaluate(
    driver.send,
    `(() => {
    window.__sessionHoverClick = null;
    document.addEventListener('click', event => {
      window.__sessionHoverClick = { trusted: event.isTrusted };
    }, { capture: true, once: true });
  })()`,
  );
  await driver.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: point.x, y: point.y }] });
  await settleCard(driver);
  const card = await measureCard(driver);
  assertCard(card, false);
  await saveCard(driver, "390-touch");
  await driver.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await driver.waitPage("window.__sessionHoverClick !== null", { label: "native long-press compatibility click" });
  const click = await evaluate(driver.send, "window.__sessionHoverClick");
  const afterPanes = await evaluate(driver.send, "window.overviewGuardState().panes");
  if (!click.trusted || JSON.stringify(beforePanes) !== JSON.stringify(afterPanes)) {
    throw new Error("long press activated a session or failed to receive the native compatibility click");
  }
  // The lift must not dismiss the card: only an outside touch or a scroll does.
  // Without this, the outside-dismiss wait below would pass vacuously against a
  // regression that hides the card on pointerup.
  await driver.waitPage("window.__sessionHoverGuard.card() !== null", {
    label: "card stays visible after the lifted long press",
  });
  assertCard(await measureCard(driver), false);
  // Tap the non-interactive header title row clear of the leading Hide Sessions button (x: 8..52).
  await driver.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: 160, y: 20 }] });
  await driver.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await driver.waitPage("window.__sessionHoverGuard.card() === null", { label: "outside touch dismisses context" });

  // A fresh long press after the dismissal reveals the card again: the window
  // cancellation listeners belong to the gesture that opened the card, not to
  // its lifetime, so a dismissed or cancelled gesture leaves the next one free
  // to arm its own pair.
  await driver.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: point.x, y: point.y }] });
  await settleCard(driver);
  const refreshed = await measureCard(driver);
  assertCard(refreshed, false);
  await evaluate(
    driver.send,
    `(() => {
    window.__sessionHoverClick = null;
    document.addEventListener('click', event => {
      window.__sessionHoverClick = { trusted: event.isTrusted };
    }, { capture: true, once: true });
  })()`,
  );
  await driver.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await driver.waitPage("window.__sessionHoverClick !== null", { label: "fresh long-press compatibility click" });
  const freshClick = await evaluate(driver.send, "window.__sessionHoverClick");
  const afterFreshPanes = await evaluate(driver.send, "window.overviewGuardState().panes");
  if (!freshClick.trusted || JSON.stringify(beforePanes) !== JSON.stringify(afterFreshPanes)) {
    throw new Error("fresh long press activated a session or lost its compatibility click");
  }
  await driver.waitPage("window.__sessionHoverGuard.card() !== null", {
    label: "refreshed card stays visible after its lifted long press",
  });
  assertCard(await measureCard(driver), false);
  await driver.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: 160, y: 20 }] });
  await driver.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await driver.waitPage("window.__sessionHoverGuard.card() === null", {
    label: "outside touch dismisses the refreshed card",
  });

  await driver.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: point.x, y: point.y }] });
  await driver.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await driver.waitPage(
    `window.overviewGuardState().panes.some(p => p.type === 'session' && p.params.ref === 'local:p0-s0')`,
    { label: "ordinary touch still opens the chosen session" },
  );
  if (await evaluate(driver.send, "window.__sessionHoverGuard.card() !== null"))
    throw new Error("ordinary touch left a context card visible");
  return {
    gap: card.row.top - card.card.bottom,
    card,
    compatibilityClick: click.trusted,
    refreshed,
    refreshedCompatibilityClick: freshClick.trusted,
    ordinaryTap: true,
  };
}

// The page expression that collects a failure witness. The witness runs only
// when a journey already failed - exactly when the title, row or rail it reads
// may be absent - so every read is guarded. A witness that threw here would
// replace the guard's real failure with its own TypeError, losing both the
// error and the diagnostic (issue #3741). Whatever cannot be read is marked
// unreadable instead, and `partial` says the evidence is incomplete.
//
// It is a named export so a Node test can evaluate the REAL expression, the way
// the skillguard driver's readiness predicate is pinned without a browser.
export function hoverWitnessExpr() {
  return `(() => {
      const state = window.__sessionHoverGuard;
      const witness = { partial: false, unreadable: [], errors: window.__shellGuardErrors || [] };
      if (!state) {
        // The guard was never installed; only the page error list is reachable.
        witness.partial = true;
        witness.unreadable.push('state');
        return witness;
      }
      const read = (name, fn) => {
        try { witness[name] = fn(); }
        catch (error) {
          witness.partial = true;
          witness.unreadable.push(name);
          witness[name] = { unreadable: String(error instanceof Error ? error.message : error) };
        }
      };
      read('hoverless', () => matchMedia('(hover: none)').matches);
      read('title', () => state.title.outerHTML);
      read('row', () => state.box(state.row));
      read('sidebar', () => state.box(state.rail));
      read('card', () => state.card()?.getBoundingClientRect().toJSON() ?? null);
      read('hit', () => {
        const r = state.title.getBoundingClientRect();
        return document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2)?.outerHTML ?? null;
      });
      read('hovered', () => state.title.matches(':hover'));
      return witness;
    })()`;
}

// The error the guard rethrows when a journey fails: the guard's own message
// with the witness attached. Collecting the witness must never replace the
// failure it describes, so a rejected evaluation becomes the note and the
// original error (and its cause) is still what the operator sees. Extracted so
// a Node test can drive the same function the catch runs, through a fake CDP
// send.
export async function describeHoverFailure(driver, error) {
  return witnessFailure(driver, hoverWitnessExpr(), error, { partial: true });
}

async function onPage(cdpEndpoint, vitePort, viewport) {
  const target = await openPage(cdpEndpoint, "about:blank");
  const page = await connectPage(cdpEndpoint, target.id);
  const driver = new Driver({});
  driver.page = page;
  try {
    await driver.send("Storage.clearDataForOrigin", {
      origin: `http://127.0.0.1:${vitePort}`,
      storageTypes: "local_storage",
    });
    await applyViewport(driver.send, viewport);
    await navigateTo(page, `http://127.0.0.1:${vitePort}/shellguard.html`, {
      bootExpression: "typeof window.settledShell !== 'undefined'",
      bootLabel: "shellguard entry",
    });
    await evaluate(driver.send, "window.settledShell");
    await waitForFonts(driver.send);
    await evaluate(
      driver.send,
      `(async () => {
      const { prefsStore } = await import('/src/stores/prefs.ts');
      prefsStore.getState().setTheme(${JSON.stringify(viewport.theme)});
      prefsStore.getState().setFontSize('m');
      ${viewport.sidebar ? `prefsStore.getState().setSidebarWidth(${viewport.sidebar});` : ""}
      ${viewport.summary ? "prefsStore.getState().setOverviewWidth(280);" : ""}
    })()`,
    );
    await driver.waitPage(
      `(() => {
      const width = document.querySelector('[data-testid="rail"]')?.getBoundingClientRect().width;
      return ${viewport.sidebar ? `Math.abs(width - ${viewport.sidebar}) < 1` : "width > 0"};
    })()`,
      { label: "visible sessions sidebar" },
    );
    await evaluate(
      driver.send,
      `(async () => {
      const title = document.querySelector(${JSON.stringify(titleSelector(viewport.ref))});
      const row = title.closest('[role="treeitem"]');
      const rail = title.closest('[data-testid="rail"]');
      const box = element => element.getBoundingClientRect().toJSON();
      let scroller = row.parentElement;
      while (scroller && !['auto', 'scroll'].includes(getComputedStyle(scroller).overflowY)) scroller = scroller.parentElement;
      if (!scroller) throw new Error('session scroll owner is absent');
      window.__sessionHoverGuard = { title, row, rail, box, scroller, initialFocus: document.activeElement,
        card() { return document.getElementById(this.title.getAttribute('aria-describedby')); },
        // A programmatic scroll's event is dispatched on the next rendering
        // update, not synchronously. Any scroll dismisses a pending card, so a
        // hover sent before that event lands can arm the card only for the
        // stale event to cancel it, with the pointer left resting on the title
        // and no new mouseenter coming. A frame runs its scroll steps before
        // its animation frame callbacks, so the next callback means every
        // scroll event this move queued, on any ancestor, has been delivered.
        async scrollSettled(move) {
          move();
          await new Promise(requestAnimationFrame);
        } };
      await window.__sessionHoverGuard.scrollSettled(() => title.scrollIntoView({ block: 'center' }));
      window.__sessionHoverGuard.before = box(row);
    })()`,
    );
    return viewport.touch
      ? viewport.tightViewport
        ? await landscapeTouchJourney(driver, viewport)
        : await touchJourney(driver)
      : viewport.shortViewport
        ? await shortViewportJourney(driver, viewport)
        : await desktopJourney(driver, viewport);
  } catch (error) {
    throw await describeHoverFailure(driver, error);
  } finally {
    await clearViewportOverride(driver.send);
    page.close();
    await closePage(cdpEndpoint, target.id);
  }
}

export async function checkSessionHoverCards(cdpEndpoint, vitePort) {
  const failures = [];
  for (const viewport of CASES) {
    const label = `session hover card ${viewport.width}x${viewport.height} ${viewport.sidebar ?? "drawer"} ${viewport.theme}`;
    try {
      const result = await onPage(cdpEndpoint, vitePort, viewport);
      console.log(`${label}: ${JSON.stringify(result)}`);
    } catch (error) {
      failures.push(`${label}: ${error.message}`);
    }
  }
  return failures;
}
