import assert from "node:assert/strict";
import { existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { applyViewport, connectBrowser, connectPage, evaluate, navigateTo } from "../browserGuardCdp.mjs";
import { startBrowserGuard, waitForBrowserReady } from "../browserGuardProcess.mjs";

const frontend = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const artifacts = process.env.DOCUMENT_FILE_LINKS_ARTIFACT_DIR;
const cwd = process.env.DOCUMENT_FILE_LINKS_CWD;
assert(artifacts && cwd, "Go fixture must supply artifact and working directories");
mkdirSync(artifacts, { recursive: true });
const downloads = path.join(artifacts, "downloads");
mkdirSync(downloads, { recursive: true });
const original = readFileSync(path.join(cwd, "docs", "acceptance-view.md"));
let guard, page, browser, browserContextId;
const until = (expression) => evaluate(page.send, `(async () => {
  const end = performance.now() + 15000;
  for (;;) {
    const value = ${expression}; if (value) return value;
    if (performance.now() > end) throw new Error("timed out: " + ${JSON.stringify(expression)});
    await new Promise((resolve) => requestAnimationFrame(resolve));
  }
})()`);
const point = (selector) => evaluate(page.send, `(() => {
  const el = document.querySelector(${JSON.stringify(selector)});
  if (!el) throw new Error("missing control: " + ${JSON.stringify(selector)});
  const r = el.getBoundingClientRect(), x = r.left + r.width / 2, y = r.top + r.height / 2, hit = document.elementFromPoint(x, y);
  if (r.width <= 0 || r.height <= 0 || x < 0 || y < 0 || x >= innerWidth || y >= innerHeight || !el.contains(hit))
    throw new Error("control is not hittable: " + ${JSON.stringify(selector)} + " " + JSON.stringify({ left: r.left, top: r.top, width: r.width, height: r.height, hit: hit?.outerHTML }));
  return { x, y, left: r.left, top: r.top, width: r.width, height: r.height };
})()`);
async function click(selector) {
  const p = await point(selector);
  for (const type of ["mousePressed", "mouseReleased"]) await page.send("Input.dispatchMouseEvent", { type, button: "left", clickCount: 1, x: p.x, y: p.y });
  return p;
}
try {
  guard = await startBrowserGuard({ frontend, profilePrefix: "documentactions-chrome-" });
  const endpoint = await waitForBrowserReady(guard);
  browser = await connectBrowser(endpoint);
  // Chrome's own component downloads belong to the default browser context, so
  // this journey and its download policy own a disposable context instead.
  ({ browserContextId } = (await browser.send("Target.createBrowserContext", { disposeOnDetach: true })).result);
  const { targetId } = (await browser.send("Target.createTarget", { url: "about:blank", browserContextId })).result;
  page = await connectPage(endpoint, targetId);
  await browser.send("Browser.setDownloadBehavior", { behavior: "allow", downloadPath: downloads, browserContextId });
  await applyViewport(page.send, { width: 1400, height: 900 });
  const url = new URL(`http://127.0.0.1:${guard.vitePort}/@fs/${frontend}/documentfilelinksharness.html`);
  url.searchParams.set("cwd", cwd); url.searchParams.set("ref", process.env.DOCUMENT_FILE_LINKS_REF);
  await navigateTo(page, `${url.origin}/auth/${process.env.DOCUMENT_FILE_LINKS_TOKEN}`);
  await navigateTo(page, url.href);
  await until("!!window.fileLinksFixture");
  await evaluate(page.send, "window.fileLinksFixture.ready.then(() => true)");
  await until(`document.querySelectorAll('[data-file-links-source] a[href$="acceptance-view.md"]').length === 1`);
  await click('[data-file-links-source] a[href$="acceptance-view.md"]');
  await until("!!document.querySelector('[data-file-links-document]')");
  const paneId = await evaluate(page.send, "window.fileLinksFixture.state().focusedPaneId");
  const viewer = `[data-file-links-document="${paneId}"]`, group = `${viewer} [role="radiogroup"]`, download = `${viewer} [data-testid="doc-download"]`;
  await until(`!!document.querySelector(${JSON.stringify(group)})`);
  const rendered = `(() => { const v = document.querySelector(${JSON.stringify(viewer)}); return v?.querySelector("h1")?.textContent === "Acceptance heading" && v?.querySelector("strong")?.textContent === "bold"; })()`;
  assert(await evaluate(page.send, rendered), "Markdown opens rendered");
  const requests = await evaluate(page.send, "window.fileLinksFixture.requests()");
  const desktopRadio = await click(`${group} [role="radio"][aria-checked="false"]`);
  await until(`(() => { const v = document.querySelector(${JSON.stringify(viewer)}); return !v.querySelector("h1") && v.textContent.includes("# Acceptance heading") && v.textContent.includes("**bold**"); })()`);
  await click(`${group} [role="radio"][aria-checked="false"]`);
  await until(`!!document.querySelector(${JSON.stringify(viewer)}).querySelector("h1")`);
  assert.equal(await evaluate(page.send, "window.fileLinksFixture.state().focusedPaneId"), paneId, "same document stays focused");
  assert.equal(await evaluate(page.send, "window.fileLinksFixture.requests()"), requests, "view switch does not refetch the file");
  const desktopDownload = await click(download);
  const target = path.join(downloads, "acceptance-view.md");
  for (let n = 0; n < 200 && !(existsSync(target) && readFileSync(target).equals(original)); n++) await new Promise((resolve) => setTimeout(resolve, 50));
  assert(existsSync(target), `Download produced no ${target}: ${readdirSync(downloads).join(", ")}`);
  assert.deepEqual(readFileSync(target), original, "Download saves the exact original bytes");
  assert.deepEqual(readdirSync(downloads).sort(), ["acceptance-view.md"], "Download keeps the original filename");
  assert(!original.equals(Buffer.from(await evaluate(page.send, `document.querySelector(${JSON.stringify(viewer)}).textContent`))), "the saved file is not the rendered pane text");
  await applyViewport(page.send, { width: 390, height: 844 });
  await until(`(() => {
    const v = document.querySelector(${JSON.stringify(viewer)});
    return document.querySelectorAll(".dv-groupview").length === 0 && !!v?.querySelector("h1") && !!v.querySelector("strong")
      && !!v.querySelector('[data-testid="doc-actions"] [role="radiogroup"] [role="radio"][aria-checked="true"]')
      && !!v.querySelector('[data-testid="doc-download"]'); })()`);
  const phoneRadio = await point(`${group} [role="radio"][aria-checked="true"]`), phoneDownload = await point(download);
  await click(`${group} [role="radio"][aria-checked="false"]`);
  await until(`(() => { const v = document.querySelector(${JSON.stringify(viewer)}); return !v.querySelector("h1") && v.textContent.includes("# Acceptance heading") && v.textContent.includes("**bold**"); })()`);
  const record = { paneId, desktop: { radio: desktopRadio, download: desktopDownload }, phone: { radio: phoneRadio, download: phoneDownload }, download: { name: "acceptance-view.md", bytes: original.length } };
  writeFileSync(path.join(artifacts, "document-actions-result.json"), JSON.stringify(record, null, 2));
  writeFileSync(path.join(artifacts, "result.json"), JSON.stringify({ assertions: "pass" }, null, 2));
  console.log(JSON.stringify(record));
} finally {
  try {
    page?.close();
  } finally {
    try {
      if (browserContextId) await browser?.send("Target.disposeBrowserContext", { browserContextId });
    } finally {
      browser?.close();
      await guard?.cleanup();
    }
  }
}
