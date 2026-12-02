import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { expect, type Page } from "@playwright/test";

export interface ServerInfo {
  base_url: string;
  auth_url: string;
  work_dir: string;
  notes_file: string;
  model: string;
}

const frontendDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const infoPath = path.join(frontendDir, "test-results", "e2e-server.json");

export function readServerInfo(): ServerInfo {
  return JSON.parse(readFileSync(infoPath, "utf8")) as ServerInfo;
}

export interface RuntimeErrorWatch {
  pageErrors: string[];
  consoleErrors: string[];
}

export function watchRuntimeErrors(page: Page): RuntimeErrorWatch {
  const watch: RuntimeErrorWatch = { pageErrors: [], consoleErrors: [] };
  page.on("pageerror", (error) => {
    watch.pageErrors.push(error.message);
  });
  page.on("console", (msg) => {
    if (msg.type() === "error") {
      watch.consoleErrors.push(msg.text());
    }
  });
  return watch;
}

export async function authenticate(page: Page): Promise<ServerInfo> {
  const info = readServerInfo();
  await page.goto(info.auth_url);
  await page.waitForURL((url) => !url.pathname.startsWith("/auth/"));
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

export async function expectNoHorizontalOverflow(page: Page): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    clientWidth: document.documentElement.clientWidth,
  }));
  expect(metrics.scrollWidth).toBeLessThanOrEqual(metrics.clientWidth);
}
