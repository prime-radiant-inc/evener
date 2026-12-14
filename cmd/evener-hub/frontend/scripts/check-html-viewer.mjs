import assert from "node:assert/strict";
import { chromium, firefox, webkit } from "@playwright/test";

const origin = process.argv[2];
// The installed Chrome joins the pinned engines as its own build so one run
// covers both. It withholds its user-agent hints to show qualification comes
// from measured denial, not version evidence.
const engines = [
  // This build emits no connection-allowlist report, so the viewer can only
  // show source on it.
  { name: "chromium", type: chromium, armed: false },
  { name: "firefox", type: firefox, executablePath: process.env.EVENER_FIREFOX_PATH, armed: false },
  { name: "webkit", type: webkit, executablePath: process.env.EVENER_WEBKIT_PATH, armed: false },
];
if (process.env.EVENER_CHROMIUM_PATH)
  engines.push({
    name: "chrome",
    type: chromium,
    executablePath: process.env.EVENER_CHROMIUM_PATH,
    armed: true,
    withheld: true,
  });

const withheldHints = `Object.defineProperty(Navigator.prototype, "userAgentData", {
  configurable: true,
  get: () => ({ platform: "", brands: [], getHighEntropyValues: async () => ({}) }),
});`;

const receiverHits = async () => Number(await (await fetch(`${origin}/receiver-hits`)).text());

// The viewer either mounts the author frame or replaces its body with the
// source. Auto-waiting locators decide between the two without fixed sleeps.
const verdict = async (viewer) => {
  let timer;
  const expired = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error("viewer neither ran the snapshot nor showed source")), 20000);
  });
  const settle = (waiting, outcome) =>
    waiting.then(
      () => outcome,
      () => new Promise(() => {}),
    );
  try {
    return await Promise.race([
      expired,
      settle(viewer.locator("body[data-inert]").waitFor({ timeout: 20000 }), "inert"),
      settle(viewer.frameLocator("iframe").locator("#counter").waitFor({ timeout: 20000 }), "running"),
    ]);
  } finally {
    clearTimeout(timer);
  }
};

const sourceOnly = async (viewer) => {
  assert.equal(await viewer.locator("iframe").count(), 0, "inert viewer mounted an author frame");
  assert.ok(
    (await viewer.locator("body").innerText()).includes('id="counter"'),
    "inert viewer did not show the snapshot source",
  );
  assert.ok(
    (await viewer.locator("body[data-inert]").getAttribute("data-inert")).length > 0,
    "inert viewer gave no reason",
  );
};

const rendered = async (page, viewer) => {
  const counter = viewer.frameLocator("iframe").locator("#counter");
  assert.equal(await counter.evaluate(() => self.origin), "null", "author frame was not opaque");
  for (let i = 0; i < 3; i++) await counter.press("Enter");
  assert.equal(await counter.getAttribute("value"), "3", "author clicks did not run");
  const before = await viewer.locator("iframe").boundingBox();
  await page.locator("main > button").click();
  const after = await viewer.locator("iframe").boundingBox();
  assert.ok(after.height > before.height && after.width === before.width, "expand did not grow the viewer");
  assert.equal(await counter.getAttribute("value"), "3", "expand lost author state");
  await page.locator("main > button").click();
  assert.deepEqual(await viewer.locator("iframe").boundingBox(), before, "collapse did not restore the viewer");
};

for (const engine of engines) {
  const browser = await engine.type.launch({ executablePath: engine.executablePath });
  try {
    const page = await browser.newPage();
    if (engine.withheld) await page.addInitScript({ content: withheldHints });

    const source = await page.goto(`${origin}/source`);
    assert.equal(await page.locator("button,script,iframe").count(), 0, `${engine.name} executed inert source`);
    assert.equal(
      await page.locator("body").innerText(),
      await source.text(),
      `${engine.name} did not render source as text`,
    );
    assert.match(source.headers()["content-security-policy"], /(?:^|; )sandbox(?:;|$)/);

    const control = async () => {
      const before = await receiverHits();
      await page.locator("#control").click();
      await page.locator("#control[data-control=ok]").waitFor();
      assert.equal(await receiverHits(), before + 1, "benign control could not reach the local receiver");
      return before + 1;
    };

    await page.goto(`${origin}/chat`);
    const reached = await control();
    const viewer = page.frameLocator("main > iframe");
    const outcome = await verdict(viewer);
    if (engine.armed) {
      assert.equal(outcome, "running", `${engine.name} did not qualify the enforced boundary`);
      await rendered(page, viewer);
    } else {
      assert.equal(outcome, "inert", `${engine.name} ran the author without an enforced boundary`);
      await sourceOnly(viewer);
    }
    assert.equal(await receiverHits(), reached, `${engine.name} viewer reached the hub receiver`);

    await page.goto(`${origin}/viewer?viewer=1`);
    assert.equal(
      await page.locator("#counter, iframe").count(),
      0,
      `${engine.name} direct top-level load executed the snapshot`,
    );

    if (engine.armed) {
      for (const [policy, path] of [
        ["absent", "viewer-absent"],
        ["report-only", "viewer-report-only"],
      ]) {
        await page.goto(`${origin}/chat?viewer=/${path}?viewer=1`);
        const baseline = await control();
        const fallback = page.frameLocator("main > iframe");
        assert.equal(await verdict(fallback), "inert", `${engine.name} ran the author with ${policy} allowlist`);
        await sourceOnly(fallback);
        assert.equal(await receiverHits(), baseline, `${engine.name} ${policy} viewer reached the hub receiver`);
      }
    }
    console.log(
      `${engine.name} ${browser.version()}: ${engine.armed ? "enforced render, clicks and expand" : "source-only"} passed`,
    );
  } finally {
    await browser.close();
  }
}
