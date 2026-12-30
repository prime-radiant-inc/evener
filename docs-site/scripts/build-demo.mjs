// Builds the interactive demo and the stills the site shows of it, into the
// staged public directory. Run after prepare.mjs, which clears that directory.
// The stills come from the bundle just built, so they always show the workspace
// the demo runs.
import { execFile } from "node:child_process";
import { mkdir, stat } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { chromium } from "@playwright/test";
import { site } from "./prepare.mjs";

const frontend = path.join(site, "../cmd/evener-hub/frontend");
const publicDir = path.join(site, ".generated/public");
const demoDir = path.join(publicDir, "demo");
const stillsDir = path.join(publicDir, "stills");
const ORIGIN = "http://demo.localhost";

async function buildDemo() {
  const vite = path.join(frontend, "node_modules/vite/bin/vite.js");
  await stat(vite).catch(() => {
    throw new Error(
      "The demo needs the frontend install: run `make web-preflight` from the repository root.",
    );
  });
  await promisify(execFile)(
    process.execPath,
    [vite, "build", "--config", "scripts/site-demo.vite.config.mjs", "--outDir", demoDir, "--emptyOutDir"],
    { cwd: frontend, maxBuffer: 32 * 1024 * 1024 },
  );
}

async function openDemo(browser, theme, viewport) {
  const page = await browser.newPage({ viewport, deviceScaleFactor: 2, colorScheme: theme });
  // The bundle is static, so it is served from disk without a listener.
  await page.route(`${ORIGIN}/**`, (route) =>
    route.fulfill({ path: path.join(publicDir, new URL(route.request().url()).pathname) }),
  );
  await page.goto(`${ORIGIN}/demo/index.html?theme=${theme}`);
  await page.getByRole("radio").first().waitFor();
  await page.evaluate(() => document.fonts.ready);
  return page;
}

// The finished session, with its edit and last test run open: the change, then
// the output of the check that passes. The second picture is the same session
// laid out for a phone.
async function captureEvidence(browser, theme) {
  const page = await openDemo(browser, theme, { width: 1000, height: 1000 });
  await page.getByRole("button", { name: /^Show Sessions/ }).click();
  await page.getByText("Fix rounding on the printed").first().click();
  // Tools shows call summaries inside Steps. Leave an already open group alone.
  const steps = page.getByTestId("intent-group").last();
  await steps.waitFor();
  if (!(await steps.evaluate((group) => group.open))) await steps.locator(":scope > summary").click();
  await page.getByRole("button", { name: "Edited tidewatch/printing.py" }).click();
  await page.getByRole("button", { name: "Ran pytest tests/test_print.py" }).last().click();
  // Off the list, so its hover card closes before the capture.
  await page.mouse.move(990, 700);
  await page.evaluate(() => document.activeElement?.blur());
  await captureConversation(page, `evidence-${theme}`);
  await page.setViewportSize({ width: 440, height: 1400 });
  await captureConversation(page, `evidence-phone-${theme}`);
}

async function captureConversation(page, name) {
  // Opened output fades in; wait for it to settle.
  await page.evaluate(() =>
    Promise.all(
      document
        .getAnimations()
        .filter((animation) => animation.effect?.getComputedTiming().endTime !== Infinity)
        .map((animation) => animation.finished.catch(() => {})),
    ),
  );
  const { x, width } = await page.getByRole("region", { name: "Transcript" }).boundingBox();
  const request = await page.getByText("The printed schedule says").boundingBox();
  const answer = await page.getByText("One line changed in").boundingBox();
  await page.locator("[role=tooltip], [data-popover]").waitFor({ state: "detached" });
  const top = request.y - 48;
  await page.screenshot({
    path: path.join(stillsDir, `${name}.png`),
    clip: { x, y: top, width, height: answer.y + answer.height + 24 - top },
  });
}

async function captureStills() {
  await mkdir(stillsDir, { recursive: true });
  const browser = await chromium.launch({ channel: process.env.DOCS_BROWSER_CHANNEL || undefined });
  try {
    // Keep the social preview on the same build as the interactive workspace.
    const preview = await openDemo(browser, "light", { width: 1200, height: 630 });
    await preview.screenshot({ path: path.join(publicDir, "og-card.png"), scale: "css" });
    await preview.close();
    await Promise.all(
      ["light", "dark"].flatMap((theme) => [
        captureEvidence(browser, theme),
        openDemo(browser, theme, { width: 1160, height: 700 }).then((page) =>
          page.screenshot({ path: path.join(stillsDir, `workspace-${theme}.png`) }),
        ),
        openDemo(browser, theme, { width: 390, height: 800 }).then((page) =>
          page.screenshot({ path: path.join(stillsDir, `phone-${theme}.png`) }),
        ),
      ]),
    );
  } finally {
    await browser.close();
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  await buildDemo();
  await captureStills();
  console.log(`Built the demo and its stills in ${publicDir}.`);
}
