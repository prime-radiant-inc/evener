import { WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { cleanup, fireEvent, type RenderOptions, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ClientProvider } from "../../../shell/clientContext";
import { captureInstallPrompt, resetInstallOfferForTests } from "../../../shell/installPrompt";
import { PaneDocumentContext } from "../../../shell/paneDocument";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { emptyStateReasons } from "../../../widgets/emptystate/emptyStateTestUtils";
import { ClientsSection } from "./clients";
import { statusReasons } from "./reasonTestUtils";

// Lets one test simulate a rejected `import("qrcode.react")` chunk load: the
// mock only throws while the flag is set, so every other test imports the
// real renderer untouched.
const qrChunkControl = vi.hoisted(() => ({
  failChunkLoad: false,
  error: new Error("Simulated QR chunk load failure"),
}));

vi.mock("qrcode.react", async (importOriginal) => {
  if (qrChunkControl.failChunkLoad) {
    throw qrChunkControl.error;
  }
  return importOriginal();
});

// Vitest's mocker builds its wrapper error in the runner's realm, not the test
// file's VM context, so `instanceof Error` is false for it under the vmThreads
// pool. The Error brand survives the realm boundary.
function isError(value: unknown): value is Error {
  return Object.prototype.toString.call(value) === "[object Error]";
}

let client: FakeClient;

beforeEach(() => {
  client = new FakeClient("ready");
  connectionStore.getState().connect(client);
  resetInstallOfferForTests();
  // The section reads the hub manifest only when the pairing RPC cannot
  // mint a link; a 404 keeps every other case on the pairing path.
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => ({ ok: false, json: async () => ({}) })),
  );
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetInstallOfferForTests();
  window.localStorage.removeItem("evener_hub_auth_token");
  vi.unstubAllGlobals();
});

function renderClientsSection() {
  render(
    <ClientProvider client={client}>
      <ClientsSection />
    </ClientProvider>,
  );
}

test("keeps the pairing link usable when the QR chunk fails to load", async () => {
  // Vitest wraps the rejected mock factory; assert both that wrapper and the
  // original failure instead of accepting an arbitrary QR rendering error.
  const mockErrorMessage =
    '[vitest] There was an error when mocking a module. If you are using "vi.mock" factory, make sure there are no top level variables inside, since this call is hoisted to top of the file. Read more: https://vitest.dev/api/vi.html#vi-mock';
  const onCaughtError = vi.fn<NonNullable<RenderOptions["onCaughtError"]>>((error, info) => {
    if (!isError(error) || error.message !== mockErrorMessage || error.cause !== qrChunkControl.error) {
      console.error(error, info);
    }
  });
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));

  // This test must run before any other test in this file resolves the real
  // `import("qrcode.react")`: React.lazy caches the resolved chunk process-
  // wide, so once an earlier test renders the QR the chunk-failure path can
  // no longer be simulated in this module registry.
  qrChunkControl.failChunkLoad = true;
  vi.resetModules();
  try {
    const [
      { ClientsSection: FreshClientsSection },
      { ClientProvider: FreshClientProvider },
      { connectionStore: freshConnections },
    ] = await Promise.all([
      import("./clients"),
      import("../../../shell/clientContext"),
      import("../../../stores/connection"),
    ]);
    freshConnections.getState().connect(client);
    render(
      <FreshClientProvider client={client}>
        <FreshClientsSection />
      </FreshClientProvider>,
      { onCaughtError },
    );

    // The failure stays scoped to the QR slot: an error fallback instead of
    // the QR, with the section and its copy-pairing-link action intact.
    await waitFor(() => expect(statusReasons(document.body)).toEqual(["unavailable"]));
    expect(emptyStateReasons(document.body)).toEqual([]);
    expect(screen.getByRole("button", { name: "Copy link" })).toBeTruthy();
    expect(screen.getByRole("region", { name: "Pair a phone" })).toBeTruthy();
    expect(screen.queryByRole("img", { name: "Pairing QR code" })).toBeNull();
    expect(onCaughtError).toHaveBeenCalledTimes(1);
    const caughtError = onCaughtError.mock.calls[0]?.[0];
    expect(isError(caughtError)).toBe(true);
    expect(caughtError).toHaveProperty("message", mockErrorMessage);
    expect((caughtError as Error).cause).toBe(qrChunkControl.error);
  } finally {
    qrChunkControl.failChunkLoad = false;
  }
});

test("renders HTTP observation and reusable-capability warnings for a mixed-case scheme", async () => {
  const authURL = "HTTP://192.168.1.20:9180/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));

  renderClientsSection();

  expect(await screen.findByRole("img", { name: "Pairing QR code" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Copy link" })).toBeTruthy();
  expect(screen.getByTestId("clients-http-warning")).toBeTruthy();
  expect(screen.getByTestId("clients-reuse-warning")).toBeTruthy();
  expect(client.calls).toEqual([{ method: "evener/mobile/pairing", params: { origin: window.location.origin } }]);
});

test("renders the reusable-capability warning for HTTPS without the HTTP observation warning", async () => {
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));

  renderClientsSection();

  expect(await screen.findByRole("img", { name: "Pairing QR code" })).toBeTruthy();
  expect(screen.getByTestId("clients-reuse-warning")).toBeTruthy();
  expect(screen.queryByTestId("clients-http-warning")).toBeNull();
});

test("renders resolved QR svg output inside the labelled image wrapper", async () => {
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));

  renderClientsSection();

  const wrapper = await screen.findByRole("img", { name: "Pairing QR code" });
  // The lazy QR chunk resolved past its Skeleton fallback: a real svg with
  // encoded modules rendered inside the labelled wrapper.
  const svg = wrapper.querySelector("svg");
  if (svg === null) throw new Error("expected the resolved QR svg inside the labelled wrapper");
  expect(svg.querySelector("path")).not.toBeNull();
});

test("does not offer a direct credential QR when no destination is available", async () => {
  client.on("evener/mobile/pairing", () => {
    throw new WireError("mobile pairing requires a reachable non-loopback Hub origin", -32013, {
      evenerErrorInfo: "conflict",
    });
  });

  renderClientsSection();

  await waitFor(() => expect(emptyStateReasons(document.body)).toEqual(["needs-configuration"]));
  expect(screen.queryByRole("img", { name: "Pairing QR code" })).toBeNull();
});

test("shows the key-bearing hub link in full", async () => {
  const authURL = "http://192.168.1.20:9180/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));

  renderClientsSection();

  expect(await screen.findByText(authURL)).toBeTruthy();
  expect(screen.getByText("http://192.168.1.20:9180")).toBeTruthy();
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

test("offers the browser's install prompt when one was captured", async () => {
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));
  const stop = captureInstallPrompt(window);
  try {
    const { event, prompt } = installableEvent();
    window.dispatchEvent(event);

    renderClientsSection();

    await screen.findByRole("img", { name: "Pairing QR code" });
    fireEvent.click(screen.getByRole("button", { name: "Install app" }));
    await waitFor(() => expect(prompt).toHaveBeenCalledTimes(1));
  } finally {
    stop();
  }
});

test("falls back to the platform steps in a popped-out pane without discarding the captured offer", async () => {
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));
  const stop = captureInstallPrompt(window);
  const poppedOut = document.implementation.createHTMLDocument("popped-out settings");
  try {
    const { event, prompt } = installableEvent();
    window.dispatchEvent(event);

    render(
      <ClientProvider client={client}>
        <PaneDocumentContext.Provider value={poppedOut}>
          <ClientsSection />
        </PaneDocumentContext.Provider>
      </ClientProvider>,
    );

    await screen.findByRole("img", { name: "Pairing QR code" });
    expect(screen.queryByRole("button", { name: "Install app" })).toBeNull();
    expect(screen.getByTestId("clients-install-steps")).toBeTruthy();
    expect(prompt).not.toHaveBeenCalled();

    // The offer belongs to the opener window and was not spent by the popout:
    // the same page still offers the browser's prompt where it can be shown.
    cleanup();
    renderClientsSection();
    await screen.findByRole("img", { name: "Pairing QR code" });
    fireEvent.click(screen.getByRole("button", { name: "Install app" }));
    await waitFor(() => expect(prompt).toHaveBeenCalledTimes(1));
  } finally {
    stop();
  }
});

test("shows install steps when the browser offers no install prompt", async () => {
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));

  renderClientsSection();

  await screen.findByRole("img", { name: "Pairing QR code" });
  expect(screen.queryByRole("button", { name: "Install app" })).toBeNull();
  expect(screen.getByTestId("clients-install-steps")).toBeTruthy();
});

test("keeps the install action when the hub has no reachable pairing address", async () => {
  client.on("evener/mobile/pairing", () => {
    throw new WireError("mobile pairing requires a reachable non-loopback Hub origin", -32013, {
      evenerErrorInfo: "conflict",
    });
  });

  renderClientsSection();

  await waitFor(() => expect(emptyStateReasons(document.body)).toEqual(["needs-configuration"]));
  expect(screen.getByTestId("clients-install-steps")).toBeTruthy();
  expect(screen.getByRole("region", { name: "Sound pairing" })).toBeTruthy();
});

test("shows the install action while the pairing request is still pending", () => {
  client.on("evener/mobile/pairing", () => new Promise<never>(() => {}));

  renderClientsSection();

  expect(screen.getByTestId("clients-install-steps")).toBeTruthy();
});

test("shows the hub's own sign-in link on a hub the phone cannot reach", async () => {
  window.localStorage.setItem("evener_hub_auth_token", "origin-marker");
  client.on("evener/mobile/pairing", () => {
    throw new WireError("mobile pairing requires a reachable non-loopback Hub origin", -32013, {
      evenerErrorInfo: "conflict",
    });
  });
  const requests: URL[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string) => {
      requests.push(new URL(input, window.location.origin));
      return {
        ok: true,
        json: async () => ({ start_url: "/auth/tok-123?next=%2F" }),
      };
    }),
  );

  renderClientsSection();

  await waitFor(() => expect(emptyStateReasons(document.body)).toEqual(["needs-configuration"]));
  expect(requests[0]?.origin).toBe(window.location.origin);
  expect(requests[0]?.pathname).toBe("/manifest.webmanifest");
  expect(requests[0]?.searchParams.get("token")).toBe("origin-marker");
  const expected = new URL("/auth/tok-123?next=%2F", window.location.origin).toString();
  expect(screen.getByText(expected)).toBeTruthy();
  expect(screen.getByRole("button", { name: "Copy link" })).toBeTruthy();
});

test("tells an already-installed app that it is installed", async () => {
  const authURL = "https://hub.example.test/auth/mobile-secret";
  client.on("evener/mobile/pairing", () => ({ authUrl: authURL }));
  const agent = vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
  const stop = captureInstallPrompt(window);
  try {
    renderClientsSection();

    expect(await screen.findByTestId("clients-installed")).toBeTruthy();
    expect(screen.queryByTestId("clients-install-steps")).toBeNull();
    expect(screen.queryByRole("button", { name: "Install app" })).toBeNull();
  } finally {
    stop();
    agent.mockRestore();
  }
});
