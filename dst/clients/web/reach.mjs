// Where a person stands on the page, and the menus they reach from there.

import { enabled, find, findAll, labelOf } from "./page.mjs";

// How long a person waits for a screen to become usable before giving up, in virtual time.
export const PATIENCE = 5000;
// How long they look at a project that unfolded for the sessions in it.
const LOOK = 1000;

export const taken = Object.freeze({ taken: true });
export const refused = (reason) => ({ taken: false, reason });
export const ended = (reason) => (reason === null ? taken : refused(reason));

export const routeRef = (page) => {
  const m = /^\/(?:s|thread)\/([^/]+)$/.exec(page.window.location.pathname);
  return m === null ? null : decodeURIComponent(m[1]);
};
export const paneOf = (page, ref) => find(page.document, "[data-pane-scaffold-root]", (el) => el.getAttribute("data-pane-scaffold-root") === `session:${ref}`);
export const openPane = (page) => {
  const ref = routeRef(page);
  return ref === null ? null : paneOf(page, ref);
};
export const composerIn = (pane) => (pane === null ? null : find(pane, "[data-testid=composer-form]"));
export const composerOf = (page) => composerIn(openPane(page));

// Chooses an item of the menu of `session`. The session has one in every place of the list that shows it and one beside
// its composer, and they do not all offer the same.
export async function menu(page, session, label) {
  let result = refused("no session menu");
  for (const trigger of menusOf(page, session)) {
    const chosen = await choose(page, trigger, label);
    if (chosen.taken) return chosen;
    if (!result.offered) result = chosen;
  }
  return refused(result.reason);
}
const menusOf = (page, session) => findAll(page.document, "button", (el) => el.querySelector("[data-session-actions-ref]")?.getAttribute("data-session-actions-ref") === session);
// Unfolds the projects of the list, one after the other, until it shows the session.
export async function unfoldTo(page, session) {
  const folded = findAll(page.document, "[role=treeitem][aria-expanded=false]", (el) => find(el, "[data-project-key]") !== null);
  for (const row of folded) {
    if (menusOf(page, session).length > 0) return;
    await page.click(find(row, "[data-testid=rail-chevron]") ?? row);
    await page.realm.until(() => menusOf(page, session).length > 0, LOOK);
  }
}
// Opens the menu of `trigger` and chooses an item. `offered` tells an item that cannot be chosen now from none.
export async function choose(page, trigger, label) {
  const { document: doc } = page;
  await page.click(trigger);
  const item = find(doc, "[role=menuitem]", (el) => (label instanceof RegExp ? label.test(labelOf(el)) : labelOf(el) === label));
  if (item === null || !enabled(item)) {
    await page.key(doc.activeElement ?? doc.body, "Escape");
    return { ...refused(item === null ? "the menu does not offer it" : "the menu item is disabled"), offered: item !== null };
  }
  await page.click(item);
  return taken;
}
// The dialog each page last pressed a button of.
const answered = new WeakMap();
// The dialog closes once the hub took the answer; one that stays is given up. It covers the page until then, so an
// action that came too early to see it close leaves that to the next one.
export async function closed(page) {
  const { document: doc, realm } = page;
  const dialog = answered.get(realm);
  if (dialog === undefined) return;
  if (!(await realm.until(() => !dialog.isConnected, PATIENCE))) {
    const at = doc.activeElement ?? doc.body;
    await page.key(dialog.contains(at) ? at : dialog, "Escape");
  }
  answered.delete(realm);
}
// Presses the button of the dialog in front that this text names.
export async function confirm(page, label) {
  const { document: doc, realm } = page;
  const dialog = findAll(doc, "[role=dialog], [role=alertdialog]").at(-1) ?? null;
  const buttons = dialog === null ? [] : findAll(dialog, "button");
  const press = buttons.find((el) => labelOf(el) === label) ?? null;
  const usable = press !== null && enabled(press);
  if (usable) {
    answered.set(realm, dialog);
    await page.click(press);
    await closed(page);
  } else await page.key(doc.activeElement ?? doc.body, "Escape");
  return usable ? taken : refused(press === null ? "the dialog does not offer it" : "the dialog does not take it");
}
