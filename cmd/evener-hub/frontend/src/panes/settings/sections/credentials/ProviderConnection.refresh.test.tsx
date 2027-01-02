import type { InstanceEntry, InstanceListResponse } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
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
  enableFakeTimerClock,
  endpointConflictError,
  fingerprintList,
  listCalls,
  openPopularCopilot,
  reasonShown,
  registerProviderConnectionHooks,
  requiredSetup,
  saved,
  savedList,
  scriptAuthTestSuccess,
  scriptCopilotDevice,
  scriptSave,
  setup,
} from "./providerConnectionTestUtils";

registerProviderConnectionHooks();

const PENDING_WRITE_CASES = [
  { name: "API key", provider: "Anthropic", label: "API key", method: "evener/auth/apiKey/set" },
  {
    name: "credential JSON",
    provider: "Google Vertex",
    label: "Credential JSON",
    method: "evener/auth/credentialJson/set",
  },
] as const;

test.each(PENDING_WRITE_CASES)(
  "an unchanged listing read during a pending $name write does not retire its automatic check",
  async ({ provider: providerName, label, method }) => {
    const { user, client, connected } = setup();
    const write = deferred<typeof saved>();
    client.on(method, () => write.promise);
    scriptAuthTestSuccess(client);
    await choose(user, providerName);
    await enterText(user, screen.getByLabelText(label), "fixture-only-key");
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    expect(screen.getByRole("button", { name: "Saving…" })).toHaveProperty("disabled", true);

    const targetId = providerName === "Anthropic" ? "anthropic" : "google-vertex";
    // An ordinary read of the same unchanged destination - its loading
    // transition, then its answer - is not a change this pending write has to
    // be retired for.
    await act(async () => {
      client.on("evener/instance/list", () => savedList(targetId));
      await credentialsStore.getState().fetch();
    });

    await act(async () => {
      write.resolve(saved);
      await write.promise;
    });

    await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith(targetId));
    expect(reasonShown("changed")).toBe(false);
    expect(screen.queryByRole("button", { name: "Use reviewed access and test" })).toBeNull();
    expect(client.calls.filter((call) => call.method === method)).toHaveLength(1);
    expect(authTestCalls(client)).toHaveLength(1);
  },
);

// The store refuses a save or sign-in issued from the previous connection's
// listing (stores/credentials.ts's requireWritableClient): the destination this
// flow anchored on was read by a connection that is gone.
test.each([{ action: "save" }, { action: "sign-in" }] as const)(
  "a $action refused because the held listing belongs to a replaced connection reports the change",
  async ({ action }) => {
    const { user, client } = setup();
    let readsBefore = 0;
    if (action === "save") {
      scriptSave(client);
      await choose(user);
      await enterText(user, screen.getByLabelText("API key"), "fixture-key");
      readsBefore = listCalls(client).length;
    } else {
      client.on("evener/auth/device/start", () => ({
        provider: "openai-codex",
        flowId: "flow",
        userCode: "ABCD",
        verificationUrl: "https://verify",
        intervalSeconds: 5,
        fallback: false,
      }));
      client.on("evener/auth/login/start", () => ({ provider: "openai-codex", flowId: "flow", url: "https://auth" }));
      await choose(user, "OpenAI Codex");
    }

    // The connection is replaced and its own listing has not been applied.
    act(() => credentialsStore.setState({ listingFromPreviousConnection: true }));
    await user.click(screen.getByRole("button", { name: action === "save" ? "Save and test" : "Sign in" }));

    expect(await alertReason()).toBe("connection-replaced");
    if (action === "save") {
      expect(apiKeySetCalls(client)).toHaveLength(0);
      await waitFor(() => expect(screen.getByLabelText("API key")).toHaveProperty("value", ""));
      await waitFor(() => expect(listCalls(client).length).toBeGreaterThan(readsBefore));
      expect(authTestCalls(client)).toHaveLength(0);
    } else {
      expect(
        client.calls.filter(
          (call) => call.method === "evener/auth/device/start" || call.method === "evener/auth/login/start",
        ),
      ).toHaveLength(0);
    }
  },
);

test.each(["save", "refresh", "check"] as const)(
  "changing provider invalidates late %s and isolates the new draft",
  async (phase) => {
    const { user, client, connected } = setup();
    await choose(user);
    const save = deferred<typeof saved>();
    const refresh = deferred<InstanceListResponse>();
    const check = deferred<CheckResponse>();
    client.on("evener/auth/apiKey/set", () => save.promise);
    client.on("evener/auth/test", () => check.promise);
    await enterText(user, screen.getByLabelText("API key"), "old-draft");
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    if (phase !== "save") {
      client.on("evener/instance/list", () => refresh.promise);
      await act(async () => {
        save.resolve(saved);
        await save.promise;
      });
    }
    if (phase === "check")
      await act(async () => {
        refresh.resolve(savedList());
        await refresh.promise;
      });
    await user.click(screen.getByRole("button", { name: "Change provider" }));
    client.on("evener/instance/list", () => ({ instances: [], availableProviders: structuredClone(catalogue) }));
    await act(async () => {
      save.resolve(saved);
      refresh.resolve(savedList());
      check.resolve({ provider: "anthropic", status: "success", message: "" });
      await Promise.all([save.promise, refresh.promise, check.promise]);
    });
    await choose(user, "OpenAI");
    expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
    await enterText(user, screen.getByLabelText("API key"), "new-draft");
    expect(connected).not.toHaveBeenCalled();
    expect(screen.getByLabelText("API key")).toHaveProperty("value", "new-draft");
  },
);

test("cancelling closes the owner and a late check cannot complete", async () => {
  const { user, client, close, connected } = setup();
  scriptSave(client);
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await choose(user);
  await user.type(screen.getByLabelText("API key"), "draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await user.click(screen.getByRole("button", { name: "Close, access stays saved" }));
  expect(close).toHaveBeenCalledTimes(1);
  await act(async () => {
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
  });
  expect(connected).not.toHaveBeenCalled();
  expect(screen.queryByRole("dialog")).toBeNull();
});

// A check is evidence about the one target it named, not about the listing as a
// whole. Neither an empty notification nor another provider's update may
// retract the in-flight check when this target did not move.
test.each([
  { trigger: "an empty notification refresh", otherProvider: false },
  { trigger: "another provider's refresh", otherProvider: true },
] as const)("an unchanged target preserves its pending check during $trigger", async ({ otherProvider }) => {
  const { user, client, connected } = otherProvider
    ? setup(savedList("anthropic", { configRevision: "rev-1" }))
    : setup();
  const pending = deferred<CheckResponse>();
  if (otherProvider) {
    client.on("evener/auth/test", () => pending.promise);
    await choose(user);
    await user.click(screen.getByRole("button", { name: "Test again" }));
  } else {
    scriptSave(client);
    client.on("evener/auth/test", () => pending.promise);
    await choose(user);
    await user.type(screen.getByLabelText("API key"), "draft");
    await user.click(screen.getByRole("button", { name: "Save and test" }));
  }
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);

  vi.useFakeTimers();
  await act(async () => {
    if (otherProvider) {
      const other: InstanceEntry = {
        ...requiredSetup("openai"),
        name: "openai-team",
        implicit: false,
        activeSource: "store",
      };
      const refreshed = savedList("anthropic", { configRevision: "rev-1" });
      refreshed.instances = [...refreshed.instances, other];
      client.on("evener/instance/list", () => structuredClone(refreshed));
      client.emitNotification({ method: "evener/auth/updated", params: { provider: "openai" } });
    } else {
      client.emitNotification({ method: "evener/auth/updated", params: {} });
    }
    await vi.runOnlyPendingTimersAsync();
  });
  vi.useRealTimers();
  if (otherProvider) expect(credentialsStore.getState().instances).toHaveLength(2);
  expect(reasonShown("changed")).toBe(false);

  await act(async () => {
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
  });
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(reasonShown("changed")).toBe(false);
  expect(authTestCalls(client)).toHaveLength(1);
});

// The same refetch that is unrelated when the target stands still is a real
// change when the target's own access identity moves. The check's result was
// taken against the old row and must never confirm the new one.
test.each([
  ["configRevision", { configRevision: "rev-2" }],
  ["query-only endpoint fingerprint", { endpointFingerprint: "fp-moved" }],
])("a foreign target %s change retires a pending check and its late result", async (_label, change) => {
  const { user, client, connected } = setup(savedList("anthropic", { configRevision: "rev-1" }));
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);

  vi.useFakeTimers();
  await act(async () => {
    client.on("evener/instance/list", () => savedList("anthropic", { configRevision: "rev-1", ...change }));
    client.emitNotification({ method: "evener/auth/updated", params: { provider: "openai" } });
    await vi.runOnlyPendingTimersAsync();
  });
  vi.useRealTimers();
  expect(await alertReason()).toBe("changed");

  await act(async () => {
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
  });
  expect(connected).not.toHaveBeenCalled();
  expect(authTestCalls(client)).toHaveLength(1);
});

// A delayed acquisition refresh is self-marked, so it is not a "foreign"
// transition by the store's definition. When it carries a different target
// revision than the one the check anchored on, it is still stale evidence.
test("a self-marked refresh that moves the checked target cannot confirm its old result", async () => {
  const { user, client, connected } = setup(savedList("anthropic", { configRevision: "rev-1" }));
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);

  await act(async () => {
    client.on("evener/instance/list", () => savedList("anthropic", { configRevision: "rev-2" }));
    await credentialsStore.getState().fetchSelf();
  });
  expect(await alertReason()).toBe("changed");

  await act(async () => {
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
  });
  expect(connected).not.toHaveBeenCalled();
});

test("the originating client's own auth-update echo does not invalidate its save and check", async () => {
  const { user, client, connected } = setup();
  scriptSave(client);
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await choose(user);
  await user.type(screen.getByLabelText("API key"), "draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);
  vi.useFakeTimers();
  await act(async () => {
    // The hub BroadcastAlls the originator its own success echo.
    client.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "anthropic", activeSource: "store" },
    });
    await vi.runOnlyPendingTimersAsync();
  });
  vi.useRealTimers();
  await act(async () => {
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
  });
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(reasonShown("changed")).toBe(false);
});

test("the store's own post-save refresh does not prevent exactly-once completion", async () => {
  // The store schedules its own listing refresh the moment the save succeeds
  // (a 250ms debounce). The flow's awaited reconciliation consumes that queued
  // self refresh into its own read, so the timer cannot land later as an
  // unowned change that yanks the success away.
  const { user, client, connected } = setup();
  scriptSave(client);
  await choose(user);
  await user.type(screen.getByLabelText("API key"), "draft");
  vi.stubGlobal("jest", { advanceTimersByTime: vi.advanceTimersByTime });
  enableFakeTimerClock();
  // A plain click: `user` was set up on the real clock, and its delays would
  // wait on a timer nothing advances now.
  fireEvent.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  const reads = listCalls(client).length;
  await act(async () => {
    await vi.advanceTimersByTimeAsync(300);
  });
  expect(listCalls(client).length).toBe(reads);
  expect(credentialsStore.getState().loading).toBe(false);
  expect(connected).toHaveBeenCalledTimes(1);
  expect(reasonShown("changed")).toBe(false);
});

test("the store's own debounced post-save refresh does not invalidate an in-flight check", async () => {
  const { user, client, connected } = setup();
  scriptSave(client);
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await choose(user);
  await user.type(screen.getByLabelText("API key"), "draft");
  enableFakeTimerClock();
  fireEvent.click(screen.getByRole("button", { name: "Save and test" }));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(300);
  });
  vi.useRealTimers();
  await act(async () => {
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
  });
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(reasonShown("changed")).toBe(false);
});

test("a slow save response extends the echo window and still completes exactly once", async () => {
  const { user, client, connected } = setup();
  const save = deferred<typeof saved>();
  client.on("evener/auth/apiKey/set", () => save.promise);
  scriptAuthTestSuccess(client);
  await choose(user);
  await user.type(screen.getByLabelText("API key"), "draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(screen.getByRole("button", { name: "Saving…" })).toHaveProperty("disabled", true);

  vi.useFakeTimers();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2001);
    client.on("evener/instance/list", () => savedList("anthropic"));
    save.resolve(saved);
    await save.promise;
  });
  await act(async () => {
    client.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "anthropic", activeSource: "store" },
    });
    await vi.runOnlyPendingTimersAsync();
  });
  vi.useRealTimers();

  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(reasonShown("changed")).toBe(false);
});

test("a superseding pending refresh cannot authorize a check from discarded metadata", async () => {
  const { user, client } = setup();
  await choose(user);
  const own = deferred<InstanceListResponse>();
  const newer = deferred<InstanceListResponse>();
  client.on("evener/auth/apiKey/set", () => {
    client.on("evener/instance/list", () => own.promise);
    return saved;
  });
  await user.type(screen.getByLabelText("API key"), "draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  client.on("evener/instance/list", () => newer.promise);
  let newerFetch!: Promise<boolean>;
  await act(async () => {
    newerFetch = credentialsStore.getState().fetch();
    own.resolve(savedList());
    await own.promise;
  });
  expect(authTestCalls(client)).toHaveLength(0);
  await act(async () => {
    newer.resolve(savedList("anthropic", { baseUrl: "https://different.example" }));
    await newerFetch;
  });
  client.on("evener/instance/list", () => savedList("anthropic", { baseUrl: "https://different.example" }));
  expect(await screen.findByRole("button", { name: "Use reviewed access and test" })).toBeTruthy();
  expect(authTestCalls(client)).toHaveLength(0);
});

test("reconnect restores initial loading and invalidates late check callbacks", async () => {
  const initial = deferred<InstanceListResponse>();
  const client = new FakeClient("ready");
  client.on("evener/instance/list", () => initial.promise);
  connectionStore.getState().connect(client);
  const connected = vi.fn();
  render(<ProviderConnection onClose={() => {}} onConnected={connected} onOpenSettings={() => {}} />);
  const user = userEvent.setup();
  await act(async () => {
    client.emitStateChange("reconnecting");
    client.on("evener/instance/list", () => ({ instances: [], availableProviders: structuredClone(catalogue) }));
    client.emitReady();
    initial.resolve({ instances: [], availableProviders: [] });
    await initial.promise;
  });
  await choose(user);
  scriptSave(client);
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await user.type(screen.getByLabelText("API key"), "draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await act(async () => {
    client.emitStateChange("reconnecting");
    pending.resolve({ provider: "anthropic", status: "success", message: "" });
    await pending.promise;
    client.emitReady();
  });
  expect(connected).not.toHaveBeenCalled();
  await user.click(screen.getByRole("button", { name: "Replace" }));
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "draft");
});

test.each([{ activeSource: "api_key" }, { baseUrl: "https://changed.example/v1" }])(
  "requires explicit source/destination review after save: %j",
  async (change) => {
    const { user, client, connected } = setup();
    scriptSave(client, savedList("anthropic", change));
    await choose(user);
    await enterText(user, screen.getByLabelText("API key"), "fixture-key");
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    expect(await screen.findByRole("button", { name: "Use reviewed access and test" })).toBeTruthy();
    expect(screen.getByTestId("credential-saved")).toBeTruthy();
    expect(authTestCalls(client)).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "Use reviewed access and test" }));
    await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  },
);

test("manual retry after accepting reviewed access keeps the accepted source", async () => {
  const endpoint = requiredSetup("ollama");
  const environmentRow: InstanceEntry = {
    ...endpoint,
    activeSource: "env:OLLAMA_API_KEY",
    hasStoredFile: false,
  };
  const { user, client, connected } = setup({ instances: [environmentRow], availableProviders: catalogue });
  await choose(user, "Local endpoint");
  const storedRow: InstanceEntry = { ...environmentRow, activeSource: "store", hasStoredFile: true };
  client.on("evener/instance/list", () => ({
    instances: [structuredClone(storedRow)],
    availableProviders: catalogue,
  }));
  let probes = 0;
  client.on("evener/auth/test", ({ provider: id }) => {
    probes += 1;
    return { provider: id, status: probes === 1 ? "endpoint_failure" : "success", message: "" };
  });
  await user.click(screen.getByRole("button", { name: "Test connection" }));
  await user.click(await screen.findByRole("button", { name: "Use reviewed access and test" }));
  expect(await alertReason()).toBe("check-failed");
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("ollama"));
  expect(screen.queryByTestId("access-review")).toBeNull();
  expect(probes).toBe(2);
  expect(client.calls.filter((call) => call.method.includes("/set") || call.method.includes("/clear"))).toEqual([]);
});

test("a query-only endpoint change still requires review before the check", async () => {
  const { user, client } = setup(fingerprintList("fp-2024"));
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "sk-ant-draft");
  scriptSave(client, fingerprintList("fp-2025", "store"));

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  const review = await screen.findByTestId("access-review");
  const destinations = [...review.querySelectorAll("[data-destination]")].map((line) => [
    line.getAttribute("data-destination"),
    line.textContent?.includes("https://anthropic.example/v1"),
  ]);
  expect(destinations).toEqual([
    ["previous", true],
    ["current", true],
  ]);
});

test.each([
  { kind: "protocol change" },
  { kind: "active-source mismatch" },
  { kind: "fingerprint-only change" },
] as const)("access review surfaces $kind under an unchanged URL", async ({ kind }) => {
  const initial =
    kind === "protocol change"
      ? savedList("anthropic", { activeSource: "none", hasStoredFile: false, protocol: "openai-chat" })
      : kind === "fingerprint-only change"
        ? fingerprintList("fp-2024")
        : undefined;
  const next =
    kind === "protocol change"
      ? savedList("anthropic", { protocol: "openai-responses" })
      : kind === "active-source mismatch"
        ? savedList("anthropic", { activeSource: "api_key" })
        : fingerprintList("fp-2025", "store");

  const { user, client } = setup(initial);
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "sk-ant-draft");
  scriptSave(client, next);
  await user.click(screen.getByRole("button", { name: "Save and test" }));

  const review = await screen.findByTestId("access-review");
  if (kind === "protocol change") {
    expect(review.querySelectorAll("dt")).toHaveLength(2);
    expect(review.querySelector('[data-review-detail="hidden-endpoint"]')).toBeNull();
    expect(review.querySelector('[data-destination="previous"] [data-review-field="protocol"]')?.textContent).toContain(
      "openai-chat",
    );
    expect(review.querySelector('[data-destination="current"] [data-review-field="protocol"]')?.textContent).toContain(
      "openai-responses",
    );
  } else if (kind === "active-source mismatch") {
    const prevSource = review.querySelector('[data-destination="previous"] [data-review-field="activeSource"]');
    const currSource = review.querySelector('[data-destination="current"] [data-review-field="activeSource"]');
    expect(prevSource?.textContent?.trim()).toBeTruthy();
    expect(currSource?.textContent?.trim()).toBeTruthy();
    expect(prevSource?.textContent).not.toBe(currSource?.textContent);
  } else {
    expect(review.querySelector('[data-review-detail="hidden-endpoint"]')?.textContent?.trim()).toBeTruthy();
  }
});

test("waiting for review hides Sign in and the redundant footer test button until review is accepted or endpoint is edited", async () => {
  const { user, client, connected } = setup({ instances: [], availableProviders: [copilotProvider()] });
  await openPopularCopilot(user);
  scriptCopilotDevice(client);
  client.on("evener/instance/list", () => structuredClone(copilotListing({ protocol: "openai-responses" })));
  scriptAuthTestSuccess(client);

  vi.useFakeTimers();
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1000);
  });
  vi.useRealTimers();

  const review = await screen.findByTestId("access-review");
  expect(within(review).getByRole("button", { name: "Use reviewed access and test" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
  expect(document.querySelector('button[type="submit"][form="provider-connection-form"]')).toBeNull();

  await user.click(screen.getByRole("button", { name: "Edit" }));
  expect(document.querySelector('button[type="submit"][form="provider-connection-form"]')).not.toBeNull();
  await user.click(screen.getByRole("button", { name: "Cancel edit" }));
  expect(document.querySelector('button[type="submit"][form="provider-connection-form"]')).toBeNull();

  await user.click(within(review).getByRole("button", { name: "Use reviewed access and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("github-copilot"));
});

test("a credential draft is not saved to a destination that changed since it was typed", async () => {
  const { user, client } = setup(fingerprintList("fp-2024"));
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "sk-ant-draft");
  client.on("evener/instance/list", () => structuredClone(fingerprintList("fp-2025")));
  await act(async () => {
    await credentialsStore.getState().fetch();
  });

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  expect(apiKeySetCalls(client)).toHaveLength(0);
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
  expect(await alertReason()).toBe("endpoint-changed");
});

test("the hub's endpoint refusal re-anchors the flow instead of saving to the moved destination", async () => {
  const { user, client } = setup(fingerprintList("fp-2024"));
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "sk-ant-draft");
  client.on("evener/auth/apiKey/set", () => {
    throw endpointConflictError("anthropic");
  });
  client.on("evener/instance/list", () => structuredClone(fingerprintList("fp-2025")));
  const before = credentialsStore.getState().selfRefresh;

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  const setCall = apiKeySetCalls(client)[0];
  expect(setCall?.params).toMatchObject({ provider: "anthropic", expectedEndpointFingerprint: "fp-2024" });
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
  expect(await alertReason()).toBe("endpoint-changed");
  expect(credentialsStore.getState().selfRefresh).toBeGreaterThan(before);
  expect(await screen.findByRole("button", { name: "Save and test" })).toHaveProperty("disabled", false);
});

test("a refused assertion is reported as a changed connection, not an endpoint failure", async () => {
  const { user, client } = setup(fingerprintList("fp-reviewed"));
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "sk-ant-draft");
  scriptSave(client, savedList("anthropic", { endpointFingerprint: "fp-reviewed" }));
  client.on("evener/auth/test", () => {
    throw endpointConflictError("anthropic");
  });

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  expect(await alertReason()).toBe("endpoint-changed");
  expect(reasonShown("check-failed")).toBe(false);
});
