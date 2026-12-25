import { readFileSync } from "node:fs";
import { test as base, expect, type Page } from "@playwright/test";
import { E2E_INFO_FILE } from "./config";

export interface ServerInfo {
  base_url: string;
  auth_url: string;
  work_dir: string;
  notes_file: string;
  model: string;
  finish_url: string;
}

export function readServerInfo(): ServerInfo {
  return JSON.parse(readFileSync(E2E_INFO_FILE, "utf8")) as ServerInfo;
}

export const test = base.extend<{ runtimeErrors: undefined }>({
  runtimeErrors: [
    async ({ page }, use) => {
      const pageErrors: string[] = [];
      const consoleErrors: string[] = [];
      page.on("pageerror", (error) => {
        pageErrors.push(error.message);
      });
      page.on("console", (msg) => {
        if (msg.type() === "error") {
          consoleErrors.push(msg.text());
        }
      });
      await use(undefined);
      expect(pageErrors, "unexpected uncaught page errors").toEqual([]);
      expect(consoleErrors, "unexpected console.error messages").toEqual([]);
    },
    { auto: true },
  ],
});

export { expect };

export async function authenticate(page: Page): Promise<ServerInfo> {
  const info = readServerInfo();
  await page.goto(info.auth_url);
  await page.waitForURL((url) => !url.pathname.startsWith("/auth/"));
  // The shell route mounts behind a dynamic import after the document load
  // event. Wait for its root before returning so a test that immediately
  // navigates away cannot abort the in-flight shell import.
  await page.locator("[data-mobile], [data-desktop-workspace]").waitFor();
  return info;
}

export async function startSession(page: Page, info: ServerInfo, prompt: string): Promise<string> {
  await page.goto("/new");
  await page.getByRole("button", { name: /^(?:Working )?[Dd]irectory:/ }).click();
  const pathInput = page.getByRole("textbox", { name: "Path", exact: true });
  await pathInput.fill(info.work_dir);
  await pathInput.press("Enter");
  await page.getByRole("button", { name: "Use this folder", exact: true }).click();

  const promptBox = page.getByRole("textbox", { name: "Prompt", exact: true });
  await promptBox.click();
  await promptBox.fill(prompt);
  await page.getByRole("button", { name: "Start", exact: true }).click();
  await page.waitForURL((url) => url.pathname.startsWith("/s/"));
  return decodeURIComponent(new URL(page.url()).pathname.slice(3));
}

export async function sendFollowUp(page: Page, message: string): Promise<void> {
  const editor = page.getByRole("textbox", { name: "Message", exact: true });
  await editor.click();
  await editor.fill(message);
  await page.getByTestId("composer-submit").click();
}

export function settledAgentMessages(page: Page) {
  return page.locator('[data-testid="agent-message-item"][data-live="false"]');
}

export function liveAgentMessages(page: Page) {
  return page.locator('[data-testid="agent-message-item"][data-live="true"]');
}

// The scripted model holds the reply to a tool result open after its text.
// This lets the round finish, so the reply settles.
export async function finishHeldReplies(page: Page, info: ServerInfo): Promise<void> {
  const response = await page.request.post(info.finish_url);
  expect(response.ok()).toBe(true);
}

export async function expectNoHorizontalOverflow(page: Page): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    clientWidth: document.documentElement.clientWidth,
  }));
  expect(metrics.scrollWidth).toBeLessThanOrEqual(metrics.clientWidth);
}
