// User-level actions, performed on the rendered controls. See "User actions" in ../PROTOCOL.md.

import * as events from "../lib/events.mjs";
import { draft, send } from "./compose.mjs";
import * as manage from "./manage.mjs";
import { button, editorText, enabled, find, findAll, labelOf, Page, propsAbove } from "./page.mjs";
import { closed, composerIn, composerOf, ended, menu, openPane, paneOf, PATIENCE, refused, routeRef, taken } from "./reach.mjs";
import * as sessions from "./sessions.mjs";
import { addressed, hideOverview, hideSessions, pagesShown, survey, visit } from "./screen.mjs";
import { pendingRow } from "./view.mjs";

export async function act(realm, action) {
  const page = new Page(realm);
  const run = ACTIONS[action.do];
  if (run === undefined) return refused(`unknown action ${action.do}`);
  await closed(page);
  // Any other dialog that an earlier action left open covers the page too: a person closes it before doing anything
  // else. On a narrow page the overview and the list of sessions are dialogs, and pages a person leaves open.
  const { document: doc } = page;
  const isPage = (el) => el.closest(PAGE) !== null || find(el, PAGE) !== null;
  const dialog = () => find(doc, "[role=dialog], [role=alertdialog]", (el) => !isPage(el));
  if (action.do !== "press" && dialog() !== null) {
    await page.key(dialog(), "Escape");
    if (!(await realm.until(() => dialog() === null, PATIENCE))) return refused("a dialog is open");
  }
  if (IN_SESSION.has(action.do)) await uncover(page);
  return run(page, action);
}

const PAGE = "[data-testid=activity-sidebar], [data-testid=rail]";
const ACTIONS = {
  start,
  form: async (page) => ended(await toForm(page)),
  open,
  leave,
  send,
  draft,
  stop,
  answer,
  "edit-pending": (page, { key, text }) => pendingAction(page, key, "Edit message", async () => (text === undefined ? taken : draft(page, { text }))),
  "remove-pending": (page, { key }) => pendingAction(page, key, /^(Remove from queue|Dismiss)$/),
  "retry-pending": (page, { key }) => pendingAction(page, key, "Retry"),
  "steer-pending": (page, { key }) => pendingAction(page, key, "Steer now"),
  clear: (page) => command(page, "/clear"),
  compact: (page) => command(page, "/compact"),
  ...manage.ACTIONS,
  ...sessions.ACTIONS,
  "load-older": loadOlder,
  latest,
  press,
  visit: async (page, { page: name, more }) => {
    if (/^(overview|session) /.test(name) && !pagesShown(page.window).includes(name)) await uncover(page);
    return ended(await visit(page, name, more));
  },
  notes,
  survey: async (page, { of }) => ended(await survey(page, of)),
};
const IN_SESSION = new Set(["send", "draft", "stop", "answer", "edit-pending", "remove-pending", "retry-pending", "steer-pending", "clear", "load-older", "latest", "notes", "compact", ...manage.IN_SESSION, ...sessions.IN_SESSION]);

// A person puts aside what stands in the composer while they type a command there.
async function command(page, text) {
  const form = composerIn(openPane(page));
  const editor = form === null ? null : find(form, "[role=textbox]");
  const held = editor === null ? "" : editorText(editor);
  const result = await send(page, { text });
  if (held !== "") await draft(page, { text: held });
  return result;
}

// ---- moving around ----

async function open(page, { session }) {
  const { document: doc, realm } = page;
  if (routeRef(page) === session && paneOf(page, session) !== null) return taken;
  const row = () => find(doc, "[data-session-ref] [data-testid=rail-row-title]", (el) => el.closest("[data-session-ref]").getAttribute("data-session-ref") === session);
  if (row() === null && page.mobile && routeRef(page) !== null) await leave(page);
  if (row() !== null) await page.click(row());
  else {
    // A session the list does not show is reached by its address, as from a link or the browser's history.
    page.window.history.pushState(null, "", `/s/${encodeURIComponent(session)}`);
    page.window.dispatchEvent(new events.PopStateEvent("popstate", { state: null }));
    await page.settled();
  }
  return (await realm.until(() => routeRef(page) === session, PATIENCE)) ? taken : refused("the session did not open");
}

// Puts away what covers the open session, as a person would who wants to go on there.
async function uncover(page) {
  const { realm, window } = page;
  if (page.mobile)
    for (const name of pagesShown(window)) {
      if (name === "sessions") await hideSessions(page);
      else if (name.startsWith("overview ")) await hideOverview(page);
    }
  while (addressed(window) !== null && window.history.length > 1) {
    const from = window.location.href;
    window.history.back();
    if (!(await realm.until(() => window.location.href !== from, PATIENCE))) return;
  }
  if (routeRef(page) !== null) await realm.until(() => composerOf(page) !== null, PATIENCE);
}

async function leave(page) {
  const { document: doc, realm, window } = page;
  if (routeRef(page) === null && addressed(window) === null) return refused("no session is open");
  const back = find(doc, "[data-testid=topbar] button", (el) => /^back$/i.test(labelOf(el)));
  if (back !== null) await page.click(back);
  else {
    if (window.history.length < 2) return refused("there is nothing to go back to");
    window.history.back();
  }
  const from = window.location.href;
  await realm.until(() => window.location.href !== from || routeRef(page) === null, PATIENCE);
  return taken;
}

// ---- the open session ----

// Writes the shared note in place of what it says, and leaves the field.
// With `again` it is the text that could not be saved, and only then.
async function notes(page, { text, again = false }) {
  const reason = await visit(page, "session notes");
  if (reason !== null) return refused(reason);
  if (again && find(page.document, "[data-testid=shared-notes-error]") === null) return refused("no note failed to be saved");
  const field = find(page.document, "[data-testid=shared-notes-editor] textarea");
  if (field === null) return refused("the note cannot be written");
  if (again) {
    field.focus();
    await page.settled();
  } else await page.type(field, text);
  field.blur();
  await page.settled();
  return taken;
}

async function stop(page, { session }) {
  if (session !== undefined && session !== routeRef(page)) return sessions.stopListed(page, { session });
  const pane = openPane(page);
  const shown = () => (pane === null ? null : find(pane, "[data-testid=composer-stop]"));
  if (shown() !== null) {
    // Stop stays disabled for a moment where Send just stood, against a second click meant for Send.
    await page.realm.until(() => shown() === null || enabled(shown()), PATIENCE);
    if (shown() === null) return refused("nothing is running any more");
    if (!enabled(shown())) return refused("Stop is disabled");
    await page.click(shown());
    return taken;
  }
  return pane === null ? refused("no session is open") : menu(page, routeRef(page), "Stop");
}

async function loadOlder(page) {
  const pane = openPane(page);
  const list = pane === null ? null : find(pane, "[data-testid=transcript-virtual-list]");
  if (list === null) return refused("no transcript");
  const retry = find(pane, "[data-testid=load-older-retry]");
  if (retry !== null && enabled(retry)) {
    await page.click(retry);
    return taken;
  }
  const port = findAll(list, "div").find((el) => el._isPort()) ?? null;
  if (port === null) return refused("no transcript");
  // One long answer can be many screens high, and only the top asks for more.
  for (let i = 0; i < 100; i++) {
    port.dispatchEvent(new events.WheelEvent("wheel", { bubbles: true, cancelable: true, deltaY: -2000 }));
    port.scrollTop = Math.max(0, port.scrollTop - port.clientHeight * 3);
    await page.settled();
    if (port.scrollTop === 0) return taken;
  }
  return { taken: true, more: true };
}

// ---- questions ----

// `answers` is a list in question order, or an object by question key or header. Each entry is an option label, a
// list of labels, or { text } for a free answer.
async function answer(page, { answers }) {
  const pane = openPane(page);
  if (pane !== null && find(pane, "[data-ask-batch]") === null) await latest(page);
  const batch = pane === null ? null : find(pane, "[data-ask-batch]");
  if (batch === null) return refused("no question is pending");
  const { questions } = propsAbove(batch, (p) => p.batch?.questions !== undefined).batch;
  for (let i = 0; i < questions.length; i++) {
    const question = questions[i];
    const wanted = Array.isArray(answers) ? answers[i] : (answers?.[question.key] ?? answers?.[question.header]);
    if (wanted === undefined || wanted === null) continue;
    if (questions.length > 1) await page.click(findAll(batch, "[role=tab]")[i] ?? null);
    const card = find(batch, "[data-ask-question]", (el) => el.getAttribute("data-ask-key") === question.key);
    if (card === null) return refused("the question is not on screen");
    const choices = findAll(card, "input[type=radio], input[type=checkbox]");
    const nameOf = (el) => (el.closest("label") ?? el.parentElement).textContent.trim();
    if (typeof wanted === "object" && !Array.isArray(wanted)) {
      if (choices.length > 0 && !choices.at(-1).checked) await page.click(choices.at(-1));
      const field = find(card, "[data-ask-free-input]");
      if (field === null || !(await page.type(field, wanted.text ?? ""))) return refused("the answer is read-only");
      continue;
    }
    for (const label of [].concat(wanted)) {
      const choice = choices.find((el) => nameOf(el).startsWith(label));
      if (choice === undefined) return refused(`no option ${label}`);
      if (!enabled(choice)) return refused("the question is read-only");
      if (!choice.checked) await page.click(choice);
    }
  }
  const open = () => batch.isConnected && propsAbove(batch, (p) => p.batch?.questions !== undefined)?.batch.sending !== true;
  const primary = () => findAll(batch, "button").at(-1) ?? null;
  // The one button walks to the next unanswered question, or sends when there is none.
  const count = find(batch, "[data-testid=ask-dock-count]");
  if (count.getAttribute("data-answered") !== count.getAttribute("data-total")) return refused(`${count.getAttribute("data-answered")} of ${count.getAttribute("data-total")} questions answered`);
  if (primary() === null || !enabled(primary())) return refused("Send answers is disabled");
  await page.click(primary());
  return open() ? refused("the answers were not sent") : taken;
}

// ---- menus and rows ----

async function pendingAction(page, key, label, then) {
  const pane = openPane(page);
  if (pane !== null && pendingRow(pane, key) === null) await latest(page);
  const row = pane === null ? null : pendingRow(pane, key);
  if (row === null) return refused("no such pending row");
  const control = button(row, label);
  if (control === null) return refused("the row does not offer it");
  if (!enabled(control)) return refused("the control is disabled");
  await page.click(control);
  return then === undefined ? taken : then();
}

// Goes back to the end of the conversation with the button that a reader who left it is offered. It stops first at a
// turn that failed or an agent that waits.
async function latest(page) {
  const offer = () => {
    const pane = openPane(page);
    return pane === null ? null : find(pane, "[data-testid=new-content-pill]");
  };
  for (let presses = 0; offer() !== null; presses++) {
    if (presses === 5) return refused("the end does not come");
    const kind = offer().getAttribute("data-kind");
    await page.click(offer());
    await page.realm.until(() => offer()?.getAttribute("data-kind") !== kind, 1000);
  }
  return taken;
}

// Any other visible control, by test id or accessible name. With `strip` it is the one in the status strip over the page,
// whose words a form or a message may have on a control of its own.
async function press(page, { testid, label, strip }) {
  const root = strip ? find(page.document, "[role=status][data-reason]") : page.document;
  const el = root === null ? null : testid === undefined ? button(root, label) : find(root, `[data-testid="${testid}"]`);
  if (el === null) return refused("no such control");
  if (!enabled(el)) return refused("the control is disabled");
  await page.click(el);
  return taken;
}

// ---- starting a session ----

// How long a person waits for a form that says it is still working out its defaults, over a slow line.
const SETTLING = 30_000;

const cardOf = (doc) => find(doc, "[data-testid=spawn-prompt-card]");

// Opens the new-session form, and answers why it cannot.
async function toForm(page) {
  const { document: doc, realm } = page;
  if (cardOf(doc) !== null) return null;
  if (!(await page.click(button(doc, /^new session$/i)))) return "no New session control";
  return (await realm.until(() => cardOf(doc) !== null, PATIENCE)) ? null : "the new-session form did not appear";
}

// Without a text it presses Start for what the form already holds.
async function start(page, { text, images = [], host, cwd, model }) {
  const { document: doc, realm } = page;
  // The form of a session that is still starting closes when the answer comes, whatever was typed into it since.
  const starting = () => propsAbove(cardOf(doc), (p) => p.draft?.fields !== undefined && p.draft?.busyRef !== undefined)?.draft.busyRef.current === true;
  const busy = () => cardOf(doc) !== null && starting();
  if (busy() && (text === undefined || !(await realm.until(() => !busy(), SETTLING)))) return refused("abandoned");
  const opens = cardOf(doc) === null;
  const closed = await toForm(page);
  if (closed !== null) return refused(closed);
  // It opens with what an earlier start left there, and nobody types over that unseen.
  if (opens && text !== undefined && !["", text].includes(editorText(find(cardOf(doc), "[role=textbox]")))) return refused("the form holds an earlier message");
  if (host !== undefined) {
    const reason = await chooseHost(page, host);
    if (reason !== null) return refused(reason);
  }
  const machine = () => find(doc, "[data-testid=spawn-host-summary]")?.textContent;
  const chosen = machine();
  if (cwd !== undefined) {
    const shown = find(doc, "[data-testid=spawn-cwd-value]")?.getAttribute("title") ?? "";
    if (shown !== cwd) {
      const reason = await chooseDirectory(page, cwd);
      if (reason !== null) return refused(reason);
    }
  }
  // The form settles what the directory implies (access, default model) before a person reads and submits it.
  const resolving = () => find(doc, "[data-testid=spawn-effective-access]")?.getAttribute("data-state") === "pending";
  await realm.until(() => !resolving(), SETTLING);
  if (model !== undefined || find(doc, "[data-testid=spawn-model-slot]")?.getAttribute("data-state") === "required") {
    const reason = await manage.chooseModel(page, find(doc, "[data-testid=spawn-model-trigger]"), model);
    if (reason !== null) return refused(reason);
  }
  if (cardOf(doc) === null) return refused("the new-session form went away");
  if (images.length > 0) {
    const input = doc.querySelector("[data-pane-scaffold=spawn] input[type=file]");
    if (input === null) return refused("no attachment control");
    await page.files(input, images);
  }
  if (text !== undefined && !(await page.type(find(cardOf(doc), "[role=textbox]"), text))) return refused("the prompt is read-only");
  const submit = () => find(doc, "[data-testid=spawn-submit]");
  await realm.until(() => submit() === null || enabled(submit()), PATIENCE);
  if (submit() === null || !enabled(submit())) return refused(find(doc, "[data-testid=spawn-start-reason]")?.textContent ?? "Start is disabled");
  // The form turns to the hub's own machine when the chosen one goes offline. Nobody presses Start for that unseen.
  if (host !== undefined && machine() !== chosen) return refused("the form has turned to another machine");
  await page.click(submit());
  return taken;
}

// The form offers a host only while the hub knows more than its own machine, whose id is local.
async function chooseHost(page, host) {
  const { document: doc, realm } = page;
  const summary = find(doc, "[data-testid=spawn-host-summary]")?.closest("summary") ?? null;
  if (summary === null) return host === "local" ? null : "no host control";
  await page.click(summary);
  const list = () => find(doc, "[aria-label='Host options']");
  if (!(await realm.until(() => list() !== null, PATIENCE))) return "the hosts did not appear";
  const offer = () => propsAbove(list(), (p) => p.options !== undefined && p.onConnect !== undefined);
  await realm.until(() => list() === null || offer().options.some((option) => option.id === host && option.online), PATIENCE);
  if (list() === null) return "the hosts went away";
  const { options, value } = offer();
  const at = options.findIndex((option) => option.id === host);
  if (at < 0 || !options[at].online || value === host) {
    await page.click(summary);
    return value === host ? null : at < 0 ? "the host is not offered" : "the host is offline";
  }
  await page.click(find(findAll(list(), "li")[at], "button"));
  return null;
}

async function chooseDirectory(page, cwd) {
  const { document: doc, realm } = page;
  if (!(await page.click(find(doc, "[data-testid=spawn-cwd-trigger]") ?? find(doc, "[data-label='Working directory']")))) return "no directory control";
  const path = () => find(doc, "input[aria-label=Path]");
  if (!(await realm.until(() => path() !== null, PATIENCE))) return "the directory picker did not appear";
  const use = () => button(doc, "Use this folder");
  const usable = () => use() !== null && enabled(use());
  // The picker begins anew, at another folder, when the form learns that the machine does not have the one it held.
  for (let tries = 0; path()?.value !== cwd || !usable(); tries++) {
    if (tries === 3 || path() === null) return "the directory was refused";
    await page.type(path(), cwd);
    await page.click(button(doc, "Go"));
    if (!(await realm.until(usable, PATIENCE))) return "the directory was refused";
  }
  await page.click(use());
  return null;
}
