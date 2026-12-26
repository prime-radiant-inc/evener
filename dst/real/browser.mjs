// One client: a page in a real Chromium, operated with the mouse and the keyboard, and read with the same code that
// reads the simulator's web client (../clients/web/view.mjs), so both report the same fields in the same words.

import { existsSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const HERE = import.meta.dirname;
const FRONTEND = path.join(HERE, "../../cmd/evener-hub/frontend");

// Where the simulator's reader uses what only the simulator's DOM has, and what a real page offers in its place.
const REAL = {
  "clients/web/page.mjs": [
    ['el._attrs.has("hidden") || el._attrs.has("inert") || (el._style !== null && el._style.display === "none")', 'el.matches("[hidden], [inert]") || getComputedStyle(el).display === "none"'],
    ["root.querySelectorAll(selector)", "[...root.querySelectorAll(selector)]"],
    ["el.__reactFiber$0", 'el[Object.keys(el).find((k) => k.startsWith("__reactFiber$"))]'],
  ],
  "clients/web/view.mjs": [
    ["const { _realm: realm } = list;", "const { realm } = globalThis.__dst;"],
    ["root._realm", "globalThis.__dst.realm"],
  ],
  "clients/lib/pictures.mjs": [['Buffer.from(base64, "base64")', "Uint8Array.from(atob(base64), (c) => c.charCodeAt(0))"]],
};
// Names equal bytes equally within a page. A page has no SHA-256 that answers at once.
const HASH = `export const createHash = () => { let h = 0xcbf29ce484222325n; const o = { update(b) { for (const x of b) h = ((h ^ BigInt(x)) * 0x100000001b3n) & 0xffffffffffffffffn; return o; }, digest: () => h.toString(16).padStart(16, "0") }; return o; };`;

// The script that puts the reader into a page. An import that cannot be had, or code of the simulator that no longer
// says what is replaced here, is an error.
async function bundled() {
  const rolldownFile = path.join(FRONTEND, "node_modules/rolldown/dist/index.mjs");
  if (!existsSync(rolldownFile)) throw new Error("run `npm ci` in cmd/evener-hub/frontend first");
  const { rolldown } = await import(pathToFileURL(rolldownFile).href);
  const real = {
    name: "real-page",
    resolveId: (id) => (id === "node:crypto" ? "\0hash" : null),
    load: (id) => (id === "\0hash" ? HASH : null),
    transform(code, id) {
      const swaps = Object.entries(REAL).find(([name]) => id.endsWith(`/dst/${name}`))?.[1] ?? [];
      for (const [was, is] of swaps) {
        if (!code.includes(was)) throw new Error(`the simulator's reader no longer says: ${was}`);
        code = code.replaceAll(was, is);
      }
      return code;
    },
  };
  const onLog = (level, log) => {
    if (level === "warn") throw new Error(`the reader does not bundle: ${log.message}`);
  };
  const build = await rolldown({ input: path.join(HERE, "reader.mjs"), platform: "browser", treeshake: { moduleSideEffects: false }, plugins: [real], onLog });
  const { output } = await build.generate({ format: "iife", codeSplitting: false });
  return output[0].code;
}
let reader;

// The reader itself failed. What a page shows is then unknown, which is never the same as an empty page.
export class ReaderFault extends Error {}

const PROMPT = "[data-testid=spawn-prompt-card] [role=textbox]";
const taken = { taken: true };
const refused = (why) => ({ taken: false, why });
const PATIENCE = 15000;

export class Client {
  constructor({ id, profile, link, note }) {
    Object.assign(this, { id, profile, link, note, page: null, uncaught: [], address: "/" });
  }
  get running() {
    return this.page !== null;
  }

  // A page load. The first page of a profile signs in with the login link, and a tab that was open keeps its address.
  async start() {
    const { context } = this.profile;
    const page = await context.newPage();
    this.cdp = await context.newCDPSession(page);
    const agent = await page.evaluate(() => navigator.userAgent);
    await this.cdp.send("Emulation.setUserAgentOverride", { userAgent: `${agent} dst/${this.id}` });
    page.setDefaultTimeout(PATIENCE);
    page.on("pageerror", (e) => this.uncaught.includes(e.message) || this.uncaught.push(e.message));
    page.on("console", (m) => m.type() === "error" && this.note(this.id, "console", m.text().slice(0, 300)));
    page.on("dialog", (d) => d.accept().catch(() => {}));
    await page.addInitScript(await (reader ??= bundled()));
    this.page = page;
    this.answer = await page.goto(this.profile.origin + (this.profile.signedIn ? this.address : this.profile.login), { waitUntil: "commit", timeout: 15000 }).catch((e) => this.note(this.id, "load", e.message.split("\n")[0]));
    this.answer = this.answer?.status();
    this.profile.signedIn ||= !new URL(page.url()).pathname.startsWith("/auth/");
  }

  // Ends the page: a crash runs none of its code, a close lets it say goodbye.
  async stop(crash) {
    const { page, cdp } = this;
    const at = new URL(page.url());
    if (this.profile.signedIn && at.origin === this.profile.origin) this.address = at.pathname + at.search + at.hash;
    this.page = null;
    if (crash) {
      const gone = page.waitForEvent("crash", { timeout: 15000 });
      cdp.send("Page.crash").catch(() => {});
      await gone; // or the page would close in order
    }
    await page.close().catch(() => {});
  }

  async show(state) {
    const { page, cdp } = this;
    if (state === "offline" || state === "online") return cdp.send("Network.enable").then(() => cdp.send("Network.emulateNetworkConditions", { offline: state === "offline", latency: 0, downloadThroughput: -1, uploadThroughput: -1 }));
    await page.evaluate((state) => {
      Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
      Object.defineProperty(document, "hidden", { configurable: true, get: () => state === "hidden" });
      if (state === "hidden") window.dispatchEvent(new Event("blur"));
      document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
      if (state !== "hidden") window.dispatchEvent(new Event("focus"));
    }, state);
  }

  // ---- reading ----

  // Null while the page is away: it crashed, is being loaded, or is no page of the app.
  async read(what) {
    if (this.page === null) return null;
    const read = await this.page
      .evaluate((what) => {
        if (document.getElementById("root") === null) return { is: null };
        try {
          return { is: globalThis.__dst[what]() };
        } catch (e) {
          return { fault: e.stack };
        }
      }, what)
      .catch((e) => (this.note(this.id, "read", e.message.split("\n")[0]), { is: null }));
    if (read.fault !== undefined) throw new ReaderFault(`the reader failed in the page of ${this.id}: ${read.fault}`);
    return read.is;
  }
  view() {
    return this.read("view");
  }
  // The words of a page that may be anything.
  says() {
    return this.page?.evaluate(() => document.body?.innerText.trim().slice(0, 300)).catch((e) => e.message.split("\n")[0]);
  }
  // A picture, with the pointer out of the way.
  async shot(file) {
    await this.page?.mouse.move(1275, 600).catch(() => {});
    await this.page?.screenshot({ path: file, timeout: 15000 }).catch((e) => this.note(this.id, "screenshot", e.message.split("\n")[0]));
  }

  // ---- acting ----

  async act(action) {
    if (this.page === null) return refused("the client is not running");
    try {
      return await this[`do_${action.do.replace("-", "_")}`](action);
    } catch (e) {
      if (e instanceof ReaderFault) throw e;
      // A control that is there and enabled, and yet cannot be pressed, is named with what covers it.
      const covered = /<.*> (?:from .* )?(?:subtree )?intercepts pointer events/.exec(e.message)?.[0];
      return { ...refused(`the page did not let me: ${e.message.split("\n")[0]}${covered ? ` ${covered}` : ""}`), ...(covered ? { covered: true } : {}) };
    }
  }
  at(selector, options) {
    return this.page.locator(selector, options).filter({ visible: true }).first();
  }
  ref() {
    const m = /^\/(?:s|thread)\/([^/]+)$/.exec(new URL(this.page.url()).pathname);
    return m === null ? null : decodeURIComponent(m[1]);
  }
  pane() {
    return this.at(`[data-pane-scaffold-root=${JSON.stringify(`session:${this.ref()}`)}]`);
  }
  async there(locator, ms = PATIENCE) {
    return locator.waitFor({ timeout: ms }).then(() => true, () => false);
  }
  async press(locator, name) {
    if ((await locator.count()) === 0) return refused(`no ${name}`);
    if (!(await locator.isEnabled())) return refused(`${name} is disabled`);
    await locator.click();
    return taken;
  }
  // Selects what is there and types over it.
  async write(locator, text) {
    await locator.click();
    await locator.press("ControlOrMeta+a");
    if (text === "") await locator.press("Delete");
    else await this.page.keyboard.insertText(text);
  }

  async do_open({ session }) {
    if (this.ref() === session && (await this.pane().count()) > 0) return taken;
    const row = this.at(`[data-session-ref=${JSON.stringify(session)}] [data-testid=rail-row-title]`);
    if (await this.there(row, 1000)) await row.click();
    else {
      // A session the list does not show is reached by its address, as from a link.
      await this.page.evaluate((to) => {
        history.pushState(null, "", to);
        dispatchEvent(new PopStateEvent("popstate", { state: null }));
      }, `/s/${encodeURIComponent(session)}`);
    }
    await this.page.waitForURL((u) => decodeURIComponent(u.pathname) === `/s/${session}`).catch(() => {});
    return this.ref() === session ? taken : refused("the session did not open");
  }
  async do_leave() {
    if (this.ref() === null) return refused("no session is open");
    await this.page.evaluate(() => history.back());
    for (let i = 0; i < 40 && this.ref() !== null; i++) await this.page.waitForTimeout(50);
    return this.ref() === null ? taken : refused("the session is still open");
  }
  // Finds back in the box what a person already sent, and presses that again, unless `pressed`, rather than typing over
  // it. `again` says that the press went through. The person's new message has not been sent then.
  async held(editor, { holds, pressed }, submit) {
    const message = holds(await editor.innerText());
    if (message === undefined) return undefined;
    const again = !pressed && (await this.press(submit, "the same control again")).taken;
    return { ...refused(`the box still holds ${message}`), held: message, again };
  }
  async do_send({ text, mode, ...box }) {
    // A conversation that is still being started has no address, and no composer of its own.
    await this.page.waitForURL((u) => /^\/(s|thread)\//.test(u.pathname)).catch(() => {});
    const editor = this.pane().locator("[data-testid=composer-form] [role=textbox]");
    if (!(await this.there(editor))) return refused("the composer is hidden");
    const held = await this.held(editor, box, this.pane().locator("[data-testid=composer-submit]"));
    if (held) return held;
    await this.write(editor, text);
    return this.press(this.pane().locator(mode === "steer" ? "[data-testid=composer-steer]" : "[data-testid=composer-submit]"), mode === "steer" ? "Steer" : "Send");
  }
  async do_stop() {
    const control = this.pane().locator("[data-testid=composer-stop]");
    return (await control.count()) > 0 ? this.press(control, "Stop") : this.menu(this.ref(), /^Stop$/);
  }
  async do_answer({ answers }) {
    const batch = this.pane().locator("[data-ask-batch]").first();
    if ((await batch.count()) === 0) return refused("no question is pending");
    for (const [i, label] of answers.entries()) {
      if (answers.length > 1) await batch.locator("[role=tab]").nth(i).click();
      await batch.locator("label").filter({ hasText: new RegExp(`^\\s*${label}`), visible: true }).first().click();
    }
    return this.press(batch.locator("button").filter({ visible: true }).last(), "Send answers");
  }
  async pendingButton(key, label) {
    // The row can be drawn again under the hand; a person reaches for it once more.
    for (let i = 0; i < 3; i++) {
      const found = await this.page.evaluateHandle((key) => {
        try {
          return globalThis.__dst.pendingRow(key);
        } catch (e) {
          return { fault: e.stack };
        }
      }, key);
      const row = found.asElement();
      const fault = row === null && (await found.jsonValue())?.fault;
      if (fault) throw new ReaderFault(`the reader failed in the page of ${this.id}: ${fault}`);
      if (row === null) return refused("no such pending row");
      const button = await row.evaluateHandle((row, label) => [...row.querySelectorAll("button")].find((b) => label.test(b.getAttribute("aria-label") ?? b.innerText.trim())) ?? null, label);
      if (button.asElement() === null) return refused("the row does not offer it");
      const pressed = await button.click({ timeout: 2000 }).then(() => true, () => false);
      if (pressed) return taken;
    }
    return refused("the control did not let itself be pressed");
  }
  do_remove_pending({ key }) {
    return this.pendingButton(key, /^(Remove from queue|Dismiss)$/);
  }
  do_edit_pending({ key }) {
    return this.pendingButton(key, /^Edit message$/);
  }
  async menu(session, label) {
    // The list can redraw under the hand and take the menu with it; a person opens it again.
    for (let i = 0; i < 3; i++) {
      const row = this.at(`[data-session-ref=${JSON.stringify(session)}]`);
      if ((await row.count()) > 0) await row.hover({ timeout: 5000 }).catch(() => {});
      const trigger = this.at(`button:has([data-session-actions-ref=${JSON.stringify(session)}])`);
      if (!(await this.there(trigger, 5000))) return refused("no session menu");
      const open = await trigger.click({ timeout: 5000 }).then(() => true, () => false);
      const item = this.page.getByRole("menuitem", { name: label }).first();
      if (open && (await item.click({ timeout: 5000 }).then(() => true, () => false))) return taken;
      await this.page.keyboard.press("Escape");
    }
    return refused("the menu does not offer it");
  }
  async do_rename({ session, title }) {
    const opened = await this.menu(session, /^Rename$/);
    if (!opened.taken) return opened;
    const dialog = this.at("[role=dialog]");
    await this.write(dialog.locator("input").first(), title);
    return this.press(dialog.getByRole("button", { name: "Rename", exact: true }), "Rename");
  }
  do_archive({ session }) {
    return this.menu(session, /^(Archive|Unarchive)$/);
  }

  // Any other control of the open conversation, by CSS selector.
  do_press({ selector }) {
    return this.press(this.pane().locator(selector).filter({ visible: true }).first(), selector);
  }

  // Brings the form for a new session to the front.
  async do_form() {
    const card = this.at("[data-testid=spawn-prompt-card]");
    if (await this.there(card, 300)) return taken;
    await this.at("button", { hasText: /^\s*new session\s*$/i }).or(this.page.getByRole("button", { name: /^new session$/i })).first().click();
    return (await this.there(card)) ? taken : refused("the new-session form did not appear");
  }
  // What an earlier start has left in the form, or undefined if that is free for a new one.
  async left(box) {
    const opened = await this.do_form();
    return opened.taken ? this.held(this.at(PROMPT), box, this.at("[data-testid=spawn-submit]")) : opened;
  }
  async do_finish(box) {
    return (await this.left(box)) ?? refused("the form holds no earlier start");
  }
  async do_start({ text, cwd, ...box }) {
    const left = await this.left(box);
    if (left) return left;
    const editor = this.at(PROMPT);
    const shown = this.at("[data-testid=spawn-cwd-value]");
    if ((await shown.count()) === 0 || (await shown.getAttribute("title")) !== cwd) {
      await this.at("[data-testid=spawn-cwd-trigger], [data-label='Working directory']").click();
      await this.at("input[aria-label=Path]").fill(cwd);
      await this.page.getByRole("button", { name: "Go", exact: true }).click();
      await this.page.getByRole("button", { name: "Use this folder", exact: true }).click();
    }
    await this.page.waitForFunction(() => document.querySelector("[data-testid=spawn-effective-access]")?.getAttribute("data-state") !== "pending").catch(() => {});
    if ((await this.at("[data-testid=spawn-model-slot][data-state=required]").count()) > 0) {
      await this.at("[data-testid=spawn-model-trigger]").click();
      await this.at("[role=option]").click();
    }
    await this.write(editor, text);
    const submit = this.at("[data-testid=spawn-submit]");
    await this.page.waitForFunction(() => document.querySelector("[data-testid=spawn-submit]")?.disabled === false).catch(() => {});
    if (!(await submit.isEnabled())) return refused("Start is disabled");
    await submit.click();
    return taken;
  }
}
