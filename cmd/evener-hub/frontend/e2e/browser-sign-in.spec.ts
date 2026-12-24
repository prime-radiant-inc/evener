import type { BrowserContext, Cookie } from "@playwright/test";
import { authenticate, expect, settledAgentMessages, startSession, test } from "./helpers";

async function hubCookie(context: BrowserContext): Promise<Cookie> {
  const cookies = await context.cookies();
  expect(cookies).toHaveLength(1);
  return cookies[0] as Cookie;
}

test.describe("browser sign-in", () => {
  test("a browser holding the hub token as its cookie keeps working in every tab without it", async ({
    page,
    context,
    browser,
  }) => {
    const info = await authenticate(page);
    const token = decodeURIComponent(new URL(info.auth_url).pathname.slice("/auth/".length));
    const signedIn = await hubCookie(context);
    expect(signedIn.value === token, "sign-in stored the hub token in the cookie").toBe(false);

    // Hand the browser the cookie an earlier hub gave it, then restore two tabs.
    await context.addCookies([{ ...signedIn, value: token }]);
    const secondTab = await context.newPage();
    const [first, second] = await Promise.all([page.goto("/"), secondTab.goto("/new")]);
    expect(first?.status()).toBe(200);
    expect(second?.status()).toBe(200);
    expect((await hubCookie(context)).value === token, "the cookie still holds the hub token").toBe(false);

    // The shell, its assets and the socket all run on the replaced cookie.
    await startSession(secondTab, info, "E2E_SIGN_IN_801");
    await expect(settledAgentMessages(secondTab).filter({ hasText: "E2E_REPLY E2E_SIGN_IN_801" })).toBeVisible();

    const stranger = await browser.newContext();
    const refused = await stranger.request.get(info.base_url);
    expect(refused.status()).toBe(401);
    await stranger.close();
  });

  test("an installed app with its own cookies shares the session of the browser that installed it", async ({
    page,
    context,
    browser,
  }) => {
    const info = await authenticate(page);
    const token = decodeURIComponent(new URL(info.auth_url).pathname.slice("/auth/".length));
    const startURL = await page.evaluate(async () => {
      const href = document.querySelector<HTMLLinkElement>("link[rel=manifest]")?.href ?? "";
      const manifest = (await (await fetch(href)).json()) as { start_url: string };
      return manifest.start_url;
    });
    expect(startURL.includes(token), "the page can read the hub token from the manifest").toBe(false);

    const installed = await browser.newContext({ baseURL: info.base_url });
    const app = await installed.newPage();
    for (let launch = 0; launch < 2; launch++) {
      expect((await app.goto(startURL))?.status()).toBe(200);
      expect(new URL(app.url()).pathname).toBe("/");
      expect((await hubCookie(installed)).value === (await hubCookie(context)).value).toBe(true);
    }
    await installed.close();
  });
});
