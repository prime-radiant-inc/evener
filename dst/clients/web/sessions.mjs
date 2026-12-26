// What a person does with sessions as a whole, and with the turns they consist of. See "User actions" in ../PROTOCOL.md.

import * as events from "../lib/events.mjs";
import { send } from "./compose.mjs";
import { editorText, enabled, find, findAll, labelOf, propsAbove } from "./page.mjs";
import { choose, composerIn, confirm, menu, openPane, PATIENCE, refused, routeRef, taken, unfoldTo } from "./reach.mjs";
import { besideList } from "./screen.mjs";

const missing = async () => refused("the page has no control for it");
const inSession = { fork, "retry-turn": missing, "stop-job": missing, "stop-helper": missing };
export const IN_SESSION = Object.keys(inSession);
// What the list offers. The open session has the same menu beside its composer.
const listed = (run) => async (page, action) => {
  const isOpen = action.project === undefined && openPane(page) !== null && (action.session ?? routeRef(page)) === routeRef(page);
  if (isOpen) return run(page, action);
  const runThere = async () => {
    if (action.session !== undefined) await unfoldTo(page, action.session);
    return run(page, action);
  };
  return (await besideList(page, runThere)) ?? refused("the list did not open");
};
export const stopListed = listed((page, { session }) => menu(page, session, "Stop"));
const inList = { rename, archive, end, force, delete: remove, pin, unpin, favorite };
export const ACTIONS = { ...inSession, ...Object.fromEntries(Object.entries(inList).map(([name, run]) => [name, listed(run)])) };

// ---- another session from a message ----

const sessionPanes = (page) => findAll(page.document, "[data-pane-scaffold-root]", (el) => sessionOf(el).startsWith("session:"));
const sessionOf = (pane) => pane.getAttribute("data-pane-scaffold-root");

// Forks from the message with this key, the last one without a key. The new session opens with the message as its
// draft, on a wide page beside this one; `text` is sent there in its place.
async function fork(page, { key, text }) {
  const { realm } = page;
  if (openPane(page) === null) return refused("no session is open");
  const control = () => findAll(openPane(page), "button", (el) => labelOf(el) === "Fork from here" && (key === undefined || propsAbove(el, (p) => p.transcriptKey !== undefined)?.transcriptKey === key)).at(-1) ?? null;
  if (!(await scrollTo(page, control))) return refused("no such message offers it");
  if (!enabled(control())) return refused("the control is disabled");
  const before = new Set(sessionPanes(page).map(sessionOf));
  await page.click(control());
  if (text === undefined) return taken;
  const opened = () => sessionPanes(page).find((pane) => !before.has(sessionOf(pane))) ?? null;
  const editor = () => (composerIn(opened()) === null ? null : find(composerIn(opened()), "[role=textbox]"));
  if (!(await realm.until(() => editor() !== null && editorText(editor()) !== "", PATIENCE))) return refused("the new session did not open");
  return send(page, { text }, opened);
}

// Scrolls through the conversation, back first, until `found` finds what it looks for.
async function scrollTo(page, found) {
  const list = find(openPane(page), "[data-testid=transcript-virtual-list]");
  const port = list === null ? undefined : findAll(list, "div").find((el) => el._isPort());
  const from = port?.scrollTop;
  for (const step of [-0.5, 0.5]) {
    if (found() !== null) return true;
    if (port === undefined) return false;
    for (let at = null; found() === null && at !== port.scrollTop; ) {
      at = port.scrollTop;
      const deltaY = step * port.clientHeight;
      port.dispatchEvent(new events.WheelEvent("wheel", { bubbles: true, cancelable: true, deltaY }));
      port.scrollTop = at + deltaY;
      await page.settled();
    }
  }
  if (found() !== null) return true;
  port.scrollTop = from;
  await page.settled();
  return false;
}

// ---- a session as a whole, the open one unless another is named ----

async function confirmed(page, session, item, label) {
  const chosen = await menu(page, session ?? routeRef(page), item);
  return chosen.taken ? confirm(page, label) : chosen;
}
function end(page, { session }) {
  return confirmed(page, session, "Shut down", "Shut down");
}
function force(page, { session }) {
  return confirmed(page, session, /^Force shutdown/, "Force shutdown");
}
function remove(page, { session }) {
  return confirmed(page, session, /^Delete/, "Delete");
}
function unpin(page, { session }) {
  return menu(page, session ?? routeRef(page), "Unpin");
}

function archive(page, { session }) {
  return menu(page, session ?? routeRef(page), /^(Archive|Unarchive)$/);
}
async function rename(page, { session, title }) {
  const chosen = await menu(page, session ?? routeRef(page), "Rename");
  if (!chosen.taken) return chosen;
  const input = find(page.document, "[role=dialog] input");
  if (input === null) return refused("no name field");
  await page.type(input, title);
  return confirm(page, "Rename");
}

// Pins the session in the section with this name, which begins with it when there is none.
async function pin(page, { session, section }) {
  const { document: doc, realm } = page;
  const chosen = await menu(page, session ?? routeRef(page), /^Pin this session/);
  if (!chosen.taken) return chosen;
  const list = () => find(doc, "[aria-label='Pin sections']");
  if (!(await realm.until(() => list() !== null, PATIENCE))) {
    await page.key(doc.activeElement ?? doc.body, "Escape");
    return refused("the sections did not appear");
  }
  const rows = findAll(list(), "button");
  const known = rows.slice(0, -1).find((el) => labelOf(el) === section);
  if (known !== undefined) return confirm(page, section);
  await page.click(rows.at(-1));
  await page.type(find(findAll(doc, "[role=dialog]").at(-1), "input"), section);
  return confirm(page, "Create and pin");
}

// ---- a project ----

// Puts the project with this key among the favorites, or with `on:false` takes it out.
async function favorite(page, { project, on = true }) {
  const row = find(page.document, "[data-project-key]", (el) => el.getAttribute("data-project-key") === project);
  if (row === null) return refused("the list does not show the project");
  const trigger = findAll(row, "button", (el) => el.closest("[data-project-key]") === row).at(-1) ?? null;
  if (trigger === null) return refused("no project menu");
  const { taken: done, reason } = await choose(page, trigger, on ? "Add to pinned" : "Remove from pinned");
  return done ? taken : refused(reason);
}
