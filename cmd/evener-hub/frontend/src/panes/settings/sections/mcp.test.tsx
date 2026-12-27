import {
  ConnectionClosedError,
  friendlyErrorMessage,
  type SettingsMCPOverview,
  WireError,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { extensionsStore, resetExtensionsStoreForTests } from "../../../stores/extensions";
import surfaceStyles from "../../../styles/surface.module.css";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { requireClass } from "../../../widgets/internal/requireClass";
import { getToasts, resetToastStoreForTests } from "../../../widgets/toast/store";
import { McpSection } from "./mcp";

const SHARED_HEADING = requireClass(
  surfaceStyles.settingsSectionHeading,
  "surface.module.css",
  "settingsSectionHeading",
);
const PANE_TITLE_SIZE = requireClass(
  surfaceStyles.settingsSectionHeadingPaneTitle,
  "surface.module.css",
  "settingsSectionHeadingPaneTitle",
);
const BODY_SIZE = requireClass(
  surfaceStyles.settingsSectionHeadingBody,
  "surface.module.css",
  "settingsSectionHeadingBody",
);

// Both launch-layer editors mount together once the layer has loaded.
async function launchLayerLoaded(): Promise<void> {
  await screen.findByRole("textbox", { name: "Inline MCP servers" });
}

function discoveredBlock(): Element | null {
  return document.querySelector("[data-section='mcp-discovered']");
}

function connectMcpClient(overview: SettingsMCPOverview = { servers: [] }): FakeClient {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overview);
  return fake;
}

function mcpOverviewCalls(fake: FakeClient): number {
  return fake.calls.filter((call) => call.method === "evener/mcp/overview").length;
}

function forwardedMcpOverviewCalls(fake: FakeClient, host: string): number {
  return fake.calls.filter((call) => {
    if (call.method !== "evener/host/request") return false;
    const forwarded = call.params as { host: string; method: string };
    return forwarded.host === host && forwarded.method === "evener/mcp/overview";
  }).length;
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

test("fetches the host MCP overview on mount", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  await waitFor(() =>
    expect(fake.calls.filter((call) => call.method === "evener/mcp/overview")).toEqual([
      { method: "evener/mcp/overview", params: {} },
    ]),
  );
  await launchLayerLoaded();
});

test("renders discovered servers from the host overview data with a status per row", async () => {
  const fake = connectMcpClient({
    servers: [
      { name: "local-tool", transport: "stdio", status: "available" },
      { name: "remote-api", transport: "http", status: "unreachable", error: "probe-error-from-hub" },
    ],
  });
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  expect(await screen.findByText(/local-tool/)).toBeTruthy();
  expect(screen.getByText("available")).toBeTruthy();
  expect(screen.getByText(/remote-api/)).toBeTruthy();
  expect(screen.getByText("unreachable")).toBeTruthy();
  expect(screen.getByText("probe-error-from-hub")).toBeTruthy();
  await launchLayerLoaded();
});

test("shows the discovered-servers empty state", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  expect(await screen.findByTestId("mcp-discovered-empty")).toBeTruthy();
  await launchLayerLoaded();
});

test("headings compose the shared settings heading recipe at pane-title and body sizes", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  await screen.findByTestId("mcp-discovered-empty");
  await launchLayerLoaded();
  const paneHeading = screen.getByRole("heading", { level: 2 });
  expect(paneHeading.classList.contains(SHARED_HEADING)).toBe(true);
  expect(paneHeading.classList.contains(PANE_TITLE_SIZE)).toBe(true);
  const discoveredHeading = within(discoveredBlock() as HTMLElement).getByRole("heading", { level: 3 });
  expect(discoveredHeading.classList.contains(SHARED_HEADING)).toBe(true);
  expect(discoveredHeading.classList.contains(BODY_SIZE)).toBe(true);
});

test("shows a loading state for discovered servers before the overview resolves", async () => {
  const overviewRequest = deferred<SettingsMCPOverview>();
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewRequest.promise);
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  expect(screen.getAllByRole("status", { name: "Loading" }).length).toBeGreaterThan(0);
  await act(async () => {
    overviewRequest.resolve({ servers: [] });
  });
  await launchLayerLoaded();
});

test("a top-level diagnostic keeps the discovered servers and shows the message", async () => {
  const fake = connectMcpClient({
    error: "MCP config /home/me/.config/evener/mcp.json: parsing failed",
    servers: [{ name: "local-tool", transport: "stdio", status: "available" }],
  });
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  expect((await screen.findByRole("alert")).textContent).toContain("parsing failed");
  expect(screen.getByRole("list", { name: "Discovered MCP servers" })).toBeTruthy();
  expect(screen.getByText(/local-tool/)).toBeTruthy();
  await launchLayerLoaded();
});

test("a top-level diagnostic with no servers shows the message and no empty state", async () => {
  const fake = connectMcpClient({ error: "probe timed out" });
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  expect((await screen.findByRole("alert")).textContent).toContain("probe timed out");
  expect(screen.queryByRole("list", { name: "Discovered MCP servers" })).toBeNull();
  expect(screen.queryByTestId("mcp-discovered-empty")).toBeNull();
  await launchLayerLoaded();
});

test("renders the mcpConfigs entries from the launch layer", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: ["/etc/mcp.json"], mcps: [] }));
  render(<McpSection />);
  expect(await screen.findByText("/etc/mcp.json")).toBeTruthy();
});

// A successful MCP edit changes the set a spawned session discovers, so the
// section must re-probe its host's overview after the save.
test("adding a config file validates as kind:file and saves mcpConfigs", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", (params) => {
    expect(params).toEqual({ path: "/etc/mcp.json", kind: "file" });
    return { path: "/etc/mcp.json", valid: true };
  });
  fake.on("evener/launch/setLayer", (params) => {
    expect(params).toEqual({ cwd: "/", layer: "global", config: { mcpConfigs: ["/etc/mcp.json"], mcps: [] } });
    return { effective: {}, layers: {}, provenance: {} };
  });
  fake.on("evener/paths/complete", () => ({ data: [] }));
  render(<McpSection />);
  await launchLayerLoaded();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: /^New config file:/ }));
  await screen.findByRole("combobox", { name: "Path" });
  await user.keyboard("/etc/mcp.json");
  await user.keyboard("{Enter}");
  const addButtons = screen.getAllByRole("button", { name: "Add" });
  await user.click(addButtons[0]!);
  expect(await screen.findByText("/etc/mcp.json")).toBeTruthy();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

// Config files name FILES, so their picker lists them - clicking one fills the
// add field outright rather than only navigating toward its directory.
test("the config-file add row browses files, and picking one fills the add field", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/paths/complete", (params) => {
    expect(params).toEqual({ prefix: "", includeFiles: true });
    return { data: ["/etc/mcp/", "/etc/mcp.json"] };
  });
  render(<McpSection />);
  await launchLayerLoaded();
  await user.click(screen.getByRole("button", { name: /^New config file:/ }));
  await user.click(await screen.findByRole("option", { name: /mcp\.json/ }));
  await waitFor(() =>
    expect(screen.getByRole("button", { name: /^New config file:/ }).textContent).toMatch(/\/etc\/mcp\.json/),
  );
});

test("removing a config file confirms first, then saves with it filtered out", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: ["/etc/mcp.json"], mcps: [] }));
  fake.on("evener/launch/setLayer", (params) => {
    expect(params).toEqual({ cwd: "/", layer: "global", config: { mcpConfigs: [], mcps: [] } });
    return { effective: {}, layers: {}, provenance: {} };
  });
  render(<McpSection />);
  await screen.findByText("/etc/mcp.json");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove /etc/mcp.json" }));
  expect(screen.getByRole("dialog", { name: "Remove config file" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(screen.queryByText("/etc/mcp.json")).toBeNull());
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

// The inline-server add field takes "name command [args...]" and submits
// through the Add button of its own form (the config-file list has another).
async function addInlineServer(user: ReturnType<typeof userEvent.setup>, entry: string): Promise<void> {
  const field = screen.getByRole("textbox", { name: "Inline MCP servers" });
  await user.type(field, entry);
  const form = field.closest("form");
  if (form === null) throw new Error("the inline-server add form did not render");
  await user.click(within(form).getByRole("button", { name: "Add" }));
}

test("an inline server entry without a command is refused before validating", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  const validateSpy = vi.fn();
  fake.on("evener/path/validate", validateSpy);
  render(<McpSection />);
  await launchLayerLoaded();
  await addInlineServer(user, "search");
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(validateSpy).not.toHaveBeenCalled();
});

test("renders inline MCP servers as '{name} → {command} {args}'", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: ["--port", "9000"] }],
  }));
  render(<McpSection />);
  expect(await screen.findByText("search → /usr/bin/search-mcp --port 9000")).toBeTruthy();
});

test("adding an inline server validates the command as kind:command and saves mcps", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", (params) => {
    expect(params).toEqual({ path: "/usr/bin/search-mcp", kind: "command" });
    return { path: "/usr/bin/search-mcp", valid: true };
  });
  fake.on("evener/launch/setLayer", (params) => {
    expect(params).toEqual({
      cwd: "/",
      layer: "global",
      config: { mcpConfigs: [], mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: ["--port", "9000"] }] },
    });
    return { effective: {}, layers: {}, provenance: {} };
  });
  render(<McpSection />);
  await launchLayerLoaded();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await addInlineServer(user, "search /usr/bin/search-mcp --port 9000");
  expect(await screen.findByText("search → /usr/bin/search-mcp --port 9000")).toBeTruthy();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

test.each([
  {
    label: "an invalid command shows the inline error and does not save",
    entry: "search nope",
    validate: { path: "nope", valid: false, error: "validator-refusal" },
    expectedError: "validator-refusal",
    setLayerError: null,
    setLayerCalls: 0,
  },
  {
    label: "a setLayer failure shows error message",
    entry: "srv /usr/bin/srv",
    validate: { path: "/usr/bin/srv", valid: true },
    expectedError: "persist failed",
    setLayerError: "persist failed",
    setLayerCalls: 1,
  },
])("adding an inline server: $label", async (row) => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => row.validate);
  const setLayerSpy = vi.fn(() => {
    if (row.setLayerError !== null) throw new WireError(row.setLayerError, -1);
    return { effective: {}, layers: {}, provenance: {} };
  });
  fake.on("evener/launch/setLayer", setLayerSpy);
  render(<McpSection />);
  await launchLayerLoaded();
  await addInlineServer(user, row.entry);
  expect(await screen.findByText(row.expectedError)).toBeTruthy();
  expect(setLayerSpy).toHaveBeenCalledTimes(row.setLayerCalls);
});

test("an invalid command shows the inline error and does not save", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => ({ path: "nope", valid: false, error: "validator-refusal" }));
  const setLayerSpy = vi.fn();
  fake.on("evener/launch/setLayer", setLayerSpy);
  render(<McpSection />);
  await launchLayerLoaded();
  await addInlineServer(user, "search nope");
  expect(await screen.findByText("validator-refusal")).toBeTruthy();
  expect(setLayerSpy).not.toHaveBeenCalled();
});

test("removing an inline server confirms first, then saves with it filtered out", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: [] }],
  }));
  fake.on("evener/launch/setLayer", (params) => {
    expect(params).toEqual({ cwd: "/", layer: "global", config: { mcpConfigs: [], mcps: [] } });
    return { effective: {}, layers: {}, provenance: {} };
  });
  render(<McpSection />);
  await screen.findByText("search → /usr/bin/search-mcp");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove search" }));
  expect(screen.getByRole("dialog", { name: "Remove MCP server" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(screen.queryByText("search → /usr/bin/search-mcp")).toBeNull());
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

test("the remove-server confirm's buttons disable while the save is in flight", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: [] }],
  }));
  fake.on("evener/launch/setLayer", () => new Promise(() => {})); // never resolves - just observe the mid-flight state
  render(<McpSection />);
  await screen.findByText("search → /usr/bin/search-mcp");
  await user.click(screen.getByRole("button", { name: "Remove search" }));
  const dialog = screen.getByRole("dialog", { name: "Remove MCP server" });
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  expect((within(dialog).getByRole("button", { name: "Remove" }) as HTMLButtonElement).disabled).toBe(true);
  expect((within(dialog).getByRole("button", { name: "Cancel" }) as HTMLButtonElement).disabled).toBe(true);
});

test("a failed save while removing a config file toasts failure", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: ["/etc/mcp.json"], mcps: [] }));
  fake.on("evener/launch/setLayer", () => {
    throw new Error("disk full");
  });
  render(<McpSection />);
  await screen.findByText("/etc/mcp.json");
  await user.click(screen.getByRole("button", { name: "Remove /etc/mcp.json" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() =>
    expect(getToasts().some((t) => t.kind === "error" && t.text.includes("Remove failed:"))).toBe(true),
  );
  // Assert raw JS error text no longer appears in toast
  expect(getToasts().some((t) => t.text.includes("disk full"))).toBe(false);
});

// A setLayer failure's error text should appear (friendlyErrorMessage converts
// WireError).
test.each([
  {
    label: "an invalid path shows error without saving",
    path: "/bad/path",
    validate: { path: "", valid: false, error: "validator-refusal" },
    expectedError: "validator-refusal",
    setLayerError: null,
    setLayerCalls: 0,
  },
  {
    label: "a setLayer failure returns error to PathListEditor",
    path: "/etc/mcp.json",
    validate: { path: "/etc/mcp.json", valid: true },
    expectedError: "set-layer-failure",
    setLayerError: "set-layer-failure",
    setLayerCalls: 1,
  },
])("adding a config file: $label", async (row) => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => row.validate);
  const setLayerSpy = vi.fn(() => {
    if (row.setLayerError !== null) throw new WireError(row.setLayerError, -1);
    return { effective: {}, layers: {}, provenance: {} };
  });
  fake.on("evener/launch/setLayer", setLayerSpy);
  fake.on("evener/paths/complete", () => ({ data: [] }));
  render(<McpSection />);
  await launchLayerLoaded();
  await user.click(screen.getByRole("button", { name: /^New config file:/ }));
  await user.keyboard(row.path);
  await user.keyboard("{Enter}");
  const addButtons = screen.getAllByRole("button", { name: "Add" });
  await user.click(addButtons[0]!);
  expect(await screen.findByText(row.expectedError)).toBeTruthy();
  expect(setLayerSpy).toHaveBeenCalledTimes(row.setLayerCalls);
});

test("adding a config file with invalid path shows error without saving", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => ({ path: "", valid: false, error: "validator-refusal" }));
  const setLayerSpy = vi.fn();
  fake.on("evener/launch/setLayer", setLayerSpy);
  fake.on("evener/paths/complete", () => ({ data: [] }));
  render(<McpSection />);
  await launchLayerLoaded();
  await user.click(screen.getByRole("button", { name: /^New config file:/ }));
  await user.keyboard("/bad/path");
  await user.keyboard("{Enter}");
  const addButtons = screen.getAllByRole("button", { name: "Add" });
  await user.click(addButtons[0]!);
  expect(await screen.findByText("validator-refusal")).toBeTruthy();
  expect(setLayerSpy).not.toHaveBeenCalled();
});

test("adding a config file when setLayer fails returns error to PathListEditor", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => ({ path: "/etc/mcp.json", valid: true }));
  fake.on("evener/launch/setLayer", () => {
    throw new WireError("set-layer-failure", -1);
  });
  fake.on("evener/paths/complete", () => ({ data: [] }));
  render(<McpSection />);
  await launchLayerLoaded();
  await user.click(screen.getByRole("button", { name: /^New config file:/ }));
  await user.keyboard("/etc/mcp.json");
  await user.keyboard("{Enter}");
  const addButtons = screen.getAllByRole("button", { name: "Add" });
  await user.click(addButtons[0]!);
  // The add fails — the error text should appear (friendlyErrorMessage converts WireError)
  await screen.findByText("set-layer-failure");
});

test("adding an inline server when setLayer fails shows error message", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => ({ path: "/usr/bin/srv", valid: true }));
  fake.on("evener/launch/setLayer", () => {
    throw new WireError("persist failed", -1);
  });
  render(<McpSection />);
  await launchLayerLoaded();
  await addInlineServer(user, "srv /usr/bin/srv");
  expect(await screen.findByText("persist failed")).toBeTruthy();
});

test("removing an inline server when setLayer fails shows error toast", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "srv", command: "/usr/bin/srv", args: [] }],
  }));
  fake.on("evener/launch/setLayer", () => {
    throw new WireError("remove denied", -1);
  });
  render(<McpSection />);
  await screen.findByText("srv → /usr/bin/srv");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove srv" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(getToasts().map((toast) => toast.text)).toContain("Remove failed: remove denied"));
  // Only a successful save re-probes: a refused save changed nothing a session
  // would discover, and re-probing would report an unrelated failure as if the
  // edit caused it. The dialog closing after the toast is the ordering witness:
  // a buggy implementation would refresh before the dialog unmounts.
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(mcpOverviewCalls(fake)).toBe(1);
});

test("cancelling the remove server dialog does not call setLayer", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "srv", command: "/usr/bin/srv", args: [] }],
  }));
  const setLayerSpy = vi.fn();
  fake.on("evener/launch/setLayer", setLayerSpy);
  render(<McpSection />);
  await screen.findByText("srv → /usr/bin/srv");
  await user.click(screen.getByRole("button", { name: "Remove srv" }));
  expect(screen.getByRole("dialog", { name: "Remove MCP server" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(setLayerSpy).not.toHaveBeenCalled();
});

// The discovered-servers block reads the selected host's own evener/mcp/overview
// through the proxy, so a remote selection shows THAT host's probed and
// OAuth-aware server set rather than the controller's.
test("under a remote host the discovered-servers block comes from that host's overview", async () => {
  const fake = connectMcpClient();
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { host: string; method: string };
    expect(forwarded.host).toBe("beta");
    if (forwarded.method === "evener/launch/getLayer") return { mcps: [] } as never;
    if (forwarded.method === "evener/mcp/overview") {
      return {
        servers: [{ name: "controller-tool", transport: "stdio", status: "available" }],
      } as never;
    }
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });
  render(<McpSection host="beta" />);
  await screen.findByText(/controller-tool/);

  expect(discoveredBlock()).not.toBeNull();
  expect(forwardedMcpOverviewCalls(fake, "beta")).toBe(1);
  expect(mcpOverviewCalls(fake)).toBe(0);
});

test("the local hub still renders the discovered-servers block", async () => {
  const fake = connectMcpClient({
    servers: [{ name: "local-tool", transport: "stdio", status: "available" }],
  });
  fake.on("evener/launch/getLayer", () => ({ mcps: [] }));
  render(<McpSection />);

  expect(discoveredBlock()).not.toBeNull();
  expect(await screen.findByText(/local-tool/)).toBeTruthy();
  // The mount's launch-layer read lands before the test ends, not in the next.
  await launchLayerLoaded();
});

test("an unsaved inline-server entry survives a failed refresh and the recovery after it", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  let failRefresh = false;
  fake.on("evener/launch/getLayer", () => {
    if (failRefresh) throw new WireError("refresh failed", -1);
    return { mcpConfigs: [], mcps: [] };
  });
  render(<McpSection />);
  const field = await screen.findByRole("textbox", { name: "Inline MCP servers" });
  await user.type(field, "fs /usr/bin/fs-mcp");

  failRefresh = true;
  await act(() => extensionsStore.getState().fetchLaunchLayer());
  expect(await screen.findByRole("alert")).toBeTruthy();
  failRefresh = false;
  await act(() => extensionsStore.getState().fetchLaunchLayer());

  expect(screen.getByRole("textbox", { name: "Inline MCP servers" })).toHaveProperty("value", "fs /usr/bin/fs-mcp");
});

// Editing a layer that has not loaded yet would save a layer holding only the
// new entry, so the editors wait for the first load, however late the
// connection becomes ready.
test("the inline-server editor waits for the launch layer's first load", async () => {
  render(<McpSection />);
  expect(screen.queryByRole("textbox", { name: "Inline MCP servers" })).toBeNull();
  const fake = new FakeClient("ready");
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/mcp/overview", () => ({ servers: [] }));
  act(() => connectionStore.getState().connect(fake));
  expect(await screen.findByRole("textbox", { name: "Inline MCP servers" })).toBeTruthy();
});

// A failed refresh leaves the last good layer on screen, possibly stale, so
// nothing saves until a refresh succeeds: a write from that snapshot could
// overwrite edits made to the file elsewhere. The typed entry stays.
test("while a refresh has failed, saves are refused and keep the typed entry", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  let failReads = false;
  fake.on("evener/launch/getLayer", () => {
    if (failReads) throw new WireError("read failed", -1);
    return { mcpConfigs: [], mcps: [] };
  });
  fake.on("evener/path/validate", () => ({ path: "/usr/bin/fs-mcp", valid: true }));
  const setLayerSpy = vi.fn();
  fake.on("evener/launch/setLayer", setLayerSpy);
  render(<McpSection />);
  const field = await screen.findByRole("textbox", { name: "Inline MCP servers" });

  failReads = true;
  await act(() => extensionsStore.getState().fetchLaunchLayer());
  await addInlineServer(user, "fs /usr/bin/fs-mcp");

  expect(await screen.findAllByRole("alert")).not.toHaveLength(0);
  expect(setLayerSpy).not.toHaveBeenCalled();
  expect(field).toHaveProperty("value", "fs /usr/bin/fs-mcp");
});

test("removing one of two identical servers removes the one confirmed", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  const a = { name: "a", command: "/bin/a", args: [] };
  const b = { name: "b", command: "/bin/b", args: [] };
  // Distinct objects, as the wire decodes them: identical entries are equal,
  // never the same object.
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [{ ...a }, { ...b }, { ...a }] }));
  const setLayerSpy = vi.fn(() => ({ effective: {}, layers: {}, provenance: {} }));
  fake.on("evener/launch/setLayer", setLayerSpy);
  render(<McpSection />);
  const list = await screen.findByRole("list", { name: "Inline MCP servers" });
  const removes = within(list).getAllByRole("button");
  const last = removes[removes.length - 1];
  if (last === undefined) throw new Error("no rows rendered");
  await user.click(last);
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(setLayerSpy).toHaveBeenCalledTimes(1));
  const [params] = setLayerSpy.mock.calls[0] as unknown as [{ config: { mcps: unknown[] } }];
  expect(params.config.mcps).toEqual([a, b]);
});

test("saves stay refused while a recovery refresh is still in flight, and resume on its fresh layer", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  let mode: "ok" | "fail" | "hold" = "ok";
  let release: (layer: Record<string, unknown>) => void = () => {};
  fake.on("evener/launch/getLayer", () => {
    if (mode === "fail") throw new WireError("read failed", -1);
    if (mode === "hold") return new Promise((resolve) => (release = resolve));
    return { mcpConfigs: [], mcps: [] };
  });
  fake.on("evener/path/validate", () => ({ path: "/usr/bin/fs-mcp", valid: true }));
  const setLayerSpy = vi.fn(() => ({ effective: {}, layers: {}, provenance: {} }));
  fake.on("evener/launch/setLayer", setLayerSpy);
  render(<McpSection />);
  await screen.findByRole("textbox", { name: "Inline MCP servers" });

  mode = "fail";
  await act(() => extensionsStore.getState().fetchLaunchLayer());
  mode = "hold";
  let recovery: Promise<void> = Promise.resolve();
  act(() => {
    recovery = extensionsStore.getState().fetchLaunchLayer();
  });
  await addInlineServer(user, "fs /usr/bin/fs-mcp");
  expect(await screen.findAllByRole("alert")).not.toHaveLength(0);
  expect(setLayerSpy).not.toHaveBeenCalled();

  await act(async () => {
    release({ mcpConfigs: [], mcps: [], skillsDirs: ["/skills/changed-elsewhere"] });
    await recovery;
  });
  await user.click(
    within(screen.getByRole("textbox", { name: "Inline MCP servers" }).closest("form") as HTMLElement).getByRole(
      "button",
      { name: "Add" },
    ),
  );
  await waitFor(() => expect(setLayerSpy).toHaveBeenCalledTimes(1));
  const [params] = setLayerSpy.mock.calls[0] as unknown as [{ config: Record<string, unknown> }];
  expect(params.config.skillsDirs).toEqual(["/skills/changed-elsewhere"]);
});

// A row's meta is one truncated line, so a failed probe's error renders in
// full in its own wrapping notice under the row, never as the row's meta.
test("a discovered server's probe error is shown in full beneath its row", async () => {
  const longError = `dial unix /run/mcp/${"deep/".repeat(30)}server.sock: connect: no such file or directory`;
  const fake = connectMcpClient({
    servers: [{ name: "broken-tool", transport: "stdio", status: "error", error: longError }],
  });
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  await screen.findByText(/broken-tool/);
  const list = screen.getByRole("list", { name: "Discovered MCP servers" });
  const notice = list.querySelector('[data-reason="probe-failed"]');
  expect(notice?.textContent).toBe(longError);
  await launchLayerLoaded();
});

// A long server name keeps the label to itself, apart from the transport, and
// renders in full. Whether it wraps inside the row is layout, which jsdom
// cannot measure.
test("a discovered server's transport sits apart from a long name, and the full name is rendered", async () => {
  const longName = `team-shared-${"knowledge-".repeat(8)}server`;
  const fake = connectMcpClient({
    servers: [{ name: longName, transport: "streamable-http", status: "available" }],
  });
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  await screen.findByText(longName);
  const list = screen.getByRole("list", { name: "Discovered MCP servers" });
  const name = within(list).getByText(longName);
  expect(within(list).getByText("streamable-http")).not.toBe(name);
  expect(name.textContent).toBe(longName);
  await launchLayerLoaded();
});

// A reopened section is a fresh overview read: an edit made through any other
// surface while this section was away must not leave the discovered list stale
// until an app reload.
test("reopening the section re-probes the host overview", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  const first = render(<McpSection />);
  await launchLayerLoaded();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  first.unmount();
  render(<McpSection />);
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

// The hub fans every successful launch setLayer out as evener/launch/updated,
// including the ones this section did not make - the Session-defaults pane
// edits the same global layer's mcps and env. The pane re-probes on that
// broadcast, debounced with every other launch-backed pane.
test("a launch-config update from another surface re-probes the discovered list", async () => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  render(<McpSection />);
  await launchLayerLoaded();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  act(() => {
    fake.emitNotification({ method: "evener/launch/updated", params: { cwd: "/", layer: "global" } });
  });
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

// The launch-layer store translates a failed read while it still has its type:
// a hub's own explanation survives, and the client's connection-state wiring
// text never reaches the screen.
test.each([
  ["a hub-reported WireError", new WireError("launch.toml is being rewritten", -32000)],
  ["the client's connection-state failure", new ConnectionClosedError("AppwireClient: closed")],
])("a launch-layer read failure from %s shows its friendly form", async (_name, err) => {
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => {
    throw err;
  });
  render(<McpSection />);
  await waitFor(() => expect(extensionsStore.getState().launchLayerError).not.toBeNull());
  expect(document.body.textContent).toContain(friendlyErrorMessage(err));
  expect(screen.queryByText(/AppwireClient/)).toBeNull();
});

// A successful MCP edit changes the set a spawned session discovers, so the
// section must re-probe its host's overview after the save.
test("adding a config file refreshes the discovered list", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => ({ path: "/etc/mcp.json", valid: true }));
  fake.on("evener/launch/setLayer", () => ({ effective: {}, layers: {}, provenance: {} }));
  fake.on("evener/paths/complete", () => ({ data: [] }));
  render(<McpSection />);
  await launchLayerLoaded();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: /^New config file:/ }));
  await screen.findByRole("combobox", { name: "Path" });
  await user.keyboard("/etc/mcp.json");
  await user.keyboard("{Enter}");
  const addButtons = screen.getAllByRole("button", { name: "Add" });
  await user.click(addButtons[0]!);
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

test("removing a config file refreshes the discovered list", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: ["/etc/mcp.json"], mcps: [] }));
  fake.on("evener/launch/setLayer", () => ({ effective: {}, layers: {}, provenance: {} }));
  render(<McpSection />);
  await screen.findByText("/etc/mcp.json");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove /etc/mcp.json" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

test("adding an inline server refreshes the discovered list", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/path/validate", () => ({ path: "/usr/bin/search-mcp", valid: true }));
  fake.on("evener/launch/setLayer", () => ({ effective: {}, layers: {}, provenance: {} }));
  render(<McpSection />);
  await launchLayerLoaded();
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await addInlineServer(user, "search /usr/bin/search-mcp --port 9000");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

test("removing an inline server refreshes the discovered list", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: [] }],
  }));
  fake.on("evener/launch/setLayer", () => ({ effective: {}, layers: {}, provenance: {} }));
  render(<McpSection />);
  await screen.findByText("search → /usr/bin/search-mcp");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove search" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(2));
});

// Only a successful save re-probes: a refused save changed nothing a session
// would discover, and re-probing would report an unrelated failure as if the
// edit caused it. The dialog closing after the toast is the ordering witness:
// a buggy implementation would refresh before the dialog unmounts.
test("a failed save does not refresh the discovered list", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/launch/getLayer", () => ({
    mcpConfigs: [],
    mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: [] }],
  }));
  fake.on("evener/launch/setLayer", () => {
    throw new WireError("remove denied", -1);
  });
  render(<McpSection />);
  await screen.findByText("search → /usr/bin/search-mcp");
  await waitFor(() => expect(mcpOverviewCalls(fake)).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove search" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(getToasts().map((toast) => toast.text)).toContain("Remove failed: remove denied"));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(mcpOverviewCalls(fake)).toBe(1);
});

// A remote host's edit refreshes that host's own overview, never this hub's.
test("a remote host's edit re-probes that host's overview", async () => {
  const user = userEvent.setup();
  const fake = connectMcpClient();
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { host: string; method: string };
    if (forwarded.method === "evener/launch/getLayer") {
      return { mcpConfigs: [], mcps: [{ name: "search", command: "/usr/bin/search-mcp", args: [] }] };
    }
    if (forwarded.method === "evener/launch/setLayer") {
      return { effective: {}, layers: {}, provenance: {} };
    }
    if (forwarded.method === "evener/mcp/overview") {
      return { servers: [] } as never;
    }
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });
  render(<McpSection host="beta" />);
  await screen.findByText("search → /usr/bin/search-mcp");
  await waitFor(() => expect(forwardedMcpOverviewCalls(fake, "beta")).toBe(1));
  await user.click(screen.getByRole("button", { name: "Remove search" }));
  await user.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(forwardedMcpOverviewCalls(fake, "beta")).toBe(2));
  expect(mcpOverviewCalls(fake)).toBe(0);
});
