import { test, expect } from "@playwright/test";

// Mermaid's async import and layout continue after navigation's load event.
// Observe its completed DOM replacement instead of spending the SVG assertion's
// five-second retry window waiting for that work. The test timeout stays intact.
// The page is settled when `presentSelector` matches and, when an
// `absentSelector` is given, it matches nowhere; the broken-fence fixture,
// whose raw fence stays forever, omits the absent condition.
async function waitForDiagrams(
  page,
  presentSelector = ".vp-doc .mermaid-diagram",
  absentSelector = ".vp-doc .language-mermaid",
) {
  await page.evaluate(
    ({ presentSelector, absentSelector }) =>
      new Promise((resolve) => {
        const complete = () =>
          Boolean(document.querySelector(presentSelector)) &&
          (absentSelector === null ||
            !document.querySelector(absentSelector));
        if (complete()) {
          resolve();
          return;
        }
        const observer = new MutationObserver(() => {
          if (complete()) {
            observer.disconnect();
            resolve();
          }
        });
        observer.observe(document.documentElement, {
          childList: true,
          subtree: true,
        });
      }),
    { presentSelector, absentSelector },
  );
}

test("Mermaid fences render SVG on initial load and client navigation", async ({
  page,
}) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  await page.goto("http://127.0.0.1:4174/evener/");
  await waitForDiagrams(page);
  await expect(page.locator(".vp-doc svg .node")).toHaveCount(3);
  await expect(page.locator(".vp-doc svg")).toBeVisible();
  await page.getByRole("link", { name: "Next page", exact: true }).click();
  await expect(page).toHaveURL(/next/);
  await waitForDiagrams(page);
  await expect(page.locator(".vp-doc svg .messageLine0")).toHaveCount(1);
  await expect(page.locator(".vp-doc svg")).toBeVisible();
  await page.goBack();
  await waitForDiagrams(page);
  await expect(page.locator(".vp-doc svg .node")).toHaveCount(3);
  expect(errors).toEqual([]);
});

test("A fence mermaid cannot parse stays raw, leaks no error diagram, and does not stall later fences", async ({
  page,
}) => {
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  await page.goto("http://127.0.0.1:4174/evener/broken");
  // This page settles when its good fence renders: the broken fence stays raw
  // forever, so the default no-raw-fences predicate cannot apply, and a fixed
  // retry window cannot absorb a cold mermaid import on a slow CI runner.
  await waitForDiagrams(page, ".vp-doc .mermaid-diagram svg .node", null);
  await expect(page.locator(".vp-doc .mermaid-diagram svg .node")).toHaveCount(1);
  // The broken fence stays as its raw code block: no error diagram replaces it.
  await expect(page.locator(".vp-doc .language-mermaid")).toHaveCount(1);
  // Mermaid's temporary render element never leaks into the page body. The
  // good-fence wait above guarantees the sequential loop already attempted the
  // broken fence, so this reads the settled failure, not a pre-render page.
  expect(
    await page.evaluate(() => document.querySelectorAll('[id^="devener-diagram-"]').length),
  ).toBe(0);
  expect(errors).toEqual([]);
});

test("A mermaid label cannot inject forbidden markup into the rendered diagram", async ({
  page,
}) => {
  const imageURL = "http://127.0.0.1:4175/mermaid-exfiltration.png";
  const imageRequests = [];
  const errors = [];
  const dialogs = [];
  await page.route(imageURL, async (route) => {
    imageRequests.push(route.request().url());
    await route.fulfill({ status: 204 });
  });
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("dialog", async (dialog) => {
    dialogs.push(dialog.message());
    await dialog.dismiss();
  });
  await page.goto("http://127.0.0.1:4174/evener/injection");
  await waitForDiagrams(page);
  const diagram = page.locator(".vp-doc .mermaid-diagram");
  await expect(diagram.locator("svg")).toBeVisible();
  await expect(diagram.locator("svg .node")).toHaveCount(2);
  expect(imageRequests).toEqual([]);
  await expect(
    diagram.locator(
      "a, img, image, video, audio, iframe, object, embed, source, track, form, input",
    ),
  ).toHaveCount(0);
  await expect(diagram.locator("[onerror], [onclick], [onload]")).toHaveCount(0);
  expect(
    await diagram.locator("svg").evaluate((svg) =>
      [...svg.querySelectorAll("*")].some((element) =>
        [...element.attributes].some((attribute) =>
          /^\s*javascript:/i.test(attribute.value),
        ),
      ),
    ),
  ).toBe(false);
  await expect(diagram.locator("svg")).toContainText("visible");
  expect(dialogs).toEqual([]);
  expect(errors).toEqual([]);
});
