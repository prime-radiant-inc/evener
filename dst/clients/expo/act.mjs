// User-level actions, performed on the rendered controls. See "User actions" in ../PROTOCOL.md.

import { batchOf, composerOf, connection, dock, isRow, rowOf, transcript } from "./view.mjs";
import { button, conversationScreen, enabled, find, findAll, keyAbove, labelOf, modals, Phone, propsAbove, testId, textOf } from "./screen.mjs";
import { survey } from "./survey.mjs";

// How long a person waits for a screen to become usable before giving up, in virtual time.
const PATIENCE = 5000;

const taken = Object.freeze({ taken: true });
const refused = (reason) => ({ taken: false, reason });

export async function act(realm, action) {
  const phone = new Phone(realm);
  const run = ACTIONS[action.do];
  if (run === undefined) return refused(`unknown action ${action.do}`);
  // A dialog covers the app: only its own buttons, or Back, can be pressed.
  if (phone.device.dialogs.length > 0 && action.do !== "press" && action.do !== "leave") return refused(`a dialog is open: ${phone.device.dialogs.at(-1).title}`);
  return run(phone, action);
}

const ACTIONS = {
  start,
  open,
  leave,
  send,
  draft,
  stop,
  answer,
  "edit-pending": (phone, { key, text }) => ghostAction(phone, key, ["Edit"], async () => (text === undefined ? taken : draft(phone, { text }))),
  "remove-pending": (phone, { key }) => ghostAction(phone, key, ["Cancel", "Remove", "Discard", "Cancel message"]),
  "retry-pending": (phone, { key }) => ghostAction(phone, key, ["Check", "Send now"]),
  "steer-pending": (phone, { key }) => ghostAction(phone, key, ["Steer now"]),
  rename: async () => refused("Android offers no Rename"),
  archive,
  clear: (phone) => send(phone, { text: "/clear" }),
  "load-older": loadOlder,
  press,
  survey: async (phone, { of }) => {
    const reason = await survey(phone, of, (session) => open(phone, { session }));
    return reason === null ? taken : refused(reason);
  },
};

const refOf = (phone) => (phone.route?.name === "Conversation" || phone.route?.name === "Subagent" ? phone.route.params.ref : null);
const session = (phone) => (refOf(phone) === null ? null : phone.screen);

// ---- moving around ----

async function open(phone, { session: ref }) {
  if (refOf(phone) === ref) return taken;
  if (!(await toBoard(phone))) return refused("the session list cannot be reached");
  const row = () => (phone.screen === null ? null : find(phone.screen, (el) => isRow(el) && rowOf(el)?.row.ref === ref));
  if (row() !== null) await phone.press(row());
  else {
    // A session the Board does not show is opened the way an alert or a link to it does.
    if (phone.screen === null) return refused("the app is still loading");
    const { navigation } = phone.screen.props;
    const hubId = connection(phone.container)?.activeProfile?.id;
    if (hubId === undefined) return refused("no hub is chosen");
    navigation.navigate("Conversation", { hubId, ref, title: "" });
    await phone.settled();
  }
  return (await phone.until(() => refOf(phone) === ref, PATIENCE)) ? taken : refused("the session did not open");
}

// Backs out of whatever is in front until the Board shows.
async function toBoard(phone) {
  for (let i = 0; phone.route !== null && phone.route.name !== "Sessions"; i++) {
    if (i > 8 || phone.route.name === "Hubs" || !(await phone.back())) return false;
  }
  return true;
}

async function leave(phone) {
  return (await phone.back()) ? taken : refused("a dialog is waiting for an answer");
}

// ---- the open session ----

const field = (screen) => (screen === null ? null : find(screen, testId("composer-message")));

async function compose(phone, text, images) {
  const screen = session(phone);
  if (screen === null) return "no session is open";
  if (modals(phone.container).length > 0) return "a menu covers the composer";
  if (field(screen) === null) return "no composer";
  if (images !== undefined && images.length > 0) {
    if (!(await phone.press(button(screen, "Add")))) return "no attachment control";
    phone.device.photos = images;
    if (!(await phone.choose("Photo library"))) return "the photo library is not offered";
    await phone.settled();
  }
  if (text !== undefined && !(await phone.type(field(session(phone)), text, { append: images?.length > 0 }))) return "the composer is read-only";
  return null;
}

async function draft(phone, { text, images }) {
  const reason = await compose(phone, text, images);
  return reason === null ? taken : refused(reason);
}

async function send(phone, { text, images, mode = "auto" }) {
  if (mode === "steer") return steer(phone, text, images);
  const reason = await compose(phone, text, images);
  if (reason !== null) return refused(reason);
  const { slot, stopping } = composerOf(session(phone));
  if (slot === null || stopping) return refused("no Send control");
  if (!enabled(slot)) return refused("Send is disabled");
  const before = new Set(complaints(phone));
  const pressed = field(session(phone)).props.value;
  await phone.press(slot);
  // The app may decline the press itself: it says why and leaves the text where it was.
  const why = complaints(phone).find((text) => !before.has(text));
  if (why !== undefined && pressed !== "" && field(session(phone))?.props.value === pressed) return refused(why);
  return taken;
}

const complaints = (phone) => [
  ...findAll(phone.screen, (el) => el.props.accessibilityRole === "alert").map(textOf),
  ...phone.device.dialogs.map((d) => d.title),
];

// The phone has no Steer beside Send: a message is queued and then steered with.
async function steer(phone, text, images) {
  const before = new Set(ghosts(phone).map((g) => g.key));
  const result = await send(phone, { text, images });
  if (!result.taken) return result;
  const fresh = () => ghosts(phone).find((g) => !before.has(g.key) && g.buttons.includes("steerNow"));
  if (!(await phone.until(() => fresh() !== undefined, PATIENCE))) return refused("the queued message offered no Steer");
  return ghostAction(phone, fresh().key, ["Steer now"]);
}

async function stop(phone) {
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

async function sessionMenu(phone, label) {
  if (!(await phone.press(button(session(phone), "Session actions")))) return refused("no session menu");
  const menu = modals(phone.container).at(-1) ?? null;
  const item = menu === null ? null : find(menu, (el) => el.type === "Pressable" && labelOf(el).split(",")[0] === label);
  if (item === null || !enabled(item)) {
    await phone.back();
    return refused(item === null ? "the menu does not offer it" : "the menu item is disabled");
  }
  await phone.press(item);
  return taken;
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

// ---- waiting messages ----

function ghosts(phone) {
  const screen = conversationScreen(phone.container);
  const list = screen === null ? null : transcript(screen);
  return (list?.props.data ?? []).filter((row) => row.kind === "ghost").map((row) => row.ghost);
}

async function ghostAction(phone, key, labels, then) {
  const screen = session(phone);
  const bubble = screen === null ? null : find(screen, (el) => typeof el.props.testID === "string" && el.props.testID.startsWith("ghost:") && keyAbove(el, (k) => k === `ghost:${key}`) !== null);
  if (bubble === null) return refused("no such pending row");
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

// ---- the Board's row menu ----

async function archive(phone, { session: ref }) {
  if (refOf(phone) !== null && (ref === undefined || refOf(phone) === ref)) return sessionMenu(phone, "Archive");
  if (phone.route?.name !== "Sessions") return refused("the session list is not on screen");
  const row = find(phone.screen, (el) => isRow(el) && rowOf(el)?.row.ref === ref);
  if (row === null) return refused("the list does not show the session");
  if (!(await phone.press(row, "onLongPress"))) return refused("the row has no menu");
  const item = button(phone.screen, /^(Archive|Unarchive)$/);
  if (item === null || !enabled(item)) {
    await phone.back();
    return refused("the menu does not offer it");
  }
  await phone.press(item);
  return taken;
}

// Any other visible control, by test id or accessible name, a dialog's buttons first.
async function press(phone, { testid, label }) {
  if (phone.device.dialogs.length > 0) return (await phone.choose(label)) ? taken : refused("the dialog has no such button");
  const root = modals(phone.container).at(-1) ?? phone.screen;
  const el = root === null ? null : testid === undefined ? button(root, label) : find(root, testId(testid));
  if (el === null) return refused("no such control");
  if (!enabled(el)) return refused("the control is disabled");
  await phone.press(el);
  return taken;
}

// ---- starting a session ----

const prompt = (phone) => (phone.screen === null ? null : find(phone.screen, testId("session-prompt")));
const row = (phone, label) => find(phone.screen, (el) => el.type === "Pressable" && labelOf(el).split(",")[0] === label);

// Without a text it presses Start for what the form already holds.
async function start(phone, { text, images = [], host, cwd, model }) {
  if (prompt(phone) === null) {
    if (!(await toBoard(phone)) || phone.route === null) return refused("the session list is not on screen");
    const control = find(phone.screen, testId("new-session"));
    if (control === null || !enabled(control)) return refused(control === null ? "no New session control" : "New session is disabled");
    await phone.press(control);
    if (!(await phone.until(() => prompt(phone) !== null, PATIENCE))) return refused("the new-session form did not appear");
  }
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
    if (next === undefined || !(await phone.press(row(phone, next)))) return `the folder browser does not reach ${cwd}`;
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
  const named = ({ provider, model: id }) => model === `${provider}/${id}` || model === id;
  const option = () => find(phone.screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.entry?.model !== undefined && named(p.entry.model)) !== null);
  if (!(await phone.until(() => option() !== null, PATIENCE))) return "the model is not offered";
  await phone.press(option());
  if (phone.route?.name === "Model") await phone.back();
  return null;
}
