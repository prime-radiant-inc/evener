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

test("a loaded components cache appends the plugin's counts to its identity meta", () => {
  render(
    <InstalledPluginRow
      entry={INSTALLED}
      components={{ status: "loaded", components: COMPONENTS }}
      onOpen={() => {}}
    />,
  );
  const meta = screen.getByRole("button", { name: /superpowers/ }).textContent ?? "";
  expect(meta).toContain(`@ ${INSTALLED.marketplace}`);
  expect(meta).toContain(`v${INSTALLED.version}`);
  expect(document.querySelector('[data-kind="plugin-counts"]')?.textContent?.match(/\d+/g)).toEqual([
    "3",
    "1",
    "5",
    "2",
  ]);
});

test("an absent, loading, or error cache entry keeps today's identity-only meta", () => {
  const identity = `@ ${INSTALLED.marketplace} · v${INSTALLED.version}`;
  const { rerender } = render(<InstalledPluginRow entry={INSTALLED} onOpen={() => {}} />);
  const row = () => screen.getByRole("button", { name: /superpowers/ });
  expect(row().textContent).toBe(`${INSTALLED.plugin}${identity}`);
  rerender(<InstalledPluginRow entry={INSTALLED} components={{ status: "loading" }} onOpen={() => {}} />);
  expect(row().textContent).toBe(`${INSTALLED.plugin}${identity}`);
  rerender(
    <InstalledPluginRow
      entry={INSTALLED}
      components={{ status: "error", source: "request", error: "directory unreadable" }}
      onOpen={() => {}}
    />,
  );
  expect(row().textContent).toBe(`${INSTALLED.plugin}${identity}`);
});

test("a catalog row that is not installed carries Install in its trailing slot beside the chevron", () => {
  render(
    <CatalogPluginRow
      plugin={CATALOG}
      installed={false}
      installDisabled={false}
      onOpen={() => {}}
      onInstall={() => {}}
    />,
  );
  const main = screen.getByRole("button", { name: /deskol/ });
  const install = screen.getByRole("button", { name: "Install" });
  // No nested buttons: each control's closest button is itself.
  expect(main.closest("button")).toBe(main);
  expect(install.closest("button")).toBe(install);
  // The control rides the trailing slot; the drill-in chevron follows it.
  const slot = install.parentElement;
  expect(slot?.contains(main)).toBe(false);
  expect(slot?.children[0]).toBe(install);
  expect(slot?.children[1]?.getAttribute("aria-hidden")).toBe("true");
  // The meta line is the catalog description with its category.
  expect(main.textContent).toContain(CATALOG.description ?? "");
  expect(main.textContent).toContain(CATALOG.category ?? "");
  expect(main.closest('[data-kind="plugin-row"]')?.getAttribute("data-mode")).toBe("catalog");
});

test("Install installs without opening; the main area opens; both are keyboard targets", async () => {
  const user = userEvent.setup();
  const onOpen = vi.fn();
  const onInstall = vi.fn();
  render(
    <CatalogPluginRow
      plugin={CATALOG}
      installed={false}
      installDisabled={false}
      onOpen={onOpen}
      onInstall={onInstall}
    />,
  );
  const main = screen.getByRole("button", { name: /deskol/ });
  const install = screen.getByRole("button", { name: "Install" });
  // Two tab stops, main first: the split row's accepted keyboard shape.
  await user.tab();
  expect(document.activeElement).toBe(main);
  await user.tab();
  expect(document.activeElement).toBe(install);
  // Each control's click is its own: Install installs, the main area opens.
  await user.click(install);
  expect(onInstall).toHaveBeenCalledOnce();
  expect(onOpen).not.toHaveBeenCalled();
  await user.click(main);
  expect(onOpen).toHaveBeenCalledOnce();
  expect(onInstall).toHaveBeenCalledOnce();
});

test("a catalog row for an installed plugin shows the installed chip and no Install control", () => {
  render(
    <CatalogPluginRow plugin={CATALOG} installed installDisabled={false} onOpen={() => {}} onInstall={() => {}} />,
  );
  expect(chipKinds()).toEqual(["installed"]);
  expect(screen.queryByRole("button", { name: "Install" })).toBeNull();
  // No trailing control: the whole row is one button.
  expect(screen.getAllByRole("button")).toHaveLength(1);
});

test("the Install control carries installDisabled", () => {
  render(
    <CatalogPluginRow plugin={CATALOG} installed={false} installDisabled onOpen={() => {}} onInstall={() => {}} />,
  );
  expect((screen.getByRole("button", { name: "Install" }) as HTMLButtonElement).disabled).toBe(true);
});

test("a category without a description has no leading metadata separator", () => {
  render(
    <CatalogPluginRow
      plugin={{ name: CATALOG.name, category: CATALOG.category }}
      installed={false}
      installDisabled={false}
      onOpen={() => {}}
      onInstall={() => {}}
    />,
  );
  expect(document.querySelector('[data-kind="plugin-meta"]')?.textContent).toBe(CATALOG.category);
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
