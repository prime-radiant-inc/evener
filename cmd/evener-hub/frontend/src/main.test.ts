import { afterEach, expect, test, vi } from "vitest";

// The entry renders App; the install capture under test does not need it, and
// a real root render would need act().
vi.mock("./App", () => ({ App: () => null }));
vi.mock("react-dom/client", () => ({ createRoot: () => ({ render: () => {} }) }));

afterEach(() => {
  document.body.innerHTML = "";
  window.localStorage.removeItem("evener_hub_auth_token");
  vi.unstubAllGlobals();
});

test("the app entry captures a browser install offer before the Clients section mounts", async () => {
  document.body.innerHTML = '<div id="root"></div>';
  // jsdom has no matchMedia; the entry's pinch veto asks it one question.
  vi.stubGlobal("matchMedia", (query: string) => ({ matches: false, media: query }));
  // A fresh module registry so the entry's own import of installPrompt is the
  // instance this test reads, and so the listeners are not doubled by an
  // earlier import in this file.
  vi.resetModules();
  await import("./main");
  const { currentInstallOffer, resetInstallOfferForTests } = await import("./shell/installPrompt");
  resetInstallOfferForTests();

  const event = new Event("beforeinstallprompt", { cancelable: true });
  Object.defineProperties(event, {
    prompt: { value: vi.fn() },
    userChoice: { value: Promise.resolve({ outcome: "accepted", platform: "web" }) },
  });
  window.dispatchEvent(event);

  expect(event.defaultPrevented).toBe(true);
  expect(currentInstallOffer().event).toBe(event);
});

test("the manifest link carries this origin's token", async () => {
  window.localStorage.setItem("evener_hub_auth_token", "origin-marker");
  document.body.innerHTML = '<div id="root"></div><link rel="manifest" href="/manifest.webmanifest">';
  const fetchMock = vi.fn();
  vi.stubGlobal("fetch", fetchMock);
  vi.stubGlobal("matchMedia", (query: string) => ({ matches: false, media: query }));
  vi.resetModules();
  await import("./main");

  const link = document.querySelector<HTMLLinkElement>('link[rel="manifest"]');
  await vi.waitFor(() => {
    const url = new URL(link?.href ?? "", window.location.href);
    expect(url.origin).toBe(window.location.origin);
    expect(url.pathname).toBe("/manifest.webmanifest");
    expect(url.searchParams.get("token")).toBe("origin-marker");
  });
  expect(fetchMock).not.toHaveBeenCalled();
});
