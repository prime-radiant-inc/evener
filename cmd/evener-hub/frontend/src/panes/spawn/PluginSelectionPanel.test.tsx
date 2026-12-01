import type { PluginPreviewResponse } from "@evener/appwire-client";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { Button } from "../../widgets";
import { PluginSelectionPanel } from "./PluginSelectionPanel";

const preview: PluginPreviewResponse = {
  plugins: [
    {
      name: "alpha",
      version: "1.0.0",
      description: "Alpha tools",
      source: "installed",
      marketplace: "acme",
      path: "/plugins/alpha",
      selected: true,
      skillCount: 2,
      agentCount: 1,
      commandCount: 1,
      hookCount: 0,
      mcpCount: 0,
    },
    {
      name: "beta",
      description: "Beta helpers",
      source: "directory",
      path: "/tmp/beta",
      selected: false,
      skillCount: 0,
      agentCount: 0,
      commandCount: 0,
      hookCount: 1,
      mcpCount: 1,
    },
  ],
  diagnostics: [
    { name: "ignored", source: "directory", message: "could not be loaded" },
    {
      name: "superpowers",
      source: "installed",
      path: "/cache/superpowers",
      message: 'duplicate plugin name "superpowers"; keeping the first of: /dev/superpowers, /cache/superpowers',
    },
  ],
  selectionErrors: [{ name: "missing", reason: "no valid current winner" }],
};

function renderPanel(overrides: Partial<React.ComponentProps<typeof PluginSelectionPanel>> = {}) {
  const onSelectionChange = vi.fn();
  render(
    <PluginSelectionPanel
      preview={preview}
      selection={{ mode: "default" }}
      onSelectionChange={onSelectionChange}
      onRetry={vi.fn()}
      {...overrides}
    />,
  );
  return { onSelectionChange };
}

function rowOf(name: string): HTMLElement {
  const row = screen.getByRole("switch", { name }).closest('[data-kind="plugin-row"]');
  if (!(row instanceof HTMLElement)) throw new Error(`no row renders the ${name} switch`);
  return row;
}

/** The metadata the switch's description points at, without asserting its
 * human-readable phrasing. */
function rowDescription(name: string): HTMLElement {
  const describedBy = screen.getByRole("switch", { name }).getAttribute("aria-describedby");
  const description = describedBy === null ? null : document.getElementById(describedBy);
  if (!(description instanceof HTMLElement)) throw new Error(`no description for the ${name} switch`);
  return description;
}

test("renders named switches, source metadata, counts, and description", () => {
  renderPanel();

  expect(screen.getByRole("switch", { name: "alpha" }).getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("switch", { name: "beta" }).getAttribute("aria-checked")).toBe("false");
  const alpha = rowDescription("alpha");
  expect(alpha.textContent).toContain("acme");
  expect(alpha.textContent).toContain("v1.0.0");
  expect(alpha.querySelector('[data-kind="plugin-counts"]')?.textContent?.match(/\d+/g)).toEqual(["2", "1", "1"]);
  expect(alpha.textContent).toContain("Alpha tools");
  expect(rowDescription("beta").textContent).toContain("/tmp/beta");
  expect(screen.getByRole("status").textContent).toMatch(/1\D+2/);
});

test("each row orders source metadata, then counts, then description", () => {
  renderPanel();

  const metadata = rowOf("alpha").querySelector('[data-testid="plugin-row-metadata"]');
  if (!(metadata instanceof HTMLElement)) throw new Error("no metadata block renders");
  const [source, counts, candidateDescription] = [...metadata.children] as HTMLElement[];
  expect(source?.textContent).toContain("acme");
  expect(counts?.getAttribute("data-kind")).toBe("plugin-counts");
  expect(candidateDescription?.textContent).toBe("Alpha tools");
});

test("keyboard toggles a switch and materializes explicit selection", async () => {
  const user = userEvent.setup();
  const { onSelectionChange } = renderPanel();
  const beta = screen.getByRole("switch", { name: "beta" });

  beta.focus();
  await user.keyboard(" ");

  expect(onSelectionChange).toHaveBeenCalledWith({ mode: "explicit", names: ["alpha", "beta"] });
});

test("supports All and None", async () => {
  const user = userEvent.setup();
  const { onSelectionChange } = renderPanel();

  await user.click(screen.getByRole("button", { name: "None" }));
  expect(onSelectionChange).toHaveBeenLastCalledWith({ mode: "explicit", names: [] });
  await user.click(screen.getByRole("button", { name: "All" }));
  expect(onSelectionChange).toHaveBeenLastCalledWith({ mode: "explicit", names: ["alpha", "beta"] });
});

test("exposes diagnostics and blocking selection errors without relying on color", async () => {
  const user = userEvent.setup();
  renderPanel();
  expect(screen.getByRole("alert").textContent).toContain("missing");
  expect(screen.queryByText("could not be loaded")).toBeNull();
  await user.click(screen.getByText(/preview diagnostic/));
  expect(screen.getByText("could not be loaded")).toBeTruthy();
});

test("diagnostics render above the plugin list", async () => {
  const user = userEvent.setup();
  renderPanel();
  await user.click(screen.getByText(/preview diagnostic/));

  const diagnostic = screen.getByText("could not be loaded");
  const list = screen.getByTestId("plugin-selection-list");
  expect(diagnostic.compareDocumentPosition(list) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
});

test("a diagnostic whose message already names its path does not repeat it in parentheses", async () => {
  const user = userEvent.setup();
  renderPanel();
  await user.click(screen.getByText(/preview diagnostic/));

  const item = screen.getByText(/duplicate plugin name/).closest("li");
  if (item === null) throw new Error("duplicate diagnostic list item not found");
  expect(item.textContent).toBe(
    'superpowers: duplicate plugin name "superpowers"; keeping the first of: /dev/superpowers, /cache/superpowers',
  );
});

test("uses explicit names over preview selected flags", () => {
  renderPanel({ selection: { mode: "explicit", names: ["beta"] } });
  expect(screen.getByRole("switch", { name: "alpha" }).getAttribute("aria-checked")).toBe("false");
  expect(screen.getByRole("switch", { name: "beta" }).getAttribute("aria-checked")).toBe("true");
  expect(within(screen.getByTestId("plugin-selection-panel")).getByRole("status").textContent).toMatch(/1\D+2/);
});

test("retry is reachable", async () => {
  const user = userEvent.setup();
  const onRetry = vi.fn();
  renderPanel({ onRetry });
  await user.click(screen.getByRole("button", { name: "Retry" }));
  expect(onRetry).toHaveBeenCalledOnce();
});

test("the preview Retry uses the shared notice action treatment", () => {
  renderPanel();
  const retry = screen.getByRole("button", { name: "Retry" });
  render(
    <Button variant="quiet" size="sm">
      reference
    </Button>,
  );
  expect(retry.className).toBe(screen.getByRole("button", { name: "reference" }).className);
});

test("the panel has no Details action and no expanded detail body", () => {
  renderPanel();
  expect(document.querySelector('[data-kind="plugin-detail"]')).toBeNull();
  expect(screen.queryByRole("button", { name: /details/i })).toBeNull();
});

test("one caption explains that these switches apply only to this session", () => {
  renderPanel();
  const caption = document.querySelector('[data-kind="session-scope-caption"]');
  expect(caption).toBeTruthy();
  expect(caption?.textContent?.trim()).not.toBe("");
});

test("shows a removable retained stale name while preserving other selected names", async () => {
  const user = userEvent.setup();
  const onSelectionChange = vi.fn();
  renderPanel({ selection: { mode: "explicit", names: ["alpha", "missing"] }, onSelectionChange });

  expect(screen.getByText("missing")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Remove missing" }));
  expect(onSelectionChange).toHaveBeenLastCalledWith({ mode: "explicit", names: ["alpha"] });
});

const componentsPreview: PluginPreviewResponse = {
  plugins: [
    {
      name: "alpha",
      source: "directory",
      path: "/plugins/alpha",
      selected: true,
      skillCount: 2,
      agentCount: 0,
      commandCount: 1,
      hookCount: 2,
      mcpCount: 0,
      components: {
        skills: ["run", "debug"],
        commands: ["fmt"],
        hooks: [{ event: "PreToolUse", count: 2 }],
      },
    },
    {
      name: "beta",
      source: "directory",
      path: "/tmp/beta",
      selected: false,
      skillCount: 0,
      agentCount: 0,
      commandCount: 0,
      hookCount: 0,
      mcpCount: 0,
      components: { warnings: ["warning-sentinel"] },
    },
  ],
};

test("inline component names and load warnings render directly on the rows", () => {
  renderPanel({ preview: componentsPreview });

  const alpha = rowOf("alpha");
  expect(alpha.querySelector('[data-kind="skills"]')?.textContent).toContain("run");
  expect(alpha.querySelector('[data-kind="skills"]')?.textContent).toContain("debug");
  expect(alpha.querySelector('[data-kind="commands"]')?.textContent).toContain("fmt");
  expect(alpha.querySelector('[data-kind="hooks"]')?.textContent).toContain("PreToolUse");

  const beta = rowOf("beta");
  const warning = beta.querySelector('[data-reason="load-warnings"]');
  expect(warning?.textContent).toContain("warning-sentinel");
  expect(document.querySelector('[data-kind="plugin-detail"]')).toBeNull();
  expect(screen.queryByRole("button", { name: /details/i })).toBeNull();
});

test("a preview refresh updates the inline component lists in place", () => {
  const panel = (current: PluginPreviewResponse) => (
    <PluginSelectionPanel
      preview={current}
      selection={{ mode: "default" }}
      onSelectionChange={() => {}}
      onRetry={() => {}}
    />
  );
  const { rerender } = render(panel(componentsPreview));
  expect(rowOf("alpha").querySelector('[data-kind="skills"]')?.textContent).toContain("run");

  const candidate = componentsPreview.plugins[0];
  if (candidate === undefined) throw new Error("missing alpha fixture");
  rerender(
    panel({
      plugins: [{ ...candidate, components: { skills: ["refreshed-skill"] } }],
    }),
  );
  expect(rowOf("alpha").querySelector('[data-kind="skills"]')?.textContent).toContain("refreshed-skill");
  expect(rowOf("alpha").querySelector('[data-kind="skills"]')?.textContent).not.toContain("run");
});

test("remove-only disables inclusion for an unselected row but still allows removal", async () => {
  const user = userEvent.setup();
  const onSelectionChange = vi.fn();
  const panel = (names: string[]) => (
    <PluginSelectionPanel
      preview={preview}
      selection={{ mode: "explicit", names }}
      removeOnly
      onSelectionChange={onSelectionChange}
      onRetry={vi.fn()}
    />
  );
  const { rerender } = render(panel(["alpha"]));
  const alpha = () => screen.getByRole("switch", { name: "alpha" }) as HTMLButtonElement;
  expect(alpha().disabled).toBe(false);
  await user.click(alpha());
  expect(onSelectionChange).toHaveBeenCalledWith({ mode: "explicit", names: [] });

  rerender(panel([]));
  expect(alpha().disabled).toBe(true);
  await user.click(alpha());
  expect(onSelectionChange).toHaveBeenCalledOnce();
});
