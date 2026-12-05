import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { chromium } from "@playwright/test";
import { build } from "vite";

// The test page hosts the exact production claim loop. Only the tool request
// origin is a fixture; the browser uses the normal hub routes for every read,
// claim and result.
const [origin, session, id] = process.argv.slice(2);
const bundle = await build({
  configFile: false,
  logLevel: "error",
  build: {
    write: false,
    lib: {
      entry: fileURLToPath(new URL("../src/panes/session/htmlDebug/runner.ts", import.meta.url)),
      name: "InspectionClient",
      formats: ["iife"],
    },
  },
});
const code = (Array.isArray(bundle) ? bundle[0] : bundle).output.find((x) => x.type === "chunk").code;
const browser = await chromium.launch({ executablePath: process.env.EVENER_CHROMIUM_PATH });
try {
  const page = await browser.newPage();
  await page.route(`${origin}/fixture`, (route) =>
    route.fulfill({
      contentType: "text/html",
      body: '<!doctype html><title>Conversation fixture</title><iframe title="visible"></iframe>',
    }),
  );
  const login = await page.request.get(`${origin}/?token=html-browser-fixture`, { maxRedirects: 0 });
  assert.equal(login.status(), 302);
  await page.goto(`${origin}/fixture`);
  await page.addScriptTag({ content: code });
  const clientError = page.waitForEvent("pageerror", { timeout: 0 }).then((e) => {
    throw e;
  });
  const check = async () => {
    const url = `/api/html-displays/${encodeURIComponent(session)}/${id}?viewer=1`;
    await page.locator("iframe").evaluate((el, src) => {
      el.src = src;
    }, url);
    const counter = page.frameLocator('iframe[title="visible"]').frameLocator("iframe").locator("button");
    for (let i = 0; i < 7; i++) await counter.click();
    assert.equal(await counter.textContent(), "7");
    const claimStarted = page.waitForRequest((req) => req.url().endsWith("/claim"));
    await page.evaluate((s) => {
      window.stopInspections = new AbortController();
      void window.InspectionClient.serveInspections(s, window.stopInspections.signal);
    }, session);
    await claimStarted;
    for (let i = 0; i < 2; i++) {
      const r = await page.request.post(`${origin}/fixture/inspect`);
      assert.equal(r.status(), 200);
      const result = await r.json();
      assert.equal(result.ok, true, JSON.stringify(result));
      assert.deepEqual(result.value, { before: "0", after: "1", width: 390 });
      assert.equal(await counter.textContent(), "7");
      assert.equal(await page.locator('iframe[aria-hidden="true"]').count(), 0);
    }
    await page.evaluate(() => window.stopInspections.abort());
    console.log(
      `${browser.browserType().name()} ${browser.version()}: visible seven; two fresh phone inspections returned zero to one; hidden frames removed`,
    );
  };
  await Promise.race([check(), clientError]);
} finally {
  await browser.close();
}
