import type { MCPServerOAuthLoginResponse } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { captureNewTabs } from "../../../shell/openInNewTab.testSupport";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetExtensionsStoreForTests } from "../../../stores/extensions";
import { hostsStore } from "../../../stores/hosts";
import { hostRow } from "../../../stores/hostsTestUtils";
import { resetSettingsHostForTests, setSettingsHost } from "../../../stores/settingsHost";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds } from "../../../widgets/toast/toastTestUtils";
import { McpSectionHostScope } from "./mcp";

// The MCP settings surface's host scope (component 07b): the shared HostPicker
// over the selected host, whose own global launch layer both shows and changes
// from here, and whose own evener/mcp/overview drives the discovered and OAuth
// block. Local is today's plain-call section; a remote selection routes every
// read and write through evener/host/request and never touches the
// controller's launch layer or overview.

/** The calls this section makes about the launch layer and the path helpers it
 * uses to validate an entry - the controller's own, i.e. NOT via the proxy. */
function controllerLayerCalls(fake: FakeClient): string[] {
  return fake.calls
    .map((call) => call.method)
    .filter((method) => method.startsWith("evener/launch/") || method.startsWith("evener/path"));
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
  resetToastStoreForTests();
  hostsStore.getState().resetForTests();
  resetSettingsHostForTests();
  window.history.pushState({}, "", "/settings/mcp");
  setSettingsHost("local");
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  window.history.pushState({}, "", "/");
});

test("with this hub selected the section issues the plain MCP calls and never the proxy", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: ["/controller/mcp.json"], mcps: [] }));
  fake.on("evener/mcp/overview", () => ({
    servers: [{ name: "controller-tool", transport: "http", status: "available" }],
  }));
  fake.on("evener/host/request", () => {
    throw new Error("the local hub must never route through the proxy");
  });

  render(<McpSectionHostScope />);

  await screen.findByText("/controller/mcp.json");
  await screen.findByText(/controller-tool/);
  expect(document.querySelector("[data-section='mcp-discovered']")).not.toBeNull();
  expect(fake.calls.some((call) => call.method === "evener/host/request")).toBe(false);
  expect(controllerLayerCalls(fake)).toContain("evener/launch/getLayer");
  expect(fake.calls.some((call) => call.method === "evener/mcp/overview")).toBe(true);
});

test("a remote selection shows THAT host's own MCP lists, never this hub's", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
  // The controller's own handlers are booby-trapped: reaching any of them while
  // beta is selected is a host-scoping bug.
  fake.on("evener/launch/getLayer", () => {
    throw new Error("a remote selection must not read this hub's launch layer");
  });
  fake.on("evener/paths/complete", () => {
    throw new Error("a remote selection must not complete paths against this hub");
  });
  fake.on("evener/path/validate", () => {
    throw new Error("a remote selection must not validate paths against this hub");
  });
  const localOverview = vi.fn(() => ({
    servers: [{ name: "controller-tool", transport: "http", status: "available" }],
  }));
  fake.on("evener/mcp/overview", localOverview);
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { host: string; method: string };
    expect(forwarded.host).toBe("beta");
    if (forwarded.method === "evener/launch/getLayer") {
      return { mcpConfigs: ["/beta/mcp.json"], mcps: [] } as never;
    }
    if (forwarded.method === "evener/mcp/overview") {
      return {
        servers: [{ name: "beta-tool", transport: "http", status: "available" }],
      } as never;
    }
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });

  render(<McpSectionHostScope />);
  const user = userEvent.setup();
  const select = await screen.findByLabelText("Host");
  await screen.findByRole("option", { name: "beta" });
  // Let the local mount's own load settle, then watch only what the remote
  // selection issues: the local calls before the switch are this hub's own.
  await waitFor(() => expect(localOverview).toHaveBeenCalled());
  fake.calls.length = 0;

  await user.selectOptions(select, "beta");

  await screen.findByText("/beta/mcp.json");
  await screen.findByText(/beta-tool/);
  expect(document.querySelector("[data-section='mcp-discovered']")).not.toBeNull();
  expect(controllerLayerCalls(fake)).toEqual([]);
  expect(fake.calls.some((call) => call.method === "evener/mcp/overview")).toBe(false);
  expect(fake.calls.filter((call) => call.method === "evener/mcp/overview")).toHaveLength(0);
  expect(
    fake.calls.some(
      (call) =>
        call.method === "evener/host/request" &&
        (call.params as { host: string; method: string }).host === "beta" &&
        (call.params as { method: string }).method === "evener/mcp/overview",
    ),
  ).toBe(true);
  expect(
    fake.calls.filter(
      (call) =>
        call.method === "evener/host/request" &&
        (call.params as { host: string; method: string }).host === "beta" &&
        (call.params as { method: string }).method === "evener/mcp/overview",
    ),
  ).toHaveLength(1);
});

test("a remote MCP write goes through the proxy, never this hub's setLaunchLayer", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
  fake.on("evener/launch/setLayer", () => {
    throw new Error("a remote selection must not write this hub's launch layer");
  });
  fake.on("evener/path/validate", () => {
    throw new Error("a remote selection must not validate against this hub");
  });
  fake.on("evener/paths/complete", () => {
    throw new Error("a remote selection must not complete against this hub");
  });
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { method: string };
    if (forwarded.method === "evener/launch/getLayer") return { mcps: [] } as never;
    if (forwarded.method === "evener/mcp/overview") return { servers: [] } as never;
    if (forwarded.method === "evener/path/validate") return { valid: true, path: "/beta/server" } as never;
    if (forwarded.method === "evener/launch/setLayer") return {} as never;
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });

  setSettingsHost("beta");
  render(<McpSectionHostScope />);
  const user = userEvent.setup();
  const serverField = await screen.findByRole("textbox", { name: "Inline MCP servers" });

  await user.type(serverField, "beta-tool beta-server");
  // Two Add buttons render (the config-file list's and the inline-server
  // form's), so scope the submit to the form that owns the server field.
  const form = serverField.closest("form");
  if (form === null) throw new Error("the inline-server form did not render");
  await user.click(within(form).getByRole("button", { name: "Add" }));

  await waitFor(() =>
    expect(
      fake.calls.some(
        (call) =>
          call.method === "evener/host/request" &&
          (call.params as { method: string }).method === "evener/launch/setLayer",
      ),
    ).toBe(true),
  );
  expect(fake.calls.some((call) => call.method === "evener/launch/setLayer")).toBe(false);
});

test("switching hosts while a sign-in is in flight ignores the obsolete response", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
  fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
  fake.on("evener/mcp/overview", () => ({
    servers: [
      {
        name: "alpha",
        transport: "http",
        status: "available",
        oauthEligible: true,
        oauthState: "unsigned",
        endpointFingerprint: "fp-alpha",
      },
    ],
  }));
  const login = deferred<MCPServerOAuthLoginResponse>();
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    return login.promise;
  });
  fake.on("evener/host/request", (params) => {
    const forwarded = params as { host: string; method: string };
    expect(forwarded.host).toBe("beta");
    if (forwarded.method === "evener/launch/getLayer") return { mcpConfigs: [], mcps: [] } as never;
    if (forwarded.method === "evener/mcp/overview") return { servers: [] } as never;
    throw new Error(`unexpected forwarded method ${forwarded.method}`);
  });
  const anchors = captureNewTabs();
  render(<McpSectionHostScope />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  const signIn = document.querySelector('button[data-action="sign-in"]');
  if (!(signIn instanceof HTMLButtonElement)) throw new Error("no sign-in button rendered");
  await user.click(signIn);
  await waitFor(() => expect(loginCalls).toBe(1));

  const select = await screen.findByLabelText("Host");
  await screen.findByRole("option", { name: "beta" });
  await user.selectOptions(select, "beta");
  await waitFor(() => expect(screen.queryByText("alpha")).toBeNull());

  await act(async () => {
    login.resolve({ name: "alpha", authUrl: "https://auth.example/old-host", flowId: "flow-old" });
  });
  expect(anchors).toHaveLength(0);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(toastKinds()).toEqual([]);
  expect(loginCalls).toBe(1);
});
