// Everything a person could read on the phone, for comparing two clients. The survey goes through the screens with the
// app's own controls and reads the elements it rendered; nothing is recomputed. See "Screen" in ../PROTOCOL.md.

import { changes, Survey } from "../lib/survey.mjs";
import { button, enabled, find, findAll, labelOf, modals, propsAbove, screens, testId, textOf, walk } from "./screen.mjs";
import { isRow, transcript } from "./view.mjs";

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

function clocks(el, text) {
  if (el.type === "Pressable") text = text.replace(SINCE, ", <ago>").replace(AGENT, "$1<elapsed>");
  // What counts as unread starts with this phone's first launch.
  if (isRow(el) || idOf(el) === "idle-fold") text = text.replace(/, unread(?: sessions inside)?(?=,|$)/, "");
  return text.replace(AGO, "<ago>").replace(RUNNING, "$1<elapsed>");
}

const squeeze = (text) => text.replace(/[\s​]+/g, " ").trim();
const letters = (text) => text.replace(/[^\p{L}\p{N}]+/gu, "").toLowerCase();
const says = (text, part) => letters(text).includes(letters(part));

const DRAWN = new Set(["Text", "Markdown", "Image", "TextInput", "Switch", "ActivityIndicator", "Header", "WebView", "CameraView"]);

// One line per text, field, picture and control below `root`, in the order they are drawn.
export function lines(root, skip = () => false) {
  const out = [];
  const visit = (el, said, place) => {
    // Notices go away by themselves.
    if (el.tag === "TEXT" || el.isHidden || idOf(el).startsWith("toast:") || skip(el)) return;
    const { props } = el;
    const label = props.accessibilityLabel;
    if (props.testID === "composer-card") place = "composer";
    else if (isRow(el)) place = "row";
    const speaks = DRAWN.has(el.type) || label !== undefined || props.accessibilityState !== undefined || typeof props.onPress === "function";
    if (speaks) {
      const text = squeeze(el.type === "Text" || el.type === "Markdown" ? textOf(el) : "");
      if (DRAFT[place]?.test(label ?? text)) return;
      // What a control says about itself its own texts need not say again.
      const line = text !== "" && label === undefined && says(said, text) ? null : lineOf(el, text, place);
      if (line !== null) out.push(line);
      if (label !== undefined) said = `${said} ${label}`;
      if (el.type === "Text" || el.type === "Markdown") return;
    }
    for (const child of el.children ?? []) visit(child, said, place);
  };
  visit(root, "", null);
  return out;
}
// A draft is this phone's: its pictures and their marks in the composer, and the tag on its session's row.
const DRAFT = { composer: /^(?:(?:Remove image|Image) \d+: |\[image \d+\]$)/, row: /^Draft$/ };

function lineOf(el, text, place) {
  const { props, type } = el;
  // Whether there is something to send depends on the draft.
  const state = stateOf(props).filter((word) => word !== "disabled" || place !== "composer");
  const parts = [];
  const label = props.accessibilityLabel;
  if (label !== undefined && squeeze(label) !== text) parts.push(`(${clocks(el, squeeze(label))})`);
  if (type === "Header") parts.push(squeeze(props.title));
  if (type === "TextInput") parts.push(`= ${props.testID === "composer-message" ? "" : squeeze(props.value ?? props.input?.text ?? "")}`.trim());
  if (type === "Switch") parts.push(props.value ? "= on" : "= off");
  if (text !== "") parts.push(clocks(el, text));
  if (parts.length === 0 && state.length === 0 && (type === "Text" || type === "Pressable" || type === "View")) return null;
  const name = props.testID ?? props.accessibilityRole ?? type.toLowerCase();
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
  constructor(phone, of) {
    super(
      phone.realm,
      of,
      () => (phone.screen === null ? [] : findAll(phone.screen, loading)),
      (el) => lines(el).join(" ") || idOf(el) || el.type,
    );
    this.phone = phone;
  }
  // Opens everything closed below `root()` and scrolls its lists to their ends, and answers with a function that puts
  // it back.
  async unfold(root, skip = () => false) {
    const { phone } = this;
    const tried = new Set();
    const opened = [];
    const from = new Map();
    for (let round = 0; round < ROUNDS; round++) {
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
      const next = [...walk(at, (el) => !skip(el))].filter((el) => !tried.has(el) && closed(el));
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

// `open` opens a session from the list. Answers with what is in the way, or null.
export async function survey(phone, of, open) {
  if (phone.realm.timersHeld) return "the app is not on screen";
  const s = new PhoneSurvey(phone, of);
  try {
    await s.rest();
    const name = phone.route?.name;
    if (name !== "Sessions" && name !== "Conversation") return "neither the session list nor a session is on screen";
    if (modals(phone.container).length > 0) return "a menu is open";
    const row = name === "Conversation" ? phone.route.params.ref : null;
    const standing = front(phone);
    if (row === null) await list(s);
    else await session(s);
    if (s.wants("corrected")) s.regions.corrected = changes(standing, front(phone));
    if (row !== null) {
      if (!s.wants("sessions") && !s.wants("settings")) return s.end();
      await phone.back();
      await s.rest();
      await list(s);
    }
    if (s.wants("settings")) await hub(s);
    if (row !== null) {
      await open(row);
      await s.rest();
    }
    return s.end();
  } finally {
    s.end();
  }
}

// The screen in front, without the messages and the composer, whose controls come and go with its focus.
const front = ({ screen }) => lines(screen, (el) => el === transcript(screen) || idOf(el) === "composer-card");
async function list(s) {
  const { phone } = s;
  if (s.wants("sessions")) await s.read("sessions", () => (phone.route?.name === "Sessions" ? phone.screen : null));
}

async function session(s) {
  const { phone, regions } = s;
  const at = () => (phone.route?.name === "Conversation" ? phone.screen : null);
  const isTranscript = (el) => el === transcript(at());
  if (s.wants("session")) {
    // The composer shows its controls once it is touched.
    const field = find(at(), testId("composer-message"))?.props.input;
    const focused = field !== undefined && phone.device.focused === field;
    field?.focus();
    await phone.settled();
    await s.read("session", at, isTranscript);
    if (!focused) field?.blur();
    await phone.settled();
  }
  if (s.wants("transcript")) await messages(s, at);
  const items = await menu(s, at);
  if (items !== null) {
    if (s.wants("session menu")) regions["session menu"] = items.lines;
    for (const label of items.pages) {
      const region = `overview ${label.toLowerCase().replace(/ & /g, " and ")}`;
      if (!s.wants(region)) continue;
      const el = await choose(phone, at, label);
      if (el !== null) await s.page(region, el);
    }
  }
}

// What the session's menu offers, and which of its items lead to a page about this session.
const PAGES = new Set(["Files", "Agents", "Jobs", "Tasks", "Notes & links", "Session info"]);
const nameOf = (el) => labelOf(el).split(",")[0];
async function menu(s, at) {
  const { phone } = s;
  if (!(await phone.press(button(at(), "Session actions")))) return null;
  const open = modals(phone.container).at(-1) ?? null;
  if (open === null) return null;
  const pages = findAll(open, (el) => el.type === "Pressable" && enabled(el) && PAGES.has(nameOf(el))).map(nameOf);
  const level = find(open, (el) => el.props.accessibilityState?.selected === true);
  const said = lines(open, (el) => propsAbove(el, (p) => p.level !== undefined) !== null);
  await phone.back();
  return { lines: said, pages, level: level === null ? null : nameOf(level) };
}
async function choose(phone, at, label) {
  if (!(await phone.press(button(at(), "Session actions")))) return null;
  const open = modals(phone.container).at(-1) ?? null;
  return open === null ? null : find(open, (el) => el.type === "Pressable" && nameOf(el) === label);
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
  regions.transcript = lines(list());
  const more = find(list(), (el) => el.type === "Pressable" && /^\d+ more queued$/.test(labelOf(el)));
  if (more !== null) await s.page("transcript waiting", more);
  const items = await menu(s, at);
  if (items?.level !== null && items !== null) {
    await phone.press(await choose(phone, at, "Full"));
    await s.rest();
    await s.read("transcript full", list);
    await phone.press(await choose(phone, at, items.level));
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
async function hub(s) {
  const { phone } = s;
  const control = find(phone.screen, (el) => propsAbove(el, (p) => p.hubName !== undefined && p.onOpen !== undefined) !== null && el.type === "Pressable");
  if (control === null) return;
  await s.page("settings hub", control, async (home) => {
    for (const label of findAll(home(), leading).map(nameOf)) {
      const region = `settings ${label.toLowerCase()}`;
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
