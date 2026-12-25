// User-level actions, performed on the rendered controls. See "User actions" in ../PROTOCOL.md.

import { batchOf, composerOf, connection, dock, isRow, moreQueued, pane, rowOf, transcript, waiting } from "./view.mjs";
import { draft, send } from "./compose.mjs";
import * as manage from "./manage.mjs";
import { ended, menuOf, open, PATIENCE, refOf, refused, row, session, sessionMenu, taken, toBoard } from "./reach.mjs";
import { button, conversationScreen, enabled, find, findAll, keyAbove, labelOf, modals, Phone, propsAbove, testId, textOf } from "./screen.mjs";
import * as sessions from "./sessions.mjs";
import { endVisit, pageShown, survey, visit } from "./survey.mjs";

export async function act(realm, action) {
  const phone = new Phone(realm);
  const run = ACTIONS[action.do];
  if (run === undefined) return refused(`unknown action ${action.do}`);
  // A dialog covers the app: only its own buttons, or Back, can be pressed.
  if (action.do !== "press" && action.do !== "leave") await phone.clearDialogs();
  if (phone.device.dialogs.length > 0 && action.do !== "press" && action.do !== "leave") return refused(`a dialog is open: ${phone.device.dialogs.at(-1).title}`);
  const inSession = action.do === "visit" ? /^overview /.test(action.page) && pageShown(phone) !== action.page : IN_SESSION.has(action.do);
  if (inSession) await endVisit(phone, (ref) => reopen(phone, ref));
  return run(phone, action);
}

const ACTIONS = {
  start,
  form: async (phone) => ended(await toForm(phone)),
  open,
  leave,
  send: (phone, action) => (action.mode === "steer" ? steer(phone, action) : send(phone, action)),
  draft,
  stop,
  answer,
  "edit-pending": (phone, { key, text }) => ghostAction(phone, key, ["Edit"], async () => (text === undefined ? taken : draft(phone, { text }))),
  "remove-pending": (phone, { key }) => ghostAction(phone, key, ["Cancel", "Remove", "Discard", "Cancel message"]),
  "retry-pending": (phone, { key }) => ghostAction(phone, key, ["Check", "Send now"]),
  "steer-pending": (phone, { key }) => ghostAction(phone, key, ["Steer now"]),
  clear,
  ...manage.ACTIONS,
  ...sessions.ACTIONS,
  "load-older": loadOlder,
  press,
  visit: async (phone, { page, more }) => ended(await visit(phone, page, more)),
  notes,
  latest,
  survey: async (phone, { of }) => ended(await survey(phone, of, (session) => open(phone, { session }))),
};
const IN_SESSION = new Set(["send", "draft", "stop", "answer", "edit-pending", "remove-pending", "retry-pending", "steer-pending", "clear", "load-older", "notes", ...manage.IN_SESSION, ...sessions.IN_SESSION]);

// ---- moving around ----

async function reopen(phone, ref) {
  await open(phone, { session: ref });
  await phone.until(() => session(phone) !== null && !pane(session(phone), phone.realm).loading, PATIENCE);
}

async function leave(phone) {
  // Behind the Board there is only the choice of a hub.
  if (phone.route?.name === "Sessions") return refused("there is nothing to go back to");
  return (await phone.back()) ? taken : refused("a dialog is waiting for an answer");
}

// ---- the open session ----

// The phone has no Steer beside Send: a message is queued and then steered with.
async function steer(phone, { text, images }) {
  const before = new Set(ghosts(phone).map((g) => g.key));
  const result = await send(phone, { text, images });
  if (!result.taken) return result;
  // An earlier message may get another key when the hub takes it, so the text decides too.
  const fresh = () => ghosts(phone).find((g) => !before.has(g.key) && (text === undefined || g.text.trim() === text.trim()) && g.buttons.includes("steerNow"));
  if (!(await phone.until(() => fresh() !== undefined, PATIENCE))) return refused("the queued message offered no Steer");
  return ghostAction(phone, fresh().key, ["Steer now"]);
}

async function stop(phone, { session: ref }) {
  if (ref !== undefined && ref !== refOf(phone)) return menuOf(phone, ref, "Stop");
  const screen = session(phone);
  if (screen === null) return refused("no session is open");
  const { slot, stopping } = composerOf(screen);
  if (slot !== null && stopping) {
    if (!enabled(slot)) return refused("Stop is disabled");
    await phone.press(slot);
    return taken;
  }
  return sessionMenu(phone, "Stop");
}

async function loadOlder(phone) {
  const screen = session(phone);
  const list = screen === null ? null : transcript(screen);
  if (list === null) return refused("no transcript");
  phone.device.event(() => list.props.scroller.drag(0));
  await phone.settled();
  return taken;
}

// Clear is a command that one types. A person who can't send it takes it out of the composer again.
async function clear(phone) {
  const screen = session(phone);
  const text = screen === null ? "" : (pane(screen, phone.realm).draft?.text ?? "");
  const result = await send(phone, { text: "/clear" });
  if ((!result.taken || text !== "") && session(phone) !== null) await draft(phone, { text });
  return result;
}

// ---- questions ----

// `answers` is a list in question order, or an object by question key or header. Each entry is an option label or a
// list of labels, or { text } for an answer in your own words, which the composer sends in place of the whole batch.
async function answer(phone, { answers }) {
  const screen = session(phone);
  if (screen === null) return refused("no session is open");
  if (dock(screen) === null) {
    const folded = find(screen, (el) => el.type === "Pressable" && el.props.accessibilityState?.expanded === false && batchOf(el) !== null);
    if (folded === null) return refused("no question is pending");
    await phone.press(folded);
  }
  const card = () => dock(session(phone));
  if (card() === null) return refused("the question dock did not open");
  const { questions } = batchOf(card());
  const wantedFor = (q, i) => (Array.isArray(answers) ? answers[i] : (answers?.[q.key] ?? answers?.[q.header]));
  const own = questions.map(wantedFor).find((w) => typeof w === "object" && w !== null && !Array.isArray(w));
  if (own !== undefined) {
    const other = button(card(), /^Other answer/);
    if (other === null || !enabled(other)) return refused("the question is read-only");
    await phone.press(other);
    return send(phone, { text: own.text ?? "" });
  }
  for (let i = 0; i < questions.length; i++) {
    const wanted = wantedFor(questions[i], i);
    if (wanted === undefined || wanted === null) continue;
    const at = () => batchOf(card())?.draft.activeIndex;
    while (at() > i) if (!(await phone.press(button(card(), "Previous question")))) return refused("the question is not reachable");
    if (at() !== i) return refused("the question is not on screen");
    for (const label of [].concat(wanted)) {
      const choice = find(card(), (el) => (el.props.accessibilityRole === "radio" || el.props.accessibilityRole === "checkbox") && labelOf(el).replace(/, Recommended$/, "") === label);
      if (choice === null) return refused(`no option ${label}`);
      if (!enabled(choice)) return refused("the question is read-only");
      if (choice.props.accessibilityState.checked !== true) await phone.press(choice);
    }
    const next = find(card(), testId("question-primary:next"));
    if (at() === i && next !== null && i < questions.length - 1) await phone.press(next);
  }
  const primary = card() === null ? null : find(card(), testId("question-primary:send"));
  if (primary === null) return refused("a question is still unanswered");
  if (!enabled(primary)) return refused("Send answers is disabled");
  const { props } = primary;
  await phone.press(primary);
  const left = card() === null ? null : find(card(), testId("question-primary:send"));
  return left !== null && enabled(left) && left.props.accessibilityLabel === props.accessibilityLabel ? refused("the answers were not sent") : taken;
}

// Writes the shared note in place of what it says, and leaves the field.
async function notes(phone, { text }) {
  const reason = await visit(phone, "overview notes and links");
  if (reason !== null) return refused(reason);
  const field = find(phone.screen, (el) => el.type === "TextInput" && el.props.accessibilityLabel === "Your note");
  if (!(await phone.type(field, text))) return refused("the note cannot be written");
  field.props.input.blur();
  await phone.settled();
  return taken;
}

// ---- waiting messages ----

function ghosts(phone) {
  const screen = conversationScreen(phone.container);
  return screen === null ? [] : waiting(screen).map(({ ghost }) => ghost);
}

const bubbleOf = (screen, key) => find(screen, (el) => typeof el.props.testID === "string" && el.props.testID.startsWith("ghost:") && keyAbove(el, (k) => k === `ghost:${key}` || k === key) !== null);
async function ghostAction(phone, key, labels, then) {
  const screen = session(phone);
  if (screen === null) return refused("no session is open");
  const entry = waiting(screen).find(({ ghost }) => ghost.key === key);
  if (entry === undefined) return refused("no such pending row");
  if (entry.drawn) return pressGhost(phone, bubbleOf(screen, key), labels, then);
  // The list only counts it. The row with the count opens all of them.
  const { key: from } = phone.route;
  await phone.press(moreQueued(screen));
  const shown = () => (phone.route.key === from ? null : bubbleOf(phone.screen, key));
  if (!(await phone.until(() => shown() !== null, PATIENCE))) return refused("no such pending row");
  const result = await pressGhost(phone, shown(), labels, async () => {
    // The page may close itself for the composer.
    await phone.settled();
    if (phone.route.key !== from) await phone.back();
    return then === undefined ? taken : then();
  });
  if (!result.taken && phone.route.key !== from) await phone.back();
  return result;
}
// Opens the messages that the list only counts, and says whether they are all there.
async function latest(phone) {
  const screen = session(phone);
  if (screen === null) return refused("no session is open");
  const folded = waiting(screen).filter(({ drawn }) => !drawn).map(({ ghost }) => ghost.key);
  if (folded.length === 0) return taken;
  const { key: from } = phone.route;
  await phone.press(moreQueued(screen));
  const missing = () => (phone.route.key === from ? folded : folded.filter((key) => bubbleOf(phone.screen, key) === null));
  const all = await phone.until(() => missing().length === 0, PATIENCE);
  const n = missing().length;
  if (phone.route.key !== from) await phone.back();
  return all ? taken : refused(`the list counts ${folded.length} more, and ${n} of them are not behind it`);
}
async function pressGhost(phone, bubble, labels, then) {
  const done = () => (then === undefined ? taken : then());
  const direct = find(bubble, (el) => el.type === "Pressable" && labels.includes(labelOf(el)));
  if (direct !== null) {
    if (!enabled(direct)) return refused("the control is disabled");
    await phone.press(direct);
    return done();
  }
  const body = find(bubble, (el) => el.type === "Pressable");
  if (!(await phone.press(body))) return refused("the row does not offer it");
  // Android's menu of the row is an alert whose last button only closes it.
  const label = phone.device.dialogs.at(-1)?.buttons.slice(0, -1).find((b) => labels.includes(b.label))?.label;
  if (label === undefined) {
    await phone.choose("Cancel");
    return refused("the row does not offer it");
  }
  await phone.choose(label);
  return done();
}

// Any other visible control, by test id or accessible name, a dialog's buttons first.
// With `beside` it is the control next to the alert that says so.
async function press(phone, { testid, label, beside }) {
  if (phone.device.dialogs.length > 0) return (await phone.choose(label)) ? taken : refused("the dialog has no such button");
  let root = modals(phone.container).at(-1) ?? phone.screen;
  if (root !== null && beside !== undefined) {
    const says = (el) => el.props?.accessibilityRole === "alert" && labelOf(el).includes(beside);
    root = find(root, (el) => (el.children ?? []).some(says));
  }
  const el = root === null ? null : testid === undefined ? button(root, label) : find(root, testId(testid));
  if (el === null) return refused("no such control");
  if (!enabled(el)) return refused("the control is disabled");
  await phone.press(el);
  return taken;
}

// ---- starting a session ----

const STARTING = 30_000;

const prompt = (phone) => (phone.screen === null ? null : find(phone.screen, testId("session-prompt")));

// Opens the new-session form, and answers why it cannot.
async function toForm(phone) {
  if (prompt(phone) !== null) return null;
  if (!(await toBoard(phone)) || phone.route === null) return "the session list is not on screen";
  // The Board that was only just opened still connects.
  const plus = () => find(phone.screen, testId("new-session"));
  await phone.until(() => plus() !== null && enabled(plus()), PATIENCE);
  const control = plus();
  if (control === null || !enabled(control)) return control === null ? "no New session control" : "New session is disabled";
  await phone.press(control);
  return (await phone.until(() => prompt(phone) !== null, PATIENCE)) ? null : "the new-session form did not appear";
}

// Without a text it presses Start for what the form already holds.
async function start(phone, { text, images = [], host, cwd, model }) {
  // A form that is starting a session already is not free for another one until that has opened or was turned down,
  // and pressing Start again there does nothing.
  const starting = () => prompt(phone) !== null && button(phone.screen, "Starting…") !== null;
  if (starting() && (text === undefined || !(await phone.until(() => !starting(), STARTING)))) return refused("abandoned");
  const opens = prompt(phone) === null;
  const closed = await toForm(phone);
  if (closed !== null) return refused(closed);
  // It opens with what an earlier start left there, and nobody types over that unseen.
  if (opens && text !== undefined && !["", text].includes(prompt(phone).props.value ?? "")) return refused("the form holds an earlier message");
  if (host !== undefined) {
    const reason = await chooseHost(phone, host);
    if (reason !== null) return refused(reason);
  }
  if (cwd !== undefined) {
    const reason = await chooseProject(phone, cwd);
    if (reason !== null) return refused(reason);
  }
  if (model !== undefined) {
    const reason = await chooseModel(phone, model);
    if (reason !== null) return refused(reason);
  }
  if (images.length > 0) {
    phone.device.photos = images;
    if (!(await phone.press(button(phone.screen, "Attach images")))) return refused("no attachment control");
  }
  if (text !== undefined && !(await phone.type(prompt(phone), text, { append: images.length > 0 }))) return refused("the prompt is read-only");
  const control = () => (prompt(phone) === null ? null : button(phone.screen, "Start"));
  await phone.until(() => control() === null || enabled(control()), PATIENCE);
  if (control() === null || !enabled(control())) {
    const why = find(phone.screen, (el) => typeof el.props.testID === "string" && /^start-(block|error)/.test(el.props.testID));
    return refused(why === null ? "Start is disabled" : textOf(why));
  }
  await phone.press(control());
  return taken;
}

// The form names a host only while the hub knows more than its own machine, which heads the list.
async function chooseHost(phone, host) {
  const control = row(phone, "Host");
  if (control === null) return host === "local" ? null : "no Host control";
  await phone.press(control);
  const rows = () => findAll(phone.screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.checked !== undefined && p.label !== undefined) !== null);
  await phone.until(() => rows().length > 0, PATIENCE);
  const choice = (host === "local" ? rows()[0] : rows().find((el) => labelOf(el).split(",")[0] === host)) ?? null;
  if (choice !== null && enabled(choice)) {
    await phone.press(choice);
    return null;
  }
  await phone.back();
  return choice === null ? "the host is not offered" : "the host is offline";
}

// A project is one of the recent ones or a folder reached from the last one's parent or from home.
async function chooseProject(phone, cwd) {
  if (!(await phone.press(row(phone, "Project")))) return "no Project control";
  const recent = find(phone.screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.sub === cwd && p.label !== undefined) !== null);
  if (recent !== null) return (await phone.press(recent)) ? null : "the project cannot be chosen";
  if (!(await phone.press(button(phone.screen, /^Browse folders/)))) return "no folder browser";
  const steps = cwd.split("/").filter(Boolean);
  for (let i = 0; i < 16; i++) {
    const folders = () => findAll(phone.screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.icon === "folder" || p.icon === "arrow.up") !== null);
    await phone.until(() => find(phone.screen, testId("folder-status:loading")) === null, PATIENCE);
    const here = shownFolder(phone);
    if (here === cwd) return (await phone.press(button(phone.screen, "Use this folder"))) ? null : "the folder cannot be used";
    let next;
    if (here === null) {
      // Home is the one folder the page does not name by its path.
      const names = new Set(folders().map(labelOf));
      next = steps.find((step) => names.has(step));
    } else next = cwd.startsWith(here === "/" ? here : `${here}/`) ? steps[here.split("/").filter(Boolean).length] : "Up one folder";
    if (next === undefined || !(await phone.press(row(phone, next)))) return `the folder browser does not reach ${cwd} from ${here ?? "home"} with ${folders().map(labelOf).join(", ")}`;
  }
  return `the folder browser does not reach ${cwd}`;
}
// The folder the browser stands in, which heads its list.
function shownFolder(phone) {
  for (const el of findAll(phone.screen, (e) => e.type === "Text")) {
    const text = textOf(el).trim();
    if (text.startsWith("/")) return text === "/" ? text : text.replace(/\/$/, "");
  }
  return null;
}

async function chooseModel(phone, model) {
  if (!(await phone.press(find(phone.screen, testId("launch-option:model"))))) return "no Model control";
  const option = () => manage.modelRow(phone.screen, model);
  if (!(await phone.until(() => option() !== null, PATIENCE))) return "the model is not offered";
  await phone.press(option());
  if (phone.route?.name === "Model") await phone.back();
  return null;
}
