import assert from "node:assert/strict";
import { chromium, firefox, webkit } from "@playwright/test";

const origin = process.argv[2];
// The installed Chrome joins the pinned engines as its own build so one run
// covers both, and it renders under an untouched policy and under one that
// withholds high-entropy client hints.
const engines = [
  // This build emits no connection-allowlist report, so the viewer can only
  // show source on it.
  { name: "chromium", type: chromium, armed: false },
  { name: "firefox", type: firefox, executablePath: process.env.EVENER_FIREFOX_PATH, armed: false },
  { name: "webkit", type: webkit, executablePath: process.env.EVENER_WEBKIT_PATH, armed: false },
];
if (process.env.EVENER_CHROMIUM_PATH)
  engines.push({ name: "chrome", type: chromium, executablePath: process.env.EVENER_CHROMIUM_PATH, armed: true });

const receiverHits = async () => Number(await (await fetch(`${origin}/receiver-hits`)).text());

// The expected state is known for each engine, so wait for it directly.
const settle = async (viewer, running) => {
  const expected = running ? viewer.frameLocator("iframe").locator("#counter") : viewer.locator("body[data-inert]");
  await expected.waitFor({ timeout: 20000 });
};

// The trusted viewer's own navigator supplies the high-entropy version list
// unless the response policy withholds it.
const hints = async (viewer) =>
  viewer
    .locator("body")
    .evaluate(
      () =>
        navigator.userAgentData?.getHighEntropyValues(["fullVersionList"]).then((v) => v.fullVersionList || []) ?? [],
    );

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
    await settle(viewer, engine.armed);
    if (engine.armed) {
      await rendered(page, viewer);
      assert.ok((await hints(viewer)).length > 0, `${engine.name} viewer did not supply its own version list`);
    } else {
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
        await settle(fallback, false);
        await sourceOnly(fallback);
        assert.equal(await receiverHits(), baseline, `${engine.name} ${policy} viewer reached the hub receiver`);
      }
      await page.goto(`${origin}/chat?viewer=/viewer-withheld?viewer=1`);
      const withheld = page.frameLocator("main > iframe");
      await settle(withheld, true);
      await rendered(page, withheld);
      assert.deepEqual(
        await hints(withheld),
        [],
        `${engine.name} withheld-hint viewer still supplied its version list`,
      );
    }
    console.log(
      `${engine.name} ${browser.version()}: ${engine.armed ? "enforced render, clicks and expand" : "source-only"} passed`,
    );
  } finally {
    await browser.close();
  }
}
