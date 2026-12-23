import { execFile } from "node:child_process";
import { mkdtemp, readFile, readdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { test, expect } from "@playwright/test";

const PRODUCT_PAGES = ["/", "/surfaces.html", "/capabilities.html", "/install.html", "/security.html", "/try.html"];

function collectErrors(page) {
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  return errors;
}

// Answers the waiting agent and follows its work until the composer is free.
async function answerAgent(workspace) {
  const options = workspace.getByRole("radio");
  const stop = workspace.getByTestId("composer-stop");
  await options.first().check();
  // The question card's only button sends the answers.
  await options.first().locator("xpath=ancestor::*[.//button][1]//button").click();
  await expect(options).toHaveCount(0);
  await expect(stop).toBeVisible();
  await expect(stop).toHaveCount(0, { timeout: 20_000 });
}

test("the home page demo starts on request, plays an answered question through, and follows the color scheme", async ({
  page,
}) => {
  const errors = collectErrors(page);
  await page.goto("/");
  const demo = page.getByTestId("demo");
  await expect(demo.locator("iframe")).toHaveCount(0);
  await expect
    .poll(() => demo.locator("img:visible").evaluate((image) => image.complete && image.naturalWidth > 0))
    .toBe(true);

  await demo.locator("figcaption a").click();
  await expect(page).toHaveURL(/\/$/);
  await answerAgent(demo.frameLocator("iframe"));

  const scheme = () => demo.frameLocator("iframe").locator("html").getAttribute("data-theme");
  const before = await scheme();
  await page.locator(".VPNavBarAppearance .VPSwitchAppearance").click();
  await expect.poll(scheme).not.toBe(before);
  expect(errors).toEqual([]);
});

test("a phone opens the demo full screen, and Back returns to the site", async ({ page }) => {
  const errors = collectErrors(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/");
  await page.getByTestId("demo").locator("figcaption a").click();
  await expect(page).toHaveURL(/\/try\.html$/);
  await answerAgent(page.frameLocator("iframe"));
  await page.goBack();
  await expect(page.getByTestId("demo")).toBeVisible();
  expect(errors).toEqual([]);
});

test("setup shows different steps for each way of reaching a model", async ({ page }) => {
  await page.goto("/install.html");
  const options = page.getByRole("radio");
  const count = await options.count();
  expect(count).toBeGreaterThan(1);
  const seen = new Set();
  for (let index = 0; index < count; index++) {
    await options.nth(index).check();
    seen.add(await page.getByTestId("model-route").innerText());
  }
  expect(seen.size).toBe(count);
});

test("the copy button copies the command beside it", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  await page.goto("/");
  const command = page.locator(".ev-command").first();
  await command.getByRole("button").click();
  await expect
    .poll(() => page.evaluate(() => navigator.clipboard.readText()))
    .toBe(await command.locator("code").innerText());
});

test("the published installer is the repository's, and piping it to sh runs it", async ({ request }) => {
  const published = await (await request.get("/install.sh")).text();
  expect(published).toBe(await readFile(new URL("../../install.sh", import.meta.url), "utf8"));
  // A relative prefix is refused before anything is downloaded, which shows the
  // piped script ran without reaching the network.
  const home = await mkdtemp(path.join(os.tmpdir(), "install-pipe-"));
  try {
    const child = promisify(execFile)("sh", [], { env: { PATH: process.env.PATH, HOME: home, PREFIX: "relative" } });
    child.child.stdin.end(published);
    await expect(child).rejects.toMatchObject({ code: 1 });
    expect(await readdir(home)).toEqual([]);
  } finally {
    await rm(home, { recursive: true, force: true });
  }
});

for (const width of [320, 390, 768, 1280]) {
  test(`product pages fit a ${width}px viewport`, async ({ page }) => {
    const errors = collectErrors(page);
    await page.setViewportSize({ width, height: 844 });
    for (const route of PRODUCT_PAGES) {
      await page.goto(route);
      await expect(page.locator("h1")).toBeVisible();
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    }
    expect(errors).toEqual([]);
  });
}

test("desktop keyboard navigation and local search use evener.org /docs/ routes", async ({
  page,
}) => {
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.goto("/docs/index.html");
  await page.keyboard.press("Tab");
  await expect(page.locator(":focus")).toHaveAttribute("href", "#VPContent");
  await page.getByRole("button", { name: "Search", exact: false }).click();
  const input = page.getByRole("searchbox");
  await expect(input).toBeVisible();
  await input.fill("AppWire");
  await expect(
    page.locator('.VPLocalSearchBox a[href*="/docs/reference/appwire"]').first(),
  ).toBeVisible();
  const options = page.locator('.VPLocalSearchBox [role="option"]');
  await expect(options.first().locator("a")).toHaveAttribute(
    "href",
    /\/docs\/reference\/appwire\.html#/,
  );
  await expect(options.first()).toHaveAttribute("aria-selected", "true");
  await input.press("ArrowDown");
  await expect(options.nth(1)).toHaveAttribute("aria-selected", "true");
  await input.press("ArrowUp");
  await expect(options.first()).toHaveAttribute("aria-selected", "true");
  await input.press("Enter");
  await expect(page).toHaveURL(/\/docs\/reference\/appwire/);
  await expect(page.locator(".vp-doc table").first()).toBeVisible();
  expect(errors).toEqual([]);
});

test("mobile docs navigation opens the collapsed reference and fits the viewport", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/docs/index.html");
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBe(true);
  await page.getByRole("button", { name: "Menu", exact: true }).click();
  const sidebar = page.locator(".VPSidebar");
  const appwire = sidebar.locator('a[href="/docs/reference/appwire.html"]');
  await expect(appwire).toBeHidden();
  await sidebar.locator(".VPSidebarItem.collapsed .caret").click();
  await appwire.click();
  await expect(page).toHaveURL(/\/docs\/reference\/appwire/);
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBe(true);
});

for (const width of [1200, 320, 390]) {
  for (const input of ["pointer", "keyboard"]) {
    test(
      `Job control tool index navigates by ${input} at ${width}px`,
      async ({ page }) => {
        await page.setViewportSize({ width, height: 844 });
        for (const id of ["job_stop", "job_status", "job_watch"]) {
          await page.goto("/docs/job-control.html");
          await expect(page).toHaveURL(/\/docs\/job-control\.html$/);
          await page.evaluate(() => scrollTo(0, 0));
          const index = page.locator(".vp-doc #model-facing-tools + p");
          const link = index.locator(`a[href$="#${id}"]`);
          await expect(link).toHaveCount(1);
          if (input === "pointer") {
            await link.click();
          } else {
            await page.keyboard.press("Tab");
            for (
              let step = 0;
              step < 160 &&
              !(await link.evaluate((el) => el === document.activeElement));
              step++
            ) {
              await page.keyboard.press("Tab");
            }
            await expect(link).toBeFocused();
            await page.keyboard.press("Enter");
          }
          await expect(page).toHaveURL(
            new RegExp(`/docs/job-control\\.html#${id}$`),
          );
          await expect
            .poll(() =>
              page.evaluate((target) => {
                const rect = document
                  .getElementById(target)
                  .getBoundingClientRect();
                const stickyBottom = [
                  ...document.querySelectorAll(".VPNav, .VPLocalNav"),
                ]
                  .filter((el) => {
                    const position = getComputedStyle(el).position;
                    const bounds = el.getBoundingClientRect();
                    return (
                      (position === "fixed" || position === "sticky") &&
                      bounds.top < innerHeight &&
                      bounds.bottom > 0
                    );
                  })
                  .reduce(
                    (bottom, el) =>
                      Math.max(bottom, el.getBoundingClientRect().bottom),
                    0,
                  );
                return (
                  stickyBottom > 0 &&
                  rect.top >= stickyBottom - 1 &&
                  rect.top < innerHeight
                );
              }, id),
            )
            .toBe(true);
        }
      },
    );
  }
}
