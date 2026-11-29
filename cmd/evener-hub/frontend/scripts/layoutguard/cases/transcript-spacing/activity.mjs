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
  const x = selector.includes("tool-row-body-trigger") ? r.left + r.width * 0.2 : r.left + r.width / 2;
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

export async function checkActivity({ send }, check) {
  const read = (fn, arg) => evaluate(send, `(${fn.toString()})(${JSON.stringify(arg)})`);
  const key = async (key, code, which, modifiers = 0) => {
    for (const type of ["rawKeyDown", "keyUp"])
      await send("Input.dispatchKeyEvent", { type, key, code, windowsVirtualKeyCode: which, modifiers });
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
      await send("Input.dispatchTouchEvent", {
        type: "touchStart",
        touchPoints: [{ x: e.x, y: e.ys[edge], radiusX: 0.1, radiusY: 0.1 }],
      });
      await send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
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
    check(
      selector === open
        ? doc?.kind === "file" &&
            doc.session === "preview:transcript" &&
            doc.path === "src/headers/declarations/with-a-very-long-filename-for-the-wrapped-open-control.hpp"
        : doc === null,
      `unexpected document after ${selector}: ${JSON.stringify(doc)}`,
    );
  };
  const viewport = async (width, touch) => {
    if (!touch) await clearViewportOverride(send);
    await applyViewport(send, { width, height: 678, deviceScaleFactor: touch ? 3 : 1, mobile: touch, touch });
  };
  await viewport(382, true);
  await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-reduced-motion", value: "reduce" }] });
  await evaluate(
    send,
    `import('/src/dev/surface-sections/transcript-spacing-guard.tsx').then(m => m.mountActivity()).then(a => { window.activity = a; return true })`,
  );
  try {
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
    const reflow = await checkRemeasurement({ read, viewport, controls, edges, states, check });
    return { evidence, foldedTop, expandedTop, reflow };
  } finally {
    await evaluate(send, "window.activity.unmount()");
  }
}
