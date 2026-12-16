import assert from "node:assert/strict";
import { chromium, expect, firefox, webkit } from "@playwright/test";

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

// The browser's own observer must carry the allowlist verdict, because a
// missing report and a non-enforcing one both leave the viewer inert.
const reportDisposition = async (viewer) =>
  viewer.locator("body").evaluate(
    () =>
      new Promise((resolve) => {
        let probe;
        let timer;
        const finish = (value) => {
          clearTimeout(timer);
          probe.remove();
          resolve(value);
        };
        timer = setTimeout(() => finish("none"), 5000);
        addEventListener("message", (event) => {
          if (event.origin !== "null" || !event.data || event.data.type !== "connection-allowlist") return;
          finish(event.data.disposition || "none");
        });
        probe = document.createElement("iframe");
        probe.sandbox = "allow-scripts";
        probe.srcdoc =
          "<script>new ReportingObserver((reports) => { for (const report of reports) if (report.type === 'connection-allowlist') parent.postMessage({ type: report.type, disposition: report.body && report.body.disposition }, '*'); }, { types: ['connection-allowlist'] }).observe();" +
          "const pc = new RTCPeerConnection({ iceServers: [] }); pc.createDataChannel('allowlist-check'); pc.createOffer().then((offer) => pc.setLocalDescription(offer)).catch(() => {});</" +
          "script>";
        document.body.append(probe);
      }),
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
  // The viewer height now follows the author content, so its size hint must
  // settle before the expand and collapse boxes are comparable.
  await page.waitForFunction(
    () => document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height") !== "",
    null,
    { timeout: 5000 },
  );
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
    // Counts are read before the first navigation so a request made while a
    // page loads cannot be mistaken for the benign control.
    let expected = await receiverHits();
    const unchanged = async (phase) =>
      assert.equal(await receiverHits(), expected, `${engine.name} ${phase} reached the hub receiver`);
    const control = async () => {
      await page.locator("#control").click();
      await page.locator("#control[data-control=ok]").waitFor();
      expected += 1;
      assert.equal(
        await receiverHits(),
        expected,
        `${engine.name} benign control did not reach the local receiver once`,
      );
    };

    const source = await page.goto(`${origin}/source`);
    assert.equal(await page.locator("button,script,iframe").count(), 0, `${engine.name} executed inert source`);
    assert.equal(
      await page.locator("body").innerText(),
      await source.text(),
      `${engine.name} did not render source as text`,
    );
    assert.match(source.headers()["content-security-policy"], /(?:^|; )sandbox(?:;|$)/);
    await unchanged("source load");

    await page.goto(`${origin}/chat`);
    await unchanged("chat load");
    await control();
    const viewer = page.frameLocator("#seat iframe");
    await settle(viewer, engine.armed);
    if (engine.armed) {
      await rendered(page, viewer);
      assert.ok((await hints(viewer)).length > 0, `${engine.name} viewer did not supply its own version list`);
    } else {
      await sourceOnly(viewer);
    }
    await unchanged("viewer");

    await page.goto(`${origin}/viewer?viewer=1`);
    assert.equal(
      await page.locator("#counter, iframe").count(),
      0,
      `${engine.name} direct top-level load executed the snapshot`,
    );
    await unchanged("top-level viewer");

    if (engine.armed) {
      for (const [policy, path, disposition] of [
        ["absent", "viewer-absent", "none"],
        ["report-only", "viewer-report-only", "report"],
      ]) {
        await page.goto(`${origin}/chat?viewer=/${path}?viewer=1`);
        await unchanged(`${policy} load`);
        const fallback = page.frameLocator("#seat iframe");
        await settle(fallback, false);
        assert.equal(await reportDisposition(fallback), disposition, `${engine.name} ${policy} allowlist report`);
        await sourceOnly(fallback);
        await unchanged(`${policy} viewer`);
      }
      await page.goto(`${origin}/chat?viewer=/viewer-withheld?viewer=1`);
      await unchanged("withheld load");
      const withheld = page.frameLocator("#seat iframe");
      await settle(withheld, true);
      await rendered(page, withheld);
      assert.deepEqual(
        await hints(withheld),
        [],
        `${engine.name} withheld-hint viewer still supplied its version list`,
      );
      await unchanged("withheld viewer");

      // The live frame sizes to author content: it follows flow growth and
      // shrinkage, keeps viewport-based content at its initial size, and
      // caps one long document at two screen heights.
      const height = async () => (await page.locator("#seat iframe").boundingBox()).height;
      const heightSettles = (target) =>
        page.waitForFunction(
          (t) => Math.abs(document.querySelector("#seat iframe").getBoundingClientRect().height - t) <= 3,
          target,
          { timeout: 5000 },
        );
      // Viewport-dependent apps settle on one fixed point; sample only once the
      // size stops moving, so an app that never settles still fails.
      const sizeSettles = () =>
        page.waitForFunction(
          () =>
            new Promise((resolve) => {
              const el = document.querySelector("#seat iframe");
              let last = el.getBoundingClientRect().height;
              let stable = 0;
              const tick = () => {
                const height = el.getBoundingClientRect().height;
                stable = Math.abs(height - last) <= 1 ? stable + 1 : 0;
                last = height;
                if (stable >= 5) return resolve(true);
                requestAnimationFrame(tick);
              };
              requestAnimationFrame(tick);
            }),
          null,
          { timeout: 5000 },
        );
      const openRaw = async (path) => {
        await page.goto(`${origin}/chat?viewer=/${path}?viewer=1`);
        const app = page.frameLocator("#seat iframe");
        await settle(app, true);
        return app;
      };
      const openApp = async (path) => {
        const app = await openRaw(path);
        await page.waitForFunction(
          () => document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height") !== "",
          null,
          { timeout: 5000 },
        );
        await sizeSettles();
        return app;
      };
      const flow = await openApp("app-flow");
      const before = await height();
      assert.ok(Math.abs(before - 380) <= 3, `${engine.name} flow app did not size to content: ${before}`);
      await flow.frameLocator("iframe").locator("#toggle").click();
      await heightSettles(980);
      const grown = await height();
      assert.ok(grown > before, `${engine.name} added flow did not grow the viewer`);
      assert.ok(
        (await flow
          .frameLocator("iframe")
          .locator("body")
          .evaluate(() => document.documentElement.scrollHeight - innerHeight)) <= 1,
        "grown frame clips author content",
      );
      await flow.frameLocator("iframe").locator("#toggle").click();
      await heightSettles(380);
      const shrunk = await height();
      assert.ok(shrunk < grown, `${engine.name} removed flow did not shrink the viewer`);
      assert.ok(Math.abs(shrunk - before) <= 3, "shrunk viewer did not return to its content size");
      await flow.frameLocator("iframe").locator("#noise").click();
      await page.waitForTimeout(300);
      assert.ok(
        Math.abs((await height()) - shrunk) <= 3,
        `${engine.name} unrelated or unbounded child messages changed the size`,
      );
      await page.locator("#foreign").dispatchEvent("click");
      await page.waitForTimeout(300);
      assert.ok(
        Math.abs((await height()) - shrunk) <= 3,
        `${engine.name} a valid hint from an unrelated window changed the size`,
      );

      // The dashboard root fills the frame and reserves its scrollbar gutter, so
      // a delayed class-driven height transition never resizes the root. Only
      // the transition's end reports the final size, and the frame must follow
      // the author's settled extent.
      const dashboardFailures = [];
      for (const [path, grew, panelHeight] of [
        ["app-dashboard-grow", true, 900],
        ["app-dashboard-shrink", false, 120],
      ]) {
        const dashboard = await openApp(path);
        const author = dashboard.frameLocator("iframe");
        const extent = () =>
          author
            .locator("body")
            .evaluate(() => Math.max(document.body.getBoundingClientRect().height, document.body.scrollHeight));
        const before = await height();
        const beforeExtent = await extent();
        await author.locator("#toggle").click();
        // Wait for the real transition to reach its final geometry; the viewer
        // remeasures when it ends.
        await expect(author.locator("#panel")).toHaveCSS("height", `${panelHeight}px`, { timeout: 5000 });
        await sizeSettles();
        const afterExtent = await extent();
        const after = await height();
        const hint = await page
          .locator("#seat iframe")
          .evaluate((el) => el.style.getPropertyValue("--snapshot-height"));
        assert.ok(
          grew ? afterExtent > beforeExtent + 500 : afterExtent < beforeExtent - 500,
          `${engine.name} ${path} transition did not move the author extent: ${beforeExtent}px`,
        );
        if (Math.abs(after - afterExtent) > 3)
          dashboardFailures.push(
            `${engine.name} ${path} frame stayed at ${after}px (before ${before}px, hint ${hint}) while the author extent settled at ${afterExtent}px`,
          );
      }
      assert.deepEqual(dashboardFailures, []);

      // A late image load grows the author overflow without a mutation or root
      // resize, so only the load can report it. The scheme switch selects the
      // tall source of an existing picture.
      await page.emulateMedia({ colorScheme: "light" });
      const image = await openApp("app-image");
      await page.waitForFunction(() => {
        const el = document.querySelector("#seat iframe");
        const hint = Number.parseFloat(el.style.getPropertyValue("--snapshot-height"));
        return Math.abs(el.getBoundingClientRect().height - hint) <= 1;
      });
      const beforeImage = await height();
      await page.emulateMedia({ colorScheme: "dark" });
      const natural = await image
        .frameLocator("iframe")
        .locator("img")
        .evaluate(
          (el) =>
            new Promise((resolve, reject) => {
              const timer = setTimeout(() => reject(new Error("image source did not switch")), 10000);
              const ready = () => {
                if (el.naturalHeight < 500) return;
                clearTimeout(timer);
                resolve(el.naturalHeight);
              };
              el.addEventListener("load", ready);
              ready();
            }),
        );
      assert.ok(natural >= 500, `${engine.name} late image did not load`);
      await page.waitForFunction(
        (start) => document.querySelector("#seat iframe").getBoundingClientRect().height >= start + 500,
        beforeImage,
        { timeout: 10000 },
      );
      await page.emulateMedia({ colorScheme: "light" });

      // A real author mutation during a height change is a distinct signal, even
      // when the two deltas cancel. The seat starts at 400px, so the author's
      // first measurement already sits at that height when the collapse lands.
      await page.goto(`${origin}/chat?viewer=/app-collapse?viewer=1&frame=400`);
      const collapse = page.frameLocator("#seat iframe");
      await settle(collapse, true);
      await page.waitForFunction(
        () => document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height") !== "",
        null,
        { timeout: 5000 },
      );
      await page.locator("#frame500").dispatchEvent("click");
      await page.waitForFunction(
        () =>
          Math.abs(
            Number.parseFloat(document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height")) - 430,
          ) <= 3,
        null,
        { timeout: 5000 },
      );

      // A real collapse that lands with the requested height is still a content
      // change; no distinct outstanding request marks it.
      await page.goto(`${origin}/chat?viewer=/app-collapse-request?viewer=1&frame=400`);
      const landing = page.frameLocator("#seat iframe");
      await settle(landing, true);
      await page.waitForFunction(
        () => document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height") !== "",
        null,
        { timeout: 5000 },
      );
      await page.locator("#frame500").dispatchEvent("click");
      await page.waitForFunction(
        () =>
          Math.abs(
            Number.parseFloat(document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height")) - 400,
          ) <= 3,
        null,
        { timeout: 5000 },
      );

      // A rule-only height change resizes the root without a mutation, load, or
      // width change, so only the root observer can report the taller block.
      const rule = await openApp("app-insert-rule");
      const beforeRule = await height();
      const ruleFrame = rule.frameLocator("iframe");
      const block = ruleFrame.locator("#block");
      await ruleFrame.locator("#grow").dispatchEvent("click");
      assert.ok(
        Math.abs((await block.evaluate((el) => el.getBoundingClientRect().height)) - 300) <= 1,
        `${engine.name} insert-rule block did not grow to 300px`,
      );
      await heightSettles(beforeRule + 200);

      // Viewport-dependent content must settle instead of alternating as each
      // applied hint changes the viewport that produced it; height media queries
      // and a height-dependent block are the same feedback. A capped applied
      // height is not the requested size, so the ceiling is one more cycle.
      for (const path of [
        "app-loop",
        "app-media",
        "app-resize-loop",
        "app-ceiling-loop",
        "app-resize-ceiling",
        "app-bands",
      ]) {
        const app = await openApp(path);
        const cycles = await page.locator("#seat iframe").evaluate(async (el) => {
          const seen = [];
          for (let i = 0; i < 40; i++) {
            seen.push(el.getBoundingClientRect().height);
            await new Promise((next) => requestAnimationFrame(next));
          }
          return [Math.min(...seen), Math.max(...seen)];
        });
        assert.ok(cycles[1] - cycles[0] <= 1, `${engine.name} ${path} viewport-dependent size alternated: ${cycles}`);
        assert.ok(
          (await app
            .frameLocator("iframe")
            .locator("body")
            .evaluate(() => document.documentElement.scrollHeight - innerHeight)) <= 1,
          `${engine.name} ${path} settled with author content clipped`,
        );
      }

      // A correction applies only to the height that produced it: a later
      // height-only resize with its own mutation must still report the shrink.
      await page.goto(`${origin}/chat?viewer=/app-carried?viewer=1&frame=400`);
      const carried = page.frameLocator("#seat iframe");
      await settle(carried, true);
      const resizeSeat = (px) =>
        page.locator("#seat iframe").evaluate((el, height) => (el.style.height = `${height}px`), px);
      const hintSettles = (target) =>
        page.waitForFunction(
          (t) =>
            Math.abs(
              Number.parseFloat(document.querySelector("#seat iframe").style.getPropertyValue("--snapshot-height")) - t,
            ) <= 3,
          target,
          { timeout: 5000 },
        );
      await resizeSeat(500);
      await hintSettles(600);
      await resizeSeat(700);
      await hintSettles(450);

      // The author grows as the seat height changes at a size the viewer never
      // applied, so a later genuine shrink must still report.
      await page.goto(`${origin}/chat?viewer=/app-stale-growth?viewer=1&frame=1440`);
      const stale = page.frameLocator("#seat iframe");
      await settle(stale, true);
      await hintSettles(2000);
      await resizeSeat(1400);
      await hintSettles(2100);
      await resizeSeat(1500);
      await hintSettles(1200);

      // A growth the viewer applied arms a correction that must not outlive the
      // measurement where the applied hint settled: the app grows to the size
      // its first measurement reported, the viewer applies that hint, and a
      // later genuine shrink at another height must still report.
      await page.goto(`${origin}/chat?viewer=/app-stale-grew?viewer=1&frame=400`);
      const settledGrowth = page.frameLocator("#seat iframe");
      await settle(settledGrowth, true);
      await hintSettles(500);
      await resizeSeat(500);
      await hintSettles(600);
      await page.locator("#seat iframe").evaluate((el) => el.style.removeProperty("height"));
      await heightSettles(600);
      // The tracking measure for the applied height runs before the author's
      // next animation frame, so wait for that frame before resizing again.
      await settledGrowth
        .frameLocator("iframe")
        .locator("body")
        .evaluate(() => new Promise((resolve) => requestAnimationFrame(resolve)));
      await resizeSeat(700);
      await hintSettles(450);
      assert.equal(
        await settledGrowth
          .frameLocator("iframe")
          .locator("body")
          .evaluate(() => document.body.scrollHeight),
        450,
        `${engine.name} settled growth reported a height the author did not reach`,
      );

      // A handler that sets a block to the frame height adds the toolbar to
      // each measurement; repeated matching deltas must not ratchet to the cap.
      // A viewport-relative block grows by more than the viewport delta, so a
      // differing delta must not ratchet either.
      for (const path of ["app-ratchet", "app-ratio", "app-ratio-fractional"]) {
        await openApp(path);
        const ratchet = await height();
        assert.ok(
          ratchet < 2 * (await page.viewportSize()).height,
          `${engine.name} ${path} ratcheted to the ceiling: ${ratchet}`,
        );
      }

      // A width change is reflow even when the author content height follows it.
      await openApp("app-reflow");
      const wide = await height();
      await page.locator("#width").dispatchEvent("click");
      await heightSettles(270);
      const narrow = await height();
      assert.ok(narrow < wide - 500, `${engine.name} narrowing the seat did not reflow the author content`);
      await page.locator("#width").dispatchEvent("click");
      await heightSettles(wide);

      // A fixed root has no in-flow content: its margins must not become the size.
      await openRaw("app-fixed");
      const fixedInitial = await height();
      await page.waitForTimeout(400);
      assert.ok(
        Math.abs((await height()) - fixedInitial) <= 1,
        `${engine.name} margin-only content changed the size: ${fixedInitial} -> ${await height()}`,
      );
      assert.equal(
        await page.locator("#seat iframe").evaluate((el) => el.style.getPropertyValue("--snapshot-height")),
        "",
        `${engine.name} margin-only content produced a size hint`,
      );

      await openApp("app-viewport");
      const initial = await height();
      await page.waitForTimeout(400);
      assert.ok(Math.abs((await height()) - initial) <= 1, "viewport-based content did not keep a stable height");
      await page.locator("main > button").click();
      await heightSettles((await page.viewportSize()).height * 0.8);
      await page.locator("main > button").click();
      await heightSettles(initial);
      assert.ok(Math.abs((await height()) - initial) <= 3, "collapse did not restore the viewport-based app");

      const capped = await openApp("app-tall");
      const viewport = await page.viewportSize();
      await heightSettles(2 * viewport.height);
      const tall = await height();
      assert.ok(tall <= 2 * viewport.height + 1, `${engine.name} long app exceeded the two-screen ceiling`);
      assert.ok(tall >= 2 * viewport.height - 3, `${engine.name} long app did not reach the ceiling`);
      await capped
        .frameLocator("iframe")
        .locator("body")
        .evaluate(() => scrollTo(0, 800));
      await capped
        .frameLocator("iframe")
        .locator("body")
        .evaluate(() => {
          const grown = document.createElement("div");
          grown.style.height = "10px";
          document.body.appendChild(grown);
        });
      await page.waitForTimeout(300);
      assert.ok(Math.abs((await height()) - tall) <= 3, "resize while the capped app scrolled changed its size");
      await unchanged("sizing apps");
    }
    await unchanged("end of run");
    console.log(
      `${engine.name} ${browser.version()}: ${engine.armed ? "enforced render, clicks and expand" : "source-only"} passed`,
    );
  } finally {
    await browser.close();
  }
}
