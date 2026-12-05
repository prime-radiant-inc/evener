import assert from "node:assert/strict";
import { chromium, firefox, webkit } from "@playwright/test";

const origin = process.argv[2];
for (const engine of [chromium, firefox, webkit]) {
  const browser = await engine.launch({ executablePath: process.env[`EVENER_${engine.name().toUpperCase()}_PATH`] });
  try {
    const page = await browser.newPage();
    const requests = [];
    page.on("request", (request) => requests.push(request.url()));
    const source = await page.goto(`${origin}/source`);
    assert.equal(await page.locator("button,script,iframe").count(), 0);
    assert.equal(await page.locator("body").innerText(), await source.text());
    assert.match(source.headers()["content-security-policy"], /(?:^|; )sandbox(?:;|$)/);
    const viewerResponse = page.waitForResponse(`${origin}/viewer?viewer=1`);
    await page.goto(`${origin}/chat`);
    assert.match((await viewerResponse).headers()["content-security-policy"], /frame-src 'none'/);
    const viewer = page.frameLocator("main > iframe");
    assert.equal(await viewer.locator("iframe").getAttribute("sandbox"), "allow-scripts");
    const counter = viewer.frameLocator("iframe").locator("#counter");
    for (let i = 0; i < 7; i++) await counter.press("Enter");
    assert.equal(await counter.getAttribute("value"), "7");
    assert.equal(await counter.evaluate(() => self.origin), "null");
    const before = await viewer.locator("iframe").boundingBox();
    await page.locator("main > button").click();
    const after = await viewer.locator("iframe").boundingBox();
    assert.ok(after.height > before.height && after.width === before.width);
    assert.equal(await counter.getAttribute("value"), "7");
    await page.locator("main > button").click();
    assert.deepEqual(await viewer.locator("iframe").boundingBox(), before);
    assert.equal(await counter.getAttribute("value"), "7");
    assert.deepEqual(
      requests.filter((url) => !url.startsWith("about:")),
      ["source", "chat", "viewer?viewer=1"].map((path) => `${origin}/${path}`),
    );
    const observation = await page.evaluate(async () => {
      const hidden = document.createElement("iframe");
      hidden.hidden = true;
      hidden.src = "/viewer?viewer=1#debug";
      const loaded = new Promise((resolve) => (hidden.onload = resolve));
      document.body.append(hidden);
      await loaded;
      const channel = new MessageChannel();
      const outcome = new Promise((resolve) => (channel.port1.onmessage = (event) => resolve(event.data)));
      hidden.contentWindow.postMessage(
        {
          type: "evener:html-debug",
          javascript: `const b = await debug.waitFor(() => document.querySelector("#counter"));const before=b.value;b.click();return [before,b.value];`,
        },
        location.origin,
        [channel.port2],
      );
      return await outcome;
    });
    assert.deepEqual(observation.value, ["0", "1"]);
    assert.equal(await counter.getAttribute("value"), "7");
    console.log(`${engine.name()} ${browser.version()}: inert source and fixed local counter passed`);
  } finally {
    await browser.close();
  }
}
