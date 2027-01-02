import type { MarketplaceEntry, PluginComponents, PluginEntry } from "@evener/appwire-client";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { resetConnectionStoreForTests } from "../../../../stores/connection";
import { extensionsStore, resetExtensionsStoreForTests } from "../../../../stores/extensions";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { getToasts, resetToastStoreForTests } from "../../../../widgets/toast/store";
import { chipKinds } from "./marketplacesTestUtils";
import { PluginDetailSheet, type PluginDetailTarget } from "./PluginDetailSheet";

const LINTER: PluginEntry = {
  plugin: "linter",
  marketplace: "acme-plugins",
  version: "1.2.0",
  enabled: true,
  autoUpgrade: false,
  broken: false,
  installPath: "/x",
  installedAt: 1,
  lastUpdated: 1,
};

const ACME: MarketplaceEntry = {
  name: "acme-plugins",
  source: { kind: "github", repo: "acme/plugins" },
  lastUpdated: 1,
};

const TARGET: PluginDetailTarget = { plugin: "linter", marketplace: "acme-plugins" };

/** The pair form the sheet's RPCs address a plugin by. */
const PAIR = { plugin: "linter", marketplace: "acme-plugins" };

const COMPONENTS: PluginComponents = {
  skills: ["run"],
  commands: ["fmt"],
  mcpServers: ["acme-mcp"],
  warnings: ["settings-warning-sentinel"],
};

/** A browse cache already holding the marketplace's catalog, so a test never
 * waits on (or counts) the lazy browse. */
function seededCatalog(plugins: { name: string; description?: string; author?: string }[]) {
  return new Map([["acme-plugins", { status: "loaded" as const, plugins }]]);
}

/** The sheet's dialog, named by its title (the plugin the pair addresses). */
function sheet(): HTMLElement {
  const dialog = screen.getByRole("dialog", { name: "linter" });
  return dialog;
}

/** The shared detail composition the sheet body renders. */
function detail(container: ParentNode = document): HTMLElement {
  const el = container.querySelector('[data-kind="plugin-detail"]');
  if (!(el instanceof HTMLElement)) throw new Error("no plugin detail renders");
  return el;
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

test("an open installed sheet renders the entry's chips, metadata, and switches", async () => {
  connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [{ ...LINTER, broken: true, enabled: false, autoUpgrade: true }],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter", description: "Checks code style." }]),
  });
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  const dialog = sheet();
  expect(chipKinds(dialog)).toEqual(["broken", "disabled", "auto-upgrade"]);
  expect(within(dialog).getByText("v1.2.0")).toBeTruthy();
  expect(within(dialog).getByText("acme-plugins")).toBeTruthy();
  expect(detail(dialog).querySelector('[data-kind="plugin-source"]')?.textContent).toContain("acme/plugins");
  expect(within(detail(dialog)).getByRole("switch", { name: "Enabled by default" })).toBeTruthy();
  expect(within(detail(dialog)).getByRole("switch", { name: "Auto-upgrade" })).toBeTruthy();
  expect(within(dialog).getByRole("button", { name: "Remove" })).toBeTruthy();
  expect(within(dialog).queryByRole("button", { name: "Upgrade" })).toBeNull();
  await act(async () => {});
});

test("a closed sheet renders no dialog", () => {
  connectReadyFakeClient();
  extensionsStore.setState({ plugins: [LINTER], marketplaces: [ACME] });
  render(<PluginDetailSheet target={TARGET} open={false} onClose={() => {}} />);
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("the Enabled and Auto-upgrade switches reflect the entry's state", async () => {
  connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  expect(screen.getByRole("switch", { name: "Enabled by default" }).getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("switch", { name: "Auto-upgrade" }).getAttribute("aria-checked")).toBe("false");
  await act(async () => {});
});

test("the Enabled switch applies immediately through the store", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/disable", () => ({ plugins: [{ ...LINTER, enabled: false }] }));
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  await user.click(screen.getByRole("switch", { name: "Enabled by default" }));
  await waitFor(() =>
    expect(screen.getByRole("switch", { name: "Enabled by default" }).getAttribute("aria-checked")).toBe("false"),
  );
  expect(fake.calls.filter((call) => call.method === "evener/plugin/disable").map((call) => call.params)).toEqual([
    PAIR,
  ]);
  expect(getToasts()).toEqual([]);
});

test("the Auto-upgrade switch applies immediately through the store", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/setAutoUpgrade", () => ({ plugins: [{ ...LINTER, autoUpgrade: true }] }));
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  await user.click(screen.getByRole("switch", { name: "Auto-upgrade" }));
  await waitFor(() =>
    expect(screen.getByRole("switch", { name: "Auto-upgrade" }).getAttribute("aria-checked")).toBe("true"),
  );
  expect(
    fake.calls.filter((call) => call.method === "evener/plugin/setAutoUpgrade").map((call) => call.params),
  ).toEqual([{ ...PAIR, autoUpgrade: true }]);
});

test("a failed toggle toasts the failure's detail", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/disable", () => {
    throw new Error("boom");
  });
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  await user.click(screen.getByRole("switch", { name: "Enabled by default" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("boom"))).toBe(true));
});

test("Upgrade shows only when the hub found an update", async () => {
  connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  expect(screen.queryByRole("button", { name: "Upgrade" })).toBeNull();
  expect(chipKinds()).not.toContain("update-available");

  act(() => extensionsStore.setState({ plugins: [{ ...LINTER, updateAvailable: true }] }));
  expect(screen.getByRole("button", { name: "Upgrade" })).toBeTruthy();
  expect(chipKinds()).toContain("update-available");
  await act(async () => {});
});

test("Upgrade applies the upgrade, toasts success, and keeps the keyboard in the sheet", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [{ ...LINTER, updateAvailable: true }],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/upgrade", () => ({ plugins: [LINTER] }));
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  await user.click(screen.getByRole("button", { name: "Upgrade" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success" && t.text.includes("linter"))).toBe(true));
  expect(fake.calls.filter((call) => call.method === "evener/plugin/upgrade").map((call) => call.params)).toEqual([
    PAIR,
  ]);
  // The upgrade answered with the plugin current, so Upgrade is gone; the
  // rehome keeps the keyboard inside the sheet's dialog (its own first
  // control) rather than falling to <body>.
  await waitFor(() => expect(screen.queryByRole("button", { name: "Upgrade" })).toBeNull());
  await waitFor(() => expect(sheet().contains(document.activeElement)).toBe(true));
});

test("a failed upgrade toasts failure and keeps the sheet open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [{ ...LINTER, updateAvailable: true }],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/upgrade", () => {
    throw new Error("boom");
  });
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  await user.click(screen.getByRole("button", { name: "Upgrade" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("boom"))).toBe(true));
  expect(sheet()).toBeTruthy();
});

test("the Contents block loads with the sheet and surfaces load warnings", async () => {
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter", description: "Checks code style." }]),
  });
  fake.on("evener/plugin/components", () => ({
    results: [{ plugin: "linter", marketplace: "acme-plugins", components: COMPONENTS }],
  }));
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  const dialog = sheet();
  await waitFor(() => expect(detail(dialog).querySelector('[data-kind="plugin-contents"]')).toBeTruthy());
  const warning = within(detail(dialog)).getByRole("alert");
  expect(warning.getAttribute("data-reason")).toBe("load-warnings");
  expect(warning.textContent).toContain(COMPONENTS.warnings?.[0]);
  expect(detail(dialog).querySelector('[data-kind="skills"]')?.textContent).toContain("run");
  expect(within(detail(dialog)).getByText("acme-mcp")).toBeTruthy();
  expect(detail(dialog).querySelector('[data-reason="manifest-only"]')).toBeNull();
});

test("Remove is confirm-gated: confirming removes, toasts, and closes the sheet", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/remove", () => ({ plugins: [] }));
  const onClose = vi.fn();
  render(<PluginDetailSheet target={TARGET} open onClose={onClose} />);
  await user.click(screen.getByRole("button", { name: "Remove" }));
  const dialog = screen.getByRole("dialog", { name: "Remove plugin" });
  expect(within(dialog).getByText(/linter/)).toBeTruthy();
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success" && t.text.includes("linter"))).toBe(true));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(fake.calls.filter((call) => call.method === "evener/plugin/remove").map((call) => call.params)).toEqual([
    PAIR,
  ]);
});

test("cancelling the remove confirm keeps the sheet open and never calls remove", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  const removeSpy = vi.fn();
  fake.on("evener/plugin/remove", removeSpy);
  const onClose = vi.fn();
  render(<PluginDetailSheet target={TARGET} open onClose={onClose} />);
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect(removeSpy).not.toHaveBeenCalled();
  expect(onClose).not.toHaveBeenCalled();
  expect(sheet()).toBeTruthy();
});

test("a failed remove toasts failure and keeps the sheet and its confirm open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/remove", () => {
    throw new Error("boom");
  });
  const onClose = vi.fn();
  render(<PluginDetailSheet target={TARGET} open onClose={onClose} />);
  await user.click(screen.getByRole("button", { name: "Remove" }));
  const dialog = screen.getByRole("dialog", { name: "Remove plugin" });
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("boom"))).toBe(true));
  expect(onClose).not.toHaveBeenCalled();
  expect(screen.getByRole("dialog", { name: "Remove plugin" })).toBeTruthy();
  expect(sheet()).toBeTruthy();
});

test("the remove confirm's buttons disable while the removal is in flight", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  fake.on("evener/plugin/remove", () => new Promise(() => {})); // never resolves - observe the mid-flight state
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  await user.click(screen.getByRole("button", { name: "Remove" }));
  const dialog = screen.getByRole("dialog", { name: "Remove plugin" });
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  expect((within(dialog).getByRole("button", { name: "Remove" }) as HTMLButtonElement).disabled).toBe(true);
  expect((within(dialog).getByRole("button", { name: "Cancel" }) as HTMLButtonElement).disabled).toBe(true);
});

test("catalog mode: the one Install lives in the footer, not the body, and routes to the section's confirm", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "formatter", description: "Formats code.", author: "Acme Corp" }]),
  });
  const onInstall = vi.fn();
  render(
    <PluginDetailSheet
      target={{ plugin: "formatter", marketplace: "acme-plugins" }}
      open
      onClose={() => {}}
      onInstall={onInstall}
    />,
  );
  const dialog = screen.getByRole("dialog", { name: "formatter" });
  const body = detail(dialog);
  expect(body.getAttribute("data-mode")).toBe("catalog");
  expect(within(body).getByText("Formats code.")).toBeTruthy();
  // No switches, no Contents block, and no components read in catalog mode.
  expect(within(body).queryByRole("switch")).toBeNull();
  expect(body.querySelector('[data-kind="plugin-contents"]')).toBeNull();
  expect(fake.calls.some((c) => c.method === "evener/plugin/components")).toBe(false);
  expect(chipKinds(dialog)).toEqual([]);
  // Catalog metadata: Marketplace, Source, Author when present; no Version.
  expect(within(body).getByText("acme-plugins")).toBeTruthy();
  expect(within(body).getByText("Acme Corp")).toBeTruthy();
  expect(body.querySelector('[data-kind="plugin-version"]')).toBeNull();
  // The sheet owns no install confirm: the one Install button lives in the
  // footer (inside the dialog, outside the detail body) and routes to the
  // section's shared confirm.
  expect(within(dialog).getAllByRole("button", { name: "Install" })).toHaveLength(1);
  expect(within(body).queryByRole("button", { name: "Install" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Install" }));
  expect(onInstall).toHaveBeenCalledOnce();
  expect(fake.calls.filter((c) => c.method === "evener/plugin/install")).toHaveLength(0);
  expect(screen.getByRole("dialog", { name: "formatter" })).toBeTruthy();
});

test("the footer Install waits on the hub write gate", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "formatter", description: "Formats code." }]),
  });
  const onInstall = vi.fn();
  render(
    <PluginDetailSheet
      target={{ plugin: "formatter", marketplace: "acme-plugins" }}
      open
      onClose={() => {}}
      onInstall={onInstall}
    />,
  );
  // The held hub write gate is the sheet's own mutation gate: the footer
  // Install disables on it straight from the store, with no caller threading
  // the state through a prop.
  act(() => extensionsStore.setState({ hubWriteBusy: true }));
  const install = screen.getByRole("button", { name: "Install" }) as HTMLButtonElement;
  expect(install.disabled).toBe(true);
  await user.click(install);
  expect(onInstall).not.toHaveBeenCalled();
});

test("a failed list read surfaces its notice and retry inside the sheet, recovering in place", async () => {
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter", description: "Checks code style." }]),
  });
  const user = userEvent.setup();
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  const dialog = sheet();
  expect((within(dialog).getByRole("button", { name: "Remove" }) as HTMLButtonElement).disabled).toBe(false);
  // The automatic inventory re-read after the update check fails. The sheet's
  // scrim and focus trap fence the page's notice off, so the sheet itself must
  // carry the error and the retry.
  fake.on("evener/plugin/list", () => {
    throw new Error("read failed");
  });
  await act(async () => {
    await extensionsStore.getState().fetchPlugins();
  });
  expect(extensionsStore.getState().pluginsError).not.toBeNull();
  expect((within(dialog).getByRole("button", { name: "Remove" }) as HTMLButtonElement).disabled).toBe(true);
  const retry = within(dialog).getByRole("button", { name: "Retry plugins" });
  fake.on("evener/plugin/list", () => ({ plugins: [LINTER] }));
  await user.click(retry);
  await waitFor(() => expect(extensionsStore.getState().pluginsError).toBeNull());
  const reopened = sheet();
  expect(within(reopened).queryByRole("button", { name: "Retry plugins" })).toBeNull();
  expect((within(reopened).getByRole("button", { name: "Remove" }) as HTMLButtonElement).disabled).toBe(false);
});

test("an installed sheet closes itself when its entry vanishes from the store", async () => {
  connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter" }]),
  });
  const onClose = vi.fn();
  render(<PluginDetailSheet target={TARGET} open onClose={onClose} />);
  expect(sheet()).toBeTruthy();
  act(() => extensionsStore.setState({ plugins: [] }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
});

test("a retired catalog refills an open catalog sheet, closing only when the refreshed catalog omits the plugin", async () => {
  const fake = connectReadyFakeClient();
  const browseCalls: string[] = [];
  fake.on("evener/marketplace/browse", (params) => {
    browseCalls.push(params.name);
    return { name: params.name, plugins: [{ name: "formatter", description: "Formats code freshly." }] };
  });
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "formatter", description: "Formats code." }]),
  });
  const onClose = vi.fn();
  render(<PluginDetailSheet target={{ plugin: "formatter", marketplace: "acme-plugins" }} open onClose={onClose} />);
  expect(screen.getByRole("dialog", { name: "formatter" })).toBeTruthy();
  // The update check's refresh - or any other client's marketplace change -
  // retires every cached catalog without naming one, even for marketplaces
  // the change never touched. A retired cache is an unconfirmed subject, not
  // a vanished one: the sheet stays open while its own browse re-asks.
  act(() => extensionsStore.setState({ browseCatalogs: new Map() }));
  await waitFor(() => expect(screen.getByText("Formats code freshly.")).toBeTruthy());
  expect(onClose).not.toHaveBeenCalled();
  expect(browseCalls).toContain("acme-plugins");
  // Only a refreshed catalog that omits the plugin - or a marketplace that
  // leaves the list - takes the sheet down.
  act(() => extensionsStore.setState({ browseCatalogs: seededCatalog([{ name: "other-plugin" }]) }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
});

test("lazily browses an uncached marketplace and shows the catalog description", async () => {
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
  });
  fake.on("evener/marketplace/browse", () => ({
    name: "acme-plugins",
    plugins: [{ name: "linter", description: "Checks code style on every save." }],
  }));
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  expect(fake.calls.filter((c) => c.method === "evener/marketplace/browse").map((c) => c.params)).toEqual([
    { name: "acme-plugins" },
  ]);
  expect(await screen.findByText("Checks code style on every save.")).toBeTruthy();
});

test("a retired catalog refills an open installed sheet's description", async () => {
  const fake = connectReadyFakeClient();
  const browseCalls: string[] = [];
  fake.on("evener/marketplace/browse", (params) => {
    browseCalls.push(params.name);
    return { name: params.name, plugins: [{ name: "linter", description: "Checks code style." }] };
  });
  extensionsStore.setState({
    plugins: [LINTER],
    marketplaces: [ACME],
    browseCatalogs: seededCatalog([{ name: "linter", description: "Checks code style." }]),
  });
  render(<PluginDetailSheet target={TARGET} open onClose={() => {}} />);
  expect(screen.getByText("Checks code style.")).toBeTruthy();

  // A third-party marketplace change retires every cached catalog. The open
  // installed sheet keeps its entry, and its description must refill from a
  // fresh browse, not vanish for good.
  act(() => extensionsStore.setState({ browseCatalogs: new Map() }));
  expect(await screen.findByText("Checks code style.")).toBeTruthy();
  expect(browseCalls).toEqual(["acme-plugins"]);
});
