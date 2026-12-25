// Everything a person could read on the phone, for comparing two clients. The survey goes through the screens with the
// app's own controls and reads the elements it rendered; nothing is recomputed. See "Screen" in ../PROTOCOL.md.

import { changes, outdated, Survey } from "../lib/survey.mjs";
import { describe } from "../lib/pictures.mjs";
import { button, enabled, find, findAll, labelOf, modals, propsAbove, screens, testId, textOf } from "./screen.mjs";
import { isOwn, isRow, moreQueued, transcript, waiting } from "./view.mjs";

// ---- reading ----

const idOf = (el) => (typeof el.props.testID === "string" ? el.props.testID : "");

// Clocks that run on this phone. No element carries the moment they count from.
const SHORT = String.raw`\d+(?:ms|[smhd])(?: ?\d+[smh])?`;
const SPOKEN = String.raw`\d+ (?:second|minute|hour|day)s?(?:,? \d+ (?:second|minute|hour)s?)?`;
const AGO = new RegExp(`\\b(?:just now|(?:${SHORT}|${SPOKEN}) ago)\\b`, "g");
const RUNNING = new RegExp(`\\b((?:Working|Quiet|running|no updates for)(?:,| ·)? )(?:${SHORT}|${SPOKEN})`, "gi");
// How long ago a list's row last changed or ended, which closes what the row says of itself.
const SINCE = new RegExp(`, (?:now|${SPOKEN})$`);

// How long an agent has been running, or how long ago it ended, on its row in the transcript.
const AGENT = new RegExp(`(, (?:running|done|failed|stopped) · )${SHORT}(?=,|$)`);
const AGENT_STATE = new RegExp(`^((?:running|done|failed|stopped) · )${SHORT}$`);
const BARE = new RegExp(`^(?:now|${SHORT})$`);

function clocks(el, text) {
  // That it was this phone which asked an agent to stop is known to this phone alone.
  if (el.type === "Pressable") text = text.replace(SINCE, ", <ago>").replace(AGENT, "$1<elapsed>").replace(/(, Stopped) at your request(?=,|$)/, "$1");
  if (el.type === "Text" && BARE.test(text)) return "<ago>";
  if (idOf(el) === "subagent-row-state") text = text.replace(AGENT_STATE, "$1<elapsed>");
  // What counts as unread starts with this phone's first launch.
  if (isRow(el) || idOf(el) === "idle-fold") text = text.replace(/, unread(?: sessions inside)?(?=,|$)/, "");
  return text.replace(AGO, "<ago>").replace(RUNNING, "$1<elapsed>");
}

const squeeze = (text) => text.replace(/[\s​]+/g, " ").trim();
const letters = (text) => text.replace(/[^\p{L}\p{N}]+/gu, "").toLowerCase();
// How long ago, in short, inside a control that says it in words.
const BARE = new RegExp(`^(?:now|${SHORT})$`);
// It says "2 minutes ago" there and "2m ago" here.
const words = (text) => letters(text.replace(AGO, "ago"));
const says = (text, part) => words(text).includes(words(part)) || (text.includes("<ago>") && BARE.test(part));

const isToast = (el) =>
  idOf(el).startsWith("toast:") || (el.props.pointerEvents === "box-none" && propsAbove(el, (p) => p.toast?.text !== undefined && typeof p.dismiss === "function") !== null);

const DRAWN = new Set(["Text", "Markdown", "Image", "TextInput", "Switch", "ActivityIndicator", "Header", "WebView", "CameraView"]);

// One line per text, field, picture and control below `root`, in the order they are drawn.
export function lines(root, skip = () => false) {
  const out = [];
  const visit = (el, said, place) => {
    // Notices go away by themselves.
    if (el.tag === "TEXT" || el.isHidden || isToast(el) || skip(el)) return;
    if (idOf(el).startsWith("ghost:") && isOwn(propsAbove(el, (p) => p.ghost !== undefined).ghost)) return;
    const { props } = el;
    const label = props.accessibilityLabel;
    if (props.testID === "composer-card") place = "composer";
    else if (props.testID === "question-dock") place = "question";
    else if (isRow(el)) place = "row";
    const speaks = DRAWN.has(el.type) || label !== undefined || props.accessibilityState !== undefined || typeof props.onPress === "function";
    if (speaks) {
      const text = squeeze(el.type === "Text" || el.type === "Markdown" ? textOf(el) : "");
      if (DRAFT[place]?.test(label ?? text)) return;
      // What a control says about itself its own texts need not say again, though it may spell a time in full.
      const line = text !== "" && label === undefined && says(said, clocks(el, text)) ? null : lineOf(el, text, place);
      if (line !== null) out.push(line);
      if (label !== undefined) said = `${said} ${clocks(el, squeeze(label))}`;
      if (el.type === "Text" || el.type === "Markdown") return;
    }
    for (const child of el.children ?? []) visit(child, said, place);
  };
  visit(root, "", null);
  return out;
}
// A draft is this phone's: its pictures and their marks in the composer, and the tag on its session's row.
const DRAFT = { composer: /^(?:(?:Remove image|Image) \d+: |\[image \d+\]$)/, row: /^Draft$/ };

// Nothing of the note waits to be saved; whether this phone has just saved it is known to it alone.
const AT_REST = /^note-status:(?:saved|wakesAgent|tellsAgent)$/;

function lineOf(el, text, place) {
  const { props, type } = el;
  if (AT_REST.test(idOf(el))) return "note-status";
  // Whether there is something to send depends on the draft.
  // A choice in an open question is this phone's until its answer is taken.
  const own = { composer: ["disabled"], question: ["disabled", "checked", "unchecked"] }[place] ?? [];
  const state = stateOf(props).filter((word) => !own.includes(word));
  const parts = [];
  const label = props.accessibilityLabel;
  if (label !== undefined && squeeze(label) !== text) parts.push(`(${clocks(el, squeeze(label))})`);
  if (type === "Header") parts.push(squeeze(props.title));
  if (type === "TextInput") parts.push(`= ${props.testID === "composer-message" ? "" : squeeze(props.value ?? props.input?.text ?? "")}`.trim());
  if (type === "Image" && props.source?.uri !== undefined) parts.push(describe(props.view.picture));
  if (type === "Switch") parts.push(props.value ? "= on" : "= off");
  if (text !== "") parts.push(clocks(el, text));
  if (parts.length === 0 && state.length === 0 && (type === "Text" || type === "Pressable" || type === "View")) return null;
  const name = place === "question" && idOf(el).startsWith("question-primary:") ? "question-primary" : (props.testID ?? props.accessibilityRole ?? type.toLowerCase());
  return `${name}${state.length > 0 ? `[${state.join(" ")}]` : ""} ${parts.join(" ")}`.trimEnd();
}

function stateOf({ accessibilityState = {}, accessibilityValue, disabled }) {
  const { checked, selected, busy } = accessibilityState;
  const out = [];
  if (checked !== undefined) out.push(checked === true ? "checked" : checked === "mixed" ? "mixed" : "unchecked");
  if (selected === true) out.push("selected");
  if (busy === true) out.push("busy");
  if (disabled === true || accessibilityState.disabled === true) out.push("disabled");
  if (accessibilityValue?.text !== undefined) out.push(accessibilityValue.text);
  return out;
}

// ---- walking through the app ----

const ROUNDS = 12;

const LOADING = /skeleton|-loading$|^folder-status:loading/;
const loading = (el) => el.type === "ActivityIndicator" || LOADING.test(idOf(el)) || el.props.accessibilityState?.busy === true;
// Everything that opens, and everything that brings more.
const closed = (el) =>
  el.type === "Pressable" && enabled(el) && (el.props.accessibilityState?.expanded === false || /^(Expand|Load more|Show all|Show \d+ more|\d+ more(?! queued))\b/.test(labelOf(el)));
const isList = (el) => el.type === "FlatList" || el.type === "SectionList" || el.type === "ScrollView";

class PhoneSurvey extends Survey {
  constructor(phone, of, limit) {
    super(
      phone.realm,
      of,
      () => (phone.screen === null ? [] : findAll(phone.screen, loading)),
      (el) => lines(el).join(" ") || idOf(el) || el.type,
      limit,
    );
    this.phone = phone;
  }
  // Opens everything closed below `root()` and scrolls its lists to their ends, and answers with a function that puts
  // it back.
  async unfold(root, skip = () => false, rounds = ROUNDS) {
    const { phone } = this;
    const tried = new Set();
    const opened = [];
    const from = new Map();
    for (let round = 0; round < rounds; round++) {
      const at = root();
      if (at === null) break;
      let grew = false;
      for (const list of findAll(at, isList)) {
        const { scroller } = list.props;
        if (skip(list) || scroller === undefined || scroller.offset >= scroller.end) continue;
        if (!from.has(scroller)) from.set(scroller, scroller.offset);
        phone.device.event(() => scroller.drag(scroller.end));
        grew = true;
      }
      const next = findAll(at, (el) => !tried.has(el) && closed(el), (el) => !skip(el));
      if (next.length === 0 && !grew) break;
      for (const el of next) {
        tried.add(el);
        if (here(root(), el) && (await phone.press(el)) && el.props.accessibilityState?.expanded !== undefined) opened.push(el);
      }
      await this.rest();
    }
    return async () => {
      for (const el of opened.reverse()) if (here(root(), el) && el.props.accessibilityState?.expanded === true) await phone.press(el);
      for (const [scroller, offset] of from) phone.device.event(() => scroller.moveTo(offset));
      await phone.settled();
    };
  }
  // Reads `root()` with everything in it open.
  async read(region, root, skip) {
    this.place = region;
    const close = await this.unfold(root, skip);
    const at = root();
    if (at !== null) this.regions[region] = lines(at, skip);
    await close();
  }
  // Presses `el`, reads the page it leads to, goes on with `then` there, and comes back.
  async page(region, el, then) {
    const { phone } = this;
    const from = phone.route?.key;
    if (!(await phone.press(el)) || phone.route?.key === from) return;
    await this.rest(region);
    const key = phone.route.key;
    const root = () => (phone.route?.key === key ? phone.screen : null);
    if (this.wants(region)) await this.read(region, root);
    await then?.(root);
    while (phone.route !== null && phone.route.key !== from) if (!(await phone.back())) break;
    await this.rest();
  }
}
const here = (root, el) => root !== null && find(root, (at) => at === el) !== null;

// ---- pages a person opens and leaves open ----

// The front screens that are such pages, by route, named like the regions a survey reads them as.
const ROUTES = {
  Activity: ({ kind }) => `overview ${kind}`,
  TasksSheet: () => "overview tasks",
  FilesSheet: () => "overview files",
  NotesSheet: () => "overview notes and links",
  SessionInfoSheet: () => "overview session info",
  HubHome: () => "settings hub",
  Hosts: () => "settings hosts",
  Providers: () => "settings providers",
  Plugins: () => "settings plugins",
  KeybindingPreferences: () => "settings web keyboard shortcuts",
  LaunchSettings: () => "settings launch defaults",
  HubSettings: () => "settings hub settings",
};
export const PAGES = ["sessions", ...["agents", "jobs"].map((kind) => ROUTES.Activity({ kind })), ...Object.keys(ROUTES).slice(1).map((route) => ROUTES[route]())];
export const pageShown = ({ route }) => (route === null ? null : (ROUTES[route.name]?.(route.params ?? {}) ?? null));
const isShown = (phone, name) => (name === "sessions" ? phone.route?.name === "Sessions" : pageShown(phone) === name);

// Goes back until the conversation or the Board shows.
async function putAway(phone, board = false) {
  for (let i = 0; phone.route !== null && phone.route.name !== "Sessions" && (board || phone.route.name !== "Conversation"); i++) if (i > 8 || !(await phone.back())) return false;
  return phone.route !== null;
}
async function bring(phone, name) {
  if (isShown(phone, name)) return true;
  if (!(await putAway(phone, !name.startsWith("overview ")))) return false;
  if (name.startsWith("overview ")) {
    if (phone.route.name !== "Conversation") return false;
    if (!(await phone.press(await choose(phone, () => phone.screen, (label) => overviewOf(label) === name)))) return false;
  } else if (name !== "sessions") {
    await phone.press(hubControl(phone));
    await phone.settled();
    if (name !== "settings hub") await phone.press(find(phone.screen, (el) => leading(el) && settingOf(nameOf(el)) === name));
  }
  return phone.until(() => isShown(phone, name), PATIENCE);
}
// How long a person waits for a page to appear.
const PATIENCE = 5000;

// Opens the page called `name`, brings `more` times more of it on screen, and leaves it open. Answers with what is in
// the way, or null.
export async function visit(phone, name, more = 0) {
  if (!PAGES.includes(name)) return `no page is called ${name}`;
  const { realm } = phone;
  const s = new PhoneSurvey(phone, undefined, 1);
  const ref = phone.route?.name === "Conversation" ? phone.route.params.ref : (realm.visited?.ref ?? null);
  try {
    if (!(await bring(phone, name))) return `${name} did not open`;
    realm.visited = { name, more, ref };
    if (more > 0) {
      await s.rest(name);
      await s.unfold(() => (isShown(phone, name) ? phone.screen : null), undefined, more);
    }
    return null;
  } finally {
    s.close();
  }
}
// Puts away a page that a visit left open, and goes back to the session that was open then. An action that another one
// interrupted can have left a page open too.
export async function endVisit(phone, open) {
  const { visited } = phone.realm;
  const ref = visited !== undefined && visited !== null && isShown(phone, visited.name) ? visited.ref : null;
  if (ref === null && pageShown(phone) === null) return;
  phone.realm.visited = null;
  if ((await putAway(phone)) && phone.route.name === "Sessions" && ref !== null) await open(ref);
}

// ---- the survey ----

// `open` opens a session from the list. Answers with what is in the way, or null.
export async function survey(phone, of, open) {
  if (phone.realm.timersHeld) return "the app is not on screen";
  const s = new PhoneSurvey(phone, of);
  try {
    await s.rest();
    const left = pageShown(phone);
    const was = left === null ? null : lines(phone.screen);
    if (left !== null) {
      if (s.wants("page")) s.regions[`page ${left}`] = was;
      if (s.stays) return s.end();
      await putAway(phone);
      await s.rest();
    }
    const name = phone.route?.name;
    if (name !== "Sessions" && name !== "Conversation") return "neither the session list nor a session is on screen";
    if (modals(phone.container).length > 0) return "a menu is open";
    const row = name === "Conversation" ? phone.route.params.ref : null;
    const standing = front(phone);
    if (row === null) await list(s);
    else await session(s);
    const found = changes(standing, front(phone));
    if (row !== null && (s.wants("sessions") || s.wants("settings"))) {
      await phone.back();
      await s.rest();
      await list(s);
    }
    if (s.wants("settings")) await hub(s);
    if (row !== null) {
      await open(row);
      await s.rest();
    }
    if (left !== null) {
      await bring(phone, left);
      await s.rest();
      // What more of a page was brought on screen is folded again when the page is opened anew.
      const { visited } = phone.realm;
      found.push(...(visited?.name === left && visited.more > 0 ? outdated(was, s.regions[left]) : changes(was, lines(phone.screen))));
    }
    if (s.wants("corrected")) s.regions.corrected = found;
    return s.end();
  } finally {
    s.end();
  }
}

// The screen in front, without the messages and the composer, whose controls come and go with its focus, as the offer
// of the next session does.
const front = ({ screen }) => lines(screen, (el) => el === transcript(screen) || idOf(el) === "composer-card" || isPill(el) || isNext(el));
const isNext = (el) => el.type === "Pressable" && /^Next, /.test(labelOf(el));
// The count of what came while this phone showed an older place.
const isPill = (el) => el.type === "Pressable" && propsAbove(el, (p) => Object.keys(p).sort().join() === "count,onPress") !== null;
async function list(s) {
  const { phone } = s;
  if (s.wants("sessions")) await s.read("sessions", () => (phone.route?.name === "Sessions" ? phone.screen : null));
}

async function session(s) {
  const { phone, regions } = s;
  const at = () => (phone.route?.name === "Conversation" ? phone.screen : null);
  if (s.wants("session")) {
    // The composer shows its controls once it is touched.
    const field = find(at(), testId("composer-message"))?.props.input;
    const focused = field !== undefined && phone.device.focused === field;
    field?.focus();
    await phone.settled();
    // What Send does depends on whether a message of this very phone waits, even one that its session has accepted
    // without running it, and on a command in the field.
    const command = field?.text.startsWith("/") ?? false;
    const holds = waiting(at()).some(({ ghost }) => ghost.origin.kind !== "queue");
    const isSend = (el) => el.type === "Pressable" && propsAbove(el, (p) => p.sendLabel !== undefined)?.sendLabel === labelOf(el);
    await s.read("session", at, (el) => el === transcript(at()) || isPill(el) || isSend(el));
    const sends = find(at(), isSend);
    regions["session send"] = holds || command || sends === null ? null : [labelOf(sends)];
    if (!focused) field?.blur();
    await phone.settled();
  }
  if (s.wants("transcript")) await messages(s, at);
  const items = await menu(s, at);
  if (items !== null) {
    if (s.wants("session menu")) regions["session menu"] = items.lines;
    for (const label of items.pages) {
      const region = overviewOf(label);
      if (!s.wants(region)) continue;
      const el = await choose(phone, at, (name) => name === label);
      if (el !== null) await s.page(region, el);
    }
  }
}

// What the session's menu offers, and which of its items lead to a page about this session.
const nameOf = (el) => labelOf(el).split(",")[0];
const overviewOf = (label) => `overview ${label.toLowerCase().replace(/ & /g, " and ")}`;
const settingOf = (label) => `settings ${label.toLowerCase()}`;
async function menu(s, at) {
  const { phone } = s;
  if (!(await phone.press(button(at(), "Session actions")))) return null;
  const open = modals(phone.container).at(-1) ?? null;
  if (open === null) return null;
  const pages = findAll(open, (el) => el.type === "Pressable" && enabled(el) && PAGES.includes(overviewOf(nameOf(el)))).map(nameOf);
  const level = find(open, (el) => el.props.accessibilityState?.selected === true);
  const said = lines(open, (el) => propsAbove(el, (p) => p.level !== undefined) !== null);
  await phone.back();
  return { lines: said, pages, level: level === null ? null : nameOf(level) };
}
async function choose(phone, at, named) {
  if (!(await phone.press(button(at(), "Session actions")))) return null;
  const open = modals(phone.container).at(-1) ?? null;
  if (open === null) return null;
  const item = find(open, (el) => el.type === "Pressable" && enabled(el) && named(nameOf(el)));
  if (item === null) await phone.back();
  return item;
}

// The messages at the level of detail the session stands at, then at the fullest with every row open.
async function messages(s, at) {
  const { phone, regions } = s;
  const list = () => (at() === null ? null : transcript(at()));
  if (list() === null) return;
  const { scroller } = list().props;
  const from = scroller.offset;
  const atEnd = from >= scroller.end;
  for (let height = -1; height !== scroller.content; ) {
    height = scroller.content;
    phone.device.event(() => scroller.drag(0));
    await s.rest();
  }
  // The list draws the first waiting messages and only counts the others, which have a page of their own.
  const more = moreQueued(at());
  const isMore = (el) => el === moreQueued(at());
  regions.transcript = lines(list(), isMore);
  if (more !== null) await s.page("transcript waiting", more);
  if (waiting(at()).some(({ ghost }) => isOwn(ghost))) regions["transcript waiting"] = null;
  const items = await menu(s, at);
  if (items?.level !== null && items !== null) {
    await phone.press(await choose(phone, at, (name) => name === "Full"));
    await s.rest();
    await s.read("transcript full", list, isMore);
    await phone.press(await choose(phone, at, (name) => name === items.level));
  }
  phone.device.event(() => (atEnd ? scroller.scrollToEnd() : scroller.moveTo(from)));
  await s.rest();
}

// These hold the phone's own choices and the hubs it knows.
const OWN = new Set(["Display", "In-app alerts", "Hubs"]);
// Pages whose rows lead to a page about one host or one provider.
const LISTS = new Set(["Hosts", "Providers"]);
const isView = (el) => el.props.accessibilityRole === "radio" && el.props.accessibilityState?.checked === false;
const leading = (el) => el.type === "Pressable" && enabled(el) && propsAbove(el, (p) => p.chevron === true && typeof p.onPress === "function") !== null;
const hubControl = (phone) => find(phone.screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.hubName !== undefined && p.onOpen !== undefined) !== null);
async function hub(s) {
  const { phone } = s;
  const control = hubControl(phone);
  if (control === null) return;
  await s.page("settings hub", control, async (home) => {
    for (const label of findAll(home(), leading).map(nameOf)) {
      const region = settingOf(label);
      if (OWN.has(label) || !s.wants(region)) continue;
      await s.page(region, find(home(), (el) => leading(el) && nameOf(el) === label), async (list) => {
        for (const view of findAll(list(), isView).map(labelOf)) {
          await phone.press(find(list(), (el) => isView(el) && labelOf(el) === view));
          await s.rest();
          await s.read(`${region} ${view}`, list);
        }
        if (!LISTS.has(label)) return;
        for (const name of findAll(list(), leading).map(nameOf)) await s.page(`${region} ${name}`, find(list(), (el) => leading(el) && nameOf(el) === name));
      });
    }
  });
}

// What the last survey collected; before the first one, only what the app shows as it stands.
export const screen = (realm) => realm.surveyed ?? { page: realm.device.root === null ? [] : screens(realm.device.root).flatMap((el) => lines(el)) };
