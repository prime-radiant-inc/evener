// Everything a person could read on the page, as lines of text by region. See "Screen" in ../PROTOCOL.md.
//
// `survey` walks through the page as a person would, opening what is closed, and puts it back. It reads what already
// stands on the page before it opens anything, since opening a panel makes the client ask the hub again.

import * as events from "../lib/events.mjs";
import { changes, Survey } from "../lib/survey.mjs";
import { button, find, findAll, visible } from "./page.mjs";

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

// What this device alone knows: the unread divider, a draft's images, notices that go away by themselves, and
// announcements for screen readers, which tell what just happened and are not seen.
function own(el) {
  const testid = el.getAttribute("data-testid") ?? "";
  if (el.hasAttribute("data-seen-divider") || testid === "attachment-tile" || el.getAttribute("aria-label") === "Notifications") return true;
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
    if (SILENT.has(el.localName) || !visible(el) || own(el) || skip(el)) return;
    if (el.localName === "time") return say(owner, `<${el.getAttribute("datetime")}>`);
    const starts = startsLine(el);
    if (starts) {
      end();
      open = { el, first: true, text: "" };
      if (el.getAttribute("role") === "textbox") return end();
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
  walk(root, root);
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
  constructor(page, of) {
    super(page.realm, of, () => loading(page.document), saying);
    this.page = page;
  }
  // Opens everything closed below `root()`, and answers with a function that closes it again.
  async unfold(root, skip = () => false) {
    const tried = new WeakSet();
    const opened = [];
    for (let round = 0; round < ROUNDS; round++) {
      const at = root();
      if (at === null) break;
      const closed = findAll(at, CLOSED, (el) => !tried.has(el) && !(el.localName === "summary" && el.parentElement.open) && !within(el, at, skip));
      if (closed.length === 0) break;
      for (const el of closed) {
        tried.add(el);
        if (!el.isConnected) continue;
        await this.toggle(el);
        opened.push(el);
      }
      await this.rest();
    }
    return async () => {
      for (const el of opened.reverse()) if (el.isConnected && (el.localName === "summary" ? el.parentElement.open : el.getAttribute("aria-expanded") === "true")) await this.toggle(el);
    };
  }
  toggle(el) {
    const row = el.getAttribute("role") === "treeitem";
    const chevron = row ? find(el, "[data-testid=rail-chevron]") : null;
    if (row && chevron === null) return this.page.key(el, el.getAttribute("aria-expanded") === "true" ? "ArrowLeft" : "ArrowRight");
    return this.page.click(chevron ?? el);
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

export async function survey(page, of) {
  const { document: doc, realm, window } = page;
  if (doc.hidden) return "the page is not on screen";
  const s = new WebSurvey(page, of);
  const pane = () => find(doc, "[data-pane-scaffold-root]", (el) => el.getAttribute("data-pane-scaffold-root").startsWith("session:"));
  try {
    const { pathname } = window.location;
    // A card that shows under the pointer goes with it.
    page.point(null);
    await s.rest();
    const early = standing(doc);
    if (s.wants("sessions")) await sessions(s);
    if (pane() !== null) await session(s, pane);
    if (s.wants("corrected")) s.regions.corrected = corrected(early, standing(doc));
    if (s.wants("schedules")) {
      await visit(s, "/schedules");
      await s.read("schedules", () => front(page));
    }
    if (s.wants("settings")) await settings(s);
    while (window.location.pathname !== pathname) {
      window.history.back();
      await realm.until(() => true);
    }
    await s.rest();
  } finally {
    s.end();
  }
  return s.end();
}

async function sessions(s) {
  const { page } = s;
  const doc = page.document;
  const rail = () => find(doc, "[data-testid=rail]");
  const show = rail() === null ? button(doc, /^(Sessions$|Show sidebar)/) : null;
  if (show !== null) {
    await page.click(show);
    await s.rest();
  }
  await s.read("sessions", rail, (el) => el.getAttribute("role") === "separator");
  if (show !== null) await page.click(button(doc, /^Hide (Sessions|sidebar)$/));
  await s.rest();
}

// What stands on the page while everything stays as it is.
const standing = (doc) => lines(doc.body, (el) => isRow(el) || isCount(el) || isJump(el) || el.getAttribute("role") === "tab");
// Opening something makes the client ask the hub, and the answer can put right what the page showed wrongly until then.
// The regions would hide that, so the lines that went and came are a region of their own.
function corrected(early, late) {
  // The list learns which sessions are archived when a project is opened.
  return changes(early, late).filter((line) => !/^now button Archived sessions/.test(line));
}

// The offer to scroll down to the latest message.
const isJump = (el) => el.getAttribute("data-testid") === "new-content-pill";
const isRow = (el) => el.hasAttribute("data-index");
const isCount = (el) => el.hasAttribute("data-activity-tab");
const UNKNOWN = "—";

async function session(s, pane) {
  const { page, regions } = s;
  const counts = () => findAll(pane(), "[data-activity-tab]").map((el) => ({ tab: el.getAttribute("data-activity-tab"), text: lines(el).join(" ") }));
  const first = counts();
  if (s.wants("session")) {
    const skip = (el) => isRow(el) || isCount(el);
    const close = await s.unfold(pane, skip);
    // On the phone the header is the app's top bar, and the composer shows its controls once it is touched.
    const bar = find(page.document, "[data-testid=topbar]");
    const editor = find(pane(), "[data-testid=composer-form] [role=textbox]");
    if (editor !== null) await page.click(editor);
    // At the end of the transcript there is nothing left to jump to.
    const back = await toEnd(s, pane);
    regions.session = [...(bar === null ? [] : lines(bar)), ...lines(pane(), skip)];
    await back();
    editor?.blur();
    await close();
    await s.rest();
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
  const panel = () => find(doc, "[data-testid=activity-sidebar]");
  const wasOpen = panel() !== null;
  if (!wasOpen) {
    const show = button(doc, /^(Show )?Overview$/);
    if (show === null) return;
    await page.click(show);
    await s.rest();
  }
  const tabs = () => findAll(panel(), "[role=tab]");
  const before = tabs().findIndex((el) => el.getAttribute("aria-selected") === "true");
  for (let i = 0; panel() !== null && i < tabs().length; i++) {
    const tab = tabs()[i];
    const name = /-tab-(\w+)$/.exec(tab.id)[1];
    const region = `overview ${name}`;
    if (!s.wants(region) && !unknown.includes(name)) continue;
    await page.click(tab);
    await s.rest();
    if (s.wants(region)) await s.read(region, () => (panel() === null ? null : find(panel(), "[role=tabpanel]")));
  }
  if (panel() === null) return;
  if (before >= 0) await page.click(tabs()[before]);
  if (!wasOpen) await page.click(button(panel(), "Hide Overview"));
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
  for (;;) {
    const close = await s.unfold(() => list);
    for (const row of findAll(list, "[data-index]")) rows.set(Number(row.getAttribute("data-index")), lines(row));
    await close();
    const at = port.scrollTop;
    if (isAtEnd(port)) break;
    port.scrollTop = at + port.clientHeight / 2;
    await page.settled();
    if (port.scrollTop === at) break;
  }
  s.regions.transcript = [...rows].sort((a, b) => a[0] - b[0]).flatMap(([, text]) => text);
  port.scrollTop = atEnd ? port.scrollHeight : from;
  await page.settled();
}

// Beside a session, a page opens in a pane of its own.
const front = (page) => find(page.document, "[data-pane-scaffold-root]", (el) => !el.getAttribute("data-pane-scaffold-root").startsWith("session:"));

async function visit(s, path) {
  const { window } = s.page;
  window.history.pushState(null, "", path);
  window.dispatchEvent(new events.PopStateEvent("popstate", { state: null }));
  await s.rest();
}

// These hold this browser's own choices and its cache; the other sections show the hub's state.
const OWN = new Set(["theme", "keybindings", "notifications", "clients", "storage", "about"]);
// Choices of what a section shows; the others change a setting.
const VIEWS = new Set(["View", "Device layout"]);
const captionOf = (doc, group) => doc.getElementById(group.getAttribute("aria-labelledby") ?? "")?.textContent.trim();

async function settings(s) {
  const { page } = s;
  const { document: doc, window } = page;
  await visit(s, "/settings/about");
  const links = () => {
    const nav = find(doc, "nav[aria-label='Settings sections']");
    return nav === null ? [] : findAll(nav, "button");
  };
  for (let i = 0; i < links().length; i++) {
    await page.click(links()[i]);
    const id = window.location.pathname.split("/").at(-1);
    const region = `settings ${id}`;
    if (OWN.has(id) || !s.wants(region)) continue;
    await s.rest();
    const skip = (el) => el.localName === "nav";
    await s.read(region, () => front(page), skip);
    const views = () => findAll(front(page), "[role=radio]", (el) => VIEWS.has(captionOf(doc, el.closest("[role=radiogroup]"))));
    const first = views().findIndex((el) => el.getAttribute("aria-checked") === "true");
    for (let v = 0; v < views().length; v++) {
      if (v === first) continue;
      const name = views()[v].textContent.trim();
      await page.click(views()[v]);
      await s.rest();
      await s.read(`${region} ${name}`, () => front(page), skip);
    }
    if (first >= 0) await page.click(views()[first]);
  }
}

// What the last survey collected; before the first one, only what the page shows as it stands.
export const screen = (realm) => realm.surveyed ?? { page: lines(realm.window.document.body) };
