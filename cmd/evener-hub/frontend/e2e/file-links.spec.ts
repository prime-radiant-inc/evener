import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { authenticate, expect, startSession, test } from "./helpers";

function writeFixture(workDir: string, path: string, body: string): void {
  const file = join(workDir, path);
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, body);
}

function documentHash(session: string, cwd: string, path: string): string {
  return `doc:${encodeURIComponent(JSON.stringify({ session, path, cwd }))}`;
}

test("file links keep a clean native destination and open beside on ordinary click", async ({ page }) => {
  const info = await authenticate(page);
  writeFixture(info.work_dir, "docs/report.md", "report body\n");
  const ref = await startSession(page, info, "docs/report.md");
  const link = page.locator('a[href*="#doc:"]').first();
  await expect(link).toBeVisible();

  const href = await link.getAttribute("href");
  const url = new URL(href ?? "", info.base_url);
  expect(url.pathname).toBe(`/s/${encodeURIComponent(ref)}`);
  expect(url.searchParams.get("token")).toBeNull();
  expect(await link.getAttribute("target")).toBe("_blank");
  expect(await link.getAttribute("rel")).toBe("noopener noreferrer");

  const popupPromise = page.context().waitForEvent("page");
  await link.click({ modifiers: [process.platform === "darwin" ? "Meta" : "Control"] });
  const popup = await popupPromise;
  await popup.waitForLoadState();
  await expect(popup).toHaveURL(/\/s\/.*#doc:/);
  expect(new URL(popup.url()).searchParams.get("token")).toBeNull();
  await expect(popup.getByTestId("doc-actions")).toBeVisible();
  await popup.close();

  await link.click();
  await expect(page.getByTestId("doc-actions")).toBeVisible();
});

test("same-session document fragments open after placement without duplicating panes", async ({ page }) => {
  const info = await authenticate(page);
  writeFixture(info.work_dir, "docs/a.md", "first\n");
  writeFixture(info.work_dir, "docs/b.md", "second\n");
  const ref = await startSession(page, info, "ready");
  const deepLink = (path: string) => `/s/${encodeURIComponent(ref)}#${documentHash(ref, info.work_dir, path)}`;

  await page.goto(deepLink("docs/a.md"));
  await expect(page.getByTestId("doc-actions")).toHaveCount(1);

  await page.evaluate(
    (hash) => {
      window.location.hash = hash;
    },
    documentHash(ref, info.work_dir, "docs/b.md"),
  );
  await expect(page.getByTestId("doc-actions")).toHaveCount(2);

  await page.evaluate(
    (hash) => {
      window.location.hash = hash;
    },
    documentHash(ref, info.work_dir, "docs/a.md"),
  );
  await expect(page.getByTestId("doc-actions")).toHaveCount(2);
});

test("mobile same-session document fragments focus the requested document", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const info = await authenticate(page);
  writeFixture(info.work_dir, "docs/a.md", "alpha body\n");
  writeFixture(info.work_dir, "docs/b.md", "beta body\n");
  const ref = await startSession(page, info, "ready");
  const deepLink = (path: string) => `/s/${encodeURIComponent(ref)}#${documentHash(ref, info.work_dir, path)}`;

  await page.goto(deepLink("docs/a.md"));
  await expect(page.getByTestId("doc-actions")).toBeVisible();
  await expect(page.getByText("alpha body")).toBeVisible();

  await page.evaluate(
    (hash) => {
      window.location.hash = hash;
    },
    documentHash(ref, info.work_dir, "docs/b.md"),
  );
  await expect(page.getByText("beta body")).toBeVisible();
  await expect(page.getByText("alpha body")).toHaveCount(0);
  await expect(page.locator('[data-stacked-pane-type="doc"]')).toBeVisible();

  await page.evaluate(
    (hash) => {
      window.location.hash = hash;
    },
    documentHash(ref, info.work_dir, "docs/a.md"),
  );
  await expect(page.getByText("alpha body")).toBeVisible();
  await expect(page.getByText("beta body")).toHaveCount(0);
});
