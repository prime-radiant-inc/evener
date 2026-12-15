import type { MarketplaceEntry } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { extensionsStore, resetExtensionsStoreForTests } from "../../../../stores/extensions";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { getToasts, resetToastStoreForTests } from "../../../../widgets/toast/store";
import { MarketplaceSheet, type MarketplaceSheetProps } from "./MarketplaceSheet";

const ACME: MarketplaceEntry = {
  name: "acme",
  source: { kind: "github", repo: "acme/plugins" },
  installLocation: "/home/u/.config/evener/plugins/marketplaces/acme",
  lastUpdated: 1_700_000_000,
};

const LOCAL: MarketplaceEntry = {
  name: "local",
  source: { kind: "directory", path: "/srv/mkt" },
  installLocation: "",
  lastUpdated: 0,
};

function renderSheet(overrides: Partial<MarketplaceSheetProps> = {}) {
  const entry = overrides.marketplaceName === "local" ? LOCAL : ACME;
  extensionsStore.setState({ marketplaces: [entry] });
  const onRenamed = vi.fn();
  const onClose = vi.fn();
  const onAppliedRemoval = vi.fn();
  const props: MarketplaceSheetProps = {
    marketplaceName: entry.name,
    open: true,
    onClose,
    onRenamed,
    appliedRemovalNames: new Set<string>(),
    connectionClient: connectionStore.getState().client ?? null,
    onAppliedRemoval,
    ...overrides,
  };
  const view = render(<MarketplaceSheet {...props} />);
  return { view, props, onRenamed, onClose, onAppliedRemoval };
}

function field(label: string): HTMLInputElement {
  return screen.getByLabelText(label) as HTMLInputElement;
}
function saveButton(): HTMLButtonElement {
  return screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
}
function removeButton(): HTMLButtonElement {
  return screen.getByRole("button", { name: "Remove" }) as HTMLButtonElement;
}

function cloneLitterError(marketplaces: unknown, extra: Record<string, unknown> = {}): WireError {
  return new WireError('marketplace "acme": marketplace unregistered, but its clone could not be removed', -32603, {
    evenerErrorInfo: "marketplaceUnregisteredCloneRemains",
    applied: { marketplaces },
    ...extra,
  });
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
  resetToastStoreForTests();
  connectReadyFakeClient();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

test("the sheet is the editor: the form shows prefilled and Save stays off until something changes", async () => {
  const user = userEvent.setup();
  renderSheet();
  expect(field("Name").value).toBe("acme");
  expect(field("owner/repo").value).toBe("acme/plugins");
  expect(saveButton().disabled).toBe(true);
  // No Edit toggle: the sheet is the edit surface.
  expect(screen.queryByRole("button", { name: "Edit" })).toBeNull();

  await user.type(field("Name"), "x");
  expect(saveButton().disabled).toBe(false);
});

test("shows install location, the ref pin, and last updated", () => {
  renderSheet();
  // A pinned ref landing after open - a refresh answered with the pinned
  // source - reconciles into the sheet's meta table.
  act(() =>
    extensionsStore.setState({
      marketplaces: [{ ...ACME, source: { kind: "github", repo: "acme/plugins", ref: "main" } }],
    }),
  );
  expect(screen.getByTestId("marketplace-install-location").textContent).toContain("/marketplaces/acme");
  expect(screen.getByTestId("marketplace-pinned-to").textContent).toBe("main");
  expect(screen.getByTestId("marketplace-last-updated").textContent).not.toBe("never");
  expect(screen.getByRole("button", { name: "Refresh" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Remove" })).toBeTruthy();
});

test("a directory-source sheet offers the directory field and no pin row", () => {
  renderSheet({ marketplaceName: "local" });
  expect(screen.queryByTestId("marketplace-pinned-to")).toBeNull();
  expect(screen.getByRole("button", { name: /Local path: \/srv\/mkt/ })).toBeTruthy();
  expect(screen.getByTestId("marketplace-last-updated").textContent).toBe("never");
});

test("switching the kind shows the re-fetch note", async () => {
  const user = userEvent.setup();
  renderSheet();
  expect(screen.queryByTestId("marketplace-refetch-note")).toBeNull();
  await user.click(screen.getByRole("radio", { name: "Local path" }));
  expect(screen.getByRole("button", { name: /Local path/ })).toBeTruthy();
  expect(screen.queryByLabelText("owner/repo")).toBeNull();
  expect(screen.getByTestId("marketplace-refetch-note")).toBeTruthy();
});

test("a rename saves through editMarketplace and the re-selected new name keeps the sheet open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/edit", () => ({ marketplaces: [{ ...ACME, name: "acme-2" }] }));
  const { view, props, onRenamed, onClose } = renderSheet();
  await user.clear(field("Name"));
  await user.type(field("Name"), "acme-2");
  await user.click(saveButton());

  await waitFor(() => expect(onRenamed).toHaveBeenCalledWith("acme", "acme-2"));
  expect(onClose).not.toHaveBeenCalled();
  // The page re-selects the new name, the way onRenamed tells it to; the
  // sheet stays open under it.
  view.rerender(<MarketplaceSheet {...props} marketplaceName="acme-2" />);
  expect(screen.getByRole("dialog", { name: "acme-2" })).toBeTruthy();
  expect(onClose).not.toHaveBeenCalled();
});

test("a rename resolved after the connection was replaced does not reselect the replaced sheet", async () => {
  const user = userEvent.setup();
  const first = connectReadyFakeClient();
  let releaseEdit!: (resp: { marketplaces: MarketplaceEntry[] }) => void;
  const editGate = new Promise<{ marketplaces: MarketplaceEntry[] }>((resolve) => {
    releaseEdit = resolve;
  });
  first.on("evener/marketplace/edit", () => editGate);
  first.on("evener/marketplace/browse", () => ({ name: "acme-2", plugins: [] }));
  const editMarketplace = vi.spyOn(extensionsStore.getState(), "editMarketplace");
  const browseMarketplace = vi.spyOn(extensionsStore.getState(), "browseMarketplace");
  const { view, props, onRenamed } = renderSheet();
  await user.clear(field("Name"));
  await user.type(field("Name"), "acme-2");
  await user.click(saveButton());
  const editCall = editMarketplace.mock.results[0];
  if (editCall?.type !== "return") throw new Error("the save did not start its edit");

  // The hub connection is replaced while the rename is in flight; the sheet
  // now belongs to the new connection's registry. Act-wrapped, with the
  // replacement's list reads answered and drained: the store reconciles its
  // lists against the new registration, and those updates belong inside the
  // test's act scope, not after it.
  let second!: FakeClient;
  await act(async () => {
    second = connectReadyFakeClient();
    second.on("evener/marketplace/list", () => ({ marketplaces: [ACME] }));
    second.on("evener/plugin/list", () => ({ plugins: [] }));
    await new Promise((resolve) => {
      setTimeout(resolve, 0);
    });
  });
  view.rerender(<MarketplaceSheet {...props} connectionClient={connectionStore.getState().client ?? null} />);

  // The completed save still reports, but its continuation no longer owns the
  // replaced sheet: no re-select, no seeding onto the new connection's form.
  await act(async () => {
    releaseEdit({ marketplaces: [{ ...ACME, name: "acme-2" }] });
    await editCall.value;
    const browse = browseMarketplace.mock.results[0];
    if (browse?.type === "return") await browse.value;
  });
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success")).toBe(true));
  expect(onRenamed).not.toHaveBeenCalled();
  expect(field("Name").value).toBe("acme");
  expect(second.calls.filter((c) => c.method === "evener/marketplace/edit")).toHaveLength(0);
});

test("a source save reseeds the form from the refreshed entry", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const refreshed = { ...ACME, source: { kind: "url" as const, url: "https://example.com/acme.git" } };
  fake.on("evener/marketplace/edit", () => ({ marketplaces: [refreshed] }));
  renderSheet();
  await user.click(screen.getByRole("radio", { name: "Git URL" }));
  const url = field("Git URL");
  await user.type(url, "https://example.com/acme.git");
  await user.click(saveButton());
  await waitFor(() => expect(field("Git URL").value).toBe("https://example.com/acme.git"));
  await waitFor(() => expect(saveButton().disabled).toBe(true));
});

test("a source changed elsewhere offers reload or keep, and keeps Save off until chosen", async () => {
  const user = userEvent.setup();
  renderSheet();
  await user.type(field("Name"), "x");
  act(() =>
    extensionsStore.setState({
      marketplaces: [{ ...ACME, source: { kind: "github" as const, repo: "acme/plugins-moved" } }],
    }),
  );

  expect(screen.getByRole("button", { name: "Reload latest" })).toBeTruthy();
  expect(saveButton().disabled).toBe(true);
  await user.click(screen.getByRole("button", { name: "Keep my edits" }));
  expect(saveButton().disabled).toBe(false);
});

test("a failed save shows the error inline and toasts", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/edit", () => {
    throw new Error("edit failed");
  });
  renderSheet();
  await user.type(field("Name"), "x");
  await user.click(saveButton());

  expect(within(screen.getByRole("form", { name: "Edit acme" })).getByText(/edit failed/)).toBeTruthy();
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("edit failed"))).toBe(true));
});

test("a late add success does not close the editor the sheet moved on to", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let releaseAdd!: (resp: { marketplaces: MarketplaceEntry[] }) => void;
  const addGate = new Promise<{ marketplaces: MarketplaceEntry[] }>((resolve) => {
    releaseAdd = resolve;
  });
  fake.on("evener/marketplace/add", () => addGate);
  const addMarketplace = vi.spyOn(extensionsStore.getState(), "addMarketplace");
  const { view, props, onClose } = renderSheet({ marketplaceName: null, adding: true });
  await user.click(screen.getByRole("radio", { name: "owner/repo" }));
  await user.type(screen.getByPlaceholderText("owner/repo"), "acme/plugins");
  await user.click(screen.getByRole("button", { name: "Add" }));
  const addCall = addMarketplace.mock.results[0];
  if (addCall?.type !== "return") throw new Error("the add did not start");

  view.rerender(<MarketplaceSheet {...props} marketplaceName={null} adding={false} open={false} />);
  view.rerender(<MarketplaceSheet {...props} marketplaceName="acme" adding={false} open />);
  expect(screen.getByRole("dialog", { name: "acme" })).toBeTruthy();

  await act(async () => {
    releaseAdd({ marketplaces: [ACME] });
    await addCall.value;
  });
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success")).toBe(true));
  expect(onClose).not.toHaveBeenCalled();
  expect(screen.getByRole("dialog", { name: "acme" })).toBeTruthy();
});

test("a late add failure does not inject its error into the editor the sheet moved on to", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let rejectAdd!: (err: Error) => void;
  const addGate = new Promise<never>((_resolve, reject) => {
    rejectAdd = reject;
  });
  fake.on("evener/marketplace/add", () => addGate);
  const addMarketplace = vi.spyOn(extensionsStore.getState(), "addMarketplace");
  const { view, props, onClose } = renderSheet({ marketplaceName: null, adding: true });
  await user.click(screen.getByRole("radio", { name: "owner/repo" }));
  await user.type(screen.getByPlaceholderText("owner/repo"), "acme/plugins");
  await user.click(screen.getByRole("button", { name: "Add" }));
  const addCall = addMarketplace.mock.results[0];
  if (addCall?.type !== "return") throw new Error("the add did not start");

  view.rerender(<MarketplaceSheet {...props} marketplaceName={null} adding={false} open={false} />);
  view.rerender(<MarketplaceSheet {...props} marketplaceName="acme" adding={false} open />);
  const editForm = screen.getByRole("form", { name: "Edit acme" });

  await act(async () => {
    rejectAdd(new Error("add clone failed"));
    await addCall.value.catch(() => undefined);
  });
  await waitFor(() =>
    expect(getToasts().some((t) => t.kind === "error" && t.text.includes("add clone failed"))).toBe(true),
  );
  expect(within(editForm).queryByRole("alert")).toBeNull();
  expect(onClose).not.toHaveBeenCalled();
});

test("Enter in the form never saves - the footer's Save is the only path", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const edit = vi.fn(() => ({ marketplaces: [ACME] }));
  fake.on("evener/marketplace/edit", edit);
  renderSheet();
  await user.type(field("Name"), "x{Enter}");
  expect(edit).not.toHaveBeenCalled();
});

// jsdom never performs a browser's implicit submission (user-event only
// clicks a submit button that lives INSIDE the form element, and this
// sheet's Add sits in the footer outside it), so the Enter contract pins
// its two halves directly: the footer's Add declares itself the form's
// submit button - the association a real browser needs to fire Enter -
// and the form's submit event performs the add - the event that Enter
// produces. The edit sheet above stays under the opposite law: its footer
// Save never associates, so Enter there submits nothing.
test("Enter submits the add - the footer's Add is the form's submit button", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const add = vi.fn(() => ({ marketplaces: [ACME] }));
  fake.on("evener/marketplace/add", add);
  renderSheet({ marketplaceName: null, adding: true });
  await user.click(screen.getByRole("radio", { name: "owner/repo" }));
  await user.type(screen.getByPlaceholderText("owner/repo"), "acme/plugins");
  const form = screen.getByRole("form", { name: "Add marketplace" });
  const addButton = screen.getByRole("button", { name: "Add" }) as HTMLButtonElement;
  expect(form.id).not.toBe("");
  expect(addButton.type).toBe("submit");
  expect(addButton.getAttribute("form")).toBe(form.id);
  await act(async () => {
    fireEvent.submit(form);
  });
  await waitFor(() => expect(add).toHaveBeenCalledTimes(1));
  expect(add).toHaveBeenCalledWith({ name: "", source: { kind: "github", repo: "acme/plugins" } });
});

test("Refresh refreshes the marketplace and then re-browses its catalog", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/refresh", () => ({ marketplaces: [ACME] }));
  fake.on("evener/marketplace/browse", () => ({ name: "acme", plugins: [] }));
  renderSheet();
  await user.click(screen.getByRole("button", { name: "Refresh" }));
  await waitFor(() => {
    const methods = fake.calls.map((c) => c.method);
    const refresh = methods.lastIndexOf("evener/marketplace/refresh");
    const browse = methods.lastIndexOf("evener/marketplace/browse");
    expect(refresh).toBeGreaterThanOrEqual(0);
    expect(browse).toBeGreaterThan(refresh);
  });
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success" && t.text.includes("acme"))).toBe(true));
});

test("Remove asks first; confirming removes and the sheet closes when the entry vanishes", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/remove", () => ({ marketplaces: [] }));
  const { onClose } = renderSheet();
  await user.click(removeButton());
  const dialog = screen.getByRole("dialog", { name: "Remove marketplace" });
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/marketplace/remove")).toHaveLength(1));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
});

test("cancelling the remove confirm calls nothing", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  renderSheet();
  await user.click(removeButton());
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect(fake.calls.filter((c) => c.method === "evener/marketplace/remove")).toHaveLength(0);
});

test("an ordinary remove failure keeps the sheet and its confirm open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/remove", () => {
    throw new Error("boom");
  });
  const { onClose } = renderSheet();
  await user.click(removeButton());
  const dialog = screen.getByRole("dialog", { name: "Remove marketplace" });
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("boom"))).toBe(true));
  expect(screen.getByRole("dialog", { name: "Remove marketplace" })).toBeTruthy();
  expect(onClose).not.toHaveBeenCalled();
});

test("a removal applied before reconciliation records it for the owning connection", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/remove", () => {
    throw cloneLitterError([ACME]);
  });
  const { onAppliedRemoval } = renderSheet();
  await user.click(removeButton());
  await user.click(
    within(screen.getByRole("dialog", { name: "Remove marketplace" })).getByRole("button", { name: "Remove" }),
  );

  await waitFor(() => expect(onAppliedRemoval).toHaveBeenCalled());
});

test("the applied-removal guard and a busy hub gate the Remove button", () => {
  const { view, props } = renderSheet({ appliedRemovalNames: new Set(["acme"]) });
  expect(removeButton().disabled).toBe(true);
  view.rerender(<MarketplaceSheet {...props} appliedRemovalNames={new Set()} />);
  expect(removeButton().disabled).toBe(false);
  act(() => extensionsStore.setState({ hubWriteBusy: true }));
  expect(removeButton().disabled).toBe(true);
});

test("the sheet closes itself when its entry vanishes from the store", async () => {
  const { onClose } = renderSheet();
  expect(screen.getByRole("dialog", { name: "acme" })).toBeTruthy();
  act(() => extensionsStore.setState({ marketplaces: [] }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
});

test("a connection change closes the remove confirm and reseeds the editor", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  const { view, props } = renderSheet();
  await user.type(field("Name"), "-draft");
  await user.click(removeButton());
  expect(screen.getByRole("dialog", { name: "Remove marketplace" })).toBeTruthy();

  // A replacement registration: the open confirm and the draft belonged to
  // the previous client.
  const second = connectReadyFakeClient();
  const client = connectionStore.getState().client ?? null;
  view.rerender(<MarketplaceSheet {...props} connectionClient={client} />);

  expect(screen.queryByRole("dialog", { name: "Remove marketplace" })).toBeNull();
  expect(field("Name").value).toBe("acme");
  expect(second.calls.filter((c) => c.method === "evener/marketplace/remove")).toHaveLength(0);
});

test("a save disabling the focused Save button mid-flight keeps the keyboard in the sheet", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  renderSheet();
  await user.type(field("Name"), "x");
  saveButton().focus();
  expect(document.activeElement).toBe(saveButton());
  act(() => extensionsStore.setState({ hubWriteBusy: true }));
  expect(saveButton().disabled).toBe(true);
  await waitFor(() => expect(screen.getByRole("dialog", { name: "acme" }).contains(document.activeElement)).toBe(true));
});
