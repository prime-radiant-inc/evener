// What runs inside the page: the reader of the simulator's web client, and what only a real screen has. browser.mjs
// bundles it with everything that it imports.

import { find, findAll, propsAbove } from "../clients/web/page.mjs";
import { view } from "../clients/web/view.mjs";

// The realm that the reader asks about the page. The simulator keeps the pictures that came; here only a picture that
// failed to load is told apart.
const realm = {
  window,
  absolute: (src) => new URL(src, location.href).href,
  pictures: { get: (src) => ([...document.images].some((el) => el.src === src && el.complete && el.naturalWidth === 0) ? null : undefined) },
};

// What stands on the screen, as a person reads it: the words, and which of them move.
function words() {
  const say = (el) => (el === null ? "" : el.innerText.replace(/\s*\n\s*/g, " | ").trim());
  const moving = (el) => [...new Set(el.getAnimations({ subtree: true }).filter((a) => a.playState === "running" && a.effect?.getTiming().iterations === Infinity).map((a) => a.animationName ?? a.id ?? "animation"))];
  const pane = findAll(document, "[data-pane-scaffold-root]").at(-1) ?? document.body;
  return {
    title: document.title,
    header: say(find(pane, "h2")),
    pane: say(pane),
    rows: findAll(pane, "[data-row-id]").map((el) => ({ id: el.getAttribute("data-row-id"), says: say(el), ...(moving(el).length > 0 ? { moving: moving(el) } : {}) })),
    pending: findAll(pane, "[data-testid=pending-row-stack]").map(say),
    list: findAll(document, "[data-session-ref]").map(say),
    toasts: findAll(document, "[data-testid=toast], [data-toast]").map(say),
  };
}
const pendingRow = (key) => findAll(document, "[data-testid=pending-row-stack]").flatMap((s) => [...s.children]).find((li) => propsAbove(li, (p) => p.item !== undefined && p.provisional !== undefined)?.item.id === key) ?? null;

globalThis.__dst = { realm, view: () => view(realm), words, pendingRow };
