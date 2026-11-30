import { applyViewport, clearViewportOverride, evaluate } from "../../../browserGuardCdp.mjs";
import { checkRemeasurement } from "./remeasure.mjs";

const call = (id) => `[data-item-id="${id}"]`;
const intent = (id) => `${call(id)} [data-testid="tool-row-trigger"]`;
const group = (id) => `[data-guard-group="${id}"] > summary`;
const thought = (id) => `[data-view-anchor-id="${id}"] [data-testid="think-block"] summary`;
const body = `${call("failed-call")} [data-testid="tool-row-body-trigger"]`;
const open = `${call("failed-call")} [data-open-shell] button`;
const controls = [
  group("first-call"),
  intent("first-call"),
  thought("settled-thought"),
  group("next-call"),
  intent("next-call"),
  intent("short-call"),
  intent("failed-call"),
  body,
  open,
  thought("following-thought"),
];

// Runs inside Chrome. Use the containing line, not just the outer call: an
// absolute overlay must never cover the next line's independent control.
function edges(selector) {
  const button = document.querySelector(selector);
  if (!button) throw new Error(`Missing control: ${selector}`);
  button.scrollIntoView({ block: "center", behavior: "instant" });
  const r = button.getBoundingClientRect();
  const owner = button.closest('[data-body-trigger="true"], [data-testid="tool-row"], details');
  const box = owner.getBoundingClientRect();
  const x = r.left + (button.matches('[data-testid="tool-row-body-trigger"]') ? r.width * 0.2 : r.width / 2);
  const ys = [r.top + 1, r.bottom - 1];
  return {
    x,
    ys,
    height: r.height,
    width: r.width,
    contained: box.top <= r.top + 0.1 && box.bottom >= r.bottom - 0.1,
    hits: ys.map((y) => button.contains(document.elementFromPoint(x, y))),
  };
}

function states(selectors) {
  return selectors.map((selector) => {
    const el = document.querySelector(selector);
    if (!el?.checkVisibility()) return null;
    if (el.matches("summary")) return el.parentElement.open;
    return el.hasAttribute("aria-expanded") ? el.getAttribute("aria-expanded") === "true" : null;
  });
}

async function fileBoundary(mode) {
  const edit = document.querySelector('[data-tool-name="edit_file"]');
  const write = document.querySelector('[data-tool-name="write_file"]');
  const disclosure = (call) => call.querySelector('[data-testid="tool-row-trigger"]');
  const editTrigger = disclosure(edit);
  const writeTrigger = disclosure(write);
  const editOpen = edit.querySelector("[data-open-shell] button");
  const open = write.querySelector("[data-open-shell] button");
  const divider = edit.closest('details[data-testid="intent-group"]').querySelector(":scope > summary");
  const mouse = mode === "divider" || mode === "edit-open";
  const atLimit = mode === "scroll-limit";
  const root = document.documentElement;
  if (atLimit) window.scrollTo({ top: root.scrollHeight, behavior: "instant" });
  else (mouse ? divider : write).scrollIntoView({ block: "center", behavior: "instant" });
  await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  const rect = (el) => {
    const { left, right, top, bottom } = el.getBoundingClientRect();
    return { left, right, top, bottom };
  };
  const bounds = { edit: rect(editTrigger), write: rect(writeTrigger), editOpen: rect(editOpen), open: rect(open) };
  const writeTop = write.getBoundingClientRect().top;
  const target = mouse ? bounds.editOpen : bounds.open;
  const x = (target.left + target.right) / 2;
  let y = writeTop - 1;
  const dividerBottom = divider.getBoundingClientRect().bottom;
  if (mode === "divider") y = Math.floor(dividerBottom - 1);
  else if (mode === "open" || mode === "edit-open") y = (target.top + target.bottom) / 2;
  // At the scroll limit, Chromium can round fractional touch coordinates.
  else if (atLimit) y = Math.floor(y);
  const recipient = (el) => {
    if (divider.contains(el)) return "divider";
    if (open.contains(el)) return "write-open";
    if (editOpen.contains(el)) return "edit-open";
    if (editTrigger.contains(el)) return "edit-disclosure";
    if (writeTrigger.contains(el)) return "write-disclosure";
    return "other";
  };
  window.fileBoundaryEvents = {};
  for (const type of mouse ? ["mousedown", "mouseup", "click"] : ["touchstart", "touchend", "click"]) {
    document.addEventListener(
      type,
      (e) => {
        const { clientX, clientY } = e.changedTouches?.[0] ?? e;
        window.fileBoundaryEvents[type] = { clientX, clientY, trusted: e.isTrusted, recipient: recipient(e.target) };
      },
      { once: true, capture: true, passive: true },
    );
  }
  return {
    x,
    y,
    bounds,
    dividerBottom,
    writeTop,
    scrollY,
    scrollLimit: root.scrollHeight - root.clientHeight,
    adjacent: edit.closest("[data-view-anchor-id]").nextElementSibling === write.closest("[data-view-anchor-id]"),
    intentless: !edit.querySelector('[data-intent="true"]') && !write.querySelector('[data-intent="true"]'),
    hit: recipient(document.elementFromPoint(x, y)),
  };
}

async function checkFileDivider(send, read, check) {
  await read(() => { document.querySelector('[data-tool-name="edit_file"]').closest("details").dataset.guardGroup = "files"; });
  const fileGroup = group("files");
  const click = async (x, y) => {
    for (const type of ["mousePressed", "mouseReleased"])
      await send("Input.dispatchMouseEvent", { type, button: "left", clickCount: 1, x, y });
  };
  const { fine, desktop } = await read(() => ({
    fine: matchMedia("(pointer: fine)").matches,
    desktop: innerWidth === 1200 && !navigator.maxTouchPoints && !matchMedia("(any-pointer: coarse)").matches,
  }));
  check(desktop, "expected non-touch desktop for file divider clicks");
  const clicks = [];
  for (const mode of ["divider", "edit-open"]) {
    const [before] = await read(states, [fileGroup]);
    const { x, y, dividerBottom, bounds: { edit, editOpen }, intentless } = await read(fileBoundary, mode);
    await click(x, y);
    const [after] = await read(states, [fileGroup]);
    const { events, doc } = await read(() => ({ events: window.fileBoundaryEvents, doc: window.activity.openedFile() }));
    const result = { mode, x, y, dividerBottom, editOpen, click: events.click, before, after, path: doc?.path ?? null };
    const atOpen = mode === "edit-open";
    const trusted = ["mousedown", "mouseup", "click"].every((type) => events[type]?.trusted && events[type].recipient === mode);
    check(intentless && trusted && before === true && after === atOpen &&
      (atOpen ? doc?.kind === "file" && doc.session === "preview:transcript" && doc.path === "agent/tree.go" : doc === null),
      `desktop file action: ${JSON.stringify(result)}`);
    if (atOpen) check(editOpen.right - editOpen.left === 28 && editOpen.bottom - editOpen.top === 28 &&
      editOpen.top >= edit.top && editOpen.bottom <= edit.bottom, `desktop edit Open bounds: ${JSON.stringify({ edit, editOpen })}`);
    clicks.push(result);
    if (!after) {
      const header = await read(edges, fileGroup);
      await click(header.x, (header.ys[0] + header.ys[1]) / 2);
    }
  }
  const wrapped = await read(() => {
    const column = document.querySelector("#mixed");
    const edit = column.querySelector('[data-tool-name="edit_file"]');
    column.style.maxWidth = "150px";
    const range = document.createRange();
    range.selectNodeContents(edit.querySelector('[data-testid="tool-row-summary"]'));
    const lines = [...range.getClientRects()];
    const centers = ['[data-testid="tool-row-icon-slot"] svg', "[data-open-shell] button"].map((s) => {
      const box = edit.querySelector(s).getBoundingClientRect();
      return box.top + box.height / 2;
    });
    return { first: lines[0].top, bottom: lines[0].bottom, last: lines.at(-1).top, centers };
  });
  check(wrapped.last > wrapped.bottom && wrapped.centers.every((y) => y >= wrapped.first && y <= wrapped.bottom),
    `wrapped edit first line: ${JSON.stringify(wrapped)}`);
  return { fine, clicks, wrapped };
}

export async function checkActivity({ send }, check, input = "touch") {
  const read = (fn, arg) => evaluate(send, `(${fn.toString()})(${JSON.stringify(arg)})`);
  const key = async (key, code, which, modifiers = 0) => {
    for (const type of ["rawKeyDown", "keyUp"])
      await send("Input.dispatchKeyEvent", { type, key, code, windowsVirtualKeyCode: which, modifiers });
  };
  const tap = async (x, y) => {
    await send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y, radiusX: 0.1, radiusY: 0.1 }] });
    await send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  };
  const activate = async (selector, edge) => {
    const before = await read(states, controls);
    const i = controls.indexOf(selector);
    const e = await read(edges, selector);
    check(
      e.height >= 44 && e.width >= 44 && e.contained && e.hits.every(Boolean),
      `${selector} ${edge}: ${JSON.stringify(e)}`,
    );
    await read((s) => {
      const target = document.querySelector(s);
      window.activityClick = false;
      document.addEventListener(
        "click",
        (e) => {
          window.activityClick = e.isTrusted && target.contains(e.target);
        },
        { once: true, capture: true },
      );
    }, selector);
    if (edge === "keyboard") {
      await read((s) => document.querySelector(s).focus(), selector);
      await key("Tab", "Tab", 9);
      await key("Tab", "Tab", 9, 8);
      const focus = await read((s) => {
        const b = document.querySelector(s);
        return (
          document.activeElement === b && b.matches(":focus-visible") && getComputedStyle(b).outlineStyle !== "none"
        );
      }, selector);
      check(focus, `no visible keyboard focus: ${selector}`);
      await send("Input.dispatchKeyEvent", {
        type: "keyDown",
        key: "Enter",
        code: "Enter",
        windowsVirtualKeyCode: 13,
        text: "\r",
      });
      await send("Input.dispatchKeyEvent", { type: "keyUp", key: "Enter", code: "Enter", windowsVirtualKeyCode: 13 });
    } else {
      await tap(e.x, e.ys[edge]);
    }
    await evaluate(send, "new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))");
    const after = await read(states, controls);
    check(await evaluate(send, "window.activityClick"), `wrong click recipient: ${selector} ${edge}`);
    if (selector !== open)
      check(after[i] === !before[i], `did not toggle ${selector} with ${edge}: ${before[i]} -> ${after[i]}`);
    for (let j = 0; j < before.length; j++) {
      if (j !== i && before[j] !== null && after[j] !== null)
        check(before[j] === after[j], `${selector} also toggled ${controls[j]}`);
    }
    const doc = await evaluate(send, "window.activity.openedFile()");
    const docDiagnostic = `unexpected document after ${selector}: ${JSON.stringify(doc)}`;
    if (selector === open) {
      check(
        doc?.kind === "file" &&
          doc.session === "preview:transcript" &&
          doc.path === "src/headers/declarations/with-a-very-long-filename-for-the-wrapped-open-control.hpp",
        docDiagnostic,
      );
    } else {
      check(doc === null, docDiagnostic);
    }
  };
  const viewport = async (width, touch) => {
    if (!touch) await clearViewportOverride(send);
    await applyViewport(send, { width, height: 678, deviceScaleFactor: touch ? 3 : 1, mobile: touch, touch });
  };
  if (input === "touch") await viewport(382, true);
  await evaluate(
    send,
    `import('/src/dev/transcript-spacing-guard.tsx').then(m => m.mountActivity()).then(a => { window.activity = a; return true })`,
  );
  try {
    if (input === "mouse") return await checkFileDivider(send, read, check);
    await read(
      (ids) => {
        for (const id of ids)
          document.querySelector(`[data-item-id="${id}"]`).closest("details").dataset.guardGroup = id;
      },
      ["first-call", "next-call"],
    );
    const initial = await read(states, controls);
    check(initial[5] === false && initial[6] === false, `adjacent intents: ${JSON.stringify(initial)}`);
    for (const selector of controls.filter((s) => s !== open && s !== body)) {
      await activate(selector, 0);
      await activate(selector, 1);
      await activate(selector, "keyboard");
      await activate(selector, "keyboard");
    }
    await activate(intent("failed-call"), "keyboard");
    if ((await read(states, controls))[7]) await activate(body, 1);
    const nextTop = () =>
      read((s) => document.querySelector(s).getBoundingClientRect().top + scrollY, thought("following-thought"));
    const foldedTop = await nextTop();
    await activate(body, 0);
    const evidence = await read((s) => {
      const call = document.querySelector(s);
      const row = call.getBoundingClientRect();
      const band = call.querySelector('[data-testid="tool-call-body"]');
      if (!band) return null;
      const box = band.getBoundingClientRect();
      const summary = call.querySelector('[data-testid="tool-row-summary"]');
      const button = call.querySelector("[data-open-shell] button").getBoundingClientRect();
      const walker = document.createTreeWalker(summary, NodeFilter.SHOW_TEXT);
      const fragments = [];
      for (let text = walker.nextNode(); text; text = walker.nextNode()) {
        if (!text.textContent.trim()) continue;
        const range = document.createRange();
        range.selectNodeContents(text);
        fragments.push(...range.getClientRects());
      }
      const first = fragments[0],
        last = fragments.at(-1);
      const center = button.top + button.height / 2;
      return {
        height: box.height,
        flush: box.left === row.left && box.right === row.right,
        error: band.textContent.includes("EACCES"),
        wrapped: last.top > first.bottom && last.top <= center && center <= last.bottom,
      };
    }, call("failed-call"));
    const expandedTop = await nextTop();
    check(
      evidence?.error && evidence.flush && evidence.wrapped && expandedTop >= foldedTop + evidence.height - 1,
      `expanded evidence: ${JSON.stringify(evidence)}`,
    );
    for (const edge of [0, 1, "keyboard"]) await activate(open, edge);
    await activate(body, 1);
    await activate(body, "keyboard");
    const fileDisclosures = ["edit_file", "write_file"].map(
      (tool) => `[data-tool-name="${tool}"] [data-testid="tool-row-trigger"]`,
    );
    const fileTouches = [];
    const touchFile = async (mode) => {
      const atOpen = mode === "open";
      const before = await read(states, fileDisclosures);
      const point = await read(fileBoundary, mode);
      await tap(point.x, point.y);
      await evaluate(send, "new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))");
      const events = await evaluate(send, "window.fileBoundaryEvents");
      const doc = await evaluate(send, "window.activity.openedFile()");
      const after = await read(states, fileDisclosures);
      const result = { mode, ...point, events, doc, before, after };
      const expected = atOpen ? "write-open" : "edit-disclosure";
      const { edit, write, editOpen, open } = point.bounds;
      const details = JSON.stringify(result);
      check(
        point.adjacent && point.intentless && Object.values(point.bounds).every(({ left, right, top, bottom }) =>
          right - left >= 44 && bottom - top >= 44),
        `file controls: ${details}`,
      );
      check(
        editOpen.top >= edit.top && editOpen.bottom <= edit.bottom &&
          open.top >= point.writeTop && open.bottom <= write.bottom &&
          (atOpen || (point.y >= edit.top && point.y < edit.bottom && point.x >= edit.left && point.x < edit.right)),
        `file hit bounds: ${details}`,
      );
      check(
        point.hit === expected && ["touchstart", "touchend", "click"].every(
          (type) => events[type]?.trusted && events[type].recipient === expected,
        ),
        `expected ${expected}: ${details}`,
      );
      if (mode === "scroll-limit") check(point.scrollY === point.scrollLimit, `expected scroll limit: ${details}`);
      check(
        (atOpen ? before.every((v) => typeof v === "boolean") : before.every((v) => v === false)) &&
          after[0] === (atOpen ? before[0] : !before[0]) && after[1] === before[1] &&
          (atOpen ? doc?.kind === "file" && doc.session === "preview:transcript" && doc.path === "agent/tree_order.go" : doc === null),
        `wrong disclosure or pane after ${expected}: ${details}`,
      );
      fileTouches.push(result);
    };
    await touchFile("seam");
    await touchFile("open");
    if ((await read(states, fileDisclosures))[0]) {
      const edge = await read(edges, fileDisclosures[0]);
      await tap(edge.x, (edge.ys[0] + edge.ys[1]) / 2);
      await evaluate(send, "new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))");
    }
    await touchFile("scroll-limit");
    const reflow = await checkRemeasurement({ read, viewport, controls, edges, states, check });
    return { evidence, foldedTop, expandedTop, fileTouches, reflow };
  } finally {
    await evaluate(send, "window.activity.unmount()");
  }
}
