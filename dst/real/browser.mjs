// One client: a page in a real Chromium, operated with the mouse and the keyboard, and read with the same code that
// reads the simulator's web client (../clients/web/view.mjs), so both report the same fields in the same words.

import { readFileSync } from "node:fs";

const source = (name) => readFileSync(new URL(`../clients/web/${name}`, import.meta.url), "utf8").replace(/^import [^;]*;$/gm, "").replace(/^export \{[^}]*\};?$/gm, "").replace(/^export /gm, "");
const READER = `(() => { if (globalThis.__dst) return;
const createHash = () => { let h = 0xcbf29ce484222325n; const o = { update(b) { for (const x of b) h = ((h ^ BigInt(x)) * 0x100000001b3n) & 0xffffffffffffffffn; return o; }, digest: () => h.toString(16).padStart(16, "0") }; return o; };
const Buffer = { from: (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0)) };
${source("page.mjs").replace("return el.isConnected;", "return el.isConnected && el.checkVisibility();")}
${source("view.mjs")}
globalThis.__dst = { view: () => view({ window }), words,
  pendingRow: (key) => findAll(document, "[data-testid=pending-row-stack]").flatMap((s) => [...s.children]).find((li) => propsAbove(li, (p) => p.item !== undefined && p.provisional !== undefined)?.item.id === key) ?? null };
// What stands on the screen, as a person reads it: the words, and which of them move.
function words() {
  const say = (el) => (el === null ? "" : el.innerText.replace(/\\s*\\n\\s*/g, " | ").trim());
  const moving = (el) => [...new Set(el.getAnimations({ subtree: true }).filter((a) => a.playState === "running" && a.effect?.getTiming().iterations === Infinity).map((a) => a.animationName ?? a.id ?? "animation"))];
  const pane = findAll(document, "[data-pane-scaffold-root]").at(-1) ?? document.body;
  return {
    title: document.title, header: say(find(pane, "h2")), pane: say(pane),
    rows: findAll(pane, "[data-row-id]").map((el) => ({ id: el.getAttribute("data-row-id"), says: say(el), ...(moving(el).length > 0 ? { moving: moving(el) } : {}) })),
    pending: findAll(pane, "[data-testid=pending-row-stack]").map(say),
    list: findAll(document, "[data-session-ref]").map(say),
    toasts: findAll(document, "[data-testid=toast], [data-toast]").map(say),
  };
}
})()`;

const taken = { taken: true };
const refused = (why) => ({ taken: false, why });
const PATIENCE = 5000;

export class Client {
  constructor({ id, profile, link, note }) {
    Object.assign(this, { id, profile, link, note, page: null, uncaught: [] });
  }
  get running() {
    return this.page !== null;
  }

  // A page load. The first page of a profile signs in with the login link.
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
    await page.addInitScript(READER);
    this.page = page;
    await page.goto(this.profile.origin + (this.profile.signedIn ? "/" : this.profile.login), { waitUntil: "commit", timeout: 15000 }).catch((e) => this.note(this.id, "load", e.message.split("\n")[0]));
    this.profile.signedIn ||= !new URL(page.url()).pathname.startsWith("/auth/");
  }

  // Ends the page: a crash runs none of its code, a close lets it say goodbye.
  async stop(crash) {
    const { page, cdp } = this;
    this.page = null;
    if (crash) {
      const gone = page.waitForEvent("crash", { timeout: 3000 }).catch(() => {});
      cdp.send("Page.crash").catch(() => {});
      await gone;
    }
    await page.close().catch(() => {});
  }

  async show(state) {
    const { page, cdp } = this;
    if (state === "frozen" || state === "active") return cdp.send("Page.setWebLifecycleState", { state });
    if (state === "offline" || state === "online") return cdp.send("Network.enable").then(() => cdp.send("Network.emulateNetworkConditions", { offline: state === "offline", latency: 0, downloadThroughput: -1, uploadThroughput: -1 }));
    await page.evaluate((state) => {
      Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
      Object.defineProperty(document, "hidden", { configurable: true, get: () => state === "hidden" });
      document.dispatchEvent(new Event("visibilitychange"));
    }, state);
  }

  // ---- reading ----

  read(what) {
    if (this.page === null) return null;
    return this.page.evaluate((what) => globalThis.__dst?.[what]() ?? null, what).catch((e) => (this.note(this.id, "read", e.message.split("\n")[0]), null));
  }
  view() {
    return this.read("view");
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
      return refused(`the page did not let me: ${e.message.split("\n")[0]}`);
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
    await locator.click({ timeout: 2000 });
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
    return taken;
  }
  async do_draft({ text }) {
    const editor = this.pane().locator("[data-testid=composer-form] [role=textbox]");
    if (!(await this.there(editor))) return refused("the composer is hidden");
    await this.write(editor, text);
    return taken;
  }
  async do_send({ text, mode }) {
    const written = await this.do_draft({ text });
    if (!written.taken) return written;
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
    const row = (await this.page.evaluateHandle((key) => __dst.pendingRow(key), key)).asElement();
    if (row === null) return refused("no such pending row");
    for (const b of await row.$$("button")) {
      if (!label.test((await b.getAttribute("aria-label")) ?? (await b.innerText()).trim())) continue;
      if (!(await b.isEnabled())) return refused("the control is disabled");
      await b.click();
      return taken;
    }
    return refused("the row does not offer it");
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
      if ((await row.count()) > 0) await row.hover({ timeout: 1000 }).catch(() => {});
      const trigger = this.at(`button:has([data-session-actions-ref=${JSON.stringify(session)}])`);
      if (!(await this.there(trigger, 1000))) return refused("no session menu");
      const open = await trigger.click({ timeout: 1000 }).then(() => true, () => false);
      const item = this.page.getByRole("menuitem", { name: label }).first();
      if (open && (await item.click({ timeout: 1500 }).then(() => true, () => false))) return taken;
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

  // Any other control, by CSS selector.
  do_press({ selector }) {
    return this.press(this.at(selector), selector);
  }

  async do_start({ text, cwd }) {
    const card = this.at("[data-testid=spawn-prompt-card]");
    if (!(await this.there(card, 300))) {
      await this.at("button", { hasText: /^\s*new session\s*$/i }).or(this.page.getByRole("button", { name: /^new session$/i })).first().click();
      if (!(await this.there(card))) return refused("the new-session form did not appear");
    }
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
    await this.write(card.locator("[role=textbox]"), text);
    const submit = this.at("[data-testid=spawn-submit]");
    await this.page.waitForFunction(() => document.querySelector("[data-testid=spawn-submit]")?.disabled === false).catch(() => {});
    if (!(await submit.isEnabled())) return refused("Start is disabled");
    await submit.click();
    return taken;
  }
}
