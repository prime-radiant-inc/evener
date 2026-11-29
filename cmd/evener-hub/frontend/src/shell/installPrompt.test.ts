import { afterEach, expect, test, vi } from "vitest";
import {
  captureInstallPrompt,
  currentInstallOffer,
  detectInstallPlatform,
  resetInstallOfferForTests,
  showInstallPrompt,
} from "./installPrompt";

let stop: (() => void) | undefined;

afterEach(() => {
  stop?.();
  stop = undefined;
  resetInstallOfferForTests();
});

function installableEvent(outcome: "accepted" | "dismissed" = "accepted") {
  const event = new Event("beforeinstallprompt", { cancelable: true });
  const prompt = vi.fn().mockResolvedValue(undefined);
  Object.defineProperties(event, {
    prompt: { value: prompt },
    userChoice: { value: Promise.resolve({ outcome, platform: "web" }) },
  });
  return { event, prompt };
}

test("captures the browser's install offer and suppresses its mini-infobar", () => {
  stop = captureInstallPrompt(window);
  const { event } = installableEvent();
  window.dispatchEvent(event);
  expect(event.defaultPrevented).toBe(true);
  expect(currentInstallOffer().event).not.toBeNull();
});

test("shows the prompt once and clears the single-use event after a dismissal", async () => {
  stop = captureInstallPrompt(window);
  const { event, prompt } = installableEvent("dismissed");
  window.dispatchEvent(event);

  expect(await showInstallPrompt()).toBe("dismissed");
  expect(prompt).toHaveBeenCalledTimes(1);
  expect(currentInstallOffer().event).toBeNull();
  expect(await showInstallPrompt()).toBe("unavailable");
});

test("an accepted install marks the app installed", async () => {
  stop = captureInstallPrompt(window);
  const { event } = installableEvent("accepted");
  window.dispatchEvent(event);

  expect(await showInstallPrompt()).toBe("accepted");
  expect(currentInstallOffer().event).toBeNull();
  expect(currentInstallOffer().installed).toBe(true);
});

test("the browser's appinstalled event marks the app installed", () => {
  stop = captureInstallPrompt(window);
  window.dispatchEvent(new Event("appinstalled"));
  expect(currentInstallOffer().installed).toBe(true);
});

test("reports the app installed when the page runs from an iOS Home Screen window", () => {
  Object.defineProperty(navigator, "standalone", { value: true, configurable: true });
  try {
    stop = captureInstallPrompt(window);
    expect(currentInstallOffer().installed).toBe(true);
  } finally {
    Reflect.deleteProperty(navigator, "standalone");
  }
});

test("reports the app installed inside the native shell", () => {
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  try {
    stop = captureInstallPrompt(window);
    expect(currentInstallOffer().installed).toBe(true);
  } finally {
    agent.mockRestore();
  }
});

function mockNavigator(userAgent: string, maxTouchPoints = 0): Navigator {
  return { userAgent, maxTouchPoints } as Navigator;
}

test.each([
  ["Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Safari/605.1.15", 5, "ios"],
  ["Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) Safari/605.1.15", 5, "ios"],
  ["Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Version/17.0 Safari/605.1.15", 5, "ipados"],
  ["Mozilla/5.0 (Linux; Android 14) Chrome/120.0.0.0 Mobile Safari/537.36", 5, "android"],
  ["Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Version/17.0 Safari/605.1.15", 0, "macos-safari"],
  ["Mozilla/5.0 (X11; Linux x86_64) Chrome/120.0.0.0 Safari/537.36", 0, "chromium"],
  ["Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.0.0", 0, "chromium"],
  ["Mozilla/5.0 (X11; Linux x86_64; rv:120.0) Gecko/20100101 Firefox/120.0", 0, "other"],
] as const)("maps %s with %s touch points to %s", (userAgent, maxTouchPoints, expected) => {
  expect(detectInstallPlatform(mockNavigator(userAgent, maxTouchPoints))).toBe(expected);
});
