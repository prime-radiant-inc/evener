import type { InstanceListResponse } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { connectionStore } from "../../../../stores/connection";
import { credentialsStore } from "../../../../stores/credentials";
import { enterText } from "../../../../textEntryTestUtils";
import {
  alertReason,
  apiKeySetCalls,
  authTestCalls,
  type CheckResponse,
  catalogue,
  choose,
  clickOAuthSignIn,
  credentialConflictError,
  deferred,
  enableFakeTimerClock,
  finishRedirectSignIn,
  listCalls,
  provider,
  reasonShown,
  registerProviderConnectionHooks,
  saved,
  savedList,
  scriptAuthTestSuccess,
  scriptOAuthFlow,
  setup,
  startHeldCheck,
} from "./providerConnectionTestUtils";

registerProviderConnectionHooks();

test.each(["device", "redirect"] as const)(
  "%s authorization survives its own delayed listing refresh and proceeds to a real check",
  async (flow) => {
    const { user, client, connected } = setup();
    await choose(user, "OpenAI Codex");
    scriptOAuthFlow(client, flow);
    scriptAuthTestSuccess(client);
    const pending = deferred<InstanceListResponse>();
    if (flow === "device") {
      vi.useFakeTimers();
      await clickOAuthSignIn(user, flow);
      client.on("evener/instance/list", () => pending.promise);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });
      client.on("evener/instance/list", () =>
        savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true }),
      );
      await act(async () => {
        pending.resolve(savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true }));
        await pending.promise;
      });
      vi.useRealTimers();
    } else {
      let reads = 0;
      client.on("evener/instance/list", () => {
        reads += 1;
        return reads === 1
          ? pending.promise
          : savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true, configRevision: "rev-oauth" });
      });
      await clickOAuthSignIn(user, flow);
      await finishRedirectSignIn(user);
      expect(reads).toBe(1);
      await act(async () => {
        pending.resolve(
          savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true, configRevision: "rev-oauth" }),
        );
        await pending.promise;
      });
    }

    await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("openai-codex"));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(authTestCalls(client)).toEqual([
      {
        method: "evener/auth/test",
        params: { provider: "openai-codex", expectedEndpointFingerprint: "fp-openai-codex" },
      },
    ]);
  },
);

test.each([
  { flow: "device", completedCall: "evener/auth/device/start" },
  { flow: "redirect", completedCall: "evener/auth/login/complete" },
] as const)(
  "$flow authorization interrupted by reconnect still completes automatically",
  async ({ flow, completedCall }) => {
    const { user, client, connected } = setup();
    await choose(user, "OpenAI Codex");
    scriptOAuthFlow(client, flow);
    scriptAuthTestSuccess(client);
    const held = deferred<InstanceListResponse>();
    if (flow === "device") {
      vi.useFakeTimers();
      await clickOAuthSignIn(user, flow);
      // Hold the child's first post-authorization read: the authorization has
      // already been confirmed when this read is out.
      client.on("evener/instance/list", () => held.promise);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });
    } else {
      await clickOAuthSignIn(user, flow);
      client.on("evener/instance/list", () => held.promise);
      await finishRedirectSignIn(user);
      vi.useFakeTimers();
    }

    // Transport reconnects to the SAME destination, without cancelling.
    await act(async () => {
      client.emitStateChange("reconnecting");
    });
    await act(async () => {
      client.emitStateChange("ready");
    });
    await act(async () => {
      held.resolve(savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true }));
      await held.promise;
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    vi.useRealTimers();

    await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("openai-codex"));
    expect(client.calls.filter((call) => call.method === completedCall)).toHaveLength(1);
    expect(authTestCalls(client)).toHaveLength(1);
    expect(reasonShown("changed")).toBe(false);
    expect(screen.queryByRole("dialog")).toBeNull();
  },
);

test.each([
  { label: "a changed destination invalidates", moveDestination: true },
  { label: "an unchanged listing read keeps", moveDestination: false },
] as const)("$label a pending OAuth start", async ({ moveDestination }) => {
  const { user, client } = setup();
  await choose(user, "OpenAI Codex");
  const pending = deferred<{
    provider: string;
    flowId: string;
    userCode: string;
    verificationUrl: string;
    intervalSeconds: number;
    fallback: boolean;
  }>();
  client.on("evener/auth/device/start", () => pending.promise);
  client.on("evener/auth/login/start", () => ({
    provider: "openai-codex",
    flowId: moveDestination ? "old" : "kept",
    url: moveDestination ? "https://auth.example/old" : "https://auth.example/kept",
  }));
  const opened = moveDestination ? vi.spyOn(window, "open").mockReturnValue(null) : null;
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  await act(async () => {
    if (moveDestination) {
      client.on("evener/instance/list", () => ({
        instances: [],
        availableProviders: catalogue.map((candidate) =>
          candidate.id === "openai-codex"
            ? provider("openai-codex", "OpenAI Codex", ["oauth"], {
                endpointFingerprint: "fp-moved",
                baseUrl: "https://moved.example/v1",
              })
            : candidate,
        ),
      }));
    }
    await credentialsStore.getState().fetch();
    pending.resolve({
      provider: "openai-codex",
      flowId: moveDestination ? "old" : "kept",
      userCode: moveDestination ? "old" : "kept",
      verificationUrl: "https://auth.example",
      intervalSeconds: 5,
      fallback: true,
    });
    await pending.promise;
  });
  if (moveDestination) {
    expect(opened).not.toHaveBeenCalled();
    expect(screen.queryByLabelText("Redirect URL")).toBeNull();
  } else {
    expect(client.calls.filter((call) => call.method === "evener/auth/login/start")).toHaveLength(1);
    expect(screen.getByLabelText("Redirect URL")).toBeTruthy();
    expect(reasonShown("changed")).toBe(false);
  }
});

test("a temporary endpoint failure retries on the paced schedule and completes once after one write", async () => {
  const { client, connected, settleCheck } = await startHeldCheck();
  let attempts = 1;
  await settleCheck("endpoint_failure");
  expect(attempts).toBe(1);
  expect(connected).not.toHaveBeenCalled();
  // Saved access plus a scheduled automatic retry is said out loud, so a
  // transient failure does not read as a terminal rejection.
  const scheduledNotice = document.querySelector<HTMLElement>('[data-retry="scheduled"]');
  expect(scheduledNotice).not.toBeNull();
  expect(scheduledNotice?.getAttribute("role")).toBe("status");
  expect(scheduledNotice?.textContent?.trim()).not.toBe("");

  // First retry is one second after the failed check, the next two seconds.
  client.on("evener/auth/test", ({ provider: id }) => {
    attempts += 1;
    return { provider: id, status: attempts === 2 ? "endpoint_failure" : "success", message: "" };
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(999);
  });
  expect(attempts).toBe(1);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(attempts).toBe(2);
  expect(connected).not.toHaveBeenCalled();
  expect(document.querySelector('[data-retry="scheduled"]')).toBeTruthy();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1999);
  });
  expect(attempts).toBe(2);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1);
  });
  expect(attempts).toBe(3);
  expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
  expect(apiKeySetCalls(client)).toHaveLength(1);
  expect(client.calls.filter((call) => call.method === "thread/start")).toHaveLength(0);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
});

// The hub refuses a probe result that a credential write superseded while the
// check ran (appwire.Conflict with evenerErrorInfo "conflict"). This is not an
// endpoint failure: the saved access is retained, the dialog stays open, and
// the paced retry rereads the listing and checks the replacement without
// saving it again.
test.each([
  { outcome: "fresh success", retryStatus: "success" },
  { outcome: "the replacement's own rejection", retryStatus: "auth_rejected" },
] as const)("a superseded credential check keeps saved access and retries to $outcome", async ({ retryStatus }) => {
  let probes = 0;
  const { client, close, connected, check } = await startHeldCheck({
    onProbe: () => {
      probes += 1;
    },
  });
  await act(async () => {
    check.reject(credentialConflictError());
    await check.promise.catch(() => {});
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(reasonShown("access-changed")).toBe(true);
  expect(connected).not.toHaveBeenCalled();
  expect(screen.getByTestId("credential-saved")).toBeTruthy();
  if (retryStatus === "success") {
    expect(close).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(screen.getByRole("button", { name: /^Close, access stays saved$/ })).toBeTruthy();
    expect(apiKeySetCalls(client)).toHaveLength(1);
  }

  const readsBeforeRetry = listCalls(client).length;
  client.on("evener/auth/test", ({ provider: id }) => {
    probes += 1;
    return { provider: id, status: retryStatus, message: "" };
  });
  if (retryStatus === "success") {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(999);
    });
    expect(probes).toBe(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
    expect(listCalls(client).length).toBeGreaterThan(readsBeforeRetry);
  } else {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(reasonShown("check-failed")).toBe(true);
    expect(connected).not.toHaveBeenCalled();
    // The replacement's rejection is a terminal answer about that credential,
    // so no further retry is pending and the saved access remains.
    expect(document.querySelector('[data-retry="scheduled"]')).toBeNull();
    expect(screen.getByTestId("credential-saved")).toBeTruthy();
  }
  expect(probes).toBe(2);
  // Recovery tested the replacement; it did not save it again.
  expect(apiKeySetCalls(client)).toHaveLength(1);
});

// A credential-header selector edit can leave the public revision equal while
// replacing the key the check sent. The server refuses that superseded
// probe too, and the refreshed row that carries the change must retire the old
// attempt: the connector may not send another check to the replacement before
// the person reviews it, and it must not treat the refusal as a fresh save.
test("a refreshed same-revision credential-header row waits for review instead of checking the replacement", async () => {
  const { user, client, connected } = setup(
    savedList("anthropic", {
      configRevision: "rev-hdr",
      credentialHeader: "Authorization=Bearer $KEY_A",
    }),
  );
  const pending = deferred<CheckResponse>();
  client.on("evener/auth/test", () => pending.promise);
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);

  vi.useFakeTimers();
  await act(async () => {
    client.on("evener/instance/list", () =>
      savedList("anthropic", {
        configRevision: "rev-hdr",
        credentialHeader: "Authorization=Bearer $KEY_B",
      }),
    );
    client.emitNotification({ method: "evener/auth/updated", params: { provider: "anthropic" } });
    await vi.runOnlyPendingTimersAsync();
  });
  vi.useRealTimers();
  expect(await alertReason()).toBe("changed");

  // The hub's refusal of the old attempt must not revive completion or start a
  // check against the changed access.
  await act(async () => {
    pending.reject(credentialConflictError());
    await pending.promise.catch(() => {});
  });
  expect(connected).not.toHaveBeenCalled();
  expect(authTestCalls(client)).toHaveLength(1);
  expect(apiKeySetCalls(client)).toHaveLength(0);

  // The replacement is checked only through the existing review action.
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  expect(await screen.findByTestId("access-review")).toBeTruthy();
  expect(authTestCalls(client)).toHaveLength(1);
  await user.click(screen.getByRole("button", { name: "Use reviewed access and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

// The other order: the hub's generic Conflict reaches the connector while the
// row on screen is still the old access. The paced retry then performs the real
// store refresh, and that refresh discovers the changed credential header
// under the same public revision. The connector must stop at review rather than
// check the replacement, and recovery happens only after the review action.
test("a superseded check whose retry discovers changed credential-header access waits for review", async () => {
  const { user, client, connected } = setup(
    savedList("anthropic", {
      configRevision: "rev-hdr",
      credentialHeader: "Authorization=Bearer $KEY_A",
    }),
  );
  const first = deferred<CheckResponse>();
  let probes = 0;
  client.on("evener/auth/test", () => {
    probes += 1;
    return first.promise;
  });
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await screen.findByRole("button", { name: "Testing…" });

  enableFakeTimerClock();
  await act(async () => {
    first.reject(credentialConflictError());
    await first.promise.catch(() => {});
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(reasonShown("access-changed")).toBe(true);
  expect(connected).not.toHaveBeenCalled();
  expect(probes).toBe(1);

  // The scheduled retry's own read carries the replacement access.
  client.on("evener/instance/list", () =>
    savedList("anthropic", {
      configRevision: "rev-hdr",
      credentialHeader: "Authorization=Bearer $KEY_B",
    }),
  );
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1000);
  });
  vi.useRealTimers();
  expect(await screen.findByTestId("access-review")).toBeTruthy();
  expect(probes).toBe(1);
  expect(connected).not.toHaveBeenCalled();
  expect(apiKeySetCalls(client)).toHaveLength(0);

  client.on("evener/auth/test", ({ provider: id }) => {
    probes += 1;
    return { provider: id, status: "success", message: "" };
  });
  await user.click(screen.getByRole("button", { name: "Use reviewed access and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(probes).toBe(2);
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

test("saved OAuth access awaiting an automatic retry does not invite another sign-in", async () => {
  const { user, client } = setup(savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true }));
  client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status: "endpoint_failure", message: "" }));
  await choose(user, "OpenAI Codex");
  expect(screen.getByRole("button", { name: "Sign in" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Test again" }));

  await waitFor(() => expect(reasonShown("check-failed")).toBe(true));
  const scheduledNotice = document.querySelector<HTMLElement>('[data-retry="scheduled"]');
  expect(scheduledNotice).not.toBeNull();
  expect(scheduledNotice?.getAttribute("role")).toBe("status");
  expect(scheduledNotice?.textContent?.trim()).not.toBe("");
  // Recovery is already running on stored access: offering a fresh acquisition
  // would invite a needless sign-in.
  expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
  // Manual retry and dismissal are still the person's.
  expect(screen.getByRole("button", { name: "Test again" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Close, access stays saved" })).toBeTruthy();
});

test("a manual retry cancels the scheduled one so checks do not overlap", async () => {
  const { client, connected, settleCheck } = await startHeldCheck();
  await settleCheck("endpoint_failure");

  scriptAuthTestSuccess(client);
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Test again" }));
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
  await act(async () => {
    await vi.advanceTimersByTimeAsync(15000);
  });
  expect(connected).toHaveBeenCalledTimes(1);
});

test.each(["auth_rejected", "missing", "configuration_failure"])("%s stops automatic retry", async (status) => {
  const { client, connected, settleCheck } = await startHeldCheck();
  await settleCheck(status);
  expect(reasonShown("check-failed")).toBe(true);
  const attempts = authTestCalls(client).length;
  expect(attempts).toBe(1);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60000);
  });
  expect(authTestCalls(client)).toHaveLength(attempts);
  expect(connected).not.toHaveBeenCalled();
});

test("unmounting clears the scheduled retry", async () => {
  const mounted = await startHeldCheck();
  await mounted.settleCheck("endpoint_failure");
  const attempts = authTestCalls(mounted.client).length;
  mounted.unmount();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60000);
  });
  expect(authTestCalls(mounted.client)).toHaveLength(attempts);
});

test("a scheduled retry survives reconnect and re-anchors with the recovered client", async () => {
  const { client, connected, settleCheck } = await startHeldCheck();
  await settleCheck("endpoint_failure");
  scriptAuthTestSuccess(client);
  await act(async () => {
    client.emitStateChange("reconnecting");
    await vi.advanceTimersByTimeAsync(1000);
  });
  // The retry came due while the transport was down: it waits rather than
  // spending its attempt on a request that cannot land.
  expect(authTestCalls(client)).toHaveLength(1);
  await act(async () => {
    client.emitReady();
    await vi.advanceTimersByTimeAsync(2000);
  });
  expect(authTestCalls(client)).toHaveLength(2);
  expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
  expect(apiKeySetCalls(client)).toHaveLength(1);
});

test("a retry after the client is replaced re-anchors on the replacement, not the old listing", async () => {
  const { client, connected, settleCheck } = await startHeldCheck();
  await settleCheck("endpoint_failure");

  const replacement = new FakeClient("ready");
  replacement.on("evener/instance/list", () => structuredClone(savedList()));
  scriptAuthTestSuccess(replacement);
  await act(async () => {
    connectionStore.getState().connect(replacement);
  });
  // A same-controller replacement is transport, not credential removal. The
  // saved access stays visible and a manual recovery must only read/check.
  expect(screen.getByRole("button", { name: /^Close, access stays saved$/i })).toBeTruthy();
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Test again" }));
    await vi.advanceTimersByTimeAsync(0);
  });
  expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
  expect(authTestCalls(replacement)).toHaveLength(1);
  expect(apiKeySetCalls(client)).toHaveLength(1);
  await act(async () => {
    await vi.advanceTimersByTimeAsync(15000);
  });
  expect(connected).toHaveBeenCalledTimes(1);
  expect(apiKeySetCalls(replacement)).toHaveLength(0);
  expect(authTestCalls(client)).toHaveLength(1);
  expect(apiKeySetCalls(client)).toHaveLength(1);
});

test.each([
  { phase: "an in-flight check", expectedProbes: 2 },
  { phase: "an in-flight listing read", expectedProbes: 1 },
  { phase: "an automatic retry check", expectedProbes: 3 },
] as const)(
  "a reconnect during $phase schedules a fresh attempt and completes once",
  async ({ phase, expectedProbes }) => {
    if (phase === "an in-flight listing read") {
      const { user, client, connected } = setup();
      client.on("evener/auth/apiKey/set", () => saved);
      scriptAuthTestSuccess(client);
      await choose(user);
      await enterText(user, screen.getByLabelText("API key"), "fixture-key");
      const refresh = deferred<InstanceListResponse>();
      client.on("evener/instance/list", () => refresh.promise);
      await user.click(screen.getByRole("button", { name: "Save and test" }));
      await screen.findByRole("button", { name: "Reading providers…" });
      enableFakeTimerClock();
      await act(async () => {
        client.emitStateChange("reconnecting");
        refresh.resolve(savedList());
        await refresh.promise;
      });
      expect(connected).not.toHaveBeenCalled();
      client.on("evener/instance/list", () => savedList());
      await act(async () => {
        client.emitReady();
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });
      expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
      expect(authTestCalls(client)).toHaveLength(expectedProbes);
      expect(apiKeySetCalls(client)).toHaveLength(1);
      return;
    }

    const { client, connected, check, settleCheck } = await startHeldCheck();
    let held = check;
    if (phase === "an automatic retry check") {
      await settleCheck("endpoint_failure");
      held = deferred<CheckResponse>();
      client.on("evener/auth/test", () => held.promise);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });
      expect(screen.getByRole("button", { name: "Testing…" })).toHaveProperty("disabled", true);
    }
    await act(async () => {
      client.emitStateChange("reconnecting");
      held.resolve({ provider: "anthropic", status: "success", message: "" });
      await held.promise;
    });
    expect(connected).not.toHaveBeenCalled();
    scriptAuthTestSuccess(client);
    await act(async () => {
      client.emitReady();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(authTestCalls(client)).toHaveLength(expectedProbes);
    expect(apiKeySetCalls(client)).toHaveLength(1);
    expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
  },
);

test.each([
  {
    action: "changing provider",
    async perform() {
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "Change provider" }));
      });
      expect(screen.getByRole("button", { name: "Anthropic" })).toBeTruthy();
    },
    checkAfter: true,
  },
  {
    action: "switching to host access",
    async perform() {
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "Replace" }));
      });
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "use this host's access instead" }));
      });
    },
    checkAfter: false,
  },
] as const)("$action retires a scheduled retry", async ({ perform, checkAfter }) => {
  const { client, connected, settleCheck } = await startHeldCheck();
  await settleCheck("endpoint_failure");
  await perform();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60000);
  });
  expect(authTestCalls(client)).toHaveLength(1);
  expect(connected).not.toHaveBeenCalled();
  if (checkAfter) expect(screen.getByRole("button", { name: "Anthropic" })).toBeTruthy();
});

test.each([
  { stage: "probe", reason: "check-failed", expectedProbes: 2 },
  { stage: "listing read", reason: "refresh-failed", expectedProbes: 1 },
] as const)(
  "a failed $stage is retried automatically and completes without another write",
  async ({ stage, reason, expectedProbes }) => {
    if (stage === "probe") {
      const { client, connected, check } = await startHeldCheck();
      await act(async () => {
        check.reject(new Error("probe transport down"));
        await check.promise.catch(() => {});
      });
      expect(reasonShown(reason)).toBe(true);
      expect(connected).not.toHaveBeenCalled();
      scriptAuthTestSuccess(client);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });
      expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
      expect(authTestCalls(client)).toHaveLength(expectedProbes);
      expect(apiKeySetCalls(client)).toHaveLength(1);
      return;
    }

    const { user, client, connected } = setup();
    client.on("evener/auth/apiKey/set", () => saved);
    scriptAuthTestSuccess(client);
    await choose(user);
    await enterText(user, screen.getByLabelText("API key"), "fixture-key");
    const refresh = deferred<InstanceListResponse>();
    client.on("evener/instance/list", () => refresh.promise);
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    await screen.findByRole("button", { name: "Reading providers…" });
    enableFakeTimerClock();
    await act(async () => {
      refresh.reject(new Error("listing transport down"));
      await refresh.promise.catch(() => {});
    });
    expect(reasonShown(reason)).toBe(true);
    expect(connected).not.toHaveBeenCalled();
    client.on("evener/instance/list", () => savedList());
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic");
    expect(authTestCalls(client)).toHaveLength(expectedProbes);
    expect(apiKeySetCalls(client)).toHaveLength(1);
  },
);

test("a newer dialog owns a late result from the previous target", async () => {
  const { user, client, connected, settleCheck } = await startHeldCheck({ fakeTimers: false });
  await user.click(screen.getByRole("button", { name: "Change provider" }));
  client.on("evener/instance/list", () => ({ instances: [], availableProviders: structuredClone(catalogue) }));
  await choose(user, "OpenAI");
  expect(screen.getByRole("dialog", { name: "OpenAI" })).toBeTruthy();
  await settleCheck("success");
  expect(connected).not.toHaveBeenCalled();
  expect(screen.getByRole("dialog", { name: "OpenAI" })).toBeTruthy();
});

test.each(["redirect", "device"] as const)(
  "manual retry after %s sign-in keeps the OAuth source and does not review unchanged access",
  async (flow) => {
    const { user, client, connected } = setup();
    await choose(user, "OpenAI Codex");
    scriptOAuthFlow(client, flow);
    client.on("evener/instance/list", () =>
      savedList("openai-codex", { activeSource: "oauth", hasStoredOAuth: true, configRevision: "rev-oauth" }),
    );
    let probes = 0;
    client.on("evener/auth/test", ({ provider: id }) => {
      probes += 1;
      return { provider: id, status: probes === 1 ? "endpoint_failure" : "success", message: "" };
    });
    if (flow === "device") {
      enableFakeTimerClock();
      await clickOAuthSignIn(user, flow);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000);
      });
      expect(reasonShown("check-failed")).toBe(true);
    } else {
      await clickOAuthSignIn(user, flow);
      await finishRedirectSignIn(user);
      expect(await alertReason()).toBe("check-failed");
    }
    expect(screen.getByRole("button", { name: /^Close, access stays saved$/i })).toBeTruthy();
    if (flow === "device") {
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "Test again" }));
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(connected).toHaveBeenCalledExactlyOnceWith("openai-codex");
    } else {
      await user.click(screen.getByRole("button", { name: "Test again" }));
      await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("openai-codex"));
    }
    expect(screen.queryByTestId("access-review")).toBeNull();
    expect(authTestCalls(client)).toHaveLength(2);
    expect(client.calls.filter((call) => call.method === "evener/auth/device/start")).toHaveLength(1);
  },
);

test("cancelling OAuth drops a late authorization result", async () => {
  const { user, client, connected } = setup();
  await choose(user, "OpenAI Codex");
  client.on("evener/auth/device/start", () => ({
    provider: "openai-codex",
    flowId: "device",
    userCode: "CODE",
    verificationUrl: "https://auth.example",
    intervalSeconds: 1,
  }));
  const late = deferred<{ provider: string; state: string }>();
  client.on("evener/auth/device/poll", () => late.promise);
  enableFakeTimerClock();
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  });
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1000);
  });
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  });
  await act(async () => {
    late.resolve({ provider: "openai-codex", state: "authorized" });
    await late.promise;
    await vi.advanceTimersByTimeAsync(5000);
  });
  expect(authTestCalls(client)).toHaveLength(0);
  expect(connected).not.toHaveBeenCalled();
});
