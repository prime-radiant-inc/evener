import { authenticate, expect, settledAgentMessages, test } from "./helpers";

test("hub availability persists while a draft opts into a hub-off instance", async ({ page }) => {
  const info = await authenticate(page);
  const secondaryModel = `fake-secondary/${info.model.split("/")[1]}`;
  const sentinel = "E2E_PROVIDER_AVAILABILITY_7A";

  await page.goto("/settings/credentials");
  const hubToggle = page.getByRole("switch", { name: "fake-secondary", exact: true });
  await expect(hubToggle).toHaveAttribute("aria-checked", "true");
  await hubToggle.click();
  await expect(hubToggle).toHaveAttribute("aria-checked", "false");
  await page.reload();
  await expect(hubToggle).toHaveAttribute("aria-checked", "false");

  await page.goto("/new");
  await page.getByRole("button", { name: /^(?:Working )?[Dd]irectory:/ }).click();
  const pathInput = page.getByRole("textbox", { name: "Path", exact: true });
  await pathInput.fill(info.work_dir);
  await pathInput.press("Enter");
  await page.getByRole("button", { name: "Use this folder", exact: true }).click();

  await page.getByText("Advanced", { exact: true }).click();
  const draftToggle = page.getByRole("switch", { name: "fake-secondary", exact: true });
  await expect(draftToggle).toHaveAttribute("aria-checked", "false");
  await draftToggle.click();
  await expect(draftToggle).toHaveAttribute("aria-checked", "true");

  await page.getByTestId("spawn-model-trigger").click();
  const modelInput = page.getByRole("combobox", { name: "Model" });
  await modelInput.fill("fake-secondary");
  const secondaryOption = page.getByRole("listbox", { name: "Model" }).getByRole("option");
  await expect(secondaryOption).toHaveCount(1);
  await secondaryOption.click();
  await expect(page.getByTestId("spawn-model-value")).toHaveText(secondaryModel);
  const prompt = page.getByRole("textbox", { name: "Prompt", exact: true });
  await prompt.fill(sentinel);
  await page.getByRole("button", { name: "Start", exact: true }).click();
  await page.waitForURL((url) => url.pathname.startsWith("/s/"));
  await expect(settledAgentMessages(page).filter({ hasText: `E2E_REPLY ${sentinel}` })).toBeVisible();

  await page.reload();
  await expect(settledAgentMessages(page).filter({ hasText: `E2E_REPLY ${sentinel}` })).toBeVisible();
  await page.goto("/settings/credentials");
  await expect(hubToggle).toHaveAttribute("aria-checked", "false");
});
