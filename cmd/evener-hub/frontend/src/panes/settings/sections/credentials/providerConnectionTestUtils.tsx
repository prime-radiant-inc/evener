import type { InstanceEntry, InstanceListResponse, ProviderDescriptor } from "@evener/appwire-client";
import { ErrorEndpointConflict, WireError } from "@evener/appwire-client";
import { deferred as sharedDeferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeEach, expect, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { credentialsStore, resetCredentialsStoreForTests } from "../../../../stores/credentials";
import { setMutationClientIdentityForTests } from "../../../../stores/mutationClientIdentity";
import { enterText } from "../../../../textEntryTestUtils";
import { ProviderConnection } from "./ProviderConnection";

export type CheckResponse = { provider: string; status: string; message: string };
export type OAuthFlow = "device" | "redirect";
export type TestUser = ReturnType<typeof userEvent.setup>;

/** Registers the shared store/timer/mock reset hooks for ProviderConnection suites. */
export function registerProviderConnectionHooks(): void {
  beforeEach(() => {
    resetConnectionStoreForTests();
    resetCredentialsStoreForTests();
    // The auth mutations carry the page identity on the wire, so the exact
    // call assertions can pin a value that does not vary per run.
    setMutationClientIdentityForTests("test-tab");
  });
  afterEach(() => {
    cleanup();
    resetConnectionStoreForTests();
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });
}

export function enableFakeTimerClock(): void {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
}

// The flow's state, read from its markers rather than from the words it shows:
// the alert by its data-reason, the confirmed check by its status's data-state,
// and the reveal by the disclosure's own testid.
export const alertReason = async (): Promise<string | null> =>
  (await screen.findByRole("alert")).getAttribute("data-reason");

export const reasonShown = (reason: string): boolean =>
  document.querySelector(`[role="alert"][data-reason="${reason}"]`) !== null;

export const revealAllProviders = async (): Promise<HTMLElement> => {
  const summary = (await screen.findByTestId("show-all-providers")).querySelector("summary");
  if (!(summary instanceof HTMLElement)) throw new Error("Missing show-all-providers summary");
  return summary;
};

// A current successful check retires the flow and calls onConnected once; the
// owner (not the connector) is what removes it from the page. Tests wrap the
// connector in this owner so the completion path is the production one.
export function Owner({
  onConnected,
  onClose,
  onOpenSettings,
}: {
  onConnected(name?: string): void;
  onClose(): void;
  onOpenSettings(): void;
}) {
  const [open, setOpen] = useState(true);
  if (!open) return null;
  return (
    <ProviderConnection
      onClose={() => {
        setOpen(false);
        onClose();
      }}
      onConnected={(name) => {
        onConnected(name);
        setOpen(false);
      }}
      onOpenSettings={onOpenSettings}
    />
  );
}

export function provider(
  id: string,
  name: string,
  modes = ["apiKey"],
  extra: Partial<InstanceEntry> = {},
): ProviderDescriptor {
  return {
    id,
    name,
    protocol: "openai-chat",
    auth: "bearer",
    implicit: true,
    authModes: modes,
    setup: {
      name: id,
      providerId: id,
      protocol: "openai-chat",
      auth: "bearer",
      implicit: true,
      isDefault: false,
      activeSource: "none",
      hasStoredOAuth: false,
      credentialRequired: true,
      authModes: modes,
      baseUrl: `https://${id}.example/v1`,
      endpointFingerprint: `fp-${id}`,
      ...extra,
    },
  };
}

export const catalogue = [
  provider("anthropic", "Anthropic"),
  provider("openai", "OpenAI"),
  provider("google", "Gemini"),
  provider("openrouter", "OpenRouter"),
  provider("openai-codex", "OpenAI Codex", ["oauth"], { auth: "oauth-openai-codex" }),
  provider("ollama", "Local endpoint", ["apiKey"], { credentialRequired: false, baseUrl: "http://localhost:8080/v1" }),
  provider("google-vertex", "Google Vertex", ["credentialJson"]),
  {
    id: "azure",
    name: "Azure",
    protocol: "openai-chat",
    auth: "api-key",
    implicit: false,
    authModes: ["apiKey"],
    vars: { resource: "AZURE_RESOURCE" },
  },
  {
    id: "openai-compatible",
    name: "Custom endpoint",
    protocol: "openai-chat",
    auth: "none",
    implicit: false,
    authModes: [],
  },
] satisfies ProviderDescriptor[];

export const saved = {
  provider: "anthropic",
  supported: true,
  signedIn: true,
  activeSource: "store",
  hasStoredOAuth: false,
};

export function requiredSetup(id: string): InstanceEntry {
  const entry = catalogue.find((candidate) => candidate.id === id)?.setup;
  if (!entry) throw new Error(`Missing catalogue setup for ${id}`);
  return entry;
}

export function setup(list: InstanceListResponse = { instances: [], availableProviders: catalogue }) {
  const client = new FakeClient("ready");
  client.on("evener/instance/list", () => structuredClone(list));
  connectionStore.getState().connect(client);
  const connected = vi.fn();
  const close = vi.fn();
  const openSettings = vi.fn();
  const view = render(<Owner onClose={close} onConnected={connected} onOpenSettings={openSettings} />);
  return { client, connected, close, openSettings, ...view, user: userEvent.setup() };
}

export function savedList(id = "anthropic", extra: Partial<InstanceEntry> = {}): InstanceListResponse {
  const row = { ...requiredSetup(id), activeSource: "store", hasStoredFile: true, ...extra };
  return { instances: [row], availableProviders: catalogue.map((p) => (p.id === id ? { ...p, setup: row } : p)) };
}

/** The saved Anthropic row repointed at another endpoint, as a listing. */
export function movedList(): InstanceListResponse {
  return savedList("anthropic", { baseUrl: "https://moved.example/v1", endpointFingerprint: "fp-moved" });
}

/** The catalogue with one provider's endpoint fingerprint set: what the hub
 * reports when the endpoint moved in a part the sanitized baseUrl cannot show. */
export function fingerprintList(fingerprint: string, activeSource = "none"): InstanceListResponse {
  return {
    instances: [],
    availableProviders: catalogue.map((row) =>
      row.id === "anthropic"
        ? provider("anthropic", "Anthropic", ["apiKey"], { endpointFingerprint: fingerprint, activeSource })
        : row,
    ),
  };
}

/** The azure-team row the create-flow tests author; a fresh object per call so
 * a listing read cannot mutate another read's baseline. */
export function azureTeamRow(): InstanceEntry {
  return {
    name: "azure-team",
    providerId: "azure",
    base: "azure",
    baseUrl: "https://team.azure.example/v1",
    endpointFingerprint: "fp-azure-team",
    protocol: "openai-chat",
    auth: "api-key",
    authModes: ["apiKey"],
    implicit: false,
    isDefault: false,
    activeSource: "none",
    hasStoredOAuth: false,
    credentialRequired: true,
  };
}

export function copilotProvider(): ProviderDescriptor {
  return provider("github-copilot", "GitHub Copilot", ["oauth"], { auth: "oauth-github-copilot" });
}

export function copilotListing(extra: Partial<InstanceEntry> = {}): InstanceListResponse {
  const copilot = copilotProvider();
  const base = copilot.setup;
  if (!base) throw new Error("Missing Copilot setup");
  const row = { ...base, activeSource: "oauth", hasStoredOAuth: true, ...extra };
  return { instances: [row], availableProviders: [{ ...copilot, setup: row }] };
}

export async function openPopularCopilot(user: TestUser): Promise<HTMLElement> {
  const popular = (await screen.findAllByRole("list", { name: "Providers" }))[0];
  if (!popular) throw new Error("Missing popular Providers list");
  await user.click(await screen.findByRole("button", { name: "GitHub Copilot" }));
  return screen.findByRole("dialog", { name: "GitHub Copilot" });
}

export function scriptCopilotDevice(client: FakeClient): void {
  client.on("evener/auth/device/start", () => ({
    provider: "github-copilot",
    flowId: "device",
    userCode: "CODE",
    verificationUrl: "https://github.com/login/device",
    intervalSeconds: 1,
  }));
  client.on("evener/auth/device/poll", () => ({ provider: "github-copilot", state: "authorized" }));
}

export async function choose(user: TestUser, name = "Anthropic"): Promise<void> {
  // Choosing from the revealed catalogue covers both kinds of provider this
  // helper is used for (popular and not), and keeps one path through the
  // picker for every caller. The reveal stays open across a Change provider,
  // so it is only clicked when the catalogue is not already showing.
  const reveal = await revealAllProviders();
  if (screen.queryByLabelText("Search providers") === null) await user.click(reveal);
  await user.click(screen.getByRole("button", { name }));
}

/** The add card's Name field starts with the provider id, so filling it is a
 * replace rather than an append. */
export async function enterName(user: TestUser, value: string): Promise<void> {
  const field = screen.getByLabelText("Name");
  await user.clear(field);
  await enterText(user, field, value);
}

/** The key row's host-access link is inside the row while it is editing. */
export async function openHostAccess(user: TestUser): Promise<void> {
  await user.click(screen.getByRole("button", { name: "use this host's access instead" }));
}

export function endpointConflictError(name = "anthropic"): WireError {
  return new WireError(
    `${name} no longer resolves to the endpoint this form was opened on: review its destination and enter the credential again`,
    -32013,
    { evenerErrorInfo: ErrorEndpointConflict },
  );
}

export function credentialConflictError(): WireError {
  return new WireError("Credentials changed while this check was running.", -32013, { evenerErrorInfo: "conflict" });
}

export function scriptAuthTestSuccess(client: FakeClient): void {
  client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status: "success", message: "" }));
}

export function scriptSave(client: FakeClient, next = savedList()): void {
  client.on("evener/auth/apiKey/set", () => {
    client.on("evener/instance/list", () => structuredClone(next));
    return saved;
  });
  client.on("evener/auth/test", ({ provider: id }) => ({
    provider: id,
    status: "success",
    message: "raw-provider-secret",
  }));
}

export function scriptCreate(client: FakeClient, listing: InstanceListResponse): void {
  client.on("evener/instance/create", () => {
    client.on("evener/instance/list", () => structuredClone(listing));
    return structuredClone(listing);
  });
}

export function scriptEdit(client: FakeClient, listing: InstanceListResponse): void {
  client.on("evener/instance/edit", () => structuredClone(listing));
}

export function scriptListing(client: FakeClient, listing: InstanceListResponse): void {
  client.on("evener/instance/list", () => structuredClone(listing));
}

export const createCalls = (client: FakeClient) =>
  client.calls.filter((call) => call.method === "evener/instance/create");

export const editCalls = (client: FakeClient) => client.calls.filter((call) => call.method === "evener/instance/edit");

export const apiKeySetCalls = (client: FakeClient) =>
  client.calls.filter((call) => call.method === "evener/auth/apiKey/set");

export const authTestCalls = (client: FakeClient) => client.calls.filter((call) => call.method === "evener/auth/test");

export const listCalls = (client: FakeClient) => client.calls.filter((call) => call.method === "evener/instance/list");

export function deferred<T>() {
  const { promise, resolve, reject } = sharedDeferred<T>();
  return { promise, resolve, reject: (reason?: unknown) => reject(reason) };
}

/** Runs one editor save until its create is unconfirmed: the create's own
 * answer was superseded and every confirming read failed. */
export async function unconfirmedCreate(
  client: FakeClient,
  start: () => Promise<void>,
  listing: InstanceListResponse,
): Promise<void> {
  const create = deferred<InstanceListResponse>();
  client.on("evener/instance/create", () => create.promise);
  await start();
  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
  client.on("evener/instance/list", () => {
    throw new Error("listing unavailable");
  });
  await act(async () => {
    await credentialsStore.getState().fetch();
    create.resolve(structuredClone(listing));
    await create.promise;
  });
  expect(await alertReason()).toBe("save-unconfirmed");
}

/** Runs one editor edit until its confirmation is unconfirmed: the edit's own
 * answer was superseded and every confirming read failed. */
export async function unconfirmedEdit(
  client: FakeClient,
  start: () => Promise<void>,
  listing: InstanceListResponse,
): Promise<void> {
  const edit = deferred<InstanceListResponse>();
  client.on("evener/instance/edit", () => edit.promise);
  await start();
  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  client.on("evener/instance/list", () => {
    throw new Error("listing unavailable");
  });
  await act(async () => {
    await credentialsStore.getState().fetch();
    edit.resolve(structuredClone(listing));
    await edit.promise;
  });
  expect(await alertReason()).toBe("save-unconfirmed");
}

/** Runs the settings editor save until its edit is unconfirmed, returning the
 * authored row and listing the reload will confirm. */
export async function startUnconfirmedSettingsSave(): Promise<{
  user: TestUser;
  client: FakeClient;
  authored: InstanceEntry;
  authoredListing: InstanceListResponse;
}> {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByText("All connection settings"));
  await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");

  const base = savedList().instances[0];
  if (!base) throw new Error("Missing saved instance");
  const authored: InstanceEntry = { ...base, apiKeyEnv: "TEAM_KEY" };
  const authoredListing: InstanceListResponse = {
    instances: [authored],
    availableProviders: structuredClone(catalogue),
  };
  await unconfirmedEdit(
    client,
    async () => {
      await user.click(screen.getByRole("button", { name: "Save settings" }));
    },
    authoredListing,
  );
  return { user, client, authored, authoredListing };
}

export function scriptOAuthFlow(client: FakeClient, flow: OAuthFlow): void {
  if (flow === "device") {
    client.on("evener/auth/device/start", () => ({
      provider: "openai-codex",
      flowId: "device",
      userCode: "CODE",
      verificationUrl: "https://auth.example",
      intervalSeconds: 1,
    }));
    client.on("evener/auth/device/poll", () => ({ provider: "openai-codex", state: "authorized" }));
    return;
  }
  client.on("evener/auth/device/start", () => ({
    provider: "openai-codex",
    fallback: true,
    flowId: "redirect",
    userCode: "",
    verificationUrl: "",
    intervalSeconds: 5,
  }));
  client.on("evener/auth/login/start", () => ({
    provider: "openai-codex",
    flowId: "redirect",
    url: "https://auth.example/authorize",
  }));
  client.on("evener/auth/login/complete", () => ({
    status: {
      provider: "openai-codex",
      supported: true,
      signedIn: true,
      activeSource: "oauth",
      hasStoredOAuth: true,
    },
  }));
  vi.spyOn(window, "open").mockReturnValue(null);
}

export async function clickOAuthSignIn(user: TestUser, flow: OAuthFlow): Promise<void> {
  if (flow === "device") {
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
    });
    return;
  }
  await user.click(screen.getByRole("button", { name: "Sign in" }));
}

export async function finishRedirectSignIn(user: TestUser): Promise<void> {
  await enterText(user, screen.getByLabelText("Redirect URL"), "https://auth.example/callback?code=1");
  await user.click(screen.getByRole("button", { name: "Finish" }));
}

/** The create's own answer and the listing a concurrent read reconciled it to. */
export function supersededCreateFixtures(rowFp: string | undefined): {
  authored: InstanceListResponse;
  reconciled: InstanceListResponse;
} {
  const authoredRow: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "recovered-team",
    providerId: "azure",
    base: "azure",
    implicit: false,
    baseUrl: "https://recovered.example/v1",
    endpointFingerprint: "fp-authored",
  };
  const reconciledRow: InstanceEntry = { ...authoredRow, endpointFingerprint: rowFp };
  return {
    authored: { instances: [authoredRow], availableProviders: structuredClone(catalogue) },
    reconciled: { instances: [reconciledRow], availableProviders: structuredClone(catalogue) },
  };
}

export async function startRecoveredCreate(user: TestUser): Promise<void> {
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "old-draft");
  await user.click(screen.getByRole("button", { name: "Change provider" }));
  await choose(user, "Azure");
  await enterName(user, "recovered-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://recovered.example/v1");
  await enterText(user, screen.getByLabelText("API key"), "add-card-key");
}

/** Drives a discovery-only endpoint save until its create is unconfirmed:
 * the create's own answer was superseded and every confirming read failed. */
export async function unconfirmedEndpointCreate(
  client: FakeClient,
  endpoint: string,
  createdBaseUrl = endpoint,
  fingerprint = "fp-proxy",
): Promise<{ created: InstanceEntry; listing: InstanceListResponse }> {
  const reveal = await revealAllProviders();
  if (screen.queryByLabelText("Search providers") === null) await act(async () => fireEvent.click(reveal));
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Anthropic" })));
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Edit" })));
  await act(async () => fireEvent.change(screen.getByLabelText("Endpoint URL"), { target: { value: endpoint } }));
  const created: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "anthropic",
    implicit: false,
    baseUrl: createdBaseUrl,
    endpointFingerprint: fingerprint,
  };
  const listing: InstanceListResponse = { instances: [created], availableProviders: structuredClone(catalogue) };
  await unconfirmedCreate(
    client,
    async () => {
      await act(async () => fireEvent.click(screen.getByRole("button", { name: "Save endpoint" })));
    },
    listing,
  );
  return { created, listing };
}

/** Drives the credential form up to its held auth check: selects the provider, enters the fixture key, starts the save-and-check, and waits for the in-flight progress state. Tests settle the held response themselves so recovery can run under fake timers. */
export async function startHeldCheck({
  onProbe,
  fakeTimers = true,
}: {
  onProbe?: () => void;
  fakeTimers?: boolean;
} = {}) {
  const view = setup();
  const { user, client } = view;
  scriptSave(client);
  const check = deferred<CheckResponse>();
  client.on("evener/auth/test", () => {
    onProbe?.();
    return check.promise;
  });
  await choose(user);
  await enterText(user, screen.getByLabelText("API key"), "fixture-key");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await screen.findByRole("button", { name: "Testing…" });
  if (fakeTimers) enableFakeTimerClock();
  async function settleCheck(status: string, providerId = "anthropic") {
    await act(async () => {
      check.resolve({ provider: providerId, status, message: "" });
      await check.promise;
    });
  }
  return { ...view, check, settleCheck };
}
