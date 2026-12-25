import { type SignInEntry, WireError } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ClientProvider } from "../../../shell/clientContext";
import * as pageReload from "../../../shell/pageReload";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { DATE_WITH_YEAR } from "./hubStamp";
import { alertReasons, statusReasons } from "./reasonTestUtils";
import { describeUserAgent, SignInsCard } from "./signIns";

const MAC_CHROME =
  "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36";
const IPHONE_SAFARI =
  "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.1 Mobile/15E148 Safari/604.1";

const here: SignInEntry = { id: "here", userAgent: MAC_CHROME, createdAt: 1, lastUsedAt: 2, current: true };
const phone: SignInEntry = { id: "phone", userAgent: IPHONE_SAFARI, createdAt: 1, lastUsedAt: 2 };

let client: FakeClient;
let signIns: SignInEntry[];

beforeEach(() => {
  client = new FakeClient("ready");
  connectionStore.getState().connect(client);
  signIns = [here, phone];
  client.on("evener/signIn/list", () => ({ signIns }));
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  vi.restoreAllMocks();
});

function renderCard() {
  render(
    <ClientProvider client={client}>
      <SignInsCard />
    </ClientProvider>,
  );
}

function row(id: string): HTMLElement {
  const found = document.querySelector<HTMLElement>(`[data-sign-in="${id}"]`);
  if (found === null) throw new Error(`no row for ${id}`);
  return found;
}

async function revoke(id: string) {
  const user = userEvent.setup();
  await waitFor(() => row(id));
  await user.click(within(row(id)).getByRole("button"));
  await user.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Sign out" }));
}

test("marks only the browser it runs in", async () => {
  renderCard();
  await waitFor(() => row("phone"));
  expect(row("here").getAttribute("aria-current")).toBe("true");
  expect(row("phone").getAttribute("aria-current")).toBeNull();
});

test("shows a device under the name its user approved, unchanged", async () => {
  const name = "Kitchen Linux box";
  signIns = [here, { id: "device", name, userAgent: "okhttp/4.12.0", createdAt: 1, lastUsedAt: 2 }];
  renderCard();
  await waitFor(() => row("device"));
  expect(within(row("device")).getByText(name)).toBeTruthy();
});

test("shows dates for a paired device only once it has connected", async () => {
  const approved = Date.UTC(2026, 5, 15, 12);
  const connected = Date.UTC(2026, 6, 20, 12);
  const device = { name: "Kitchen Linux box", userAgent: "", createdAt: approved };
  signIns = [here, { ...device, id: "waiting", lastUsedAt: 0 }, { ...device, id: "connected", lastUsedAt: connected }];
  renderCard();
  await waitFor(() => row("waiting"));
  for (const date of [approved, connected]) {
    expect(row("connected").textContent).toContain(DATE_WITH_YEAR.format(date));
  }
  for (const date of [approved, 0]) {
    expect(row("waiting").textContent).not.toContain(DATE_WITH_YEAR.format(date));
  }
  expect(within(row("waiting")).getByRole("button")).toBeTruthy();
});

test("signs another browser out only after a confirmation, then reads the list again", async () => {
  const reload = vi.spyOn(pageReload, "reloadPage").mockImplementation(() => {});
  const revoked: string[] = [];
  client.on("evener/signIn/revoke", ({ id }) => {
    revoked.push(id);
    signIns = signIns.filter((entry) => entry.id !== id);
    return {};
  });
  renderCard();
  await waitFor(() => row("phone"));
  await userEvent.click(within(row("phone")).getByRole("button"));
  await screen.findByRole("dialog");
  expect(revoked).toEqual([]);
  await userEvent.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  await revoke("phone");
  await waitFor(() => expect(document.querySelector('[data-sign-in="phone"]')).toBeNull());
  expect(revoked).toEqual(["phone"]);
  expect(row("here")).toBeTruthy();
  expect(reload).not.toHaveBeenCalled();
});

// The hub drops this browser's socket along with its sign-in, so the reply can
// be lost. The reload shows where things stand either way.
test("reloads after signing this browser out, even when the reply is lost", async () => {
  const reload = vi.spyOn(pageReload, "reloadPage").mockImplementation(() => {});
  client.on("evener/signIn/revoke", () => {
    throw new Error("connection closed");
  });
  renderCard();
  await revoke("here");
  await waitFor(() => expect(reload).toHaveBeenCalledOnce());
});

test("keeps the browser listed and says so when the hub refuses", async () => {
  const reload = vi.spyOn(pageReload, "reloadPage").mockImplementation(() => {});
  client.on("evener/signIn/revoke", () => {
    throw new WireError("disk full", -32603);
  });
  renderCard();
  await revoke("here");
  await waitFor(() => expect(alertReasons()).toEqual(["mutation-failed"]));
  expect(row("here")).toBeTruthy();
  expect(reload).not.toHaveBeenCalled();
});

test("reports a list it cannot read", async () => {
  client.on("evener/signIn/list", () => {
    throw new WireError("unreadable", -32603);
  });
  renderCard();
  await waitFor(() => expect(statusReasons()).toEqual(["load-failed"]));
});

test.each([
  [MAC_CHROME, ["Chrome", "Mac"]],
  [IPHONE_SAFARI, ["Safari", "iPhone"]],
  [`${MAC_CHROME} Edg/143.0.0.0`, ["Edge", "Mac"]],
  ["Mozilla/5.0 (X11; Linux x86_64; rv:146.0) Gecko/20100101 Firefox/146.0", ["Firefox", "Linux"]],
  [
    "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Mobile Safari/537.36",
    ["Chrome", "Android"],
  ],
  [
    "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/143.0 Mobile/15E148 Safari/604.1",
    ["Chrome", "iPhone"],
  ],
  // A home-screen app on iOS drops the Safari token.
  [
    "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148",
    ["iPhone"],
  ],
  ["Evener/412 CFNetwork/3860.200.71 Darwin/25.1.0", ["iPhone"]],
  ["okhttp/4.12.0", ["Android"]],
  ["curl/8.7.1", ["curl/8.7.1"]],
])("names the browser and device in %s", (userAgent, parts) => {
  const name = describeUserAgent(userAgent);
  for (const part of parts) expect(name).toContain(part);
});
