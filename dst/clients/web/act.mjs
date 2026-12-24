// User-level actions, performed on the rendered controls. See "User actions" in ../PROTOCOL.md.

import * as events from "../lib/events.mjs";
import { button, editorText, enabled, find, findAll, labelOf, Page, propsAbove } from "./page.mjs";
import { survey } from "./screen.mjs";
import { toastsOf } from "./view.mjs";

// How long a person waits for a screen to become usable before giving up, in virtual time.
const PATIENCE = 5000;

const taken = Object.freeze({ taken: true });
const refused = (reason) => ({ taken: false, reason });

export async function act(realm, action) {
  const page = new Page(realm);
  const run = ACTIONS[action.do];
  if (run === undefined) return refused(`unknown action ${action.do}`);
  return run(page, action);
}

const ACTIONS = {
  start,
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
  rename: (page, { session, title }) => rename(page, session, title),
  archive: (page, { session }) => menu(page, session, /^(Archive|Unarchive)$/),
  clear: (page) => send(page, { text: "/clear" }),
  "load-older": loadOlder,
  press,
  survey: async (page, { of }) => {
    const reason = await survey(page, of);
    return reason === null ? taken : refused(reason);
  },
};

// ---- moving around ----

const routeRef = (page) => {
  const m = /^\/(?:s|thread)\/([^/]+)$/.exec(page.window.location.pathname);
  return m === null ? null : decodeURIComponent(m[1]);
};
const paneOf = (page, ref) => find(page.document, "[data-pane-scaffold-root]", (el) => el.getAttribute("data-pane-scaffold-root") === `session:${ref}`);
const openPane = (page) => {
  const ref = routeRef(page);
  return ref === null ? null : paneOf(page, ref);
};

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

async function leave(page) {
  const { document: doc, realm, window } = page;
  if (routeRef(page) === null) return refused("no session is open");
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

function composerOf(page) {
  const pane = openPane(page);
  return pane === null ? null : find(pane, "[data-testid=composer-form]");
}

async function compose(page, text, images) {
  const form = composerOf(page);
  if (form === null) return openPane(page) === null ? "no session is open" : "no composer";
  const editor = find(form, "[role=textbox]");
  if (editor === null) return "the composer is hidden";
  if (images !== undefined && images.length > 0) {
    const input = form.querySelector("input[type=file]");
    if (input === null) return "no attachment control";
    await page.files(input, images);
  }
  if (text !== undefined) {
    // Attachment markers live in the text; typing goes after them, as with a real caret.
    const ok = images?.length > 0 ? await page.append(editor, text) : await page.type(editor, text);
    if (!ok) return "the composer is read-only";
  }
  return null;
}

async function draft(page, { text, images }) {
  const reason = await compose(page, text, images);
  return reason === null ? taken : refused(reason);
}

async function send(page, { text, images, mode = "auto" }) {
  const reason = await compose(page, text, images);
  if (reason !== null) return refused(reason);
  const form = composerOf(page);
  if (form === null) return refused("the composer closed");
  const control = find(form, mode === "steer" ? "[data-testid=composer-steer]" : "[data-testid=composer-submit]");
  if (control === null) return refused(`no ${mode === "steer" ? "Steer" : "Send"} control`);
  if (!enabled(control)) return refused("the control is disabled");
  const before = new Set(toastsOf(page.document));
  const pressed = editorText(find(form, "[role=textbox]"));
  await page.click(control);
  // The app may decline the press itself: it says why and leaves the text where it was.
  const error = toastsOf(page.document).find((el) => el.getAttribute("data-kind") === "error" && !before.has(el));
  const left = composerOf(page);
  if (error !== undefined && left !== null && editorText(find(left, "[role=textbox]")) === pressed) return refused(error.textContent);
  return taken;
}

async function stop(page) {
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
  const retry = find(pane, "button", (el) => /older|retry/i.test(labelOf(el)) && el.closest("[data-testid=pending-row-stack]") === null);
  if (retry !== null && enabled(retry)) {
    await page.click(retry);
    return taken;
  }
  const port = findAll(list, "div").find((el) => el._isPort()) ?? null;
  if (port === null) return refused("no transcript");
  port.dispatchEvent(new events.WheelEvent("wheel", { bubbles: true, cancelable: true, deltaY: -2000 }));
  port.scrollTop = Math.max(0, port.scrollTop - port.clientHeight * 3);
  await page.settled();
  return port.scrollTop === 0 ? taken : { taken: true, more: true };
}

// ---- questions ----

// `answers` is a list in question order, or an object by question key or header. Each entry is an option label, a
// list of labels, or { text } for a free answer.
async function answer(page, { answers }) {
  const pane = openPane(page);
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
  const stack = pane === null ? null : find(pane, "[data-testid=pending-row-stack]");
  const row = stack === null ? null : [...stack.children].find((li) => propsAbove(li, (p) => p.item !== undefined && p.provisional !== undefined)?.item.id === key);
  if (!row) return refused("no such pending row");
  const control = button(row, label);
  if (control === null) return refused("the row does not offer it");
  if (!enabled(control)) return refused("the control is disabled");
  await page.click(control);
  return then === undefined ? taken : then();
}

async function menu(page, session, label) {
  const { document: doc } = page;
  const trigger = find(doc, "button", (el) => el.querySelector("[data-session-actions-ref]")?.getAttribute("data-session-actions-ref") === session);
  if (trigger === null) return refused("no session menu");
  await page.click(trigger);
  const item = find(doc, "[role=menuitem]", (el) => (label instanceof RegExp ? label.test(labelOf(el)) : labelOf(el) === label));
  if (item === null || !enabled(item)) {
    await page.key(doc.activeElement ?? doc.body, "Escape");
    return refused(item === null ? "the menu does not offer it" : "the menu item is disabled");
  }
  await page.click(item);
  return taken;
}

async function rename(page, session, title) {
  const { document: doc } = page;
  const result = await menu(page, session ?? routeRef(page), "Rename");
  if (!result.taken) return result;
  const dialog = find(doc, "[role=dialog]");
  const input = dialog === null ? null : find(dialog, "input");
  if (input === null) return refused("no name field");
  await page.type(input, title);
  const save = findAll(dialog, "button").find((el) => labelOf(el) === "Rename") ?? null;
  if (save === null || !enabled(save)) return refused("Rename is disabled");
  await page.click(save);
  return taken;
}

// Any other visible control, by test id or accessible name.
async function press(page, { testid, label }) {
  const el = testid === undefined ? button(page.document, label) : find(page.document, `[data-testid="${testid}"]`);
  if (el === null) return refused("no such control");
  if (!enabled(el)) return refused("the control is disabled");
  await page.click(el);
  return taken;
}

// ---- starting a session ----

// Without a text it presses Start for what the form already holds.
async function start(page, { text, images = [], host, cwd, model }) {
  const { document: doc, realm } = page;
  const card = () => find(doc, "[data-testid=spawn-prompt-card]");
  if (card() === null) {
    if (!(await page.click(button(doc, /^new session$/i)))) return refused("no New session control");
    if (!(await realm.until(() => card() !== null, PATIENCE))) return refused("the new-session form did not appear");
  }
  if (host !== undefined) {
    const reason = await chooseHost(page, host);
    if (reason !== null) return refused(reason);
  }
  if (cwd !== undefined) {
    const shown = find(doc, "[data-testid=spawn-cwd-value]")?.getAttribute("title") ?? "";
    if (shown !== cwd) {
      const reason = await chooseDirectory(page, cwd);
      if (reason !== null) return refused(reason);
    }
  }
  // The form settles what the directory implies (access, default model) before a person reads and submits it.
  const resolving = () => find(doc, "[data-testid=spawn-effective-access]")?.getAttribute("data-state") === "pending";
  await realm.until(() => !resolving(), PATIENCE);
  if (model !== undefined || find(doc, "[data-testid=spawn-model-slot]")?.getAttribute("data-state") === "required") {
    const reason = await chooseModel(page, model);
    if (reason !== null) return refused(reason);
  }
  if (images.length > 0) {
    const input = doc.querySelector("[data-pane-scaffold=spawn] input[type=file]");
    if (input === null) return refused("no attachment control");
    await page.files(input, images);
  }
  if (text !== undefined && !(await page.type(find(card(), "[role=textbox]"), text))) return refused("the prompt is read-only");
  const submit = () => find(doc, "[data-testid=spawn-submit]");
  await realm.until(() => submit() === null || enabled(submit()), PATIENCE);
  if (submit() === null || !enabled(submit())) return refused(find(doc, "[data-testid=spawn-start-reason]")?.textContent ?? "Start is disabled");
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
  const { options, value } = propsAbove(list(), (p) => p.options !== undefined && p.onConnect !== undefined);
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
  await page.type(path(), cwd);
  await page.click(button(doc, "Go"));
  const use = () => button(doc, "Use this folder");
  if (!(await realm.until(() => use() !== null && enabled(use()), PATIENCE))) return "the directory was refused";
  await page.click(use());
  return null;
}

async function chooseModel(page, model) {
  const { document: doc, realm } = page;
  if (!(await page.click(find(doc, "[data-testid=spawn-model-trigger]")))) return "no model control";
  // An option's id ends in the provider and the model's own name; the text has the name people read.
  const option = () => find(doc, "[role=option]", (el) => model === undefined || el.id.endsWith(`:${model}`) || el.id.endsWith(`/${model}`));
  if (!(await realm.until(() => option() !== null, PATIENCE))) return "the model is not offered";
  await page.click(option());
  return null;
}
