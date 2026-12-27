import type {
  MCPServerOAuthCompleteResponse,
  MCPServerOAuthLoginResponse,
  MCPServerOAuthLogoutResponse,
  SettingsMCPOverview,
  SettingsMCPServerEntry,
} from "@evener/appwire-client";
import { ErrorEndpointConflict, WireError } from "@evener/appwire-client";
import { type Deferred, deferred } from "@evener/appwire-client/testing/deferred";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { captureNewTabs, NEW_TAB_POLICY, openedNewTab } from "../../../shell/openInNewTab.testSupport";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { resetExtensionsStoreForTests } from "../../../stores/extensions";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds, toastReasons } from "../../../widgets/toast/toastTestUtils";
import { connectWithBeta } from "./hostScopeTestUtils";
import { McpSection } from "./mcp";
import { useMCPOverview } from "./mcpOAuth";
import { renderWithToasts } from "./settingsTestUtils";

function server(overrides: Partial<SettingsMCPServerEntry> = {}): SettingsMCPServerEntry {
  const entry: SettingsMCPServerEntry = {
    name: "server",
    transport: "http",
    status: "available",
    oauthEligible: true,
    oauthState: "unsigned",
    endpointFingerprint: "fingerprint-server",
    ...overrides,
  };
  if (!("logoutEndpointFingerprint" in overrides)) {
    entry.logoutEndpointFingerprint = entry.endpointFingerprint;
  }
  return entry;
}

function overviewOf(...servers: SettingsMCPServerEntry[]): SettingsMCPOverview {
  return { servers };
}

function row(name: string): HTMLElement {
  const element = document.querySelector(`[data-mcp-server="${name}"]`);
  if (!(element instanceof HTMLElement)) throw new Error(`no rendered row for ${name}`);
  return element;
}

function actionButton(name: string, action: string): HTMLButtonElement {
  const button = row(name).querySelector(`button[data-action="${action}"]`);
  if (!(button instanceof HTMLButtonElement)) throw new Error(`no ${action} action for ${name}`);
  return button;
}

function input(container: ParentNode, selector: string): HTMLInputElement {
  const element = container.querySelector(selector);
  if (!(element instanceof HTMLInputElement)) throw new Error(`no input matching ${selector}`);
  return element;
}

function button(container: ParentNode, selector: string): HTMLButtonElement {
  const element = container.querySelector(selector);
  if (!(element instanceof HTMLButtonElement)) throw new Error(`no button matching ${selector}`);
  return element;
}

function registrationField(dialog: ParentNode, field: string): string {
  const value = dialog.querySelector(`[data-field="${field}"] dd`);
  if (!(value instanceof HTMLElement)) throw new Error(`no registration field ${field}`);
  return value.textContent ?? "";
}

type User = ReturnType<typeof userEvent.setup>;

async function openRedirectDialog(user: User, action = "sign-in"): Promise<HTMLElement> {
  await screen.findByText("alpha");
  await user.click(actionButton("alpha", action));
  return await screen.findByRole("dialog");
}

async function completeRedirect(user: User, dialog: HTMLElement, url: string): Promise<void> {
  await user.type(input(dialog, "#mcp-oauth-redirect-url"), url);
  await user.click(button(dialog, 'button[data-action="oauth-complete"]'));
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  vi.restoreAllMocks();
});

test("shows sign-in only for OAuth-eligible rows and loads a remote host overview through hostRequest", async () => {
  const fake = connectWithBeta({
    beta: {
      "evener/launch/getLayer": () => ({ mcpConfigs: [], mcps: [] }),
      "evener/mcp/overview": () =>
        overviewOf(
          server({ name: "eligible-unsigned", oauthState: "unsigned" }),
          server({ name: "static-http", oauthEligible: false, oauthState: "" }),
          server({ name: "stdio-remote", transport: "stdio", oauthEligible: false, oauthState: "" }),
        ),
    },
  });

  renderWithToasts(<McpSection host="beta" />);

  await screen.findByText("eligible-unsigned");
  expect(actionButton("eligible-unsigned", "sign-in")).toBeTruthy();
  expect(row("static-http").querySelector("button[data-action]")).toBeNull();
  expect(row("stdio-remote").querySelector("button[data-action]")).toBeNull();
  expect(document.querySelector("[data-section='mcp-discovered']")).not.toBeNull();
  expect(fake.calls.filter((call) => call.method === "evener/host/request").map((call) => call.params)).toContainEqual({
    host: "beta",
    method: "evener/mcp/overview",
    params: {},
  });
  expect(fake.calls.some((call) => call.method === "evener/mcp/overview")).toBe(false);
});

test("refreshes the selected host overview on its OAuth completion notification", async () => {
  let overviewCalls = 0;
  const fake = connectWithBeta({
    beta: {
      "evener/launch/getLayer": () => ({ mcpConfigs: [], mcps: [] }),
      "evener/mcp/overview": () => {
        overviewCalls += 1;
        return overviewOf(
          server({
            name: "remote-tool",
            oauthState: overviewCalls > 1 ? "signed_in" : "unsigned",
          }),
        );
      },
    },
  });

  renderWithToasts(<McpSection host="beta" />);
  await screen.findByText("remote-tool");
  expect(actionButton("remote-tool", "sign-in")).toBeTruthy();

  act(() => {
    fake.emitNotification({
      method: "evener/host/notification",
      params: {
        host: "beta",
        method: "mcpServer/oauthLogin/completed",
        params: { name: "remote-tool", success: true },
      },
    });
  });

  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(actionButton("remote-tool", "sign-out")).toBeTruthy());
});

test("refreshes the selected host overview on its launch-config notification", async () => {
  let overviewCalls = 0;
  const fake = connectWithBeta({
    beta: {
      "evener/launch/getLayer": () => ({ mcpConfigs: [], mcps: [] }),
      "evener/mcp/overview": () => {
        overviewCalls += 1;
        return overviewOf(server({ name: "remote-tool" }));
      },
    },
  });

  renderWithToasts(<McpSection host="beta" />);
  await screen.findByText("remote-tool");
  await waitFor(() => expect(overviewCalls).toBe(1));

  act(() => {
    fake.emitNotification({
      method: "evener/host/notification",
      params: { host: "beta", method: "evener/launch/updated", params: {} },
    });
  });

  await waitFor(() => expect(overviewCalls).toBe(2));
});

test("refreshes the selected remote host overview after the controller connection recovers", async () => {
  let overviewCalls = 0;
  connectWithBeta({
    beta: {
      "evener/launch/getLayer": () => ({ mcpConfigs: [], mcps: [] }),
      "evener/mcp/overview": () => {
        overviewCalls += 1;
        if (overviewCalls === 1) throw new Error("remote read failed while disconnected");
        return overviewOf(server({ name: "remote-tool", oauthState: "signed_in" }));
      },
    },
  });

  renderWithToasts(<McpSection host="beta" />);
  await waitFor(() => expect(overviewCalls).toBe(1));
  expect(document.querySelector('[data-reason="mcp-overview-error"]')).not.toBeNull();

  act(() => connectionStore.setState({ state: "reconnecting" }));
  act(() => connectionStore.setState({ state: "ready" }));

  await screen.findByText("remote-tool");
  await waitFor(() => expect(overviewCalls).toBe(2));
  expect(actionButton("remote-tool", "sign-out")).toBeTruthy();
});

test("sign-in sends the row fingerprint, opens the authorize URL, completes with the pasted redirect, and refreshes on notification", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        oauthState: overviewCalls > 1 ? "signed_in" : "unsigned",
      }),
    );
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: "https://auth.example/authorize?state=1",
      flowId: "flow-1",
      redirectUri: "http://127.0.0.1:18901/mcp-oauth/callback",
    };
  });
  const completeRequests: unknown[] = [];
  fake.on("mcpServer/oauth/complete", (params) => {
    completeRequests.push(params);
    return { name: "alpha" };
  });
  const anchors = captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-in"));

  expect(loginRequests).toEqual([{ name: "alpha", expectedEndpointFingerprint: "fingerprint-alpha" }]);
  expect(openedNewTab(anchors)).toEqual({
    url: "https://auth.example/authorize?state=1",
    target: "_blank",
    rel: NEW_TAB_POLICY,
  });

  const dialog = await screen.findByRole("dialog");
  const redirectUrl = "http://127.0.0.1:18901/mcp-oauth/callback?code=abc&state=1";
  await completeRedirect(user, dialog, redirectUrl);

  await waitFor(() => expect(completeRequests).toEqual([{ name: "alpha", flowId: "flow-1", redirectUrl }]));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(overviewCalls).toBe(1);

  act(() => {
    fake.emitNotification({
      method: "mcpServer/oauthLogin/completed",
      params: { name: "alpha", success: true },
    });
  });

  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(actionButton("alpha", "sign-out")).toBeTruthy());
});

test("clientRequired asks for client credentials, retries with the continuation, and clears the secret on submit", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha", endpointFingerprint: "fingerprint-alpha" })));
  const loginRequests: unknown[] = [];
  const secondLogin = deferred<{
    name: string;
    authUrl: string;
    flowId: string;
  }>();
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    if (loginRequests.length === 1) {
      return {
        name: "alpha",
        clientRequired: true,
        continuation: "continuation-1",
        issuer: "https://issuer.example/one",
        redirectUri: "http://127.0.0.1:18901/callback-one",
      };
    }
    return secondLogin.promise;
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha" }));
  const anchors = captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-in"));

  const clientDialog = await screen.findByRole("dialog");
  expect(registrationField(clientDialog, "mcp-oauth-issuer")).toBe("https://issuer.example/one");
  expect(registrationField(clientDialog, "mcp-oauth-redirect-uri")).toBe("http://127.0.0.1:18901/callback-one");
  const clientIdInput = input(clientDialog, "#mcp-oauth-client-id");
  const clientSecretInput = input(clientDialog, "#mcp-oauth-client-secret");
  await user.type(clientIdInput, "client-id-1");
  await user.type(clientSecretInput, "client-secret-1");
  await user.click(button(clientDialog, 'button[data-action="oauth-client-submit"]'));

  await waitFor(() => expect(loginRequests).toHaveLength(2));
  expect(loginRequests[1]).toEqual({
    name: "alpha",
    expectedEndpointFingerprint: "fingerprint-alpha",
    clientId: "client-id-1",
    clientSecret: "client-secret-1",
    continuation: "continuation-1",
  });
  expect(clientIdInput.value).toBe("");
  expect(clientSecretInput.value).toBe("");
  expect(document.body.textContent).not.toContain("client-secret-1");

  await act(async () => {
    secondLogin.resolve({
      name: "alpha",
      authUrl: "https://auth.example/client-authorized",
      flowId: "flow-client",
    });
  });

  await waitFor(() => expect(input(document.body, "#mcp-oauth-redirect-url")).toBeTruthy());
  expect(openedNewTab(anchors).url).toBe("https://auth.example/client-authorized");
});

test("a restart that also requires client registration reopens the client prompt with the returned continuation", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha", endpointFingerprint: "fingerprint-alpha" })));
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: "https://auth.example/authorize",
      flowId: `flow-${loginRequests.length}`,
      issuer: "https://issuer.example/restart",
      redirectUri: "http://127.0.0.1:18901/callback-restart",
    };
  });
  const completeRequests: unknown[] = [];
  fake.on("mcpServer/oauth/complete", (params) => {
    completeRequests.push(params);
    return { name: "alpha", restart: true, clientRequired: true, continuation: "continuation-restart" };
  });
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  const redirectDialog = await openRedirectDialog(user);
  await completeRedirect(user, redirectDialog, "http://127.0.0.1:18901/callback?code=1");

  await waitFor(() =>
    expect(completeRequests).toEqual([
      {
        name: "alpha",
        flowId: "flow-1",
        redirectUrl: "http://127.0.0.1:18901/callback?code=1",
      },
    ]),
  );
  expect(loginRequests).toHaveLength(1);

  const clientDialog = await screen.findByRole("dialog");
  expect(registrationField(clientDialog, "mcp-oauth-issuer")).toBe("https://issuer.example/restart");
  expect(registrationField(clientDialog, "mcp-oauth-redirect-uri")).toBe("http://127.0.0.1:18901/callback-restart");
  await user.type(input(clientDialog, "#mcp-oauth-client-id"), "client-id-2");
  await user.type(input(clientDialog, "#mcp-oauth-client-secret"), "client-secret-2");
  await user.click(button(clientDialog, 'button[data-action="oauth-client-submit"]'));

  await waitFor(() => expect(loginRequests).toHaveLength(2));
  expect(loginRequests[1]).toEqual({
    name: "alpha",
    expectedEndpointFingerprint: "fingerprint-alpha",
    clientId: "client-id-2",
    clientSecret: "client-secret-2",
    continuation: "continuation-restart",
  });
});

test("a renewed client-required response after restart updates the issuer and redirect URI", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha", endpointFingerprint: "fingerprint-alpha" })));
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    if (loginRequests.length === 1) {
      return {
        name: "alpha",
        authUrl: "https://auth.example/flow-1",
        flowId: "flow-1",
        issuer: "https://issuer.example/old",
        redirectUri: "http://127.0.0.1:18901/callback-old",
      };
    }
    return {
      name: "alpha",
      clientRequired: true,
      continuation: "continuation-renewed",
      issuer: "https://issuer.example/new",
      redirectUri: "http://127.0.0.1:18901/callback-new",
    };
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha", restart: true }));
  captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=old");

  await waitFor(() => expect(loginRequests).toHaveLength(2));
  const clientDialog = await screen.findByRole("dialog");
  expect(registrationField(clientDialog, "mcp-oauth-issuer")).toBe("https://issuer.example/new");
  expect(registrationField(clientDialog, "mcp-oauth-redirect-uri")).toBe("http://127.0.0.1:18901/callback-new");
});

test("a restart completion without client registration starts a fresh sign-in", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha", endpointFingerprint: "fingerprint-alpha" })));
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: `https://auth.example/flow-${loginRequests.length}`,
      flowId: `flow-${loginRequests.length}`,
    };
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha", restart: true }));
  const anchors = captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=old");

  await waitFor(() => expect(loginRequests).toHaveLength(2));
  expect(loginRequests[1]).toEqual({
    name: "alpha",
  });
  await waitFor(() =>
    expect(anchors.map((anchor) => anchor.getAttribute("href"))).toEqual([
      "https://auth.example/flow-1",
      "https://auth.example/flow-2",
    ]),
  );
});

test("sign out sends the logout fingerprint and refreshes the overview while surfacing a revocation warning", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        logoutEndpointFingerprint: "logout-fingerprint-alpha",
        oauthState: overviewCalls > 1 ? "unsigned" : "signed_in",
      }),
    );
  });
  const logoutRequests: unknown[] = [];
  const warning = "revocation failed for the remote authorization server";
  fake.on("mcpServer/oauth/logout", (params) => {
    logoutRequests.push(params);
    return { removed: true, warning };
  });
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-out"));

  expect(logoutRequests).toEqual([{ name: "alpha", expectedEndpointFingerprint: "logout-fingerprint-alpha" }]);
  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(row("alpha")).toBeTruthy());
  await waitFor(() =>
    expect(document.querySelector('[data-reason="mcp-oauth-revocation-warning"]')?.textContent).toContain(warning),
  );
  expect(toastKinds()).toContain("warning");
  expect(toastReasons()).toContain("mcp-oauth-revocation-warning");
});

test("a stale fingerprint refusal shows an error, refreshes the overview, and leaves the list intact", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        oauthState: "signed_in",
      }),
      server({
        name: "beta",
        endpointFingerprint: "fingerprint-beta",
        oauthState: "unsigned",
      }),
    );
  });
  const refusal = "alpha no longer resolves to the endpoint this sign-out was confirmed for";
  fake.on("mcpServer/oauth/logout", () => {
    throw new WireError(refusal, -32013, { evenerErrorInfo: ErrorEndpointConflict });
  });
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  expect(row("beta")).toBeTruthy();
  await user.click(actionButton("alpha", "sign-out"));

  await waitFor(() =>
    expect(document.querySelector('[data-reason="mcp-oauth-stale-endpoint"]')?.textContent).toContain(refusal),
  );
  await waitFor(() => expect(overviewCalls).toBe(2));
  expect(row("alpha")).toBeTruthy();
  expect(row("beta")).toBeTruthy();
  expect(toastKinds()).toContain("error");
});

test("a local sign-out failure is shown as an error", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha", oauthState: "signed_in" })));
  const refusal = "the MCP credential store is locked";
  fake.on("mcpServer/oauth/logout", () => {
    throw new WireError(refusal, -32603);
  });
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-out"));

  await waitFor(() =>
    expect(document.querySelector('[data-reason="mcp-oauth-logout-failed"]')?.textContent).toContain(refusal),
  );
  expect(toastKinds()).toContain("error");
  expect(toastReasons()).toContain("mcp-oauth-logout-failed");
});

test("grant scopes sends required scopes and issuer, keeps signed-in actions, and clears pending state after refresh", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        issuer: "https://issuer.example",
        oauthState: "signed_in",
        grantedScopes: overviewCalls > 1 ? ["tools:read", "files:write"] : ["tools:read"],
        requiredScopes: overviewCalls > 1 ? [] : ["files:write"],
      }),
    );
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: "https://auth.example/step-up",
      flowId: "flow-step-up",
    };
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha" }));
  const anchors = captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  expect(actionButton("alpha", "sign-out")).toBeTruthy();
  expect(actionButton("alpha", "grant-scopes")).toBeTruthy();
  await user.click(actionButton("alpha", "grant-scopes"));

  expect(loginRequests).toEqual([
    {
      name: "alpha",
      expectedEndpointFingerprint: "fingerprint-alpha",
      scopes: ["files:write"],
      issuer: "https://issuer.example",
    },
  ]);
  expect(openedNewTab(anchors).url).toBe("https://auth.example/step-up");
  const dialog = await screen.findByRole("dialog");
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=step");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  act(() => {
    fake.emitNotification({
      method: "mcpServer/oauthLogin/completed",
      params: { name: "alpha", success: true },
    });
  });

  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(row("alpha").querySelector('[data-action="grant-scopes"]')).toBeNull());
  expect(actionButton("alpha", "sign-out")).toBeTruthy();
});

test("renders per-row probe errors and an overview diagnostic without dropping the server list", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => ({
    servers: [
      server({
        name: "broken",
        status: "unreachable",
        oauthEligible: false,
        oauthState: "",
        error: "probe failed at the endpoint",
      }),
    ],
    error: "one config file could not be parsed",
  }));
  renderWithToasts(<McpSection />);

  await screen.findByText("broken");
  expect(document.querySelector('[data-reason="probe-failed"]')?.textContent).toContain("probe failed at the endpoint");
  const alerts = screen.getAllByRole("alert").map((alert) => alert.textContent ?? "");
  expect(alerts.some((text) => text.includes("one config file could not be parsed"))).toBe(true);
  expect(within(row("broken")).getByText("broken")).toBeTruthy();
});

test("starts the overview in the loading state before its first request is issued", () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => new Promise<SettingsMCPOverview>(() => {}));
  const seen: boolean[] = [];
  function Probe() {
    const overview = useMCPOverview("local");
    seen.push(overview.loading);
    return null;
  }
  render(<Probe />);
  expect(seen[0]).toBe(true);
});

test("renders the discovered skeleton, not the empty state, before the connection is ready", async () => {
  render(<McpSection />);
  const block = document.querySelector("[data-section='mcp-discovered']");
  if (!(block instanceof HTMLElement)) throw new Error("no discovered block rendered");
  expect(within(block).getByRole("status", { name: "Loading" })).toBeTruthy();
  expect(within(block).queryByTestId("mcp-discovered-empty")).toBeNull();

  const overview = deferred<SettingsMCPOverview>();
  act(() => {
    connectReadyFakeClient((fake) => {
      fake.on("evener/launch/getLayer", () => ({ mcpConfigs: [], mcps: [] }));
      fake.on("evener/mcp/overview", () => overview.promise);
    });
  });
  expect(within(block).getByRole("status", { name: "Loading" })).toBeTruthy();
  expect(within(block).queryByTestId("mcp-discovered-empty")).toBeNull();

  await act(async () => {
    overview.resolve({ servers: [] });
  });
  expect(await within(block).findByTestId("mcp-discovered-empty")).toBeTruthy();
});

test.each([
  [
    "response",
    (login: Deferred<MCPServerOAuthLoginResponse>) =>
      login.resolve({ name: "alpha", authUrl: "https://auth.example/late", flowId: "flow-late" }),
  ],
  [
    "failure",
    (login: Deferred<MCPServerOAuthLoginResponse>) => login.reject(new WireError("late sign-in failure", -32603)),
  ],
] as const)("an unmounted section ignores a late sign-in %s", async (_outcome, settle) => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" })));
  const login = deferred<MCPServerOAuthLoginResponse>();
  fake.on("mcpServer/oauth/login", () => login.promise);
  const anchors = captureNewTabs();
  const view = render(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-in"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "mcpServer/oauth/login")).toBe(true));
  view.unmount();

  await act(async () => {
    settle(login);
  });
  expect(anchors).toHaveLength(0);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(toastKinds()).toEqual([]);
  expect(toastReasons()).toEqual([]);
});

test("duplicate sign-in clicks issue one login and disable row actions while it is in flight", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" }), server({ name: "beta" })));
  const login = deferred<MCPServerOAuthLoginResponse>();
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    return login.promise;
  });
  const anchors = captureNewTabs();
  render(<McpSection />);

  await screen.findByText("alpha");
  const signIn = actionButton("alpha", "sign-in");
  act(() => {
    signIn.click();
    signIn.click();
  });
  await waitFor(() => expect(loginCalls).toBe(1));
  expect(actionButton("alpha", "sign-in").disabled).toBe(true);
  expect(actionButton("beta", "sign-in").disabled).toBe(true);

  await act(async () => {
    login.resolve({ name: "alpha", authUrl: "https://auth.example/start", flowId: "flow-1" });
  });
  await waitFor(() => expect(openedNewTab(anchors).url).toBe("https://auth.example/start"));
});

test("duplicate sign-out clicks issue one logout and disable the action while it is in flight", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(server({ name: "alpha", oauthState: "signed_in" }));
  });
  const logout = deferred<MCPServerOAuthLogoutResponse>();
  let logoutCalls = 0;
  fake.on("mcpServer/oauth/logout", () => {
    logoutCalls += 1;
    return logout.promise;
  });
  render(<McpSection />);

  await screen.findByText("alpha");
  const signOut = actionButton("alpha", "sign-out");
  act(() => {
    signOut.click();
    signOut.click();
  });
  await waitFor(() => expect(logoutCalls).toBe(1));
  expect(actionButton("alpha", "sign-out").disabled).toBe(true);

  await act(async () => {
    logout.resolve({ removed: true });
  });
  await waitFor(() => expect(overviewCalls).toBe(2));
});

test("cancelling a client-required dialog while login is in flight ignores the late response", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" })));
  const secondLogin = deferred<MCPServerOAuthLoginResponse>();
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    if (loginCalls === 1) return { name: "alpha", clientRequired: true, continuation: "cont-1" };
    return secondLogin.promise;
  });
  const anchors = captureNewTabs();
  render(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-in"));
  const dialog = await screen.findByRole("dialog");
  await user.type(input(dialog, "#mcp-oauth-client-id"), "cid");
  await user.click(button(dialog, 'button[data-action="oauth-client-submit"]'));
  await waitFor(() => expect(loginCalls).toBe(2));

  dialog.focus();
  await user.keyboard("{Escape}");
  expect(screen.getByRole("dialog")).toBeTruthy();
  await user.click(button(screen.getByRole("dialog"), 'button[data-action="oauth-cancel"]'));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  await act(async () => {
    secondLogin.resolve({ name: "alpha", authUrl: "https://auth.example/late", flowId: "flow-late" });
  });
  expect(anchors).toHaveLength(0);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(toastKinds()).toEqual([]);
});

test("cancelling a redirect dialog while completion is in flight ignores the late response", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" })));
  fake.on("mcpServer/oauth/login", () => ({
    name: "alpha",
    authUrl: "https://auth.example/start",
    flowId: "flow-1",
  }));
  const complete = deferred<MCPServerOAuthCompleteResponse>();
  fake.on("mcpServer/oauth/complete", () => complete.promise);
  const anchors = captureNewTabs();
  render(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=1");
  await waitFor(() => expect(fake.calls.some((call) => call.method === "mcpServer/oauth/complete")).toBe(true));

  await user.click(button(dialog, 'button[data-action="oauth-cancel"]'));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  await act(async () => {
    complete.resolve({ name: "alpha", restart: true, clientRequired: true, continuation: "cont-late" });
  });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(anchors).toHaveLength(1);
  expect(openedNewTab(anchors).url).toBe("https://auth.example/start");
  expect(toastKinds()).toEqual([]);
});

test("cancelling a restart login in flight ignores the late response", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" })));
  const restartLogin = deferred<MCPServerOAuthLoginResponse>();
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    if (loginCalls === 1) return { name: "alpha", authUrl: "https://auth.example/flow-1", flowId: "flow-1" };
    return restartLogin.promise;
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha", restart: true }));
  const anchors = captureNewTabs();
  render(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=1");
  await waitFor(() => expect(loginCalls).toBe(2));

  const restartingDialog = await screen.findByRole("dialog");
  await user.click(button(restartingDialog, 'button[data-action="oauth-cancel"]'));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  await act(async () => {
    restartLogin.resolve({ name: "alpha", authUrl: "https://auth.example/flow-2", flowId: "flow-2" });
  });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(anchors).toHaveLength(1);
  expect(toastKinds()).toEqual([]);
});

test("a restart login keeps the dialog open and row actions locked until it settles", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" }), server({ name: "beta" })));
  const restartLogin = deferred<MCPServerOAuthLoginResponse>();
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    if (loginCalls === 1) return { name: "alpha", authUrl: "https://auth.example/flow-1", flowId: "flow-1" };
    return restartLogin.promise;
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha", restart: true }));
  const anchors = captureNewTabs();
  render(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=1");
  await waitFor(() => expect(loginCalls).toBe(2));

  expect(screen.getByRole("dialog")).toBeTruthy();
  expect(actionButton("alpha", "sign-in").disabled).toBe(true);
  expect(actionButton("beta", "sign-in").disabled).toBe(true);
  const beforeClick = loginCalls;
  act(() => {
    actionButton("beta", "sign-in").click();
  });
  expect(loginCalls).toBe(beforeClick);

  await act(async () => {
    restartLogin.resolve({ name: "alpha", authUrl: "https://auth.example/flow-2", flowId: "flow-2" });
  });
  await waitFor(() =>
    expect(anchors.map((anchor) => anchor.getAttribute("href"))).toEqual([
      "https://auth.example/flow-1",
      "https://auth.example/flow-2",
    ]),
  );
});

test("a stale fingerprint refusal closes the client-required dialog and refreshes the row for restart", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: overviewCalls > 1 ? "fingerprint-new" : "fingerprint-old",
        status: overviewCalls > 1 ? "unavailable" : "available",
      }),
    );
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    if (loginRequests.length === 1) return { name: "alpha", clientRequired: true, continuation: "cont-old" };
    if (loginRequests.length === 2) {
      throw new WireError("endpoint moved", -32013, { evenerErrorInfo: ErrorEndpointConflict });
    }
    return { name: "alpha", authUrl: "https://auth.example/new", flowId: "flow-new" };
  });
  const anchors = captureNewTabs();
  render(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-in"));
  const clientDialog = await screen.findByRole("dialog");
  await user.type(input(clientDialog, "#mcp-oauth-client-id"), "cid");
  await user.click(button(clientDialog, 'button[data-action="oauth-client-submit"]'));

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(row("alpha").getAttribute("data-mcp-status")).toBe("unavailable"));
  expect(document.querySelector('[data-reason="mcp-oauth-stale-endpoint"]')).not.toBeNull();

  await user.click(actionButton("alpha", "sign-in"));
  await waitFor(() => expect(loginRequests).toHaveLength(3));
  expect(loginRequests[2]).toEqual({ name: "alpha", expectedEndpointFingerprint: "fingerprint-new" });
  expect(openedNewTab(anchors).url).toBe("https://auth.example/new");
});

test("a stale fingerprint refusal closes the redirect dialog and refreshes the row for restart", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: overviewCalls > 1 ? "fingerprint-new" : "fingerprint-old",
        status: overviewCalls > 1 ? "unavailable" : "available",
      }),
    );
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: `https://auth.example/flow-${loginRequests.length}`,
      flowId: `flow-${loginRequests.length}`,
    };
  });
  fake.on("mcpServer/oauth/complete", () => {
    throw new WireError("endpoint moved", -32013, { evenerErrorInfo: ErrorEndpointConflict });
  });
  const anchors = captureNewTabs();
  render(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=1");

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(row("alpha").getAttribute("data-mcp-status")).toBe("unavailable"));
  expect(document.querySelector('[data-reason="mcp-oauth-stale-endpoint"]')).not.toBeNull();

  await user.click(actionButton("alpha", "sign-in"));
  await waitFor(() => expect(loginRequests).toHaveLength(2));
  expect(loginRequests[1]).toEqual({ name: "alpha", expectedEndpointFingerprint: "fingerprint-new" });
  expect(anchors.map((anchor) => anchor.getAttribute("href"))).toEqual([
    "https://auth.example/flow-1",
    "https://auth.example/flow-2",
  ]);
});

test.each([
  [
    "client-required",
    "#mcp-oauth-client-id",
    "cid",
    "oauth-client-submit",
    [
      { name: "alpha", clientRequired: true, continuation: "cont-old" },
      new WireError("endpoint moved", -32013, { evenerErrorInfo: ErrorEndpointConflict }),
      { name: "alpha", authUrl: "https://auth.example/new", flowId: "flow-new" },
    ],
    3,
    { name: "alpha", expectedEndpointFingerprint: "fingerprint-new" },
    ["https://auth.example/new"],
  ],
  [
    "redirect",
    "#mcp-oauth-redirect-url",
    "http://127.0.0.1:18901/callback?code=1",
    "oauth-complete",
    [
      { name: "alpha", authUrl: "https://auth.example/flow-1", flowId: "flow-1" },
      { name: "alpha", authUrl: "https://auth.example/flow-2", flowId: "flow-2" },
    ],
    2,
    { name: "alpha", expectedEndpointFingerprint: "fingerprint-new" },
    ["https://auth.example/flow-1", "https://auth.example/flow-2"],
  ],
] as const)(
  "a stale fingerprint refusal closes the %s dialog and refreshes the row for restart",
  async (_dialog, inputSelector, inputValue, submitAction, loginResponses, expectedLoginCount, expectedLoginRequest, expectedHrefs) => {
    const fake = connectReadyFakeClient();
    let overviewCalls = 0;
    fake.on("evener/mcp/overview", () => {
      overviewCalls += 1;
      return overviewOf(
        server({
          name: "alpha",
          endpointFingerprint: overviewCalls > 1 ? "fingerprint-new" : "fingerprint-old",
          status: overviewCalls > 1 ? "unavailable" : "available",
        }),
      );
    });
    const loginRequests: unknown[] = [];
    fake.on("mcpServer/oauth/login", (params) => {
      loginRequests.push(params);
      const next = loginResponses[loginRequests.length - 1];
      if (next instanceof WireError) throw next;
      return next as MCPServerOAuthLoginResponse;
    });
    fake.on("mcpServer/oauth/complete", () => {
      throw new WireError("endpoint moved", -32013, { evenerErrorInfo: ErrorEndpointConflict });
    });
    const anchors = captureNewTabs();
    render(<McpSection />);
    const user = userEvent.setup();

    await screen.findByText("alpha");
    await user.click(actionButton("alpha", "sign-in"));
    const dialog = await screen.findByRole("dialog");
    await user.type(input(dialog, inputSelector), inputValue);
    await user.click(button(dialog, `button[data-action="${submitAction}"]`));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(overviewCalls).toBe(2));
    await waitFor(() => expect(row("alpha").getAttribute("data-mcp-status")).toBe("unavailable"));
    expect(document.querySelector('[data-reason="mcp-oauth-stale-endpoint"]')).not.toBeNull();

    await user.click(actionButton("alpha", "sign-in"));
    await waitFor(() => expect(loginRequests).toHaveLength(expectedLoginCount));
    expect(loginRequests.at(-1)).toEqual(expectedLoginRequest);
    expect(anchors.map((anchor) => anchor.getAttribute("href"))).toEqual(expectedHrefs);
  },
);

test("a successful redirect retry clears the previous failure notice", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" })));
  fake.on("mcpServer/oauth/login", () => ({
    name: "alpha",
    authUrl: "https://auth.example/start",
    flowId: "flow-1",
  }));
  let completeCalls = 0;
  fake.on("mcpServer/oauth/complete", () => {
    completeCalls += 1;
    if (completeCalls === 1) throw new WireError("redirect rejected", -32602);
    return { name: "alpha" };
  });
  render(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user);
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=bad");
  await waitFor(() => expect(document.querySelector('[data-reason="mcp-oauth-complete-failed"]')).not.toBeNull());
  expect(screen.getByRole("dialog")).toBeTruthy();

  await user.clear(input(screen.getByRole("dialog"), "#mcp-oauth-redirect-url"));
  await completeRedirect(user, screen.getByRole("dialog"), "http://127.0.0.1:18901/callback?code=good");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(document.querySelector('[data-reason="mcp-oauth-complete-failed"]')).toBeNull();
});

test("a successful client-registration retry clears the previous failure notice", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () => overviewOf(server({ name: "alpha" })));
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    if (loginCalls === 1) return { name: "alpha", clientRequired: true, continuation: "cont-1" };
    if (loginCalls === 2) throw new WireError("client rejected", -32602);
    return { name: "alpha", authUrl: "https://auth.example/after-client", flowId: "flow-client" };
  });
  render(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "sign-in"));
  let dialog = await screen.findByRole("dialog");
  await user.type(input(dialog, "#mcp-oauth-client-id"), "client-1");
  await user.click(button(dialog, 'button[data-action="oauth-client-submit"]'));
  await waitFor(() => expect(document.querySelector('[data-reason="mcp-oauth-login-failed"]')).not.toBeNull());
  expect(screen.getByRole("dialog")).toBeTruthy();

  dialog = screen.getByRole("dialog");
  await user.type(input(dialog, "#mcp-oauth-client-id"), "client-2");
  await user.click(button(dialog, 'button[data-action="oauth-client-submit"]'));
  await waitFor(() => expect(document.querySelector("#mcp-oauth-redirect-url")).not.toBeNull());
  expect(document.querySelector('[data-reason="mcp-oauth-login-failed"]')).toBeNull();
  expect(input(document.body, "#mcp-oauth-redirect-url")).toBeTruthy();
});

test("renders persistent denied scope sets distinctly without offering a grant-scopes action for denied-only rows", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        issuer: "https://issuer.example",
        oauthState: "signed_in",
        grantedScopes: ["tools:read"],
        requiredScopes: [],
        deniedScopeSets: [["files:write", "files:admin"]],
      }),
    ),
  );
  renderWithToasts(<McpSection />);

  await screen.findByText("alpha");
  const alphaRow = row("alpha");
  const deniedNotice = alphaRow.querySelector('[data-reason="mcp-oauth-denied-scopes"]');
  expect(deniedNotice).not.toBeNull();
  expect(deniedNotice?.getAttribute("data-denied-scopes")).toBe("files:write files:admin");
  expect(deniedNotice?.querySelector('button[data-action="grant-scopes"]')).toBeNull();
  expect(alphaRow.querySelector('[data-reason="mcp-oauth-required-scopes"]')).toBeNull();
  expect(alphaRow.querySelector('button[data-action="grant-scopes"]')).toBeNull();
  expect(actionButton("alpha", "sign-out")).toBeTruthy();
});

test("renders long granted scopes below the row without crowding the row action", async () => {
  const fake = connectReadyFakeClient();
  const grantedScopes = ["files:read", "files:write", `tools:${"a-very-long-scope-name-".repeat(12)}execute`];
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "alpha",
        oauthState: "signed_in",
        grantedScopes,
      }),
    ),
  );
  renderWithToasts(<McpSection />);

  await screen.findByText("alpha");
  const alphaRow = row("alpha");
  const notice = alphaRow.querySelector('[data-reason="mcp-oauth-granted-scopes"]');
  expect(notice).not.toBeNull();
  expect(notice?.textContent).toContain(grantedScopes[0]);
  expect(notice?.textContent).toContain(grantedScopes[2]);
  expect(alphaRow.querySelector('[data-kind="mcp-granted-scopes"]')).toBeNull();
  expect(actionButton("alpha", "sign-out").disabled).toBe(false);
});

test("renders both grantable pending scopes and persistent denied scope sets distinctly and grants only grantable scopes", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        issuer: "https://issuer.example",
        oauthState: "signed_in",
        grantedScopes: overviewCalls > 1 ? ["tools:read", "notes:write"] : ["tools:read"],
        requiredScopes: overviewCalls > 1 ? [] : ["notes:write"],
        deniedScopeSets: overviewCalls > 1 ? [] : [["files:write"], ["billing:admin"]],
      }),
    );
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: "https://auth.example/step-up",
      flowId: "flow-mixed",
    };
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha" }));
  captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  const alphaRow = row("alpha");
  const requiredNotice = alphaRow.querySelector('[data-reason="mcp-oauth-required-scopes"]');
  const deniedNotice = alphaRow.querySelector('[data-reason="mcp-oauth-denied-scopes"]');
  expect(requiredNotice).not.toBeNull();
  expect(deniedNotice).not.toBeNull();
  expect(requiredNotice).not.toBe(deniedNotice);
  expect(deniedNotice?.getAttribute("data-denied-scopes")).toBe("files:write,billing:admin");
  expect(deniedNotice?.querySelector('button[data-action="grant-scopes"]')).toBeNull();

  await user.click(actionButton("alpha", "grant-scopes"));
  expect(loginRequests).toEqual([
    {
      name: "alpha",
      expectedEndpointFingerprint: "fingerprint-alpha",
      scopes: ["notes:write"],
      issuer: "https://issuer.example",
    },
  ]);

  const dialog = await screen.findByRole("dialog");
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=mixed");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  act(() => {
    fake.emitNotification({
      method: "mcpServer/oauthLogin/completed",
      params: { name: "alpha", success: true },
    });
  });

  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() => expect(row("alpha").querySelector('[data-reason="mcp-oauth-denied-scopes"]')).toBeNull());
  expect(row("alpha").querySelector('[data-reason="mcp-oauth-required-scopes"]')).toBeNull();
});

test("omits denied scope notice when deniedScopeSets is absent or empty", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "alpha",
        oauthState: "signed_in",
        deniedScopeSets: [[]],
      }),
    ),
  );
  renderWithToasts(<McpSection />);
  await screen.findByText("alpha");
  expect(row("alpha").querySelector('[data-reason="mcp-oauth-denied-scopes"]')).toBeNull();
});

test("a Grant scopes restart starts fresh without stale pinned issuer or fingerprint and refreshes the overview", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: overviewCalls > 1 ? "fingerprint-new" : "fingerprint-old",
        issuer: overviewCalls > 1 ? "https://new-issuer.example" : "https://old-issuer.example",
        oauthState: "signed_in",
        grantedScopes: ["tools:read"],
        requiredScopes: ["files:write"],
      }),
    );
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: `https://auth.example/flow-${loginRequests.length}`,
      flowId: `flow-${loginRequests.length}`,
    };
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha", restart: true }));
  const anchors = captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  await user.click(actionButton("alpha", "grant-scopes"));
  expect(loginRequests[0]).toEqual({
    name: "alpha",
    expectedEndpointFingerprint: "fingerprint-old",
    scopes: ["files:write"],
    issuer: "https://old-issuer.example",
  });

  const dialog = await screen.findByRole("dialog");
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=old");

  await waitFor(() => expect(loginRequests).toHaveLength(2));
  expect(loginRequests[1]).toEqual({
    name: "alpha",
    scopes: ["files:write"],
  });
  await waitFor(() => expect(overviewCalls).toBe(2));
  await waitFor(() =>
    expect(anchors.map((anchor) => anchor.getAttribute("href"))).toEqual([
      "https://auth.example/flow-1",
      "https://auth.example/flow-2",
    ]),
  );
});

test("a restart login failure closes the dialog, surfaces the error, and refreshes the overview", async () => {
  const fake = connectReadyFakeClient();
  let overviewCalls = 0;
  fake.on("evener/mcp/overview", () => {
    overviewCalls += 1;
    return overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: overviewCalls > 1 ? "fingerprint-new" : "fingerprint-old",
        issuer: "https://old-issuer.example",
        oauthState: "signed_in",
        requiredScopes: ["files:write"],
      }),
    );
  });
  let loginCalls = 0;
  fake.on("mcpServer/oauth/login", () => {
    loginCalls += 1;
    if (loginCalls === 1) {
      return {
        name: "alpha",
        authUrl: "https://auth.example/flow-1",
        flowId: "flow-1",
      };
    }
    throw new WireError("selected authorization server is no longer advertised", -32602);
  });
  fake.on("mcpServer/oauth/complete", () => ({ name: "alpha", restart: true }));
  captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  const dialog = await openRedirectDialog(user, "grant-scopes");
  await completeRedirect(user, dialog, "http://127.0.0.1:18901/callback?code=old");

  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => expect(overviewCalls).toBe(2));
  expect(document.querySelector('[data-reason="mcp-oauth-login-failed"]')).not.toBeNull();
  expect(toastKinds()).toContain("error");
  expect(toastReasons()).toContain("mcp-oauth-login-failed");
});

test("does not offer Sign in for rows with invalid endpoint metadata", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "missing-url",
        status: "unreachable",
        oauthEligible: true,
        oauthState: "",
        endpointFingerprint: undefined,
      }),
    ),
  );
  renderWithToasts(<McpSection />);

  await screen.findByText("missing-url");
  expect(row("missing-url").querySelector('[data-action="sign-in"]')).toBeNull();
  expect(row("missing-url").querySelector('[data-action="reconnect"]')).toBeNull();
  expect(row("missing-url").querySelector('[data-action="sign-out"]')).toBeNull();
});

test("reauth-required rows offer Reconnect and Sign out, and Sign out sends the logout fingerprint", async () => {
  const fake = connectReadyFakeClient();
  let signedOut = false;
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "alpha",
        endpointFingerprint: "fingerprint-alpha",
        logoutEndpointFingerprint: "logout-fingerprint-alpha",
        oauthState: signedOut ? "unsigned" : "reauth_required",
      }),
    ),
  );
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: "https://auth.example/reconnect",
      flowId: "flow-reconnect",
      redirectUri: "http://127.0.0.1:18901/mcp-oauth/callback",
    };
  });
  const logoutRequests: unknown[] = [];
  fake.on("mcpServer/oauth/logout", (params) => {
    logoutRequests.push(params);
    signedOut = true;
    return { removed: true };
  });
  captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  const reconnect = actionButton("alpha", "reconnect");
  const signOut = actionButton("alpha", "sign-out");
  expect(reconnect).toBeTruthy();
  expect(signOut).toBeTruthy();

  await user.click(reconnect);
  await waitFor(() =>
    expect(loginRequests).toEqual([{ name: "alpha", expectedEndpointFingerprint: "fingerprint-alpha" }]),
  );
  const dialog = await screen.findByRole("dialog");
  await user.click(button(dialog, 'button[data-action="oauth-cancel"]'));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

  await user.click(actionButton("alpha", "sign-out"));
  await waitFor(() =>
    expect(logoutRequests).toEqual([{ name: "alpha", expectedEndpointFingerprint: "logout-fingerprint-alpha" }]),
  );
  await waitFor(() => expect(actionButton("alpha", "sign-in")).toBeTruthy());
});

test("offers logout recovery instead of Sign in for corrupt token rows and restores Sign in after clearing", async () => {
  const fake = connectReadyFakeClient();
  let cleared = false;
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "alpha",
        status: "needs_auth",
        oauthState: "needs_auth",
        oauthNeedsReset: !cleared,
        requiredScopes: cleared ? [] : ["files:write"],
        endpointFingerprint: "fp-corrupt-token",
      }),
    ),
  );
  const logoutRequests: unknown[] = [];
  fake.on("mcpServer/oauth/logout", (params) => {
    logoutRequests.push(params);
    cleared = true;
    return { removed: true };
  });
  const loginRequests: unknown[] = [];
  fake.on("mcpServer/oauth/login", (params) => {
    loginRequests.push(params);
    return {
      name: "alpha",
      authUrl: "https://auth.example/authorize?state=recovered",
      flowId: "flow-recovered",
      redirectUri: "http://127.0.0.1:18901/mcp-oauth/callback",
    };
  });
  const anchors = captureNewTabs();
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  expect(row("alpha").querySelector('[data-action="sign-in"]')).toBeNull();
  expect(row("alpha").querySelector('[data-action="reconnect"]')).toBeNull();
  expect(row("alpha").querySelector('[data-action="grant-scopes"]')).toBeNull();
  const clearBtn = actionButton("alpha", "clear-oauth");

  await user.click(clearBtn);
  await waitFor(() => expect(logoutRequests).toHaveLength(1));
  expect(logoutRequests[0]).toEqual({ name: "alpha", expectedEndpointFingerprint: "fp-corrupt-token" });

  const signInBtn = await waitFor(() => actionButton("alpha", "sign-in"));
  expect(row("alpha").querySelector('[data-action="clear-oauth"]')).toBeNull();

  await user.click(signInBtn);
  await waitFor(() => expect(loginRequests).toHaveLength(1));
  expect(anchors.map((anchor) => anchor.getAttribute("href"))).toEqual([
    "https://auth.example/authorize?state=recovered",
  ]);
});

test("offers logout recovery instead of Sign in for corrupt challenge rows while unsigned", async () => {
  const fake = connectReadyFakeClient();
  let cleared = false;
  fake.on("evener/mcp/overview", () =>
    overviewOf(
      server({
        name: "alpha",
        status: "available",
        oauthState: "unsigned",
        oauthNeedsReset: !cleared,
        endpointFingerprint: "fp-corrupt-challenge",
      }),
    ),
  );
  const logoutRequests: unknown[] = [];
  fake.on("mcpServer/oauth/logout", (params) => {
    logoutRequests.push(params);
    cleared = true;
    return { removed: true };
  });
  renderWithToasts(<McpSection />);
  const user = userEvent.setup();

  await screen.findByText("alpha");
  expect(row("alpha").querySelector('[data-action="sign-in"]')).toBeNull();
  expect(row("alpha").querySelector('[data-action="reconnect"]')).toBeNull();
  const clearBtn = actionButton("alpha", "clear-oauth");

  await user.click(clearBtn);
  await waitFor(() => expect(logoutRequests).toHaveLength(1));
  expect(logoutRequests[0]).toEqual({ name: "alpha", expectedEndpointFingerprint: "fp-corrupt-challenge" });

  await waitFor(() => expect(row("alpha").querySelector('[data-action="sign-in"]')).not.toBeNull());
  expect(row("alpha").querySelector('[data-action="clear-oauth"]')).toBeNull();
});
