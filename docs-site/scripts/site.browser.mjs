import { test, expect } from "@playwright/test";

test("evener.org landing page, install switcher, screenshot tabs, and product pages work cleanly", async ({
  page,
}) => {
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));

  await page.goto("/");
  await expect(page.locator("h1")).toBeVisible();

  // Interactive install command switcher separates prepare/review from run
  const install = page.getByTestId("install-widget");
  await expect(install).toBeVisible();
  const installTabs = install.getByRole("tab");
  await expect(installTabs).toHaveCount(3);
  await expect(installTabs.nth(0)).toHaveAttribute("aria-selected", "true");
  await expect(install.getByTestId("install-prepare")).toContainText("less evener-install.sh");
  await expect(install.getByTestId("install-prepare")).not.toContainText("sh evener-install.sh");
  await expect(install.getByTestId("install-run")).toContainText("EVENER_INSTALL_VERSION=snapshot");
  await installTabs.nth(1).click();
  await expect(installTabs.nth(1)).toHaveAttribute("aria-selected", "true");
  await expect(install.getByTestId("install-run")).toContainText("EVENER_INSTALL_VERSION=latest");

  // Interactive UI showcase tabs load real captured images
  const showcase = page.getByTestId("showcase-window");
  const shotImg = showcase.locator("img");
  await expect(shotImg).toBeVisible();
  const initialSrc = await shotImg.getAttribute("src");
  const showcaseTabs = page.getByRole("tablist", { name: "Interface walkthrough" }).getByRole("tab");
  await expect(showcaseTabs).toHaveCount(4);
  await showcaseTabs.nth(0).click();
  await expect(shotImg).not.toHaveAttribute("src", initialSrc);
  await expect
    .poll(() => shotImg.evaluate((el) => el.complete && el.naturalWidth > 0))
    .toBe(true);

  // Navigate across all product pages with zero page errors and zero overflow
  for (const route of ["/surfaces.html", "/capabilities.html", "/install.html", "/security.html"]) {
    await page.goto(route);
    await expect(page.locator("h1")).toBeVisible();
    expect(
      await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
    ).toBe(true);
  }

  expect(errors).toEqual([]);
});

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

test("mobile navigation fits the viewport on home, product pages, and docs", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  for (const route of ["/", "/surfaces.html", "/capabilities.html", "/install.html", "/security.html"]) {
    await page.goto(route);
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
  }
  await page.goto("/docs/index.html");
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBe(true);
  await page.getByRole("button", { name: "Menu", exact: true }).click();
  await page
    .locator(".VPSidebar")
    .getByRole("link", { name: "AppWire protocol", exact: true })
    .click();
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
