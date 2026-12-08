import type {
  MarketplaceCatalogPlugin,
  PluginComponents,
  PluginEntry,
  PluginLaunchCandidate,
} from "@evener/appwire-client";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { readModuleCss, topRuleBlock } from "../../styles/cssBlock";
import { chipKinds } from "../settings/sections/marketplacesPlugins/marketplacesTestUtils";
import { CatalogPluginRow, InstalledPluginRow, LauncherPluginRow } from "./PluginRow";

const INSTALLED: PluginEntry = {
  plugin: "superpowers",
  marketplace: "obra-plugins",
  version: "1.2.0",
  enabled: true,
  autoUpgrade: false,
  broken: false,
  installPath: "/plugins/superpowers",
  installedAt: 1,
  lastUpdated: 1,
};

const COMPONENTS: PluginComponents = {
  skills: ["brainstorm", "debug", "plan"],
  commands: ["commit"],
  hooks: [
    { event: "PreToolUse", count: 3 },
    { event: "PostToolUse", count: 2 },
  ],
  mcpServers: ["github", "sentry"],
};

const CATALOG: MarketplaceCatalogPlugin = {
  name: "deskol",
  description: "Session desks for every project",
  category: "productivity",
};

test("the plugin row's meta lines compose the shared truncation recipe", () => {
  const css = readModuleCss(import.meta.url, "pluginRow.module.css");
  for (const selector of [".source", ".counts"]) {
    const rule = topRuleBlock(css, selector);
    expect(rule, selector).toContain('composes: truncate from "../../styles/text.module.css"');
    expect(rule, selector).not.toMatch(/overflow|text-overflow|white-space/);
  }
});

test("an installed row with a broken entry shows the failed dot and its status chips", () => {
  render(
    <InstalledPluginRow entry={{ ...INSTALLED, broken: true, enabled: false, autoUpgrade: true }} onOpen={() => {}} />,
  );
  expect(document.querySelector('[role="img"][data-state="failed"]')).toBeTruthy();
  expect(chipKinds()).toEqual(["broken", "disabled", "auto-upgrade"]);
});

test("a loaded components cache appends the plugin's counts to its version meta", () => {
  render(
    <InstalledPluginRow
      entry={INSTALLED}
      components={{ status: "loaded", components: COMPONENTS }}
      onOpen={() => {}}
    />,
  );
  const meta = screen.getByRole("button", { name: /superpowers/ }).textContent ?? "";
  expect(meta).toContain(`v${INSTALLED.version}`);
  expect(meta).not.toContain("@");
  expect(document.querySelector('[data-kind="plugin-counts"]')?.textContent?.match(/\d+/g)).toEqual([
    "3",
    "1",
    "5",
    "2",
  ]);
});

test("an absent, loading, or error cache entry keeps the version-only meta", () => {
  const identity = `v${INSTALLED.version}`;
  const { rerender } = render(<InstalledPluginRow entry={INSTALLED} onOpen={() => {}} />);
  const row = () => screen.getByRole("button", { name: /superpowers/ });
  expect(row().textContent).toBe(`${INSTALLED.plugin} from ${INSTALLED.marketplace}${identity}`);
  rerender(<InstalledPluginRow entry={INSTALLED} components={{ status: "loading" }} onOpen={() => {}} />);
  expect(row().textContent).toBe(`${INSTALLED.plugin} from ${INSTALLED.marketplace}${identity}`);
  rerender(
    <InstalledPluginRow
      entry={INSTALLED}
      components={{ status: "error", source: "request", error: "directory unreadable" }}
      onOpen={() => {}}
    />,
  );
  expect(row().textContent).toBe(`${INSTALLED.plugin} from ${INSTALLED.marketplace}${identity}`);
});

test("an installed row's accessible name carries its marketplace", () => {
  render(<InstalledPluginRow entry={INSTALLED} onOpen={() => {}} />);
  // A screen reader's buttons list drops the group header, so the name must
  // still tell two same-named plugins from different marketplaces apart -
  // the pair is the protocol's address for an installed plugin.
  expect(screen.getByRole("button", { name: /superpowers.*obra-plugins/ })).toBeTruthy();
});

test("an installed row carries aria-current when its sheet is open and no disclosure attributes", () => {
  const { rerender } = render(<InstalledPluginRow entry={INSTALLED} onOpen={() => {}} />);
  const row = screen.getByRole("button", { name: /superpowers/ });
  expect(row.getAttribute("aria-current")).toBeNull();
  expect(row.getAttribute("aria-expanded")).toBeNull();
  expect(row.getAttribute("aria-controls")).toBeNull();
  rerender(<InstalledPluginRow entry={INSTALLED} selected onOpen={() => {}} />);
  expect(row.getAttribute("aria-current")).toBe("true");
  expect(row.getAttribute("aria-expanded")).toBeNull();
  expect(row.getAttribute("aria-controls")).toBeNull();
});

test("a catalog row is one whole-button target with no Install of its own and category-only meta", async () => {
  const user = userEvent.setup();
  const onOpen = vi.fn();
  const { rerender } = render(<CatalogPluginRow plugin={CATALOG} installed={false} onOpen={onOpen} />);
  const row = screen.getByRole("button", { name: /deskol/ });
  expect(row.tagName).toBe("BUTTON");
  expect(within(row).queryByRole("button", { name: "Install" })).toBeNull();
  expect(document.querySelectorAll("button")).toHaveLength(1);
  expect(document.querySelector('[data-kind="plugin-meta"]')?.textContent).toBe(CATALOG.category);
  expect(row.textContent).not.toContain(CATALOG.description ?? "");
  await user.click(row);
  expect(onOpen).toHaveBeenCalledOnce();
  expect(row.getAttribute("aria-current")).toBeNull();
  rerender(<CatalogPluginRow plugin={CATALOG} installed={false} selected onOpen={onOpen} />);
  expect(row.getAttribute("aria-current")).toBe("true");
  expect(row.getAttribute("aria-expanded")).toBeNull();
  expect(row.getAttribute("aria-controls")).toBeNull();
});

test("a catalog row for an installed plugin shows the installed chip and stays one whole-row button", () => {
  render(<CatalogPluginRow plugin={CATALOG} installed onOpen={() => {}} />);
  expect(chipKinds()).toEqual(["installed"]);
  expect(screen.queryByRole("button", { name: "Install" })).toBeNull();
  expect(screen.getAllByRole("button")).toHaveLength(1);
});

test("a catalog row without a category keeps its meta empty rather than falling back to the description", () => {
  render(
    <CatalogPluginRow
      plugin={{ name: CATALOG.name, description: CATALOG.description }}
      installed={false}
      onOpen={() => {}}
    />,
  );
  expect(document.querySelector('[data-kind="plugin-meta"]')?.textContent).toBe("");
});

const LAUNCHER_COMPONENTS: PluginComponents = {
  skills: ["brainstorm", "debug", "plan"],
  agents: ["helper"],
  commands: ["commit"],
  hooks: [
    { event: "PreToolUse", count: 3 },
    { event: "PostToolUse", count: 2 },
  ],
  mcpServers: ["github", "sentry"],
};

function launcherCandidate(overrides: Partial<PluginLaunchCandidate> = {}): PluginLaunchCandidate {
  return {
    name: "launch-fixture",
    version: "2.0.0",
    source: "directory",
    path: "/fixture",
    selected: false,
    skillCount: 3,
    agentCount: 1,
    commandCount: 1,
    hookCount: 5,
    mcpCount: 2,
    components: LAUNCHER_COMPONENTS,
    ...overrides,
  };
}

function launcherRow(): HTMLElement {
  const row = document.querySelector('[data-kind="plugin-row"][data-mode="launcher"]');
  if (!(row instanceof HTMLElement)) throw new Error("no launcher row renders");
  return row;
}

/** The switch's own described element: the only metadata assistive tech reads
 * for the control. Component names must not appear inside it. */
function switchDescription(name: string): HTMLElement {
  const control = screen.getByRole("switch", { name });
  const describedBy = control.getAttribute("aria-describedby");
  const description = describedBy === null ? null : document.getElementById(describedBy);
  if (!(description instanceof HTMLElement)) throw new Error("the switch has no description");
  return description;
}

test("a launcher row keeps one top-level switch and lists contents beneath it", async () => {
  const user = userEvent.setup();
  const onToggleSelected = vi.fn();
  render(
    <LauncherPluginRow
      candidate={launcherCandidate()}
      selected={false}
      removeOnly={false}
      onToggleSelected={onToggleSelected}
    />,
  );

  const row = launcherRow();
  expect(within(row).getAllByRole("switch")).toHaveLength(1);
  expect(within(row).queryByRole("button", { name: /details/i })).toBeNull();

  const description = switchDescription("launch-fixture");
  expect(description.textContent).toContain("v2.0.0");
  // The contents are a sibling of the switch, not part of its description.
  for (const kind of ["skills", "agents", "commands", "hooks", "mcpServers"]) {
    const contents = row.querySelector(`[data-kind="${kind}"]`);
    expect(contents, kind).toBeTruthy();
    expect(description.contains(contents)).toBe(false);
  }
  expect(description.textContent).not.toContain("brainstorm");
  // The hook row's badge counts registered hooks, not events.
  expect(row.querySelector('[data-kind="hooks"]')?.textContent).toContain("5");

  await user.click(screen.getByRole("switch", { name: "launch-fixture" }));
  expect(onToggleSelected).toHaveBeenCalledWith(true);
});

test("expanding more than eight names keeps the keyboard inside the row", async () => {
  const user = userEvent.setup();
  const nineSkills = Array.from({ length: 9 }, (_, i) => `skill-0${i + 1}`);
  render(
    <LauncherPluginRow
      candidate={launcherCandidate({ components: { skills: nineSkills } })}
      selected
      removeOnly={false}
      onToggleSelected={() => {}}
    />,
  );
  const row = launcherRow();
  const expander = within(row).getByRole("button", { name: "+1 more" });
  expander.focus();
  await user.keyboard("{Enter}");
  expect(expander.isConnected).toBe(false);
  expect(row.contains(document.activeElement)).toBe(true);
  expect(row.querySelector('[data-kind="skills"]')?.textContent).toContain(nineSkills[8]);
});

test("load warnings render below the switch without an alert role", () => {
  render(
    <LauncherPluginRow
      candidate={launcherCandidate({ components: { warnings: ["warning-sentinel"] } })}
      selected
      removeOnly={false}
      onToggleSelected={() => {}}
    />,
  );
  const notice = document.querySelector('[data-reason="load-warnings"]');
  expect(notice).toBeTruthy();
  expect(notice?.getAttribute("role")).toBeNull();
  expect(notice?.textContent).toContain("warning-sentinel");
  expect(switchDescription("launch-fixture").contains(notice)).toBe(false);
});

test("a manifest-only inventory reads as componentless instead of falling back to counts", () => {
  render(
    <LauncherPluginRow
      candidate={launcherCandidate({ components: {} })}
      selected
      removeOnly={false}
      onToggleSelected={() => {}}
    />,
  );
  const counts = document.querySelector('[data-kind="plugin-counts"]');
  expect(counts).toBeTruthy();
  expect(counts?.textContent?.trim()).not.toBe("");
  expect(counts?.textContent?.match(/\d+/g)).toBeNull();
  expect(document.querySelectorAll('[data-kind="skills"], [data-kind="hooks"], [data-kind="mcpServers"]')).toHaveLength(
    0,
  );
});

test("an older hub that omits components keeps its counts fallback", () => {
  render(
    <LauncherPluginRow
      candidate={launcherCandidate({ components: undefined })}
      selected
      removeOnly={false}
      onToggleSelected={() => {}}
    />,
  );
  expect(document.querySelector('[data-kind="plugin-counts"]')?.textContent?.match(/\d+/g)).toEqual([
    "3",
    "1",
    "1",
    "5",
    "2",
  ]);
  expect(document.querySelectorAll('[data-kind="skills"], [data-kind="hooks"], [data-kind="mcpServers"]')).toHaveLength(
    0,
  );
});

test("remove-only disables the switch for an unselected plugin", async () => {
  const user = userEvent.setup();
  const onToggleSelected = vi.fn();
  const { rerender } = render(
    <LauncherPluginRow
      candidate={launcherCandidate()}
      selected={false}
      removeOnly
      onToggleSelected={onToggleSelected}
    />,
  );
  expect((screen.getByRole("switch", { name: "launch-fixture" }) as HTMLButtonElement).disabled).toBe(true);
  await user.click(screen.getByRole("switch", { name: "launch-fixture" }));
  expect(onToggleSelected).not.toHaveBeenCalled();

  rerender(
    <LauncherPluginRow candidate={launcherCandidate()} selected removeOnly onToggleSelected={onToggleSelected} />,
  );
  await user.click(screen.getByRole("switch", { name: "launch-fixture" }));
  expect(onToggleSelected).toHaveBeenCalledWith(false);
});
