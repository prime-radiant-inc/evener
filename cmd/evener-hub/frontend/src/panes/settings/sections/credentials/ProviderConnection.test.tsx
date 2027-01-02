import type { InstanceListResponse } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { NEW_TAB_POLICY } from "../../../../shell/openInNewTab.testSupport";
import { connectionStore } from "../../../../stores/connection";
import { credentialsStore } from "../../../../stores/credentials";
import { enterText } from "../../../../textEntryTestUtils";
import { ProviderConnection } from "./ProviderConnection";
import {
  alertReason,
  apiKeySetCalls,
  authTestCalls,
  type CheckResponse,
  catalogue,
  choose,
  copilotListing,
  copilotProvider,
  deferred,
  fingerprintList,
  Owner,
  openPopularCopilot,
  provider,
  registerProviderConnectionHooks,
  revealAllProviders,
  saved,
  savedList,
  scriptAuthTestSuccess,
  scriptCopilotDevice,
  scriptSave,
  setup,
} from "./providerConnectionTestUtils";

registerProviderConnectionHooks();

test("popular Gemini uses the real google identity, independently of provider naming", async () => {
  setup({ instances: [], availableProviders: [provider("google", "Google Generative AI")] });
  expect(await screen.findByRole("button", { name: "Gemini" })).toBeTruthy();
});

// Device sign-in providers arrive as OAuth-only cards with no API-key field and
// start the device flow directly from the card.
test.each([
  {
    name: "OpenAI Codex",
    id: "openai-codex",
    auth: "oauth-openai-codex",
    verificationUrl: "https://auth.example",
    fromCatalogue: false,
  },
  {
    name: "GitHub Copilot",
    id: "github-copilot",
    auth: "oauth-github-copilot",
    verificationUrl: "https://github.com/login/device",
    fromCatalogue: true,
  },
] as const)(
  "$name offers device sign-in without an API-key field or link",
  async ({ name, id, auth, verificationUrl, fromCatalogue }) => {
    const { user, client } = fromCatalogue
      ? setup({ instances: [], availableProviders: [provider(id, name, ["oauth"], { auth })] })
      : setup();
    if (fromCatalogue) {
      await choose(user, name);
    } else {
      await user.click(await screen.findByRole("button", { name }));
    }
    expect(await screen.findByRole("dialog", { name })).toBeTruthy();
    expect(screen.queryByLabelText("API key")).toBeNull();
    if (fromCatalogue) expect(screen.queryByRole("link", { name: "Get an API key" })).toBeNull();
    client.on("evener/auth/device/start", () => ({
      provider: id,
      flowId: "device",
      userCode: "CODE",
      verificationUrl,
      intervalSeconds: 5,
    }));
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    const starts = client.calls.filter((call) => call.method === "evener/auth/device/start");
    expect(starts).toHaveLength(1);
    expect(starts[0]!.params).toMatchObject({ provider: id });
    if (fromCatalogue) {
      // The action names this test's provider rather than a hardcoded label.
      const action = within(screen.getByRole("dialog"))
        .getAllByRole("button")
        .find((button) => (button as HTMLButtonElement).disabled);
      expect(action?.textContent).toContain(name);
    }
  },
);

test("an oauth-only provider renders its billing line without a key link", async () => {
  const { user } = setup();
  await choose(user, "OpenAI Codex");
  expect(await screen.findByRole("dialog", { name: "OpenAI Codex" })).toBeTruthy();
  expect(screen.queryByRole("link", { name: "Get an API key" })).toBeNull();
  expect(screen.getByTestId("billing-note")).toBeTruthy();
});

test("a signed-in oauth connection reports its sign-in, not a missing key", async () => {
  const codex = provider("openai-codex", "OpenAI Codex", ["oauth"], {
    activeSource: "oauth",
    storedEmail: "person@example.com",
  });
  const { user } = setup({ instances: [], availableProviders: [codex] });
  await choose(user, "OpenAI Codex");

  expect(screen.getByText("Signed in")).toBeTruthy();
  expect(screen.queryByText("Needs a key")).toBeNull();
});

test("an apiKey provider still renders its key link and its billing line", async () => {
  const { user } = setup();
  await choose(user, "Anthropic");
  expect(screen.getByRole("link", { name: "Get an API key" }).getAttribute("href")).toBe(
    "https://console.anthropic.com/settings/keys",
  );
  expect(screen.getByRole("link", { name: "Get an API key" }).getAttribute("rel")).toBe(NEW_TAB_POLICY);
  expect(screen.getByTestId("billing-note")).toBeTruthy();
});

test("the popular providers are what the picker shows first", async () => {
  setup();
  expect(await screen.findByRole("button", { name: "Anthropic" })).toBeTruthy();
  for (const name of ["OpenAI", "Gemini", "OpenRouter", "OpenAI Codex"]) {
    expect(screen.getByRole("button", { name })).toBeTruthy();
  }
  expect(screen.queryByRole("button", { name: "Azure" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Local endpoint" })).toBeNull();
  expect(screen.queryByLabelText("Search providers")).toBeNull();
});

test("the custom endpoint is in the popular set and opens the connection card", async () => {
  const { user } = setup({
    instances: [],
    availableProviders: [provider("openai-compatible", "OpenAI-compatible endpoint")],
  });
  const choice = await screen.findByRole("button", { name: "Custom endpoint" });
  expect(screen.queryByLabelText("Search providers")).toBeNull();
  await user.click(choice);
  expect(screen.getByRole("dialog", { name: "Custom endpoint" })).toBeTruthy();
  expect(screen.getByLabelText("API key")).toBeTruthy();
});

test("the connection card renders its facts and settings through the shared components", async () => {
  const { user } = setup();
  await choose(user);
  expect(screen.getByTestId("connection-facts")).toBeTruthy();
  await act(async () => {
    fireEvent.click(screen.getByText("All connection settings"));
  });
  expect(screen.getByTestId("connection-settings")).toBeTruthy();
});

test("show all providers reveals the rest of the catalogue and closes back to the popular set", async () => {
  const { user } = setup();
  const reveal = await revealAllProviders();
  await user.click(reveal);
  expect(screen.getByLabelText("Search providers")).toBeTruthy();
  for (const name of ["Azure", "Google Vertex", "Local endpoint", "Custom endpoint", "Anthropic"]) {
    expect(screen.getByRole("button", { name })).toBeTruthy();
  }
  await user.click(reveal);
  expect(screen.queryByLabelText("Search providers")).toBeNull();
  expect(screen.queryByRole("button", { name: "Azure" })).toBeNull();
  expect(screen.getByRole("button", { name: "Anthropic" })).toBeTruthy();
});

test("the show all providers control is keyboard reachable", async () => {
  const { user } = setup();
  const reveal = await revealAllProviders();
  expect(reveal.tagName).toBe("SUMMARY");
  expect(reveal.getAttribute("tabindex")).toBeNull();
  reveal.focus();
  expect(document.activeElement).toBe(reveal);
  await user.keyboard("{Enter}");
  fireEvent.click(reveal);
  expect(screen.getByLabelText("Search providers")).toBeTruthy();
});

test("a provider named like an Object.prototype member is not popular and gets no help link", async () => {
  const custom = provider("constructor", "Custom endpoint");
  const { user } = setup({ instances: [], availableProviders: [custom] });
  await revealAllProviders();
  await act(async () => {
    await credentialsStore.getState().fetch();
  });
  // Popular membership must be an own-key check: "constructor" in HELP is
  // true through the prototype chain.
  expect(screen.queryByRole("button", { name: "Custom endpoint" })).toBeNull();
  await user.click(await revealAllProviders());
  await user.click(screen.getByRole("button", { name: "Custom endpoint" }));
  expect(screen.queryByRole("link")).toBeNull();
});

test("discovery load failure focuses recovery and retries the real listing", async () => {
  const client = new FakeClient("ready");
  client.on("evener/instance/list", () => {
    throw new Error("private-wire-body");
  });
  connectionStore.getState().connect(client);
  render(<ProviderConnection onClose={() => {}} onConnected={() => {}} onOpenSettings={() => {}} />);
  const alert = await screen.findByRole("alert");
  expect(document.activeElement).toBe(alert);
  expect(screen.queryByText(/private-wire-body/)).toBeNull();
  client.on("evener/instance/list", () => ({ instances: [], availableProviders: structuredClone(catalogue) }));
  await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
  expect(await screen.findByRole("button", { name: "Anthropic" })).toBeTruthy();
});

test.each([
  {
    surface: "the existing-connections affordance",
    fromPicker: true,
    disclosure: "Already configured access on this host?",
    action: "Manage existing connections",
  },
  {
    surface: "the card's own settings disclosure",
    fromPicker: false,
    disclosure: "All connection settings",
    action: "Manage all connections",
  },
] as const)(
  "$surface hands off to the full settings without opening a second editor",
  async ({ fromPicker, disclosure, action }) => {
    const { user, openSettings, close } = setup();
    if (fromPicker) {
      await screen.findByRole("button", { name: "Anthropic" });
      await user.click(screen.getByText(disclosure));
    } else {
      await choose(user, "Anthropic");
      await act(async () => {
        fireEvent.click(screen.getByText(disclosure));
      });
    }
    await user.click(screen.getByRole("button", { name: action }));

    expect(openSettings).toHaveBeenCalledTimes(1);
    if (fromPicker) {
      expect(close).not.toHaveBeenCalled();
      expect(screen.queryByRole("button", { name: "Test connection" })).toBeNull();
    }
  },
);

test("resolved setup auth modes override public defaults rather than forcing a vendor key", async () => {
  const overridden = provider("anthropic", "Anthropic", ["apiKey"], {
    authModes: ["oauth"],
    auth: "oauth-openai-codex",
  });
  const { user } = setup({ instances: [], availableProviders: [overridden] });
  await choose(user);
  expect(screen.queryByLabelText("API key")).toBeNull();
  expect(screen.getByRole("button", { name: "Sign in" })).toBeTruthy();
  expect(screen.queryByRole("link", { name: "Get an API key" })).toBeNull();
});

test("cancelling the Copilot device dialog keeps the connection draft", async () => {
  const copilot = copilotProvider();
  const { user, client } = setup({ instances: [], availableProviders: [copilot] });
  await choose(user, "GitHub Copilot");
  client.on("evener/auth/device/start", () => ({
    provider: "github-copilot",
    flowId: "device",
    userCode: "CODE",
    verificationUrl: "https://github.com/login/device",
    intervalSeconds: 5,
  }));
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  await user.click(screen.getByRole("button", { name: "Cancel" }));

  expect(await screen.findByRole("dialog", { name: "GitHub Copilot" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Sign in" })).toBeTruthy();
  expect(authTestCalls(client)).toHaveLength(0);
});

test("the popular Copilot card offers GitHub sign-in with no API-key action and runs the ordinary model-list check", async () => {
  const { user, client, connected } = setup({ instances: [], availableProviders: [copilotProvider()] });
  const popular = (await screen.findAllByRole("list", { name: "Providers" }))[0]!;
  const choice = await within(popular).findByRole("button", { name: "GitHub Copilot" });
  expect(choice.getAttribute("data-auth-modes")).toBe("oauth");
  await user.click(choice);
  const card = await screen.findByRole("dialog", { name: "GitHub Copilot" });
  expect(card.querySelector('input[type="password"]')).toBeNull();
  expect(screen.queryByLabelText("API key")).toBeNull();
  await screen.findByText("https://github-copilot.example/v1");

  scriptCopilotDevice(client);
  client.on("evener/instance/list", () => structuredClone(copilotListing()));
  scriptAuthTestSuccess(client);

  vi.useFakeTimers();
  await act(async () => {
    fireEvent.click(within(card).getByRole("button", { name: "Sign in" }));
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1000);
  });
  vi.useRealTimers();

  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("github-copilot"));
  expect(authTestCalls(client)).toEqual([
    {
      method: "evener/auth/test",
      params: { provider: "github-copilot", expectedEndpointFingerprint: "fp-github-copilot" },
    },
  ]);
});

test.each(["unsupported", "no_usable_models"] as const)(
  "a %s Copilot model roster blocks setup completion",
  async (status) => {
    const { user, client, connected } = setup({ instances: [], availableProviders: [copilotProvider()] });
    await openPopularCopilot(user);
    scriptCopilotDevice(client);
    client.on("evener/instance/list", () => structuredClone(copilotListing()));
    client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status, message: "raw-provider-secret" }));

    vi.useFakeTimers();
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    vi.useRealTimers();

    await waitFor(() => {
      expect(authTestCalls(client)).toHaveLength(1);
      expect(document.querySelector(`[role="status"][data-state="${status}"]`)).not.toBeNull();
    });
    expect(document.querySelector('[data-action="continue-unverified"]')).toBeNull();
    expect(connected).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(document.querySelector('[role="status"][data-state="success"]')).toBeNull();
    expect(document.querySelector('[data-retry="scheduled"]')).toBeNull();
    expect(document.body.textContent).not.toContain("raw-provider-secret");
    if (status === "unsupported") {
      expect(document.querySelector('button[type="submit"][form="provider-connection-form"]')).toBeNull();
    }
  },
);

test("provider choices expose resolved authentication capabilities and select that exact provider", async () => {
  const overridden = provider("anthropic", "Anthropic", ["apiKey"], {
    authModes: ["oauth"],
    auth: "oauth-openai-codex",
  });
  const apiKey = provider("openai", "OpenAI", ["apiKey"]);
  const { user } = setup({ instances: [], availableProviders: [overridden, apiKey] });

  await waitFor(() => expect(document.querySelector('[data-auth-modes="oauth"]')).not.toBeNull());
  const oauthChoice = document.querySelector('[data-auth-modes="oauth"]');
  expect(oauthChoice?.textContent).not.toBe("");
  await user.click(oauthChoice as HTMLElement);

  expect(screen.getByRole("dialog", { name: "Anthropic" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Sign in" })).toBeTruthy();
  expect(screen.queryByLabelText("API key")).toBeNull();
});

test("provider authentication capabilities describe the choice without changing its accessible name", async () => {
  setup({ instances: [], availableProviders: [provider("anthropic", "Anthropic", ["apiKey"])] });

  const choice = await screen.findByRole("button", { name: "Anthropic" });
  const descriptionId = choice.getAttribute("aria-describedby");
  expect(descriptionId).not.toBeNull();
  const description = document.getElementById(descriptionId as string);
  expect(description).not.toBeNull();
  expect(description?.textContent).not.toBe("");
  expect(description?.getAttribute("aria-hidden")).toBeNull();
});

test("a no-auth endpoint never asks for a key", async () => {
  const noAuth = provider("no-auth", "Team endpoint", ["none"], { auth: "none", credentialRequired: false });
  const { user, client, connected } = setup({ instances: [], availableProviders: [noAuth] });
  await choose(user, "Team endpoint");
  expect(screen.queryByLabelText("API key")).toBeNull();
  client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status: "unsupported", message: "" }));
  await user.click(screen.getByRole("button", { name: "Test connection" }));
  await user.click(await screen.findByRole("button", { name: "Continue without verification" }));
  expect(connected).toHaveBeenCalledWith("no-auth");
});

test("a retry with the client gone reports no unhandled rejection", async () => {
  const { user, client } = setup();
  client.on("evener/instance/list", () => {
    throw new Error("list denied");
  });
  await act(async () => {
    await credentialsStore.getState().fetch();
  });
  const retry = await screen.findByRole("button", { name: "Retry" });

  await act(async () => {
    connectionStore.setState({ client: null });
  });
  await user.click(retry);
  expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
});

test("discovers a public provider without launch-ready instances and asks only for its masked key", async () => {
  const { user } = setup();
  await user.click(await screen.findByRole("button", { name: "Anthropic" }));
  const key = screen.getByLabelText("API key") as HTMLInputElement;
  expect(key.type).toBe("password");
  expect(key.required).toBe(true);
  expect(document.querySelectorAll("input[required]")).toHaveLength(1);
  expect(screen.getByRole("link", { name: /Get.*API key/ }).getAttribute("href")).toBe(
    "https://console.anthropic.com/settings/keys",
  );
  expect(screen.getByTestId("billing-note")).toBeTruthy();
  expect(screen.queryByLabelText("Name")).toBeNull();
  expect(screen.queryByLabelText("Base URL (optional)")).toBeNull();
});

test("show all providers searches the complete catalogue including separate Codex and configured variants", async () => {
  const { user } = setup();
  await user.click(await revealAllProviders());
  const search = screen.getByLabelText("Search providers");
  for (const row of catalogue) {
    await user.clear(search);
    await enterText(user, search, row.id);
    expect(screen.getByRole("button", { name: row.name })).toBeTruthy();
  }
});

test("the catalogue search matches id, display name and help label", async () => {
  const { user } = setup({ instances: [], availableProviders: [provider("google", "Google Generative AI")] });
  await user.click(await revealAllProviders());
  const search = screen.getByLabelText("Search providers");
  for (const query of ["google", "generative", "gemini"]) {
    await user.clear(search);
    await enterText(user, search, query);
    expect(screen.getByRole("button", { name: "Gemini" })).toBeTruthy();
  }
  await user.clear(search);
  await user.type(search, "vertex");
  expect(screen.queryByRole("button", { name: "Gemini" })).toBeNull();
});

test("a cloud choice with no usable setup opens the card's add state", async () => {
  const { user } = setup();
  await user.click(await revealAllProviders());
  await user.click(screen.getByRole("button", { name: "Azure" }));
  expect(screen.getByRole("dialog", { name: "New connection" })).toBeTruthy();
  expect(screen.getByLabelText("Name")).toHaveProperty("value", "azure");
  expect(screen.getByLabelText("Endpoint URL")).toHaveProperty("value", "");
  expect(screen.getByLabelText("API key")).toHaveProperty("type", "password");
  expect(screen.getByRole("button", { name: "Save and test" })).toBeTruthy();
  expect(screen.queryByText("All connection settings")).toBeNull();
});

test("empty required key stays focused and does not mutate", async () => {
  const { user, client } = setup();
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(document.activeElement).toBe(screen.getByLabelText("API key"));
  expect(screen.getByRole("alert").id).toBe(screen.getByLabelText("API key").getAttribute("aria-describedby"));
  expect(client.calls.filter((c) => c.method !== "evener/instance/list")).toEqual([]);
});

test("saves directly to the real public ID then reloads and checks before completing with its name", async () => {
  const { user, client, connected } = setup();
  scriptSave(client);
  await choose(user);
  await enterText(user, screen.getByLabelText("API key"), "fixture-key");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(client.calls.slice(1)).toEqual([
    {
      method: "evener/auth/apiKey/set",
      params: {
        provider: "anthropic",
        value: "fixture-key",
        expectedEndpointFingerprint: "fp-anthropic",
        originClientId: "test-tab",
      },
    },
    { method: "evener/instance/list", params: {} },
    { method: "evener/auth/test", params: { provider: "anthropic", expectedEndpointFingerprint: "fp-anthropic" } },
  ]);
  expect(screen.queryByText("raw-provider-secret")).toBeNull();
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("save failure retains the draft and retry saves once more without a premature check", async () => {
  const { user, client, connected } = setup();
  client.on("evener/auth/apiKey/set", () => {
    throw new Error("secret-failure-body");
  });
  await choose(user);
  await enterText(user, screen.getByLabelText("API key"), "fixture-key");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(await screen.findByRole("alert")).toBe(document.activeElement);
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "fixture-key");
  expect(screen.queryByText(/secret-failure-body/)).toBeNull();
  expect(authTestCalls(client)).toHaveLength(0);
  scriptSave(client);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
});

test.each(["auth_rejected", "endpoint_failure", "configuration_failure", "unsupported", "no_usable_models"])(
  "%s keeps the saved connection and retries only the check",
  async (status) => {
    const { user, client, connected } = setup();
    scriptSave(client);
    client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status, message: "secret-response" }));
    await choose(user);
    await enterText(user, screen.getByLabelText("API key"), "fixture-key");
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.queryByText(/secret-response/)).toBeNull();
    expect(screen.getByTestId("credential-saved")).toBeTruthy();
    expect(screen.queryByLabelText("API key")).toBeNull();
    const bypass = document.querySelector<HTMLButtonElement>('[data-action="continue-unverified"]');
    if (status === "unsupported") {
      if (!bypass) throw new Error("missing unverified completion action");
      await user.click(bypass);
      expect(connected).toHaveBeenCalledWith("anthropic");
      return;
    }
    expect(bypass).toBeNull();
    scriptAuthTestSuccess(client);
    await user.click(screen.getByRole("button", { name: "Test again" }));
    await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
    expect(apiKeySetCalls(client)).toHaveLength(1);
  },
);

test("a check shows one progress state instead of sign-in plus a competing check action", async () => {
  const { user, client } = setup();
  await choose(user, "OpenAI Codex");
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await user.click(screen.getByRole("button", { name: "Test connection" }));
  expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);
  await act(async () => {
    pending.resolve({ provider: "openai-codex", status: "endpoint_failure", message: "" });
    await pending.promise;
  });
  expect(await screen.findByRole("button", { name: "Test again" })).toHaveProperty("disabled", false);
});

test("saved access survives a failed check and dismissal, then reopens without another save", async () => {
  const first = setup();
  scriptSave(first.client);
  first.client.on("evener/auth/test", ({ provider: id }) => ({
    provider: id,
    status: "auth_rejected",
    message: "private",
  }));
  await choose(first.user);
  await enterText(first.user, screen.getByLabelText("API key"), "fixture-key");
  await first.user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(await alertReason()).toBe("check-failed");
  expect(apiKeySetCalls(first.client)).toHaveLength(1);

  await first.user.click(screen.getByRole("button", { name: /^Close, access stays saved$/i }));
  expect(first.close).toHaveBeenCalledTimes(1);
  first.unmount();

  scriptAuthTestSuccess(first.client);
  const connected = vi.fn();
  const reopened = render(<Owner onClose={() => {}} onConnected={connected} onOpenSettings={() => {}} />);
  const user = userEvent.setup();
  await choose(user);
  expect(screen.getByTestId("credential-saved")).toBeTruthy();
  expect(screen.queryByLabelText("API key")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(apiKeySetCalls(first.client)).toHaveLength(1);
  reopened.unmount();
});

test.each([
  { scenario: "without a write", attemptSave: false, expectedWrites: 0 },
  { scenario: "after a failed replacement write", attemptSave: true, expectedWrites: 1 },
] as const)(
  "dismissing a stored-access replacement $scenario keeps the original access and truthful dismissal",
  async ({ attemptSave, expectedWrites }) => {
    const { user, client, close } = setup(savedList());
    if (attemptSave) {
      client.on("evener/auth/apiKey/set", () => {
        throw new Error("replacement refused");
      });
    }
    await choose(user);
    await user.click(screen.getByRole("button", { name: "Replace" }));
    await enterText(user, screen.getByLabelText("API key"), "replacement-draft");
    if (attemptSave) {
      await user.click(screen.getByRole("button", { name: "Save and test" }));
      expect(await alertReason()).toBe("save-failed");
    }

    await user.click(screen.getByRole("button", { name: /^Close, access stays saved$/i }));

    expect(close).toHaveBeenCalledTimes(1);
    expect(apiKeySetCalls(client)).toHaveLength(expectedWrites);
  },
);

test("failed refresh is not proof of fresh access and does not check stale metadata", async () => {
  const { user, client, connected } = setup();
  await choose(user);
  client.on("evener/auth/apiKey/set", () => {
    client.on("evener/instance/list", () => {
      throw new Error("refresh-secret");
    });
    return saved;
  });
  await enterText(user, screen.getByLabelText("API key"), "fixture-key");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(authTestCalls(client)).toHaveLength(0);
  scriptSave(client);
  client.on("evener/instance/list", () => savedList());
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(apiKeySetCalls(client)).toHaveLength(1);
});

test("optional local access checks the host without clearing or requiring a key", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Local endpoint");
  expect(screen.getByLabelText("API key")).toHaveProperty("required", false);
  expect(screen.getByText("http://localhost:8080/v1")).toBeTruthy();
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Test connection" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("ollama"));
  expect(client.calls.filter((c) => c.method.includes("/set") || c.method.includes("/clear"))).toEqual([]);
});

test("ADC JSON is masked and sent to the JSON route, not API-key auth", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Google Vertex");
  const input = screen.getByLabelText("Credential JSON");
  expect(input).toHaveProperty("type", "password");
  client.on("evener/auth/credentialJson/set", () => {
    client.on("evener/instance/list", () => savedList("google-vertex"));
    return { ...saved, provider: "google-vertex" };
  });
  scriptAuthTestSuccess(client);
  await user.click(input);
  await user.paste('{"type":"service_account"}');
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("google-vertex"));
  expect(client.calls.find((c) => c.method === "evener/auth/credentialJson/set")?.params).toEqual({
    provider: "google-vertex",
    value: '{"type":"service_account"}',
    expectedEndpointFingerprint: "fp-google-vertex",
    originClientId: "test-tab",
  });
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

test.each([false, true])("Codex preserves the existing OAuth route (redirect=%s)", async (fallback) => {
  const { user, client } = setup();
  await choose(user, "OpenAI Codex");
  expect(screen.queryByLabelText("API key")).toBeNull();
  client.on("evener/auth/device/start", () => ({
    provider: "openai-codex",
    fallback,
    flowId: "device-flow",
    userCode: "ABCD-1234",
    verificationUrl: "https://auth.example/device",
    intervalSeconds: 5,
  }));
  client.on("evener/auth/login/start", () => ({
    provider: "openai-codex",
    flowId: "redirect-flow",
    url: "https://auth.example/authorize",
  }));
  vi.spyOn(window, "open").mockReturnValue(null);
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  if (fallback) expect(await screen.findByLabelText("Redirect URL")).toBeTruthy();
  else expect(await screen.findByText("ABCD-1234")).toBeTruthy();
  expect(client.calls.find((c) => c.method === "evener/auth/device/start")?.params).toEqual({
    provider: "openai-codex",
  });
});

test.each([
  {
    operation: "check",
    expectedReason: "check-fingerprint-unavailable",
  },
  {
    operation: "save",
    expectedReason: "fingerprint-unavailable",
  },
] as const)(
  "a connection the hub cannot fingerprint refuses the $operation locally",
  async ({ operation, expectedReason }) => {
    const list: InstanceListResponse =
      operation === "check"
        ? {
            instances: [],
            availableProviders: [
              provider("unfingerprinted", "Team endpoint", ["none"], {
                auth: "none",
                credentialRequired: false,
                endpointFingerprint: undefined,
              }),
            ],
          }
        : fingerprintList("");
    const { user, client } = setup(list);
    if (operation === "check") {
      await choose(user, "Team endpoint");
      await user.click(screen.getByRole("button", { name: "Test connection" }));
      expect(await alertReason()).toBe(expectedReason);
      expect(authTestCalls(client)).toHaveLength(0);
    } else {
      await choose(user);
      await enterText(user, screen.getByLabelText("API key"), "sk-ant-unkeyed");
      await user.click(screen.getByRole("button", { name: "Save and test" }));
      expect(apiKeySetCalls(client)).toHaveLength(0);
      expect(client.calls.some((call) => call.method === "evener/auth/credentialJson/set")).toBe(false);
      expect(authTestCalls(client)).toHaveLength(0);
      expect(await alertReason()).toBe(expectedReason);
      expect(screen.getByRole("button", { name: "Save and test" })).toHaveProperty("disabled", false);
    }
  },
);

test("custom endpoints have one URL and return to the provider catalogue", async () => {
  const { user } = setup({
    instances: [],
    availableProviders: [
      { ...catalogue.find((row) => row.id === "openai-compatible")!, vars: { BASE_URL: "OPENAI_COMPATIBLE_BASE_URL" } },
    ],
  });
  await user.click(await screen.findByRole("button", { name: "Custom endpoint" }));
  expect(screen.getByLabelText("Endpoint URL")).toBeTruthy();
  expect(screen.queryByLabelText("OPENAI_COMPATIBLE_BASE_URL")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Change provider" }));
  expect(screen.getByRole("button", { name: "Custom endpoint" })).toBeTruthy();
});

test("empty provider results explain what happened and Escape clears the filter first", async () => {
  const { user, close } = setup();
  await user.click(await revealAllProviders());
  const query = screen.getByLabelText("Search providers");
  await user.type(query, "nonesuch");
  expect(screen.getByRole("status")).toBeTruthy();
  expect(screen.queryByRole("list")).toBeNull();
  await user.keyboard("{Escape}");
  expect(query).toHaveProperty("value", "");
  expect(document.activeElement).toBe(query);
  expect(close).not.toHaveBeenCalled();
  await user.keyboard("{Escape}");
  expect(close).toHaveBeenCalledTimes(1);
});
