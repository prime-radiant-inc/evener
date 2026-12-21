import {
  ConnectionClosedError,
  friendlyErrorMessage,
  type MarketplaceEntry,
  type PluginEntry,
  WireError,
} from "@evener/appwire-client";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { extensionsStore, resetExtensionsStoreForTests } from "../../../../stores/extensions";
import { connectReadyFakeClient } from "../../../../testing/connectionTestUtils";
import { useTestDrivenFakeTimers } from "../../../../testing/fakeTimers";
import { getToasts, resetToastStoreForTests } from "../../../../widgets/toast/store";
import { showsEmptyRow } from "./marketplacesTestUtils";
import type { PluginDetailTarget } from "./PluginDetailSheet";
import { PluginsSection, type PluginsSectionProps } from "./PluginsSection";

const MARKETPLACE_A: MarketplaceEntry = {
  name: "acme-plugins",
  source: { kind: "github", repo: "acme/plugins" },
  lastUpdated: 1000,
};
const MARKETPLACE_B: MarketplaceEntry = {
  name: "other-plugins",
  source: { kind: "url", url: "https://example.com/x.git" },
  lastUpdated: 2000,
};

const INSTALLED_LINTER: PluginEntry = {
  plugin: "linter",
  marketplace: "acme-plugins",
  version: "1.0.0",
  enabled: true,
  autoUpgrade: false,
  broken: false,
  installPath: "/x",
  installedAt: 1,
  lastUpdated: 1,
};

/** An installed plugin whose marketplace registration is gone - what the old
 * Installed segment listed and the remove confirm promises stays installed. */
const ORPHAN_LINTER: PluginEntry = {
  ...INSTALLED_LINTER,
  plugin: "orphan-linter",
  marketplace: "gone-market",
};

/** Wraps the section with the lifted selection state its real parent
 * (marketplacesPlugins/index.tsx) owns - a plain useState here stands in for
 * that parent's selectedMarketplace/selectedPlugin pair. */
function Harness({
  selectedMarketplace: initialMarketplace = null,
  selectedPlugin: initialPlugin = null,
  ...overrides
}: {
  selectedMarketplace?: string | null;
  selectedPlugin?: PluginDetailTarget | null;
} & Partial<PluginsSectionProps>) {
  const [selectedMarketplace, setSelectedMarketplace] = useState<string | null>(initialMarketplace);
  const [selectedPlugin, setSelectedPlugin] = useState<PluginDetailTarget | null>(initialPlugin);
  // The page's add-open law, mirrored here: opening the add sheet clears
  // both row selections, and the sheet's own close clears it with them.
  const [adding, setAdding] = useState(false);
  const props: PluginsSectionProps = {
    selectedMarketplace,
    selectedPlugin,
    onOpenMarketplace: setSelectedMarketplace,
    onOpenPlugin: setSelectedPlugin,
    onCloseMarketplace: () => {
      setSelectedMarketplace(null);
      setAdding(false);
    },
    onClosePlugin: () => setSelectedPlugin(null),
    onRenamedMarketplace: (oldName, newName) => {
      setSelectedMarketplace((current) => (current === oldName ? newName : current));
      setSelectedPlugin((current) =>
        current !== null && current.marketplace === oldName ? { ...current, marketplace: newName } : current,
      );
    },
    appliedRemovalNames: new Set<string>(),
    connectionClient: connectionStore.getState().client ?? null,
    onAppliedRemoval: vi.fn(),
    adding,
    onOpenAdd: () => {
      setSelectedMarketplace(null);
      setSelectedPlugin(null);
      setAdding(true);
    },
    ...overrides,
  };
  return <PluginsSection {...props} />;
}

function renderSection(overrides: Parameters<typeof Harness>[0] = {}) {
  return render(<Harness {...overrides} />);
}

/** One marketplace's group in the segment. */
function groupOf(name: string): HTMLElement {
  const group = document.querySelector(`[data-marketplace="${name}"]`);
  if (!(group instanceof HTMLElement)) throw new Error(`no group renders for ${name}`);
  return group;
}

/** The fold row's native summary toggle. */
function foldSummary(name: string): HTMLElement {
  const summary = groupOf(name).querySelector("summary");
  if (!(summary instanceof HTMLElement)) throw new Error(`no fold renders for ${name}`);
  return summary;
}

/** Whether the group's catalog fold is mounted and open. */
function foldOpen(name: string): boolean {
  return groupOf(name).querySelector('ul[aria-label$=" catalog"]') !== null;
}

function seededCatalogs(entries: Record<string, { name: string; description?: string }[]>) {
  return new Map(Object.entries(entries).map(([name, plugins]) => [name, { status: "loaded" as const, plugins }]));
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

test("every marketplace renders a group with a closed fold by default, never a framed row", () => {
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A, MARKETPLACE_B],
    plugins: [],
    browseCatalogs: seededCatalogs({
      "acme-plugins": [{ name: "linter" }],
      "other-plugins": [{ name: "formatter" }],
    }),
  });
  renderSection();
  expect(foldOpen("acme-plugins")).toBe(false);
  expect(foldOpen("other-plugins")).toBe(false);
  // The header is the group-label shape, not a peer row of its plugins.
  expect(document.querySelector('[data-kind="marketplace-row"]')).toBeNull();
});

test("shows the no-marketplaces empty state", () => {
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  renderSection();
  expect(showsEmptyRow()).toBe(true);
});

test("the group header's Manage control opens the marketplace sheet and carries aria-current while open", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  renderSection();
  const manage = within(groupOf("acme-plugins")).getByRole("button", { name: /Manage/ });
  expect(manage.getAttribute("aria-current")).toBeNull();
  await user.click(manage);
  // The real sheet opens over the segment, and the control that opened it
  // carries the selection.
  expect(screen.getByRole("dialog", { name: "acme-plugins" })).toBeTruthy();
  expect(manage.getAttribute("aria-current")).toBe("true");
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("dialog", { name: "acme-plugins" })).toBeNull();
  expect(manage.getAttribute("aria-current")).toBeNull();
});

test("installed rows sit flat under their group and open the plugin sheet on tap", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }, { name: "formatter" }] }),
  });
  renderSection();
  const row = within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ });
  expect(row.getAttribute("aria-current")).toBeNull();
  await user.click(row);
  expect(screen.getByRole("dialog", { name: "linter" })).toBeTruthy();
  expect(row.getAttribute("aria-current")).toBe("true");
  // The installed row sits above the fold, which holds only the uninstalled.
  const fold = foldSummary("acme-plugins");
  expect(fold.textContent).toContain("1");
  expect(fold.textContent).toContain("acme-plugins");
  expect(within(fold).queryByText("linter")).toBeNull();
});

test("installed plugins whose marketplace is gone stay listed under their own group", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [INSTALLED_LINTER, ORPHAN_LINTER] });
  renderSection();
  // The orphan keeps its group - header and flat installed rows - but with
  // no marketplace behind it there is nothing to manage and no catalog fold.
  const orphan = groupOf("gone-market");
  expect(within(orphan).getByRole("button", { name: /orphan-linter/ })).toBeTruthy();
  expect(within(orphan).queryByRole("button", { name: /Manage/ })).toBeNull();
  expect(orphan.querySelector("summary")).toBeNull();
  // The registered marketplace's group is unchanged.
  expect(within(groupOf("acme-plugins")).getByRole("button", { name: /Manage/ })).toBeTruthy();
  await user.click(within(orphan).getByRole("button", { name: /orphan-linter/ }));
  expect(screen.getByRole("dialog", { name: "orphan-linter" })).toBeTruthy();
});

test("installed orphans render instead of the no-marketplaces empty state", () => {
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [ORPHAN_LINTER] });
  renderSection();
  expect(groupOf("gone-market").querySelector('[data-kind="plugin-row"]')).toBeTruthy();
  expect(showsEmptyRow()).toBe(false);
});

test("the fold row owns the disclosure contract and loads its catalog once on first open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  const browseSpy = vi.fn(() => ({ name: "acme-plugins", plugins: [{ name: "linter", description: "Lints code" }] }));
  fake.on("evener/marketplace/browse", browseSpy);
  renderSection();
  const summary = foldSummary("acme-plugins");
  // The native details/summary pair is the disclosure contract.
  expect(summary.closest("details")?.open).toBe(false);
  await user.click(summary);
  expect(summary.closest("details")?.open).toBe(true);
  expect(await screen.findByText("linter")).toBeTruthy();
  expect(browseSpy).toHaveBeenCalledTimes(1);
  await user.click(summary); // collapse
  expect(foldOpen("acme-plugins")).toBe(false);
  await user.click(summary); // re-open
  expect(screen.getByText("linter")).toBeTruthy();
  expect(browseSpy).toHaveBeenCalledTimes(1);
});

test("shows a Loader while a marketplace's catalog is loading", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  fake.on("evener/marketplace/browse", async () => {
    await gate;
    return { name: "acme-plugins", plugins: [{ name: "linter" }] };
  });
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
  release();
  await waitFor(() => expect(screen.getByText("linter")).toBeTruthy());
});

test.each([
  ["a hub-reported WireError", new WireError("catalog clone is locked", -32000)],
  ["the client's connection-state failure", new ConnectionClosedError("AppwireClient: closed")],
])("a failed browse from %s shows its friendly form in the fold", async (_name, err) => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  fake.on("evener/marketplace/browse", () => {
    throw err;
  });
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await waitFor(() => expect(document.body.textContent).toContain(friendlyErrorMessage(err)));
  expect(screen.queryByText(/AppwireClient/)).toBeNull();
});

test("an open fold that lands on an empty catalog shows its own empty message", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  fake.on("evener/marketplace/browse", () => ({ name: "acme-plugins", plugins: [] }));
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await waitFor(() => expect(showsEmptyRow()).toBe(true));
});

test("a marketplace whose catalog has nothing left to install keeps a counted fold", () => {
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A, MARKETPLACE_B],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({
      "acme-plugins": [{ name: "linter" }],
      "other-plugins": [{ name: "formatter" }],
    }),
  });
  renderSection();
  // acme's only catalog plugin is installed and sits flat above: the
  // landed-empty catalog says so under its fold instead of vanishing - a
  // user who looks inside can see the empty answer, not a gone fold.
  expect(foldSummary("acme-plugins").textContent).toContain("0");
  expect(foldSummary("other-plugins").textContent).toContain("1");
  expect(foldSummary("other-plugins").textContent).not.toContain("other-plugins");
});

test("an uncached marketplace's fold summary renders uncounted", () => {
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  renderSection();
  expect(foldSummary("acme-plugins").textContent).not.toMatch(/\d/);
});

test("a filter query expands every fold and hides a loaded zero-match group entirely", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A, MARKETPLACE_B], plugins: [] });
  fake.on("evener/marketplace/browse", (params) =>
    params.name === "acme-plugins"
      ? { name: "acme-plugins", plugins: [{ name: "linter" }] }
      : { name: "other-plugins", plugins: [{ name: "formatter" }] },
  );
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "lint");
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(foldOpen("acme-plugins")).toBe(true);
  expect(screen.getByText("linter")).toBeTruthy();
  // other-plugins' catalog resolved with zero matches for "lint" - the whole
  // group is hidden, not merely folded.
  expect(document.querySelector('[data-marketplace="other-plugins"]')).toBeNull();
});

test("clearing the filter immediately closes non-user-opened folds with no debounce", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  fake.on("evener/marketplace/browse", async () => {
    await gate;
    return { name: "acme-plugins", plugins: [{ name: "linter" }] };
  });
  renderSection();
  const filter = screen.getByPlaceholderText("Filter plugins and marketplaces…");
  await user.type(filter, "x");
  // The catalog is still unsettled, so the group cannot be ruled out: its
  // fold stands open on the query alone.
  expect(foldOpen("acme-plugins")).toBe(true);
  await user.clear(filter);
  // Clearing the query closes the fold immediately - no debounce round trip.
  expect(foldOpen("acme-plugins")).toBe(false);
  await act(async () => {
    release();
    await gate;
  });
});

test("a filter that names a marketplace keeps its group and opens its whole catalog", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A, MARKETPLACE_B], plugins: [] });
  fake.on("evener/marketplace/browse", (params) =>
    params.name === "acme-plugins"
      ? { name: "acme-plugins", plugins: [{ name: "linter" }] }
      : { name: "other-plugins", plugins: [{ name: "formatter" }] },
  );
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "acme");
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(foldOpen("acme-plugins")).toBe(true);
  expect(screen.getByText("linter")).toBeTruthy();
  expect(document.querySelector('[data-marketplace="other-plugins"]')).toBeNull();
});

test("a filter query outrun by a newer one leaves the tree loading no longer than the newer one", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  fake.on("evener/marketplace/browse", async () => {
    await gate;
    return { name: "acme-plugins", plugins: [{ name: "linter" }] };
  });
  renderSection();
  const filter = screen.getByPlaceholderText("Filter plugins and marketplaces…");
  await user.type(filter, "li");
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(screen.getByRole("status", { name: "Loading marketplaces" })).toBeTruthy();

  await user.type(filter, "n");
  await act(() => vi.advanceTimersByTimeAsync(150));
  await act(async () => {
    release();
    await gate;
  });

  expect(screen.queryByRole("status", { name: "Loading marketplaces" })).toBeNull();
  expect(foldOpen("acme-plugins")).toBe(true);
  expect(screen.getByText("linter")).toBeTruthy();
});

test("clearing the query retires the in-flight settle, so typing again shows no stale loader", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  fake.on("evener/marketplace/browse", async () => {
    await gate;
    return { name: "acme-plugins", plugins: [{ name: "linter" }] };
  });
  renderSection();
  const filter = screen.getByPlaceholderText("Filter plugins and marketplaces…");
  await user.type(filter, "li");
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(screen.getByRole("status", { name: "Loading marketplaces" })).toBeTruthy();
  await user.clear(filter);
  await user.type(filter, "n");
  // The cleared query retired the first settle: the tree-wide loader is not
  // shown until the new query's own settle starts one.
  expect(screen.queryByRole("status", { name: "Loading marketplaces" })).toBeNull();
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(screen.getByRole("status", { name: "Loading marketplaces" })).toBeTruthy();
  await act(async () => {
    release();
    await gate;
  });
  expect(screen.queryByRole("status", { name: "Loading marketplaces" })).toBeNull();
});

test("the filter waits for a catalog that was already loading when the query ran", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  fake.on("evener/marketplace/browse", async () => {
    await gate;
    return { name: "acme-plugins", plugins: [{ name: "linter" }] };
  });
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "lin");
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(screen.getByRole("status", { name: "Loading marketplaces" })).toBeTruthy();

  await act(async () => {
    release();
    await gate;
  });

  expect(screen.queryByRole("status", { name: "Loading marketplaces" })).toBeNull();
  expect(foldOpen("acme-plugins")).toBe(true);
  expect(screen.getByText("linter")).toBeTruthy();
});

test("zero matches anywhere shows a not-found empty state quoting the query", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  fake.on("evener/marketplace/browse", () => ({ name: "acme-plugins", plugins: [{ name: "linter" }] }));
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "zzz");
  await act(() => vi.advanceTimersByTimeAsync(150));
  // The not-found state, distinct from the no-marketplaces one.
  expect(showsEmptyRow()).toBe(false);
  expect(screen.getByText(/zzz/)).toBeTruthy();
  expect(screen.queryByText("linter")).toBeNull();
});

test("a filter narrows a matching group's installed rows to the matches", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER, { ...INSTALLED_LINTER, plugin: "formatter" }],
    browseCatalogs: seededCatalogs({ "acme-plugins": [] }),
  });
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "linter");
  const group = groupOf("acme-plugins");
  expect(within(group).getByRole("button", { name: /linter/ })).toBeTruthy();
  expect(within(group).queryByRole("button", { name: /formatter/ })).toBeNull();
});

test("a filter narrows a matching group's catalog rows and counts them in the fold summary", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }, { name: "formatter" }] }),
  });
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "linter");
  const group = groupOf("acme-plugins");
  expect(within(group).getByRole("button", { name: /linter/ })).toBeTruthy();
  expect(within(group).queryByRole("button", { name: /formatter/ })).toBeNull();
  expect(foldSummary("acme-plugins").textContent).toContain("1");
});

test("a filter matching only installed rows hides the group's fold", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "formatter" }] }),
  });
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "linter");
  const group = groupOf("acme-plugins");
  expect(within(group).getByRole("button", { name: /linter/ })).toBeTruthy();
  expect(group.querySelector("summary")).toBeNull();
});

test("a filter that hides a user-opened fold's remaining plugins shows a no-matches state", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "formatter" }] }),
  });
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  expect(foldOpen("acme-plugins")).toBe(true);
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "linter");
  const group = groupOf("acme-plugins");
  expect(within(group).getByRole("button", { name: /linter/ })).toBeTruthy();
  expect(within(group).queryByRole("button", { name: /formatter/ })).toBeNull();
  expect(foldOpen("acme-plugins")).toBe(true);
  // The filter hides the remaining catalog plugin, so this is a no-matches
  // state, not the landed-empty catalog state.
  expect(showsEmptyRow(group)).toBe(false);
  expect(group.querySelector('[data-testid="empty-state"]')).toBeTruthy();
  expect(foldSummary("acme-plugins").textContent).not.toMatch(/\d/);
});

test("a query matching an installed plugin's catalog description keeps its installed row visible", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter", description: "Checks code style" }] }),
  });
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "style");
  // The catalog entry's description is the only match: the group stays on
  // it, so the installed row stays visible - the fold excludes installed
  // plugins, and without the row the group would render bare.
  const group = groupOf("acme-plugins");
  expect(within(group).getByRole("button", { name: /linter/ })).toBeTruthy();
  expect(group.querySelector("summary")).toBeNull();
});

test("a fold whose catalog lands empty keeps its row after the user closes it", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/marketplace/browse", () => ({ name: "acme-plugins", plugins: [] }));
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({}),
  });
  renderSection();
  // The unloaded fold renders; opening it lands an empty catalog.
  await user.click(foldSummary("acme-plugins"));
  expect(foldOpen("acme-plugins")).toBe(true);
  await user.click(foldSummary("acme-plugins"));
  // The catalog landed empty and the user closed it: the fold keeps its
  // row so the empty catalog can say so instead of vanishing.
  const group = groupOf("acme-plugins");
  expect(group.querySelector("summary")).toBeTruthy();
  expect(foldSummary("acme-plugins").textContent).toContain("0");
});

test("a query alone does not browse before the debounce expires", async () => {
  useTestDrivenFakeTimers();
  const user = userEvent.setup({ delay: null, advanceTimers: vi.advanceTimersByTime });
  const fake = connectReadyFakeClient();
  const browseSpy = vi.fn(() => ({ name: "acme-plugins", plugins: [] }));
  fake.on("evener/marketplace/browse", browseSpy);
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A], plugins: [] });
  renderSection();
  await user.type(screen.getByPlaceholderText("Filter plugins and marketplaces…"), "l");
  // The fold stands open on the query alone, but the debounced settle owns
  // its request: one keystroke sends nothing.
  expect(foldOpen("acme-plugins")).toBe(true);
  expect(browseSpy).not.toHaveBeenCalled();
  await act(() => vi.advanceTimersByTimeAsync(150));
  expect(browseSpy).toHaveBeenCalledTimes(1);
});

test("each marketplace's controls carry its name in their accessible names", () => {
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [MARKETPLACE_A, MARKETPLACE_B], plugins: [] });
  renderSection();
  expect(within(groupOf("acme-plugins")).getByRole("button", { name: "Manage acme-plugins" })).toBeTruthy();
  expect(within(groupOf("other-plugins")).getByRole("button", { name: "Manage other-plugins" })).toBeTruthy();
  // The uncached fold's visible summary reads "Catalog"; its accessible
  // name names the marketplace, like the catalog list inside it.
  expect(foldSummary("acme-plugins").getAttribute("aria-label")).toContain("acme-plugins");
  expect(foldSummary("other-plugins").getAttribute("aria-label")).toContain("other-plugins");
});

test("a filter narrows orphan groups like registered ones", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [ORPHAN_LINTER],
    browseCatalogs: seededCatalogs({ "acme-plugins": [] }),
  });
  renderSection();
  const filter = screen.getByPlaceholderText("Filter plugins and marketplaces…");
  await user.type(filter, "orphan");
  expect(document.querySelector('[data-marketplace="acme-plugins"]')).toBeNull();
  expect(document.querySelector('[data-marketplace="gone-market"]')).toBeTruthy();
  await user.clear(filter);
  await user.type(filter, "acme");
  expect(document.querySelector('[data-marketplace="gone-market"]')).toBeNull();
  expect(document.querySelector('[data-marketplace="acme-plugins"]')).toBeTruthy();
});

test("the Add control opens the sheet's add form and lives only on this segment", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  renderSection();
  const add = screen.getByRole("button", { name: "+ Add marketplace" });
  // The control sits at the top of the list: the section's first row, ahead
  // of the groups, not a form at the bottom.
  const section = add.closest("section");
  if (section === null) throw new Error("no section around the Add control");
  expect(section.firstElementChild?.contains(add)).toBe(true);
  await user.click(add);
  expect(screen.getByRole("dialog", { name: "Add marketplace" })).toBeTruthy();
  expect(
    within(screen.getByRole("dialog", { name: "Add marketplace" })).getByRole("radiogroup", { name: "Source" }),
  ).toBeTruthy();
});

test("only the field matching the checked source radio is shown", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  expect(screen.getByPlaceholderText("https://github.com/owner/repo.git")).toBeTruthy();
  expect(screen.getByLabelText("Branch or tag (optional)")).toBeTruthy();
  expect(screen.queryByPlaceholderText("owner/repo")).toBeNull();

  await user.click(screen.getByRole("radio", { name: "owner/repo" }));
  expect(screen.getByPlaceholderText("owner/repo")).toBeTruthy();
  expect(screen.queryByPlaceholderText("https://github.com/owner/repo.git")).toBeNull();

  await user.click(screen.getByRole("radio", { name: "Local path" }));
  expect(screen.getByText("/absolute/path")).toBeTruthy(); // the picker's own empty-value marker
  expect(screen.queryByLabelText("Branch or tag (optional)")).toBeNull();
});

test("the local-path field browses real directories and sends the picked one", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  fake.on("evener/paths/complete", (params) => {
    expect(params.includeFiles).toBe(false);
    return { data: params.prefix === "/opt/" ? ["/opt/marketplaces"] : [] };
  });
  fake.on("evener/marketplace/add", (params) => {
    expect(params).toEqual({ name: "", source: { kind: "directory", path: "/opt/marketplaces" } });
    return { marketplaces: [] };
  });
  fake.on("evener/path/validate", ({ path }) => ({ valid: true, path: path === "~" ? "/opt" : path }));
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  await user.click(screen.getByRole("radio", { name: "Local path" }));

  await user.click(screen.getByLabelText("Local path"));
  await user.click(await screen.findByRole("button", { name: "Open /opt/marketplaces" }));
  expect(fake.calls.some((call) => call.method === "evener/marketplace/add")).toBe(false);
  await user.click(screen.getByRole("button", { name: "Use this folder" }));

  await user.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success")).toBe(true));
});

test("submitting the github kind sends {kind:github,repo} and closes on success", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  fake.on("evener/marketplace/add", (params) => {
    expect(params).toEqual({ name: "", source: { kind: "github", repo: "acme/plugins" } });
    return { marketplaces: [MARKETPLACE_A] };
  });
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  await user.click(screen.getByRole("radio", { name: "owner/repo" }));
  await user.type(screen.getByPlaceholderText("owner/repo"), "acme/plugins");
  await user.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(screen.queryByRole("radiogroup", { name: "Source" })).toBeNull());
  expect(getToasts().some((t) => t.kind === "success" && t.text === "Added marketplace")).toBe(true);
});

test("a branch or tag is sent as the git source's ref", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  fake.on("evener/marketplace/add", (params) => {
    expect(params).toEqual({
      name: "",
      source: { kind: "github", repo: "acme/plugins", ref: "release/next" },
    });
    return { marketplaces: [MARKETPLACE_A] };
  });
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  await user.click(screen.getByRole("radio", { name: "owner/repo" }));
  await user.type(screen.getByPlaceholderText("owner/repo"), "acme/plugins");
  await user.type(screen.getByLabelText("Branch or tag (optional)"), "release/next");
  await user.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success")).toBe(true));
});

test("a branch or tag is sent for a git url source", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  fake.on("evener/marketplace/add", (params) => {
    expect(params).toEqual({
      name: "",
      source: { kind: "url", url: "https://example.com/x.git", ref: "v2" },
    });
    return { marketplaces: [] };
  });
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  await user.type(screen.getByPlaceholderText("https://github.com/owner/repo.git"), "https://example.com/x.git");
  await user.type(screen.getByLabelText("Branch or tag (optional)"), "v2");
  await user.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success")).toBe(true));
});

test("a non-empty name is appended to the success toast and sent in the payload", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  fake.on("evener/marketplace/add", (params) => {
    expect(params).toEqual({ name: "my-name", source: { kind: "url", url: "https://example.com/x.git" } });
    return { marketplaces: [] };
  });
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  await user.type(screen.getByPlaceholderText("https://github.com/owner/repo.git"), "https://example.com/x.git");
  await user.type(screen.getByPlaceholderText("defaults to the marketplace's own name"), "my-name");
  await user.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success" && t.text.includes("my-name"))).toBe(true));
});

test("a failed add toasts failure and keeps the form open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  fake.on("evener/marketplace/add", () => {
    throw new Error("boom");
  });
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  await user.type(screen.getByPlaceholderText("https://github.com/owner/repo.git"), "https://example.com/x.git");
  await user.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("boom"))).toBe(true));
  expect(screen.getByRole("radiogroup", { name: "Source" })).toBeTruthy();
});

test("closing the add sheet without adding never calls addMarketplace", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({ marketplaces: [], plugins: [] });
  const addSpy = vi.fn();
  fake.on("evener/marketplace/add", addSpy);
  renderSection();
  await user.click(screen.getByRole("button", { name: "+ Add marketplace" }));
  const sheet = screen.getByRole("dialog", { name: "Add marketplace" });
  await user.click(within(sheet).getByRole("button", { name: "Close" }));
  expect(screen.queryByRole("dialog", { name: "Add marketplace" })).toBeNull();
  expect(screen.getByRole("button", { name: "+ Add marketplace" })).toBeTruthy();
  expect(addSpy).not.toHaveBeenCalled();
});

test("an open fold whose catalog was retired re-asks for its own replacement; a closed one does not", async () => {
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A, MARKETPLACE_B],
    plugins: [],
    browseCatalogs: seededCatalogs({
      "acme-plugins": [{ name: "linter" }],
      "other-plugins": [{ name: "formatter" }],
    }),
  });
  const browseSpy = vi.fn(() => ({ name: "acme-plugins", plugins: [{ name: "fresh-linter" }] }));
  fake.on("evener/marketplace/browse", browseSpy);
  const browseMarketplace = vi.spyOn(extensionsStore.getState(), "browseMarketplace");
  const user = userEvent.setup();
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  expect(screen.getByText("linter")).toBeTruthy();
  expect(browseSpy).not.toHaveBeenCalled();

  // A marketplace change from another client retires every cached catalog.
  act(() => fake.emitNotification({ method: "evener/marketplace/updated", params: {} }));
  const browse = browseMarketplace.mock.results[0];
  if (browse?.type !== "return") throw new Error("Open fold did not start its replacement browse");
  await act(() => browse.value);

  expect(await screen.findByText("fresh-linter")).toBeTruthy();
  const browseCalls = fake.calls.filter((c) => c.method === "evener/marketplace/browse");
  expect(browseCalls.map((c) => c.params)).toEqual([{ name: "acme-plugins" }]);
});

test("the sheet-footer Install runs the one shared confirm, which renders primary", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  fake.on("evener/plugin/install", (params) => {
    expect(params).toEqual({ plugin: "linter", marketplace: "acme-plugins" });
    return { plugins: [INSTALLED_LINTER] };
  });
  renderSection();
  // The catalog row is a single target: it opens the sheet, and the row
  // carries no Install of its own.
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  const sheetDialog = screen.getByRole("dialog", { name: "linter" });
  const footerInstall = within(sheetDialog).getByRole("button", { name: "Install" });
  await user.click(footerInstall);
  // One shared confirm for the whole flow, rendered primary, not danger.
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  const confirmInstall = within(confirm).getByRole("button", { name: "Install" }) as HTMLButtonElement;
  expect(confirmInstall.className).not.toMatch(/danger/);
  await user.click(confirmInstall);
  await waitFor(() => expect(getToasts().some((t) => t.kind === "success" && t.text.includes("linter"))).toBe(true));
});

test("the install confirm states the marketplace's actual source, not just its name", async () => {
  const user = userEvent.setup();
  connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  expect(within(confirm).getByText(/github: acme\/plugins/)).toBeTruthy();
});

test("cancelling the install confirm does not call installPlugin", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  const installSpy = vi.fn();
  fake.on("evener/plugin/install", installSpy);
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect(installSpy).not.toHaveBeenCalled();
  // The sheet stays open behind the cancelled confirm.
  expect(screen.getByRole("dialog", { name: "linter" })).toBeTruthy();
});

test("a failed install toasts failure", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  fake.on("evener/plugin/install", () => {
    throw new Error("boom");
  });
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  await user.click(within(confirm).getByRole("button", { name: "Install" }));
  await waitFor(() => expect(getToasts().some((t) => t.kind === "error" && t.text.includes("boom"))).toBe(true));
});

test("the install confirm's buttons disable while the install is in flight", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  fake.on("evener/plugin/install", () => new Promise(() => {})); // never resolves - observe the mid-flight state
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  await user.click(within(confirm).getByRole("button", { name: "Install" }));
  expect((within(confirm).getByRole("button", { name: "Install" }) as HTMLButtonElement).disabled).toBe(true);
  expect((within(confirm).getByRole("button", { name: "Cancel" }) as HTMLButtonElement).disabled).toBe(true);
});

test("an install re-modes the open sheet in place and moves the row to the flat list", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  let resolveInstall: (value: { plugins: PluginEntry[] }) => void = () => {};
  fake.on(
    "evener/plugin/install",
    () =>
      new Promise((resolve) => {
        resolveInstall = resolve;
      }),
  );
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  await user.click(within(confirm).getByRole("button", { name: "Install" }));
  // The write gate disables both action buttons while the install is in
  // flight. Put focus on the confirmation's still-enabled Close control before
  // resolving so only the confirm's release fallback returns focus to the
  // sheet; an earlier rehome or browser blur cannot satisfy the assertion.
  const confirmClose = within(confirm).getByRole("button", { name: "Close" });
  act(() => confirmClose.focus());
  expect(document.activeElement).toBe(confirmClose);
  await act(async () => {
    resolveInstall({ plugins: [INSTALLED_LINTER] });
  });
  // The install landed: the open sheet re-modes to the installed editor in
  // place (its switches appear), the confirm closes, and the plugin leaves
  // the fold for the flat installed list under its group header.
  const sheetDialog = await screen.findByRole("dialog", { name: "linter" });
  await waitFor(() => expect(within(sheetDialog).getByRole("switch", { name: "Enabled by default" })).toBeTruthy());
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Install plugin" })).toBeNull());
  // Issue #8452: the footer Install opener unmounted in the same commit as
  // the confirm release, so focus falls back into the still-open sheet
  // instead of dropping to <body> when the confirm finishes exiting.
  expect(sheetDialog.contains(document.activeElement)).toBe(true);
  expect(groupOf("acme-plugins").querySelector('[data-kind="plugin-row"][data-mode="installed"]')).toBeTruthy();
});

test("remove after an in-place install closes the sheet", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  fake.on("evener/plugin/install", () => ({ plugins: [INSTALLED_LINTER] }));
  fake.on("evener/plugin/remove", () => ({ plugins: [] }));
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  await user.click(within(confirm).getByRole("button", { name: "Install" }));
  // The sheet re-moded in place to the installed editor.
  const sheetDialog = await screen.findByRole("dialog", { name: "linter" });
  await waitFor(() => expect(within(sheetDialog).getByRole("switch", { name: "Enabled by default" })).toBeTruthy());
  // A remove from that editor closes the sheet on success - it does not flip
  // back into catalog mode offering Install over the just-removed plugin.
  await user.click(within(sheetDialog).getByRole("button", { name: "Remove" }));
  const removeConfirm = screen.getByRole("dialog", { name: "Remove plugin" });
  await user.click(within(removeConfirm).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "linter" })).toBeNull());
});

test("a retired catalog refills a sheet that installed in place", async () => {
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter", description: "Lints code" }] }),
  });
  fake.on("evener/plugin/install", () => ({ plugins: [INSTALLED_LINTER] }));
  fake.on("evener/marketplace/browse", () => ({
    name: "acme-plugins",
    plugins: [{ name: "linter", description: "Lints code freshly" }],
  }));
  const user = userEvent.setup();
  renderSection();
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  await user.click(screen.getByRole("button", { name: "Install" }));
  const confirm = screen.getByRole("dialog", { name: "Install plugin" });
  await user.click(within(confirm).getByRole("button", { name: "Install" }));
  const sheetDialog = await screen.findByRole("dialog", { name: "linter" });
  await waitFor(() => expect(within(sheetDialog).getByRole("switch", { name: "Enabled by default" })).toBeTruthy());
  // Another client's marketplace change retires the catalog under the
  // now-installed sheet: it stays open and its description refills, the same
  // as a sheet that opened installed.
  act(() => fake.emitNotification({ method: "evener/marketplace/updated", params: {} }));
  await waitFor(() => expect(screen.getByText("Lints code freshly")).toBeTruthy());
  expect(screen.getByRole("dialog", { name: "linter" })).toBeTruthy();
});

test("reopening a removed plugin's catalog row offers Install, not an instant close", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  extensionsStore.setState({
    marketplaces: [MARKETPLACE_A],
    plugins: [INSTALLED_LINTER],
    browseCatalogs: seededCatalogs({ "acme-plugins": [{ name: "linter" }] }),
  });
  fake.on("evener/plugin/remove", () => ({ plugins: [] }));
  renderSection();
  // Remove from the installed sheet; the removal closes it.
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  const sheetDialog = await screen.findByRole("dialog", { name: "linter" });
  await user.click(within(sheetDialog).getByRole("button", { name: "Remove" }));
  const removeConfirm = screen.getByRole("dialog", { name: "Remove plugin" });
  await user.click(within(removeConfirm).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "linter" })).toBeNull());
  // The catalog still offers the plugin: reopening its row shows the catalog
  // editor with its footer Install, not a stale installed-mode vanish.
  await user.click(foldSummary("acme-plugins"));
  await user.click(within(groupOf("acme-plugins")).getByRole("button", { name: /linter/ }));
  const reopened = await screen.findByRole("dialog", { name: "linter" });
  await waitFor(() => expect(within(reopened).getByRole("button", { name: "Install" })).toBeTruthy());
  expect(screen.getByRole("dialog", { name: "linter" })).toBeTruthy();
});
