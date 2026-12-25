// Everything a person could read on the page, as lines of text by region. See "Screen" in ../PROTOCOL.md.
//
// `survey` walks through the page as a person would, opening what is closed, and puts it back. It reads what already
// stands on the page before it opens anything, since opening a panel makes the client ask the hub again.

import * as events from "../lib/events.mjs";
import { describe } from "../lib/pictures.mjs";
import { changes, outdated, reopened, Survey } from "../lib/survey.mjs";
import { button, find, findAll, hidden, propsAbove, visible } from "./page.mjs";

// ---- reading ----

const INLINE = new Set("a abbr b bdi br code del em i ins kbd label mark q s samp small span strong sub sup time u var wbr".split(" "));
const SILENT = new Set(["script", "style", "template", "noscript", "option"]);
// What an element says about its state besides its text.
const STATE = [
  ["aria-checked", "checked"],
  ["aria-pressed", "pressed"],
  ["aria-selected", "selected"],
  ["aria-current", "current"],
  ["aria-busy", "busy"],
  ["aria-invalid", "invalid"],
  ...["state", "status", "status-kind", "kind", "tone", "attention", "unread", "host-online", "refresh-state", "runtime-state", "credential-state", "oauth-state", "mcp-status", "connection", "reason", "failed", "shadowed", "struck"].map((name) => [`data-${name}`, name]),
];
// Clocks that run on this device, where no <time> carries the moment itself.
const AGO = /^(?:now|\d+[a-z]{1,2} ago)$/;
const RUNNING = /\b(quiet|running|up|held|retires in|next ~|(?:hub|finishes|turn|ends) ·)(\s?)\d+[smhd](?:\d+[sm])?|\b\d+[smhd](?:\d+[sm])? ago\b|\bnow \d+:\d+\b/gi;

// How long ago a message was sent stands beside it while it is pending, only on the device that sent it: the hub does
// not tell the others.
const SENT = /\s*·\s*(?:held )?\d+[smhd](?:\d+[sm])?\s*$/;

const elapsed = (found, word, space) => (word !== undefined ? `${word}${space}<elapsed>` : /^now/i.test(found) ? "<now>" : "<ago>");

const squeeze = (text) => text.replace(/\s+/g, " ").trim();
const wordless = (text) => !/[\p{L}\p{N}\p{S}]/u.test(text);
const startsLine = (el) => !INLINE.has(el.localName) || el.hasAttribute("role") || el.hasAttribute("data-testid");

// The states of a waiting message that only the browser it was written in shows.
const UNSENT = new Set(["waiting", "blocked", "canceled", "refused", "refused-stop", "control-failure", "orphaned"]);

// What this device alone knows: messages and presses that only this browser still holds, the unread divider, a draft's
// images, whether its note was just saved, how far back it has read, notices that go away by themselves, and
// announcements for screen readers, which tell what just happened and are not seen.
const DEVICE = new Set(["attachment-tile", "composer-unbacked-image", "shared-notes-saved", "shared-notes-idle-wake"]);
function own(el) {
  const testid = el.getAttribute("data-testid") ?? "";
  if (UNSENT.has(el.getAttribute("data-kind")) && el.parentElement?.getAttribute("data-testid") === "pending-row-stack") return true;
  if (testid === "load-older-row" && el.getAttribute("data-state") !== "failed") return true;
  if (el.hasAttribute("data-seen-divider") || DEVICE.has(testid) || el.getAttribute("aria-label") === "Notifications") return true;
  return el.getAttribute("role") === "status" && (el.getAttribute("aria-atomic") === "true" || /announcements?$/.test(testid));
}

export function lines(root, skip = () => false) {
  const out = [];
  let open = null;
  const end = () => {
    if (open === null) return;
    const { el, first, text } = open;
    open = null;
    const line = first ? whole(el, squeeze(text)) : wordless(text) ? null : `${nameOf(el)} ${clocks(el, squeeze(text))}`;
    if (line !== null) out.push(line);
  };
  const say = (owner, text) => {
    if (open === null || open.el !== owner) {
      if (text.trim() === "") return;
      end();
      open = { el: owner, first: false, text: "" };
    }
    open.text += text;
  };
  const walk = (el, owner) => {
    if (SILENT.has(el.localName) || hidden(el) || own(el) || skip(el)) return;
    if (el.localName === "time") return say(owner, `<${el.getAttribute("datetime")}>`);
    const starts = startsLine(el);
    if (starts) {
      end();
      open = { el, first: true, text: "" };
      if (el.localName === "img") open.text = describe(el._picture);
      if (el.localName === "img" || el.localName === "textarea" || el.getAttribute("role") === "textbox") return end();
      owner = el;
    }
    let word = false;
    for (let n = el.firstChild; n !== null; n = n.nextSibling) {
      if (n.nodeType === 3) say(owner, n.data);
      else if (n.nodeType === 1) {
        // Two neighbours stand apart on the page.
        if (!startsLine(n) && word && open?.el === owner) open.text += " ";
        walk(n, owner);
      }
      word = n.nodeType === 1;
    }
    if (starts) end();
  };
  if (visible(root)) walk(root, root);
  end();
  return out;
}

const nameOf = (el) => el.getAttribute("data-testid") ?? el.getAttribute("role") ?? el.localName;

function whole(el, text) {
  const said = clocks(el, text);
  const state = [];
  for (const [attribute, name] of STATE) {
    const value = el.getAttribute(attribute);
    if (value === null || value === "false" || value === "") continue;
    state.push(value === "true" ? name : `${name}=${value}`);
  }
  if (el.getAttribute("aria-checked") === "false") state.push("unchecked");
  const sending = el.getAttribute("data-testid") === "composer-submit";
  if ((el.disabled || el.getAttribute("aria-disabled") === "true") && !sending) state.push("disabled");
  const more = [];
  const label = el.getAttribute("aria-label") ?? el.getAttribute("alt");
  if (label !== null && !same(label, text)) more.push(`(${squeeze(label).replace(RUNNING, elapsed)})`);
  const title = el.getAttribute("title");
  if (title !== null && !same(title, text) && title !== label && !AGO.test(text)) more.push(`{${squeeze(title)}}`);
  const value = field(el);
  if (value !== null) more.push(value);
  if (said === "" && more.length === 0 && (state.length === 0 || wordless(state.join("")))) return null;
  return [`${nameOf(el)}${state.length > 0 ? `[${state.join(" ")}]` : ""}`, ...more, said].filter(Boolean).join(" ");
}
const letters = (text) => text.replace(/[^\p{L}\p{N}]+/gu, "").toLowerCase();
const same = (a, b) => letters(b).includes(letters(a));

function clocks(el, text) {
  if (AGO.test(text) || el.getAttribute("data-testid") === "rail-row-time") return el.getAttribute("title") === null ? "<ago>" : `<${el.getAttribute("title")}>`;
  if (SENT.test(text) && el.closest("[data-testid=pending-row-stack]") !== null) return text.replace(SENT, "");
  if (el.getAttribute("data-testid") === "subagent-stats" && el.getAttribute("data-kind") === "running") text = text.replace(/\d+[smhd](?:\d+[smh])?$/, "<elapsed>");
  return text.replace(RUNNING, elapsed);
}

function field(el) {
  switch (el.localName) {
    case "select":
      return `= ${[...el.querySelectorAll("option")].map((o) => (o.selected ? `*${squeeze(o.textContent)}*` : squeeze(o.textContent))).join(" | ")}`;
    case "textarea":
      return `= ${squeeze(el.value)}`;
    case "input":
      return el.type === "checkbox" || el.type === "radio" ? (el.checked ? "= on" : "= off") : `= ${squeeze(el.value)}`;
    default:
      return null;
  }
}

// ---- walking through the page ----

const ROUNDS = 12;

const CLOSED = "[aria-expanded=false]:not([aria-haspopup]):not([data-activity-tab]):not([role=combobox]), summary, [data-testid=rail-row-overflow], [data-testid=next-needs-you-load-more], [data-testid=load-older-retry]";
const LOADING = "[aria-busy=true], [data-testid=loader-grid], [data-testid=skeleton-line]";
// The same grid stands beside the thought of a running turn, which may take as long as it likes.
const isThought = (el) => el.getAttribute("data-testid") === "loader-grid" && el.closest("[data-index]") !== null && find(el.ownerDocument, "[data-testid=composer-stop]") !== null;
const loading = (doc) => findAll(doc, LOADING, (el) => !isThought(el) && el.previousElementSibling?.getAttribute("data-testid") !== "skeleton-line");
const saying = (el) => lines(el.closest("[role=status], [role=alert]") ?? el.parentElement).join(" ").slice(0, 200) || nameOf(el);

const within = (el, root, test) => {
  for (let n = el; n !== null && n !== root; n = n.parentElement) if (test(n)) return true;
  return false;
};

class WebSurvey extends Survey {
  constructor(page, of, limit) {
    super(page.realm, of, () => this.waiting(), saying, limit);
    this.page = page;
    this.waitingAt = -1;
  }
  // Asked again whenever the page is idle, so it looks again only at a page that changed.
  waiting() {
    const { document } = this.page;
    if (this.waitingAt !== document._version) {
      this.shown = loading(document);
      this.waitingAt = document._version;
    }
    return this.shown;
  }
  // Opens everything closed below `root()`, and answers with a function that closes it again.
  async unfold(root, skip = () => false, rounds = ROUNDS) {
    const tried = new WeakSet();
    const opened = [];
    for (let round = 0; round < rounds; round++) {
      const at = root();
      if (at === null) break;
      const closed = findAll(at, CLOSED, (el) => !tried.has(el) && !(el.localName === "summary" && el.parentElement.open) && !within(el, at, skip));
      if (closed.length === 0) break;
      // The page draws what all of them change at once.
      for (const el of closed) {
        tried.add(el);
        this.toggle(el);
      }
      opened.push(...closed);
      await this.rest();
    }
    const isOpen = (el) => el.isConnected && (el.localName === "summary" ? el.parentElement.open : el.getAttribute("aria-expanded") === "true");
    return async () => {
      if (opened.length === 0) return;
      for (const el of opened.reverse()) if (isOpen(el)) this.toggle(el);
      await this.page.settled();
      // One that decides by what it last drew loses all but the last of several changes.
      for (const el of opened) {
        if (!isOpen(el)) continue;
        this.toggle(el);
        await this.page.settled();
      }
    };
  }
  toggle(el) {
    const row = el.getAttribute("role") === "treeitem";
    const chevron = row ? find(el, "[data-testid=rail-chevron]") : null;
    if (row && chevron === null) this.page.stroke(el, el.getAttribute("aria-expanded") === "true" ? "ArrowLeft" : "ArrowRight");
    else this.page.press(chevron ?? el);
  }
  // Goes to another page, to come back from it in the end.
  async move(path) {
    this.home ??= this.page.window.history.length - 1;
    go(this.page, path);
    await this.rest();
  }
  // Reads `root()` with everything in it open.
  async read(region, root, skip) {
    this.place = region;
    const close = await this.unfold(root, skip);
    const at = root();
    if (at !== null) this.regions[region] = lines(at, skip);
    await close();
  }
}

// ---- pages a person opens and leaves open ----

// Named like the regions a survey reads them as.
export const PAGES = [
  "sessions",
  "session notes",
  "schedules",
  ...["about", "links", "agents", "jobs", "watches", "tasks"].map((tab) => `overview ${tab}`),
  ...["transcript", "credentials", "agents", "external-harnesses", "agents-md", "launch-evener", "plugins-manager", "skills", "mcp", "hub", "hosts"].map((section) => `settings ${section}`),
];
// How long a person waits for a page to appear.
const PATIENCE = 5000;

export const isNarrow = (window) => window.innerWidth < 900;
const railOf = (doc) => find(doc, "[data-testid=rail]");
export const panelOf = (doc) => find(doc, "[data-testid=activity-sidebar]");
const tabName = (tab) => /-tab-(\w+)$/.exec(tab.id)[1];
const notesPanelOf = (doc) => find(doc, "[data-testid=top-notes-panel]");
const notesOf = (doc) => find(doc, "[data-testid=top-notes-expanded-content]");
// The page the address names, in the place of the conversation or in a pane of its own beside it.
export const addressed = ({ location }) => /^\/(schedules$|settings\/([\w-]+)$)/.exec(location.pathname)?.[1].replace("/", " ") ?? null;

// The pages that stand open now. The list of sessions is one only where it covers the conversation.
export function pagesShown(window) {
  const { document: doc } = window;
  const out = [];
  const front = addressed(window);
  if (front !== null) out.push(front);
  if (isNarrow(window) && window.location.pathname !== "/" && railOf(doc) !== null) out.push("sessions");
  const panel = panelOf(doc);
  const tab = panel === null ? null : find(panel, "[role=tab][aria-selected=true]");
  if (tab !== null) out.push(`overview ${tabName(tab)}`);
  if (notesOf(doc) !== null) out.push("session notes");
  return out;
}
function rootOf(page, name) {
  const { document: doc, window } = page;
  if (name === "sessions") return railOf(doc);
  if (!pagesShown(window).includes(name)) return null;
  if (name === "session notes") return notesOf(doc);
  return name === addressed(window) ? front(page) : find(panelOf(doc), "[role=tabpanel]");
}
const isNav = (el) => el.localName === "nav";
const read = (page, name) => lines(rootOf(page, name), isNav);
// How many parts of the page called `name` are folded.
const folded = (page, name) => {
  const root = rootOf(page, name);
  return root === null ? 0 : findAll(root, "details", (el) => !el.open).length;
};

// Opens the page called `name`, brings `more` times more of it on screen, and leaves it open. Answers with what is in
// the way, or null.
export async function visit(page, name, more = 0) {
  if (!PAGES.includes(name)) return `no page is called ${name}`;
  const s = new WebSurvey(page, undefined, 1);
  try {
    if (!(await bring(page, name))) return `${name} did not open`;
    page.realm.visited = { name, more };
    if (more > 0) {
      await s.rest(name);
      await s.unfold(() => rootOf(page, name), isNav, more);
    }
    return null;
  } finally {
    s.close();
  }
}
async function bring(page, name) {
  const { document: doc } = page;
  if (rootOf(page, name) !== null) return true;
  if (name === "sessions") await page.click(showsRail(doc));
  else if (name === "session notes") {
    if (notesPanelOf(doc) === null) return false;
    await page.click(find(notesPanelOf(doc), "summary"));
  } else if (name.startsWith("overview ")) {
    if (!(await showOverview(page))) return false;
    await page.click(find(panelOf(doc), "[role=tab]", (tab) => `overview ${tabName(tab)}` === name));
  } else go(page, `/${name.replace(" ", "/")}`);
  return page.realm.until(() => rootOf(page, name) !== null, PATIENCE);
}
// Opens the page of the Overview called `name` for as long as `then` takes, and leaves the Overview as it was. Answers with
// what `then` does, or null when the page did not open.
export async function beside(page, name, then) {
  const before = pagesShown(page.window).find((p) => p.startsWith("overview "));
  if (!(await bring(page, name))) return null;
  const result = await then();
  if (before === undefined) await hideOverview(page);
  else if (before !== name) await bring(page, before);
  return result;
}
// Shows the list of sessions for as long as `then` takes. A wide page always shows it. Answers with what `then` does, or
// null when the list did not open.
export async function besideList(page, then) {
  if (!page.mobile || rootOf(page, "sessions") !== null) return then();
  if (!(await bring(page, "sessions"))) return null;
  const result = await then();
  await hideSessions(page);
  return result;
}
// Follows a link of the app to `path`.
function go(page, path) {
  page.window.history.pushState(null, "", path);
  page.window.dispatchEvent(new events.PopStateEvent("popstate", { state: null }));
}
const showsRail = (doc) => button(doc, /^(Sessions$|Show sidebar)/);
async function showOverview(page) {
  return panelOf(page.document) !== null || page.click(button(page.document, /^(Show )?Overview$/));
}
export const hideSessions = (page) => page.click(button(page.document, /^Hide (Sessions|sidebar)$/));
export const hideOverview = (page) => page.click(button(panelOf(page.document), "Hide Overview"));

// ---- the survey ----

export async function survey(page, of) {
  const { document: doc, realm, window } = page;
  if (doc.hidden) return "the page is not on screen";
  const s = new WebSurvey(page, of);
  const pane = () => find(doc, "[data-pane-scaffold-root]", (el) => el.getAttribute("data-pane-scaffold-root").startsWith("session:"));
  try {
    // A card about a session shows while the pointer or the focus is on its row.
    page.point(null);
    if (railOf(doc)?.contains(doc.activeElement)) doc.activeElement.blur();
    await s.rest();
    const left = pagesShown(window).map((name) => ({ name, was: read(page, name), shut: folded(page, name) }));
    if (s.wants("page")) for (const { name, was } of left) s.regions[`page ${name}`] = was;
    if (s.stays) return s.end();
    if (left.some(({ name }) => name === "sessions")) await hideSessions(page);
    // Beside a page of its own the conversation is not the active pane, which the list and the controls show.
    const editor = pane() === null ? null : find(pane(), "[data-testid=composer-form] [role=textbox]");
    if (left.length > 0 && editor !== null) {
      await page.click(editor);
      editor.blur();
      await s.rest();
    }
    const rest = () => standing(doc, [notesPanelOf(doc), ...left.map(({ name }) => rootOf(page, name))]);
    const early = rest();
    if (s.wants("sessions")) await sessions(s);
    if (pane() !== null) await session(s, pane);
    const found = corrected(early, rest());
    if (s.wants("schedules")) {
      await s.move("/schedules");
      await s.read("schedules", () => front(page));
    }
    if (s.wants("settings")) await settings(s);
    // Every page above was pushed on top of the one it started on.
    if (s.home !== undefined) {
      window.history.go(s.home - (window.history.length - 1));
      await realm.until(() => true);
    }
    await s.rest();
    for (const { name, was, shut } of left) {
      await bring(page, name);
      await s.rest();
      // What more of a page was brought on screen is folded again when the page is opened anew.
      const fewer = realm.visited?.name === name && realm.visited.more > 0;
      found.push(...(fewer ? outdated(was, s.regions[name]) : reopened(was, read(page, name), s.regions[name], [shut, folded(page, name)])));
    }
    if (s.wants("corrected")) s.regions.corrected = found;
  } finally {
    s.end();
  }
  return s.end();
}

async function sessions(s) {
  const { page } = s;
  const doc = page.document;
  const rail = () => railOf(doc);
  const show = rail() === null ? showsRail(doc) : null;
  if (show !== null) {
    await page.click(show);
    await s.rest();
  }
  await s.read("sessions", rail, (el) => el.getAttribute("role") === "separator");
  if (show !== null) await hideSessions(page);
  await s.rest();
}

// What stands on the page while everything stays as it is.
// A card that a row shows for as long as it has the pointer or the focus is no part of a page.
const standing = (doc, but) => lines(doc.body, (el) => but.includes(el) || el.getAttribute("role") === "tooltip" || isRow(el) || isCount(el) || isJump(el) || el.getAttribute("role") === "tab");
// Opening something makes the client ask the hub, and the answer can put right what the page showed wrongly until then.
// The regions would hide that, so the lines that went and came are a region of their own.
function corrected(early, late) {
  // The list learns which sessions are archived when a project is opened.
  return changes(early, late).filter((line) => !/^now button Archived sessions/.test(line));
}

// The offer to scroll down to the latest message.
const isJump = (el) => el.getAttribute("data-testid") === "new-content-pill";
const isUnseenFailure = (el) => isJump(el) && el.getAttribute("data-kind") === "failed-turn";
const isRow = (el) => el.hasAttribute("data-index");
const isCount = (el) => el.hasAttribute("data-activity-tab");
const UNKNOWN = "—";

async function session(s, pane) {
  const { page, regions } = s;
  const counts = () => findAll(pane(), "[data-activity-tab]").map((el) => ({ tab: el.getAttribute("data-activity-tab"), text: lines(el).join(" ") }));
  const first = counts();
  if (s.wants("session")) {
    const skip = (el) => isRow(el) || isCount(el);
    const close = await s.unfold(pane, (el) => skip(el) || el === notesPanelOf(page.document));
    // On the phone the header is the app's top bar, and the composer shows its controls once it is touched.
    const bar = find(page.document, "[data-testid=topbar]");
    const editor = find(pane(), "[data-testid=composer-form] [role=textbox]");
    if (editor !== null) await page.click(editor);
    // At the end of the transcript there is nothing left to jump to, but a failure further up that this page's user
    // has not seen yet.
    const back = await toEnd(s, pane);
    regions.session = [...(bar === null ? [] : lines(bar)), ...lines(pane(), (el) => skip(el) || isUnseenFailure(el))];
    await back();
    editor?.blur();
    await close();
    await s.rest();
  }
  // Any press beside the notes closes them.
  if (s.wants("session notes") && notesPanelOf(page.document) !== null) {
    const wasOpen = notesOf(page.document) !== null;
    await bring(page, "session notes");
    await s.rest("session notes");
    await s.read("session notes", () => notesOf(page.document));
    if (!wasOpen) await page.click(find(notesPanelOf(page.document), "summary"));
  }
  if (s.wants("transcript")) await transcript(s, pane);
  // A count the client had no reason to ask for yet is not known until its tab is opened.
  const unknown = s.wants("session counts") ? first.filter(({ text }) => text.includes(UNKNOWN)).map(({ tab }) => tab) : [];
  if (s.wants("overview") || unknown.length > 0) await overview(s, unknown);
  if (first.length > 0 && s.wants("session counts")) {
    const last = new Map(counts().map(({ tab, text }) => [tab, text]));
    regions["session counts"] = first.map(({ tab, text }) => (unknown.includes(tab) ? last.get(tab) : text));
  }
  if (s.wants("session menu")) await menu(s, pane);
}

async function menu(s, pane) {
  const { page, regions } = s;
  const trigger = button(pane(), "Session actions");
  if (trigger === null) return;
  await page.click(trigger);
  await s.rest();
  const open = find(page.document, "[role=menu]");
  if (open === null) return;
  regions["session menu"] = lines(open);
  await page.key(open, "Escape");
  await s.rest();
}

async function overview(s, unknown) {
  const { page } = s;
  const doc = page.document;
  const panel = () => panelOf(doc);
  const wasOpen = panel() !== null;
  if (!wasOpen) {
    if (!(await showOverview(page))) return;
    await s.rest();
  }
  const tabs = () => findAll(panel(), "[role=tab]");
  const before = tabs().findIndex((el) => el.getAttribute("aria-selected") === "true");
  // About counts what the lists hold, and the session need not know a count before its list was read.
  const names = tabs().map(tabName);
  for (const name of [...names.filter((n) => n !== "about"), ...names.filter((n) => n === "about")]) {
    const tab = panel() === null ? undefined : tabs().find((el) => tabName(el) === name);
    if (tab === undefined) continue;
    const region = `overview ${name}`;
    if (!s.wants(region) && !unknown.includes(name)) continue;
    await page.click(tab);
    await s.rest();
    if (s.wants(region)) await s.read(region, () => (panel() === null ? null : find(panel(), "[role=tabpanel]")));
  }
  if (panel() === null) return;
  if (before >= 0) await page.click(tabs()[before]);
  if (!wasOpen) await hideOverview(page);
  await s.rest();
}

function transcriptPort(pane) {
  const list = find(pane(), "[data-testid=transcript-virtual-list]");
  return { list, port: list === null ? undefined : [list, ...findAll(list, "div")].find((el) => el._isPort()) };
}
const isAtEnd = (port) => port.scrollTop + port.clientHeight >= port.scrollHeight - 1;
// Scrolls the transcript to its end, and answers with a function that puts it back.
async function toEnd(s, pane) {
  const { port } = transcriptPort(pane);
  if (port === undefined || isAtEnd(port)) return () => {};
  const from = port.scrollTop;
  // Rows are measured as they come into sight, which moves the end.
  for (let i = 0; i < 5 && !isAtEnd(port); i++) {
    port.scrollTop = port.scrollHeight;
    await s.page.settled();
  }
  return async () => {
    port.scrollTop = from;
    await s.page.settled();
  };
}

async function transcript(s, pane) {
  const { page } = s;
  const { list, port } = transcriptPort(pane);
  if (port === undefined) return;
  const from = port.scrollTop;
  const atEnd = isAtEnd(port);
  // Scrolling up to the first page brings the older ones.
  for (let height = -1; height !== port.scrollHeight; ) {
    height = port.scrollHeight;
    port.dispatchEvent(new events.WheelEvent("wheel", { bubbles: true, cancelable: true, deltaY: -port.scrollTop }));
    port.scrollTop = 0;
    await s.rest();
  }
  const rows = new Map();
  for (let past = 0, last = false; ; ) {
    const close = await s.unfold(() => list);
    for (const row of findAll(list, "[data-index]")) rows.set(Number(row.getAttribute("data-index")), lines(row));
    await close();
    // What was opened can be so high that the rows below it were out of sight.
    const unread = () => findAll(list, "[data-index]").find((row) => !rows.has(Number(row.getAttribute("data-index"))));
    for (let row; (row = unread()) !== undefined; ) {
      const index = row.getAttribute("data-index");
      const shut = await s.unfold(() => find(list, `[data-index="${index}"]`));
      rows.set(Number(index), lines(find(list, `[data-index="${index}"]`) ?? row));
      await shut();
    }
    if (last || isAtEnd(port)) break;
    // Closing what was open can move the page up by more than one step goes down.
    past = Math.max(past, port.scrollTop) + port.clientHeight / 2;
    // Nothing new comes in sight before the end of a row that is higher than the screen.
    const { top, bottom } = port.getBoundingClientRect();
    const tall = findAll(list, "[data-index]").map((row) => row.getBoundingClientRect()).find((row) => row.top <= top && row.bottom > bottom);
    if (tall !== undefined) past = Math.max(past, port.scrollTop + tall.bottom - bottom);
    port.scrollTop = past;
    await page.settled();
    last = isAtEnd(port);
  }
  s.regions.transcript = [...rows].sort((a, b) => a[0] - b[0]).flatMap(([, text]) => text);
  port.scrollTop = atEnd ? port.scrollHeight : from;
  await page.settled();
}

// Beside a session, a page opens in a pane of its own.
const front = (page) => find(page.document, "[data-pane-scaffold-root]", (el) => !el.getAttribute("data-pane-scaffold-root").startsWith("session:"));

// These hold this browser's own choices and its cache; the other sections show the hub's state.
const OWN = new Set(["theme", "keybindings", "notifications", "clients", "storage", "about"]);
// Choices of what a section shows; the others change a setting.
const VIEWS = new Set(["View", "Device layout"]);
const captionOf = (doc, group) => doc.getElementById(group.getAttribute("aria-labelledby") ?? "")?.textContent.trim();

async function settings(s) {
  const { page } = s;
  const doc = page.document;
  await s.move("/settings/about");
  const links = () => {
    const nav = find(doc, "nav[aria-label='Settings sections']");
    return nav === null ? [] : findAll(nav, "button");
  };
  for (let i = 0; i < links().length; i++) {
    const link = links()[i];
    const { id } = propsAbove(link, (p) => typeof p.section?.id === "string").section;
    const region = `settings ${id}`;
    if (OWN.has(id) || !s.wants(region)) continue;
    await page.click(link);
    await s.rest();
    await s.read(region, () => front(page), isNav);
    const views = () => findAll(front(page), "[role=radio]", (el) => VIEWS.has(captionOf(doc, el.closest("[role=radiogroup]"))));
    const first = views().findIndex((el) => el.getAttribute("aria-checked") === "true");
    for (let v = 0; v < views().length; v++) {
      if (v === first) continue;
      const name = views()[v].textContent.trim();
      await page.click(views()[v]);
      await s.rest();
      await s.read(`${region} ${name}`, () => front(page), isNav);
    }
    if (first >= 0) await page.click(views()[first]);
  }
}

// What the last survey collected; before the first one, only what the page shows as it stands.
export const screen = (realm) => realm.surveyed ?? { page: lines(realm.window.document.body) };
