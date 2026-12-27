import { afterEach, describe, expect, test, vi } from "vitest";
import { CONNECTION_REPLACED_ERROR } from "../../credentialLabels";
import { errorText, friendlyErrorMessage, sessionActionError, WireError } from "../../errors";
import { deferred } from "../../testing/deferred";
import { FakeClient } from "../../testing/fakeClient";
import type {
  AuthStatusResponse,
  InstanceEntry,
  InstanceListResponse,
  InstanceModelDetailResponse,
  InstanceModelEditResponse,
  MethodName,
} from "../../types.gen";
import {
  type CredentialInstancesState,
  type CredentialInstancesStore,
  createCredentialInstancesStore,
  isStaleListingRefusal,
  staleListingHeld,
} from "./instances";
import { foreignListingChange } from "./listing";

const WORK: InstanceEntry = {
  name: "work",
  providerId: "openai-codex",
  protocol: "openai-responses",
  auth: "oauth-openai-codex",
  isDefault: true,
  implicit: false,
  authModes: ["oauth"],
  activeSource: "oauth",
  hasStoredFile: false,
  hasStoredOAuth: true,
  envVar: "",
  storedEmail: "me@example.com",
  credentialRequired: true,
};

const LISTING: InstanceListResponse = {
  instances: [WORK],
  availableProviders: [{ id: "anthropic", protocol: "anthropic", auth: "bearer", implicit: true }],
};

function readyClient(listing: InstanceListResponse = LISTING): FakeClient {
  const fake = new FakeClient("ready");
  fake.on("evener/instance/list", () => listing);
  return fake;
}

function listReads(fake: FakeClient): number {
  return fake.calls.filter((call) => call.method === "evener/instance/list").length;
}

afterEach(() => {
  vi.useRealTimers();
});

describe("two stores share nothing", () => {
  test("a listing read and a connection change in one store leave the other untouched", async () => {
    const first = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const second = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    first.connectionChanged(readyClient(), "ready");

    expect(await first.getState().fetch()).toBe(true);
    expect(first.getState().instances).toEqual([WORK]);
    expect(first.getState().diagnostics).toEqual([]);
    expect(first.getState().userLayer).toBe("");
    expect(first.getState().writesRefused).toBe(false);
    expect(second.getState().instances).toEqual([]);
    await expect(second.getState().fetch()).rejects.toThrow(/no client connected/);

    // Replacing the first store's client marks ITS held listing, not the second's.
    first.connectionChanged(readyClient(), "ready");
    expect(first.getState().listingFromPreviousConnection).toBe(true);
    expect(staleListingHeld(first.getState())).toBe(true);
    expect(second.getState().listingFromPreviousConnection).toBe(false);
  });

  test("a landed write's per-instance bookkeeping is the store's own", async () => {
    const first = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const second = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const firstClient = readyClient();
    firstClient.on("evener/instance/setDefault", () => LISTING);
    const secondClient = readyClient();
    first.connectionChanged(firstClient, "ready");
    second.connectionChanged(secondClient, "ready");
    await first.getState().fetch();
    await second.getState().fetch();

    // A refresh in the second store is out while the FIRST store lands a write
    // on the same instance name: only the first store's count moved, so the
    // second store's refresh still applies.
    const pending = deferred<InstanceListResponse>();
    secondClient.on("evener/instance/refreshModels", () => pending.promise);
    const refresh = second.getState().refreshModels("work");
    await first.getState().setDefault("work");
    pending.resolve({ ...LISTING, instances: [{ ...WORK, models: [{ id: "m1" }] }] });
    await refresh;
    expect(second.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["m1"]);
    expect(first.getState().instances[0]?.models).toBeUndefined();
  });
});

describe("refreshingInstances", () => {
  test("the store publishes a refresh while it is out and clears it when it settles", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const pending = deferred<InstanceListResponse>();
    fake.on("evener/instance/refreshModels", () => pending.promise);
    expect(store.getState().refreshingInstances.has("work")).toBe(false);

    const refresh = store.getState().refreshModels("work");
    expect(store.getState().refreshingInstances.has("work")).toBe(true);

    pending.resolve(LISTING);
    await refresh;
    expect(store.getState().refreshingInstances.has("work")).toBe(false);
  });

  test("a second refresh keeps the instance published until the last settles", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const replies = [deferred<InstanceListResponse>(), deferred<InstanceListResponse>()];
    let nth = 0;
    fake.on("evener/instance/refreshModels", () => replies[nth++]!.promise);

    const firstRefresh = store.getState().refreshModels("work");
    const secondRefresh = store.getState().refreshModels("work");
    replies[0]!.resolve(LISTING);
    await firstRefresh;
    expect(store.getState().refreshingInstances.has("work")).toBe(true);

    replies[1]!.resolve(LISTING);
    await secondRefresh;
    expect(store.getState().refreshingInstances.has("work")).toBe(false);
  });

  test("a replaced connection clears a refresh whose call is still out", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const pending = deferred<InstanceListResponse>();
    fake.on("evener/instance/refreshModels", () => pending.promise);

    const refresh = store.getState().refreshModels("work");
    expect(store.getState().refreshingInstances.has("work")).toBe(true);

    store.connectionChanged(readyClient(), "ready");
    expect(store.getState().refreshingInstances.has("work")).toBe(false);

    pending.resolve(LISTING);
    await refresh;
    expect(store.getState().refreshingInstances.has("work")).toBe(false);
  });

  test("a refresh that rejects clears the instance from the published set", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    fake.on("evener/instance/refreshModels", () => {
      throw new Error("upstream 502");
    });

    await expect(store.getState().refreshModels("work")).rejects.toThrow("upstream 502");
    expect(store.getState().refreshingInstances.has("work")).toBe(false);
  });

  test("a refresh on a replaced connection cannot unpublish a newer refresh's instance", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const oldClient = readyClient();
    store.connectionChanged(oldClient, "ready");
    await store.getState().fetch();
    const oldAnswer = deferred<InstanceListResponse>();
    oldClient.on("evener/instance/refreshModels", () => oldAnswer.promise);
    const oldRefresh = store.getState().refreshModels("work");

    // The connection is replaced while the old refresh is out, and a new
    // refresh for the same instance starts on the replacement client.
    const newClient = readyClient();
    store.connectionChanged(newClient, "ready");
    const newAnswer = deferred<InstanceListResponse>();
    newClient.on("evener/instance/refreshModels", () => newAnswer.promise);
    const newRefresh = store.getState().refreshModels("work");
    expect(store.getState().refreshingInstances.has("work")).toBe(true);

    // The old refresh settles: its bookkeeping generation is gone, so it must
    // not decrement the count the newer refresh put there.
    oldAnswer.resolve(LISTING);
    await oldRefresh;
    expect(store.getState().refreshingInstances.has("work")).toBe(true);

    newAnswer.resolve(LISTING);
    await newRefresh;
    expect(store.getState().refreshingInstances.has("work")).toBe(false);
  });
});

describe("listing reads and writes", () => {
  test("only the most recently started request replaces the listing", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    const oldAnswer = deferred<InstanceListResponse>();
    fake.on("evener/instance/list", () => (listReads(fake) === 1 ? oldAnswer.promise : LISTING));
    store.connectionChanged(fake, "ready");

    const old = store.getState().fetch();
    expect(await store.getState().fetch()).toBe(true);
    oldAnswer.resolve({ instances: [], availableProviders: [] });
    expect(await old).toBe(false);
    expect(store.getState().instances).toEqual([WORK]);
    expect(store.getState().loading).toBe(false);
  });

  test("a failed read lands its message in error and resolves false", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => {
      throw new Error("offline");
    });
    store.connectionChanged(fake, "ready");
    expect(await store.getState().fetch()).toBe(false);
    expect(store.getState().error).toBe(friendlyErrorMessage(new Error("offline")));
    expect(store.getState().loading).toBe(false);

    // A failed read after a successful one leaves the prior rows on screen.
    const populated = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const live = readyClient();
    live.on("evener/instance/list", () => LISTING);
    populated.connectionChanged(live, "ready");
    await populated.getState().fetch();
    live.on("evener/instance/list", () => {
      throw new Error("boom");
    });
    await populated.getState().fetch();
    expect(populated.getState().loading).toBe(false);
    expect(populated.getState().error).toBe(friendlyErrorMessage(new Error("boom")));
    expect(populated.getState().instances).toEqual([WORK]);
  });

  // The error is translated while it still has its type: a hub's own WireError
  // explanation survives, and a client-side failure gets the shared friendly
  // form. A consumer translating the stored text later would see only a string.
  test.each([
    ["a hub-reported WireError", new WireError("providers.toml is being rewritten", -32000)],
    ["a client-side Error", new Error("AppwireClient internal detail")],
  ])("a failed read stores %s in its friendly form", async (_label, err) => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => {
      throw err;
    });
    store.connectionChanged(fake, "ready");
    expect(await store.getState().fetch()).toBe(false);
    expect(store.getState().error).toBe(friendlyErrorMessage(err));
  });

  test("a write applies the listing it answers with and clears the replaced-connection mark", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    const renamed = { ...LISTING, instances: [{ ...WORK, isDefault: false }] };
    fake.on("evener/instance/setDefault", () => renamed);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    expect(await store.getState().setDefault("work")).toBe(true);
    expect(store.getState().instances[0]?.isDefault).toBe(false);
    expect(fake.calls.at(-1)).toEqual({
      method: "evener/instance/setDefault",
      params: { name: "work", originClientId: "tab-1" },
    });
  });

  test("setDisabled applies the returned instance listing", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/setDisabled", () => ({ ...LISTING, instances: [{ ...WORK, disabled: true }] }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    await store.getState().setDisabled({ name: "work", disabled: true });

    expect(store.getState().instances[0]?.disabled).toBe(true);
    expect(fake.calls.at(-1)).toEqual({
      method: "evener/instance/setDisabled",
      params: { name: "work", disabled: true, originClientId: "tab-1" },
    });
  });

  test.each<[string, MethodName, (state: CredentialInstancesState) => Promise<unknown>]>([
    [
      "create",
      "evener/instance/create",
      (s: CredentialInstancesState) => s.create({ name: "work", base: "anthropic" }),
    ],
    ["edit", "evener/instance/edit", (s: CredentialInstancesState) => s.edit({ name: "work", baseUrl: "https://a" })],
    ["remove", "evener/instance/remove", (s: CredentialInstancesState) => s.remove("work")],
    ["setDefault", "evener/instance/setDefault", (s: CredentialInstancesState) => s.setDefault("work")],
    [
      "setDisabled",
      "evener/instance/setDisabled",
      (s: CredentialInstancesState) => s.setDisabled({ name: "work", disabled: true }),
    ],
  ])("a superseded instance %s schedules the core's own reconcile read", async (_label, method, issue) => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    const readAnswer = deferred<InstanceListResponse>();
    fake.on("evener/instance/list", () => (listReads(fake) === 1 ? LISTING : readAnswer.promise));
    const write = deferred<InstanceListResponse>();
    fake.on(method, () => write.promise);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    const issued = issue(store.getState());
    // A read starts after the write and supersedes its answer.
    const read = store.getState().fetch();
    write.resolve(LISTING);
    const verdict = await issued;
    if (typeof verdict === "boolean") expect(verdict).toBe(false);
    const reads = listReads(fake);
    readAnswer.resolve(LISTING);
    await read;
    // The core scheduled the reconcile read itself; no caller had to ask, so a
    // screen that issued the write and then unmounted cannot strand it.
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(reads + 1);
  });

  test("a login completion the hub discarded unchecked wrote nothing, so it schedules no listing read", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/login/complete", () => ({ status: SIGNED_IN, restart: true }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const reads = listReads(fake);

    await store.getState().loginComplete("work", "flow-1", "https://example.test/callback?code=fixture");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(reads);
  });

  test("a write from a replaced connection's listing is refused with the shared words until this connection reads", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    store.connectionChanged(readyClient(), "ready");
    await store.getState().fetch();
    expect(store.getState().listingFromPreviousConnection).toBe(false);

    const restore = deferred<InstanceListResponse>();
    const replacement = new FakeClient("ready");
    replacement.on("evener/instance/list", () => restore.promise);
    replacement.on("evener/instance/setDefault", () => LISTING);
    // The replacement's own restore read is issued by the store and held open.
    store.connectionChanged(replacement, "ready");
    expect(store.getState().listingFromPreviousConnection).toBe(true);

    await expect(store.getState().setDefault("work")).rejects.toThrow(/connection changed/);
    const refusal = await store
      .getState()
      .setDefault("work")
      .then(
        () => undefined,
        (err: unknown) => err as Error,
      );
    expect(isStaleListingRefusal(refusal)).toBe(true);
    expect(refusal?.message).toBe(CONNECTION_REPLACED_ERROR);
    expect(replacement.calls.filter((call) => call.method === "evener/instance/setDefault")).toHaveLength(0);
    expect(store.getState().listingFromPreviousConnection).toBe(true);

    restore.resolve(LISTING);
    await vi.waitFor(() => expect(store.getState().listingFromPreviousConnection).toBe(false));
    expect(await store.getState().setDefault("work")).toBe(true);
  });

  test("a same-client state transition keeps the rows this client's", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/setDefault", () => LISTING);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    store.connectionChanged(fake, "reconnecting");
    expect(store.getState().listingFromPreviousConnection).toBe(false);
    expect(store.getState().instances).toEqual([WORK]);

    // Once the client is ready again the rows are still this client's, so a
    // write from them is issued rather than refused as a replaced
    // connection's - and the reconnect's own read is what the retry lands on.
    store.connectionChanged(fake, "ready");
    await vi.waitFor(() => expect(listReads(fake)).toBe(2));
    await store.getState().setDefault("work");
    expect(fake.calls.filter((call) => call.method === "evener/instance/setDefault")).toHaveLength(1);
  });
});

describe("connection changes", () => {
  test("once a view has read the listing, a client becoming ready again restores it", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    store.connectionChanged(fake, "reconnecting");
    store.connectionChanged(fake, "ready");
    await vi.waitFor(() => expect(listReads(fake)).toBe(2));

    // A fetch interrupted by disconnecting releases its spinner, and the ready
    // transition reloads the list; the interrupted answer cannot replace it.
    const interrupted = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const oldFake = new FakeClient("ready");
    let finishOld!: (value: InstanceListResponse) => void;
    oldFake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishOld = resolve;
        }),
    );
    interrupted.connectionChanged(oldFake, "ready");
    const old = interrupted.getState().fetch();
    await Promise.resolve();
    interrupted.connectionChanged(oldFake, "reconnecting");
    expect(interrupted.getState().loading).toBe(false);
    oldFake.on("evener/instance/list", () => LISTING);
    interrupted.connectionChanged(oldFake, "ready");
    await Promise.resolve();
    await Promise.resolve();
    finishOld({ instances: [], availableProviders: [] });
    await old;
    expect(interrupted.getState().instances).toEqual([WORK]);
    expect(interrupted.getState().loading).toBe(false);
  });

  test("a store that never read does not fetch on ready", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    store.connectionChanged(fake, "reconnecting");
    store.connectionChanged(fake, "ready");
    await Promise.resolve();
    expect(fake.calls).toHaveLength(0);
  });

  test("a connection change cancels a pending refetch", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");

    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "oauth" } });
    store.connectionChanged(readyClient(), "ready");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(0);
  });
});

describe("queued refresh provenance", () => {
  test("an explicit read coalesces the store's queued self refresh and keeps its mark", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/apiKey/set", () => SIGNED_IN);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const selfBefore = store.getState().selfRefresh;

    // A landed credential write queues the store's own post-write refresh.
    await store.getState().setApiKey("work", API_KEY);
    const reads = listReads(fake);
    // The caller's awaited read folds that queued read into itself: one read,
    // carrying the self mark the queued read would have carried.
    expect(await store.getState().fetch()).toBe(true);
    expect(listReads(fake)).toBe(reads + 1);
    // readListing stamps the mark on both its loading and landed transitions.
    expect(store.getState().selfRefresh).toBe(selfBefore + 2);
    // The debounce leaves no second, unowned listing update behind.
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(reads + 1);
  });

  test("an explicit read leaves a queued foreign refresh armed and unmarked", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const selfBefore = store.getState().selfRefresh;

    // Another client's change queues an unmarked refresh.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "other", activeSource: "store" } });
    const reads = listReads(fake);
    expect(await store.getState().fetch()).toBe(true);
    // The caller's read is not presented as the store's own refresh...
    expect(store.getState().selfRefresh).toBe(selfBefore);
    expect(listReads(fake)).toBe(reads + 1);
    // ...and consuming it would have lost the foreign change's own read.
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(reads + 2);
    expect(store.getState().selfRefresh).toBe(selfBefore);
  });
});

describe("resetForTests", () => {
  test("returns the listing to empty and drops the connection", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    store.connectionChanged(readyClient(), "ready");
    await store.getState().fetch();
    store.resetForTests();
    expect(store.getState().instances).toEqual([]);
    await expect(store.getState().fetch()).rejects.toThrow(/no client connected/);
  });
});

// Sentinel secret material: distinctive enough that a substring search over
// state, error text and console output is a real assertion, and shaped like
// no real credential so the repo's secret scanner does not read it as one.
const API_KEY = "never-echo-sentinel-api-key-value";
const CREDENTIAL_JSON = '{"type":"authorized_user","refresh_token":"never-echo-sentinel-refresh-token-value"}';
const SIGNED_IN: AuthStatusResponse = {
  provider: "work",
  supported: true,
  signedIn: true,
  activeSource: "api_key",
  hasStoredOAuth: false,
  hasStoredFile: true,
};

const SENTINELS = [API_KEY, CREDENTIAL_JSON, "never-echo-sentinel"];

function nowhere(haystack: string) {
  for (const secret of SENTINELS) expect(haystack).not.toContain(secret);
}

function consoleText(spies: ReturnType<typeof vi.spyOn>[]): string {
  return JSON.stringify(spies.flatMap((spy) => spy.mock.calls));
}

describe("never echo a secret", () => {
  test("no secret reaches published state, thrown errors, user-facing text or the console on any path", async () => {
    const spies = (["log", "info", "warn", "error", "debug"] as const).map((level) =>
      vi.spyOn(console, level).mockImplementation(() => {}),
    );
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/apiKey/set", () => SIGNED_IN);
    fake.on("evener/auth/credentialJson/set", () => SIGNED_IN);
    fake.on("evener/auth/apiKey/clear", () => ({ ...SIGNED_IN, signedIn: false, activeSource: "none" }));
    fake.on("evener/auth/logout", () => ({
      removed: true,
      status: { ...SIGNED_IN, signedIn: false, activeSource: "none" },
    }));
    fake.on("evener/auth/test", () => ({ provider: "work", status: "success", message: "" }));
    fake.on("evener/auth/device/poll", () => ({ state: "pending" }));
    fake.on("evener/auth/status", () => SIGNED_IN);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const seen: string[] = [];
    const record = () => seen.push(JSON.stringify(store.getState()));
    store.subscribe(record);

    // Success paths: the secret goes on the wire and nowhere else.
    await store.getState().setApiKey("work", API_KEY, "fp-1");
    await store.getState().setCredentialJson("work", CREDENTIAL_JSON);
    await store.getState().clearStoredKey("work");
    await store.getState().logout("work");
    await store.getState().testCredentials("work");
    await store.getState().devicePoll("work", "flow-1");
    await store.getState().authStatus("work");
    expect(fake.calls.find((call) => call.method === "evener/auth/apiKey/set")?.params).toEqual({
      provider: "work",
      value: API_KEY,
      expectedEndpointFingerprint: "fp-1",
      originClientId: "tab-1",
    });

    // Failure paths: a refused write, a probe that fails, a listing read that
    // fails while a write is out, and a write refused by the stale gate.
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("refused by the hub");
    });
    fake.on("evener/auth/credentialJson/set", () => {
      throw new Error("refused by the hub");
    });
    fake.on("evener/auth/test", () => {
      throw new Error("endpoint unreachable");
    });
    const failures: unknown[] = [];
    for (const attempt of [
      () => store.getState().setApiKey("work", API_KEY),
      () => store.getState().setCredentialJson("work", CREDENTIAL_JSON),
      () => store.getState().testCredentials("work"),
    ]) {
      await attempt().then(
        () => expect.fail("expected a rejection"),
        (err: unknown) => failures.push(err),
      );
    }
    fake.on("evener/instance/list", () => {
      throw new Error("listing unavailable");
    });
    await store.getState().fetch();
    store.connectionChanged(readyClient(), "ready");
    await store
      .getState()
      .setApiKey("work", API_KEY)
      .then(
        () => expect.fail("expected the stale-listing refusal"),
        (err: unknown) => failures.push(err),
      );

    expect(failures).toHaveLength(4);
    for (const err of failures) {
      const failure = err as Error & { data?: unknown };
      nowhere(failure.message);
      nowhere(JSON.stringify(failure.data ?? null));
      nowhere(errorText(failure));
      nowhere(friendlyErrorMessage(failure));
      nowhere(sessionActionError("Could not save the key", failure));
    }
    for (const snapshot of seen) nowhere(snapshot);
    nowhere(JSON.stringify(store.getState()));
    nowhere(consoleText(spies));
    for (const spy of spies) spy.mockRestore();
  });
});

describe("foreignListingChange", () => {
  async function storeWithListing() {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/apiKey/set", () => SIGNED_IN);
    fake.on("evener/instance/setDefault", () => ({ ...LISTING, instances: [{ ...WORK, isDefault: false }] }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const seen: boolean[] = [];
    store.subscribe((state, previous) => seen.push(foreignListingChange(state, previous)));
    return { store, fake, seen };
  }
  type Scenario = [
    name: string,
    foreign: boolean,
    drive: (s: Awaited<ReturnType<typeof storeWithListing>>) => Promise<void>,
  ];
  const scenarios: Scenario[] = [
    [
      "the store's own post-write refresh",
      false,
      async ({ store }) => {
        await store.getState().setApiKey("work", API_KEY);
        await vi.advanceTimersByTimeAsync(300);
      },
    ],
    ["a caller's own fetchSelf", false, async ({ store }) => void (await store.getState().fetchSelf())],
    [
      "a foreign echo's read",
      true,
      async ({ fake }) => {
        fake.emitNotification({
          method: "evener/auth/updated",
          params: { provider: "work", activeSource: "oauth", originClientId: "tab-2" },
        });
        await vi.advanceTimersByTimeAsync(300);
      },
    ],
    ["an applied write", true, async ({ store }) => void (await store.getState().setDefault("work"))],
    [
      "a read that fails, moving no rows",
      true,
      async ({ store, fake }) => {
        fake.on("evener/instance/list", () => {
          throw new Error("offline");
        });
        await store.getState().fetch();
        expect(store.getState().error).toBe(friendlyErrorMessage(new Error("offline")));
      },
    ],
  ];
  test.each(scenarios)("%s is foreign: %s", async (_name, foreign, drive) => {
    vi.useFakeTimers();
    const harness = await storeWithListing();
    await drive(harness);
    expect(harness.seen.some(Boolean)).toBe(foreign);
  });
});

describe("listingEstablished", () => {
  test("false until a listing lands, true across reads and writes, kept across a client change, reset with the store", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    expect(store.getState().listingEstablished).toBe(false);
    const fake = readyClient({ instances: [], availableProviders: [] });
    fake.on("evener/instance/setDefault", () => LISTING);
    store.connectionChanged(fake, "ready");
    expect(store.getState().listingEstablished).toBe(false);

    // An empty listing is still a listing: established, with no rows.
    expect(await store.getState().fetch()).toBe(true);
    expect(store.getState().listingEstablished).toBe(true);
    expect(store.getState().instances).toEqual([]);

    await store.getState().setDefault("work");
    expect(store.getState().listingEstablished).toBe(true);

    // A replaced client keeps the rows on screen, marked as the previous
    // connection's, until its own read lands: established says a listing has
    // been applied, listingFromPreviousConnection says whose.
    store.connectionChanged(readyClient(), "ready");
    expect(store.getState().listingEstablished).toBe(true);
    expect(store.getState().listingFromPreviousConnection).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(store.getState().listingFromPreviousConnection).toBe(false);
    store.resetForTests();
    expect(store.getState().listingEstablished).toBe(false);
  });
});

describe("a refused write", () => {
  test("an instance write reads nothing of its own; the hub's instance echo is what reads", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/remove", () => {
      throw new Error("connection lost");
    });
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    await expect(store.getState().remove("work")).rejects.toThrow("connection lost");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(1);
    expect(fake.calls.filter((call) => call.method === "evener/instance/remove")).toHaveLength(1);
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "oauth" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
  });

  test("a credential write reads nothing of its own; the hub's echo, retired of its marker, reads once", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("refused");
    });
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    await expect(store.getState().setApiKey("work", API_KEY)).rejects.toThrow("refused");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(1);
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "api_key" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
  });
});

describe("authStatus", () => {
  test("reads the provider's status through the read gate, arming no marker and refreshing nothing", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/status", () => SIGNED_IN);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const before = store.getState();

    expect(await store.getState().authStatus("work")).toEqual(SIGNED_IN);
    expect(fake.calls.at(-1)).toEqual({ method: "evener/auth/status", params: { provider: "work" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(1);
    expect(store.getState()).toBe(before);

    // A read, so it stays available while the rows on screen are a replaced
    // connection's; no client at all is still a programmer error.
    store.connectionChanged(readyClient(), "ready");
    await vi.advanceTimersByTimeAsync(0);
    const restored = new FakeClient("ready");
    restored.on("evener/instance/list", () => LISTING);
    restored.on("evener/auth/status", () => SIGNED_IN);
    store.connectionChanged(restored, "ready");
    expect(store.getState().listingFromPreviousConnection).toBe(true);
    expect(await store.getState().authStatus("work")).toEqual(SIGNED_IN);
    store.resetForTests();
    await expect(store.getState().authStatus("work")).rejects.toThrow(/no client connected/);
  });

  test("a status reply from a connection since replaced is refused with the shared words", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    const reply = deferred<AuthStatusResponse>();
    fake.on("evener/auth/status", () => reply.promise);
    store.connectionChanged(fake, "ready");

    const status = store.getState().authStatus("work");
    store.connectionChanged(readyClient(), "ready");
    reply.resolve(SIGNED_IN);
    await expect(status).rejects.toThrow(CONNECTION_REPLACED_ERROR);
  });
});

describe("credential mutations", () => {
  test("a listing read in flight when a credential write is issued cannot publish after it", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    const preWrite = deferred<InstanceListResponse>();
    let reads = 0;
    fake.on("evener/instance/list", () => (++reads === 1 ? preWrite.promise : LISTING));
    const write = deferred<AuthStatusResponse>();
    fake.on("evener/auth/apiKey/set", () => write.promise);
    store.connectionChanged(fake, "ready");

    const read = store.getState().fetch();
    const save = store.getState().setApiKey("work", API_KEY);
    // The read's answer arrives after the write was issued: it describes the
    // rows before the write, so it is not applied.
    preWrite.resolve({ instances: [{ ...WORK, storedEmail: "stale@example.com" }], availableProviders: [] });
    expect(await read).toBe(false);
    expect(store.getState().instances).toEqual([]);
    write.resolve(SIGNED_IN);
    await save;
    expect(store.getState().loading).toBe(false);
    // The store's own post-write refresh lands the post-write rows.
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().instances).toEqual([WORK]);
  });

  test("a read issued after a credential write keeps the answer's row, not the pre-write held row", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "none" }],
      availableProviders: [],
    }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    expect(store.getState().instances[0]?.activeSource).toBe("none");

    // The credential write is issued and held open, then a read starts - so the
    // read is issued AFTER the write but answers after the write has landed.
    // Its row is the post-write one, while the store holds the pre-write row it
    // read; a credential write installs no row of its own, so keeping the held
    // row here would show the pre-write row until the self-refresh lands.
    const write = deferred<AuthStatusResponse>();
    fake.on("evener/auth/apiKey/set", () => write.promise);
    const save = store.getState().setApiKey("work", API_KEY);
    const readAnswer = deferred<InstanceListResponse>();
    fake.on("evener/instance/list", () => readAnswer.promise);
    const read = store.getState().fetch();

    write.resolve({ ...SIGNED_IN, activeSource: "store" });
    await save;
    readAnswer.resolve({ instances: [{ ...WORK, activeSource: "store" }], availableProviders: [] });
    expect(await read).toBe(true);
    expect(store.getState().instances[0]?.activeSource).toBe("store");
  });

  test("a landed credential write retires the instance's in-flight refreshModels", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "none", models: [{ id: "live-old" }] }],
      availableProviders: [],
    }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-old"]);

    // A model refresh is out when the credential write lands.
    const refreshAnswer = deferred<InstanceListResponse>();
    fake.on("evener/instance/refreshModels", () => refreshAnswer.promise);
    const refresh = store.getState().refreshModels("work");
    const write = deferred<AuthStatusResponse>();
    fake.on("evener/auth/apiKey/set", () => write.promise);
    const save = store.getState().setApiKey("work", API_KEY);
    write.resolve({ ...SIGNED_IN, activeSource: "store" });
    await save;

    // The post-write listing is what the store holds.
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "store", models: [{ id: "live-post" }] }],
      availableProviders: [],
    }));
    await store.getState().fetch();
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-post"]);
    expect(store.getState().instances[0]?.activeSource).toBe("store");

    // The refresh's snapshot predates the write: its stale inventory must be
    // discarded, not merged over the post-write listing.
    refreshAnswer.resolve({
      instances: [{ ...WORK, activeSource: "none", models: [{ id: "stale-live" }] }],
      availableProviders: [],
    });
    await refresh;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-post"]);
    expect(store.getState().instances[0]?.activeSource).toBe("store");
  });

  test("a credential write that errors after applying still retires the in-flight refreshModels", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, models: [{ id: "live-old" }] }],
      availableProviders: [],
    }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // A model refresh is out when the credential write applies but a later step
    // fails (its status readback): the RPC rejects with no signal that the write
    // stood (the hub's writeApplied marks it only server-side).
    const refreshAnswer = deferred<InstanceListResponse>();
    fake.on("evener/instance/refreshModels", () => refreshAnswer.promise);
    const refresh = store.getState().refreshModels("work");
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("status read failed");
    });
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, models: [{ id: "live-post" }] }],
      availableProviders: [],
    }));
    await expect(store.getState().setApiKey("work", API_KEY)).rejects.toThrow("status read failed");

    // The errored write retired the in-flight refresh and re-read the listing,
    // so the discarded refresh's inventory is replaced rather than left stale.
    expect(listReads(fake)).toBe(1);
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-post"]);

    // The refresh's snapshot predates the applied write: retired, it must not
    // land over the post-write inventory.
    refreshAnswer.resolve({ instances: [{ ...WORK, models: [{ id: "stale-live" }] }], availableProviders: [] });
    await refresh;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-post"]);
  });

  test("a credential write that errors without a refresh in flight reads nothing of its own", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("status read failed");
    });
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    await expect(store.getState().setApiKey("work", API_KEY)).rejects.toThrow("status read failed");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(1);
  });

  test("an errored credential write after a retired refresh settles reads nothing when none is in flight", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // A refresh is out, a landed write retires it, and it then settles - which
    // leaves its monotonic version token behind with no refresh in flight.
    const refreshAnswer = deferred<InstanceListResponse>();
    fake.on("evener/instance/refreshModels", () => refreshAnswer.promise);
    const refresh = store.getState().refreshModels("work");
    fake.on("evener/auth/apiKey/set", () => SIGNED_IN);
    await store.getState().setApiKey("work", API_KEY);
    await vi.advanceTimersByTimeAsync(300); // the landed write's own refetch
    expect(listReads(fake)).toBe(2);
    refreshAnswer.resolve(LISTING);
    await refresh;

    // The later errored write has no refresh in flight, so it must not read
    // anything of its own - the lingering token is not a live refresh.
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("status read failed");
    });
    await expect(store.getState().setApiKey("work", API_KEY)).rejects.toThrow("status read failed");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
  });

  test("an overlapping refresh cannot reuse a settled refresh's version and land a stale answer", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, models: [{ id: "live-old" }] }],
      availableProviders: [],
    }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // A and B are out; B (the newer) settles first, then C starts.
    const answerA = deferred<InstanceListResponse>();
    const answerB = deferred<InstanceListResponse>();
    const answerC = deferred<InstanceListResponse>();
    let nth = 0;
    fake.on("evener/instance/refreshModels", () => [answerA.promise, answerB.promise, answerC.promise][nth++]!);
    const refreshA = store.getState().refreshModels("work");
    const refreshB = store.getState().refreshModels("work");
    answerB.resolve({ instances: [{ ...WORK, models: [{ id: "live-b" }] }], availableProviders: [] });
    await refreshB;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-b"]);

    const refreshC = store.getState().refreshModels("work");

    // A's answer was computed before B and C: it must not land now, even though
    // B's settlement would once have let C reuse A's version.
    answerA.resolve({ instances: [{ ...WORK, models: [{ id: "live-a" }] }], availableProviders: [] });
    await refreshA;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-b"]);

    answerC.resolve({ instances: [{ ...WORK, models: [{ id: "live-c" }] }], availableProviders: [] });
    await refreshC;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["live-c"]);
  });

  test("a refresh settling after its client was swapped out and back keeps a newer refresh counted", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, models: [{ id: "live-old" }] }],
      availableProviders: [],
    }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // An old refresh is out on this client object, the connection swaps to
    // another client and back to the same object, and a newer refresh starts.
    const oldAnswer = deferred<InstanceListResponse>();
    const newAnswer = deferred<InstanceListResponse>();
    let nth = 0;
    fake.on("evener/instance/refreshModels", () => (nth++ === 0 ? oldAnswer.promise : newAnswer.promise));
    const oldRefresh = store.getState().refreshModels("work");
    store.connectionChanged(new FakeClient("ready"), "ready");
    store.connectionChanged(fake, "ready");
    await vi.advanceTimersByTimeAsync(300); // the restore read
    const newRefresh = store.getState().refreshModels("work");

    // The old refresh settles: it must not decrement the newer refresh's count.
    oldAnswer.resolve({ instances: [{ ...WORK, models: [{ id: "live-old" }] }], availableProviders: [] });
    await oldRefresh;

    // An errored write still sees the newer refresh in flight, so it reads.
    const before = listReads(fake);
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("status read failed");
    });
    await expect(store.getState().setApiKey("work", API_KEY)).rejects.toThrow("status read failed");
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(before + 1);

    newAnswer.resolve({ instances: [{ ...WORK, models: [{ id: "live-new" }] }], availableProviders: [] });
    await newRefresh;
  });

  test("a landed write refreshes the listing once, self-marked; a foreign echo refreshes unmarked", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/auth/apiKey/set", () => SIGNED_IN);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();
    const marked = store.getState().selfRefresh;

    await store.getState().setApiKey("work", API_KEY);
    fake.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", activeSource: "api_key", originClientId: "tab-1" },
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);

    const afterOwn = store.getState().selfRefresh;
    fake.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", activeSource: "oauth", originClientId: "tab-2" },
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(3);
    expect(store.getState().selfRefresh).toBe(afterOwn);
  });

  test("a stale marker does not shadow a live one for the same provider", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    const first = deferred<AuthStatusResponse>();
    let sets = 0;
    fake.on("evener/auth/apiKey/set", () => (++sets === 1 ? first.promise : SIGNED_IN));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // The first mutation SETTLES (its response lands), then ages past the echo
    // window without its echo; the second is issued inside that window, so it is
    // still live when the echo arrives.
    const aged = store.getState().setApiKey("work", API_KEY);
    first.resolve(SIGNED_IN);
    await aged;
    await vi.advanceTimersByTimeAsync(1000);
    await store.getState().setApiKey("work", API_KEY);
    // 2500ms after the first mutation's stamp: that marker is stale, the
    // second's 1500ms-old one is live.
    await vi.advanceTimersByTimeAsync(1500);

    const marked = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "api_key" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);

    // The skip is what makes this second notification foreign: had the echo
    // consumed the stale marker instead, the live one would still be here to
    // absorb this unrelated change and present it as the store's own refresh.
    const afterOwn = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "oidc" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBe(afterOwn);
  });

  test("a notification on one store's client never refetches another store", async () => {
    vi.useFakeTimers();
    const first = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const second = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const firstClient = readyClient();
    const secondClient = readyClient();
    first.connectionChanged(firstClient, "ready");
    second.connectionChanged(secondClient, "ready");

    firstClient.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", activeSource: "oauth" },
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(firstClient)).toBe(1);
    expect(listReads(secondClient)).toBe(0);

    // A replaced client stops listening on the one that went away.
    first.connectionChanged(readyClient(), "ready");
    firstClient.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", activeSource: "oauth" },
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(firstClient)).toBe(1);
  });
});

describe("instance mutations and their own echo", () => {
  // An instance mutation's hub broadcast carries no provider - no single
  // provider/activeSource pair summarizes "the list changed" - so before this
  // correlation the originator read its own echo as another client's change and
  // refetched, and the web's ProviderConnection invalidated on that foreign
  // read. The mutation now stamps originClientId, and the echo carrying this
  // client's own id is consumed as a self-marked refresh.
  test("a mutation stamps originClientId and its provider-less own echo is self-marked, not foreign", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/create", () => LISTING);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // The wire stamp itself is pinned by the sibling test below; this one is
    // about what the echo carrying it does.
    await store.getState().create({ name: "work", base: "anthropic" });

    // Watch only the echo-driven read: the create's own applied answer is a
    // listing change a flow is right to invalidate on.
    const marked = store.getState().selfRefresh;
    const foreign: boolean[] = [];
    store.subscribe((state, previous) => foreign.push(foreignListingChange(state, previous)));

    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);
    expect(foreign.some(Boolean)).toBe(false);

    // A notification naming another client is foreign however provider-less it
    // is: it refetches, and the transition is not the store's own refresh.
    const afterOwn = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-2" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(3);
    expect(store.getState().selfRefresh).toBe(afterOwn);
    expect(foreign.some(Boolean)).toBe(true);
  });

  test("a provider-less notification with no id stays foreign, not spent on an outstanding mutation", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/create", () => LISTING);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    await store.getState().create({ name: "work", base: "anthropic" });
    const marked = store.getState().selfRefresh;
    const foreign: boolean[] = [];
    store.subscribe((state, previous) => foreign.push(foreignListingChange(state, previous)));

    // The server's own live-prefetch pass - or a write from an older/TUI client -
    // broadcasts with neither a provider nor an id, so it names no mutation this
    // client could correlate on and must not be read as its own echo.
    fake.emitNotification({ method: "evener/auth/updated", params: {} });
    await vi.advanceTimersByTimeAsync(300);
    expect(listReads(fake)).toBe(2);
    expect(store.getState().selfRefresh).toBe(marked);
    expect(foreign.some(Boolean)).toBe(true);
  });

  test("an early echo spends the issuing mutation's marker, so a later refusal cannot steal a newer one", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => LISTING);
    const first = deferred<InstanceListResponse>();
    const second = deferred<InstanceListResponse>();
    let edits = 0;
    fake.on("evener/instance/edit", () => (++edits === 1 ? first.promise : second.promise));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    const a = store.getState().edit({ name: "work", baseUrl: "https://a" });
    const b = store.getState().edit({ name: "work", baseUrl: "https://b" });
    // A's echo arrives first and must spend A's marker, not B's.
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    // A is refused after its echo; retiring A's (already spent) marker must not
    // take B's.
    first.reject(new Error("refused"));
    await a.catch(() => {});
    const marked = store.getState().selfRefresh;

    // B's own echo is still this client's, so it refreshes self-marked.
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);
    second.resolve(LISTING);
    await b;
  });

  test("a stale instance marker is pruned, not stranded, so it cannot absorb a later echo", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/create", () => LISTING);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // A's echo never arrives - a hub that ignores originClientId broadcasts an
    // id-less, provider-less notification, which stays foreign - so A's marker
    // is stranded until it ages out.
    await store.getState().create({ name: "work", base: "anthropic" });
    await vi.advanceTimersByTimeAsync(2500);
    // Arming B prunes A's stranded marker.
    await store.getState().create({ name: "work", base: "anthropic" });
    const marked = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);

    // Only B's marker ever existed here: a second own-id echo finds none and is
    // foreign. Were A's stale marker still around it would absorb this one.
    const afterOwn = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBe(afterOwn);
  });

  test("an in-flight marker survives the echo window, so a slow mutation's own late echo still correlates", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    fake.on("evener/instance/list", () => LISTING);
    const slow = deferred<InstanceListResponse>();
    const fast = deferred<InstanceListResponse>();
    let edits = 0;
    fake.on("evener/instance/edit", () => (++edits === 1 ? slow.promise : fast.promise));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // A's RPC is still outstanding when it ages past the echo window.
    const a = store.getState().edit({ name: "work", baseUrl: "https://a" });
    await vi.advanceTimersByTimeAsync(2500);
    // Arming B must not prune A's in-flight marker.
    const b = store.getState().edit({ name: "work", baseUrl: "https://b" });
    const marked = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);

    // A's response lands late and its own echo follows: it must still be read as
    // this client's. Were A pruned when B was armed, this echo would find no
    // marker and be misread as a foreign listing change.
    const afterFirstEcho = store.getState().selfRefresh;
    slow.resolve(LISTING);
    await a;
    // A's superseded answer schedules the core's own reconcile read. Let it run
    // now, so it does not coalesce with the echo's refetch below and mark that
    // read foreign.
    await vi.advanceTimersByTimeAsync(300);
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(afterFirstEcho);

    fast.resolve(LISTING);
    await b;
  });

  test("an id-bearing echo spends the live marker, not a settled stale one", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    const first = deferred<AuthStatusResponse>();
    let sets = 0;
    fake.on("evener/auth/apiKey/set", () => (++sets === 1 ? first.promise : SIGNED_IN));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    const aged = store.getState().setApiKey("work", API_KEY);
    first.resolve(SIGNED_IN);
    await aged;
    await vi.advanceTimersByTimeAsync(1000);
    await store.getState().setApiKey("work", API_KEY);
    await vi.advanceTimersByTimeAsync(1500); // the first marker is stale, the second live

    const marked = store.getState().selfRefresh;
    fake.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", originClientId: "tab-1" },
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);

    // The id-bearing echo must have spent the LIVE marker (retiring the stale
    // one on the way). Had it spent the stale marker instead, the live one
    // would still be here to absorb this unrelated change as the store's own.
    const afterOwn = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "oidc" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBe(afterOwn);
  });

  test("every instance mutation stamps originClientId", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    fake.on("evener/instance/create", () => LISTING);
    fake.on("evener/instance/edit", () => LISTING);
    fake.on("evener/instance/remove", () => LISTING);
    fake.on("evener/instance/setDefault", () => LISTING);
    fake.on("evener/instance/setDisabled", () => LISTING);
    fake.on("evener/instance/setModelDisabled", () => LISTING);
    fake.on("evener/instance/refreshModels", () => LISTING);
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    await store.getState().create({ name: "work", base: "anthropic" });
    await store.getState().edit({ name: "work", newName: "work-2" });
    await store.getState().remove("work", "fp-1");
    await store.getState().setDefault("work");
    await store.getState().setDisabled({ name: "work", disabled: true });
    await store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await store.getState().refreshModels("work");

    for (const method of [
      "evener/instance/create",
      "evener/instance/edit",
      "evener/instance/remove",
      "evener/instance/setDefault",
      "evener/instance/setDisabled",
      "evener/instance/setModelDisabled",
      "evener/instance/refreshModels",
    ]) {
      const call = fake.calls.filter((candidate) => candidate.method === method).at(-1);
      expect((call?.params as { originClientId?: string } | undefined)?.originClientId, method).toBe("tab-1");
    }
  });
});

const MODEL_DETAIL: InstanceModelDetailResponse = {
  name: "work",
  model: "deepseek-4.1-flash",
  disabled: false,
  authoredOnly: false,
  effective: {
    contextWindow: 1_000_000,
    compactionThreshold: 250_000,
    reasoning: true,
    defaultEffort: "medium",
    effortValues: ["low", "medium", "high"],
    inputModalities: ["text"],
    tools: true,
    protocol: "openai-chat",
    surface: "openai",
  },
  provenance: {
    ContextWindow: "catalog",
    CompactionThreshold: "config",
  },
  authored: {
    compactionThreshold: 250_000,
  },
  thinkingFormats: ["openai", "qwen"],
  thinkingShapes: ["reasoning_content", "thinking"],
};

describe("getModel and editModel", () => {
  test("getModel reads model details and rejects replies from a replaced connection", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    const pending = deferred<InstanceModelDetailResponse>();
    let calls = 0;
    fake.on("evener/instance/modelGet", () => (++calls === 1 ? MODEL_DETAIL : pending.promise));
    store.connectionChanged(fake, "ready");

    const detail = await store.getState().getModel({ name: "work", model: "deepseek-4.1-flash" });
    expect(detail).toEqual(MODEL_DETAIL);

    const stale = store.getState().getModel({ name: "work", model: "deepseek-4.1-flash" });
    store.connectionChanged(readyClient(), "ready");
    const stateBefore = store.getState();
    pending.resolve(MODEL_DETAIL);
    await expect(stale).rejects.toBeInstanceOf(Error);
    expect(store.getState()).toBe(stateBefore);
  });

  test("editModel stamps originClientId, consumes own evener/auth/updated echo without foreign refetch, and returns detail", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    const editedEntry: InstanceEntry = {
      ...WORK,
      models: [
        {
          id: "deepseek-4.1-flash",
          customized: true,
          contextWindow: 1_000_000,
          compactionThreshold: 250_000,
        },
      ],
    };
    fake.on("evener/instance/modelEdit", () => ({
      list: { ...LISTING, instances: [editedEntry] },
      detail: MODEL_DETAIL,
    }));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    const foreign: boolean[] = [];
    store.subscribe((state, previous) => foreign.push(foreignListingChange(state, previous)));

    const result = await store.getState().editModel({
      name: "work",
      model: "deepseek-4.1-flash",
      compactionThreshold: 250_000,
    });
    expect(result).toEqual({ applied: true, detail: MODEL_DETAIL });
    expect(store.getState().instances[0]?.models).toEqual(editedEntry.models);
    expect(fake.calls.find((call) => call.method === "evener/instance/modelEdit")?.params).toEqual({
      name: "work",
      model: "deepseek-4.1-flash",
      compactionThreshold: 250_000,
      originClientId: "tab-1",
    });

    foreign.length = 0;
    const marked = store.getState().selfRefresh;
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "tab-1" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(store.getState().selfRefresh).toBeGreaterThan(marked);
    expect(foreign.some(Boolean)).toBe(false);
  });

  test("keepRefreshedModels preserves customized, contextWindow, compactionThreshold, newly added custom models, and removeCustom deletions when refreshModels lands in flight", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    fake.on("evener/instance/list", () => withModels([{ id: "m1", contextWindow: 1_000_000 }]));
    store.connectionChanged(fake, "ready");
    await store.getState().fetch();

    // 1. Edit existing model while refreshModels lands in flight: preserves customized, contextWindow, compactionThreshold AND refreshed live model.
    const editGate = deferred<InstanceModelEditResponse>();
    fake.on("evener/instance/modelEdit", () => editGate.promise);
    const editPromise = store.getState().editModel({
      name: "work",
      model: "m1",
      compactionThreshold: 250_000,
    });
    fake.on("evener/instance/refreshModels", () =>
      withModels([
        { id: "m1", contextWindow: 1_000_000 },
        { id: "live-new", contextWindow: 128_000 },
      ]),
    );
    await store.getState().refreshModels("work");
    editGate.resolve({
      list: withModels([
        {
          id: "m1",
          customized: true,
          contextWindow: 1_000_000,
          compactionThreshold: 250_000,
        },
      ]),
      detail: { ...MODEL_DETAIL, model: "m1" },
    });
    await editPromise;
    expect(store.getState().instances[0]?.models).toEqual([
      {
        id: "m1",
        customized: true,
        contextWindow: 1_000_000,
        compactionThreshold: 250_000,
      },
      { id: "live-new", contextWindow: 128_000 },
    ]);

    // 2. Create custom model while refreshModels lands in flight: appends the new custom model to the refreshed list.
    const createGate = deferred<InstanceModelEditResponse>();
    fake.on("evener/instance/modelEdit", () => createGate.promise);
    const createPromise = store.getState().editModel({
      name: "work",
      model: "custom-1",
      create: true,
      compactionThreshold: 100_000,
    });
    await store.getState().refreshModels("work");
    createGate.resolve({
      list: withModels([
        { id: "m1", customized: true, contextWindow: 1_000_000, compactionThreshold: 250_000 },
        { id: "custom-1", customized: true, compactionThreshold: 100_000 },
      ]),
      detail: { ...MODEL_DETAIL, model: "custom-1", authoredOnly: true },
    });
    await createPromise;
    expect(store.getState().instances[0]?.models?.map((m) => m.id)).toEqual(["m1", "live-new", "custom-1"]);

    // 3. Remove custom model while refreshModels lands in flight: filters out the removed custom model.
    const removeGate = deferred<InstanceModelEditResponse>();
    fake.on("evener/instance/modelEdit", () => removeGate.promise);
    const removePromise = store.getState().editModel({
      name: "work",
      model: "custom-1",
      removeCustom: true,
    });
    fake.on("evener/instance/refreshModels", () =>
      withModels([
        { id: "m1", customized: true, contextWindow: 1_000_000, compactionThreshold: 250_000 },
        { id: "live-new", contextWindow: 128_000 },
        { id: "custom-1", customized: true, compactionThreshold: 100_000 },
      ]),
    );
    await store.getState().refreshModels("work");
    removeGate.resolve({
      list: withModels([{ id: "m1", customized: true, contextWindow: 1_000_000, compactionThreshold: 250_000 }]),
    });
    const removeResult = await removePromise;
    expect(removeResult).toEqual({ applied: true, detail: null });
    expect(store.getState().instances[0]?.models?.map((m) => m.id)).toEqual(["m1", "live-new"]);
  });
});

describe("credential merge races", () => {
  test.each<[string, (old: FakeClient, store: CredentialInstancesStore, next: () => FakeClient) => FakeClient]>([
    ["replacement", (_old, _store, next) => next()],
    [
      "reconnect",
      (old, store) => {
        store.connectionChanged(old, "reconnecting");
        store.connectionChanged(old, "ready");
        return old;
      },
    ],
    ["same connection", (old) => old],
  ])("a delayed mutation cannot overwrite a %s refresh", async (_name, change) => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const connectNext = (): FakeClient => {
      const next = readyClient();
      store.connectionChanged(next, "ready");
      return next;
    };
    const old = connectNext();
    let finishMutation!: (value: InstanceListResponse) => void;
    old.on(
      "evener/instance/remove",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishMutation = resolve;
        }),
    );
    const mutation = store.getState().remove("work");
    await Promise.resolve();
    const current = change(old, store, connectNext);
    let finishRead!: (value: InstanceListResponse) => void;
    current.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    const refresh = store.getState().fetch();
    await Promise.resolve();
    finishMutation({ instances: [], availableProviders: [] });
    await mutation;
    expect(store.getState().loading).toBe(true);
    finishRead(LISTING);
    await refresh;
    expect(store.getState().instances).toEqual([WORK]);
  });

  test("concurrent refreshes for different instances each land their own row", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const OTHER: InstanceEntry = { ...WORK, name: "personal" };
    const workModels = [{ id: "work-live-model" }];
    const personalModels = [{ id: "personal-live-model" }];
    const gates = new Map<string, (v: InstanceListResponse) => void>();
    fake.on("evener/instance/refreshModels", (params: { name: string }) => {
      return new Promise<InstanceListResponse>((resolve) => {
        gates.set(params.name, resolve);
      });
    });
    fake.on("evener/instance/list", () => ({ instances: [WORK, OTHER], availableProviders: [] }));
    await store.getState().fetch();
    const workRefresh = store.getState().refreshModels("work");
    await Promise.resolve();
    const personalRefresh = store.getState().refreshModels("personal");
    await Promise.resolve();
    // Each answer carries ONLY its own instance's row — the way the
    // per-instance merge must treat it. If the store replaced the whole
    // snapshot (or dropped the earlier answer), one row's models would be
    // missing below.
    gates.get("personal")?.({ instances: [{ ...OTHER, models: personalModels }], availableProviders: [] });
    await personalRefresh;
    gates.get("work")?.({ instances: [{ ...WORK, models: workModels }], availableProviders: [] });
    await workRefresh;
    const byName = new Map(store.getState().instances.map((i) => [i.name, i]));
    expect([...byName.keys()].sort()).toEqual(["personal", "work"]);
    expect(byName.get("work")?.models).toEqual(workModels);
    expect(byName.get("personal")?.models).toEqual(personalModels);
  });

  test("a refresh neither sets nor clears the global fetch spinner", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    let finishFetch!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishFetch = resolve;
        }),
    );
    const fetchPromise = store.getState().fetch();
    await Promise.resolve();
    expect(store.getState().loading).toBe(true);
    // A refresh racing the fetch must leave the spinner alone: it never
    // sets loading, and finishing must not clear the fetch's spinner.
    fake.on("evener/instance/refreshModels", () => ({ instances: [WORK], availableProviders: [] }));
    await store.getState().refreshModels("work");
    expect(store.getState().loading).toBe(true);
    finishFetch(LISTING);
    await fetchPromise;
    expect(store.getState().loading).toBe(false);
  });

  test("a refresh whose answer omits a concurrently removed instance does not resurrect it", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();
    // Order: refresh starts, remove completes (its applyMutation bumps
    // the global version past the refresh's basis), then the stale
    // refresh answer omits the removed row. The merge must leave the
    // store empty, not resurrect a phantom stub.
    let finishRefresh!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();
    fake.on("evener/instance/remove", () => ({ instances: [], availableProviders: [] }));
    await store.getState().remove("work");
    // Stale answer omits the removed row: the store must stay empty,
    // not resurrect a phantom stub.
    finishRefresh({ instances: [], availableProviders: [] });
    await refresh;
    expect(store.getState().instances).toEqual([]);
  });

  test("a stale full-list fetch keeps newer metadata and refreshed models", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "none" }],
      availableProviders: [],
    }));
    await store.getState().fetch();

    // A slow read starts, then a refresh lands with a live-only row.
    let finishRead!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    const read = store.getState().fetch();
    await Promise.resolve();
    fake.on("evener/instance/refreshModels", () => ({
      instances: [{ ...WORK, activeSource: "none", models: [{ id: "live-new" }] }],
      availableProviders: [],
    }));
    await store.getState().refreshModels("work");

    // The read's answer is the newer authority for everything except the
    // models the refresh fetched.
    finishRead({
      instances: [{ ...WORK, activeSource: "store" }],
      availableProviders: [],
      diagnostics: ["new diagnostics"],
    });
    await read;
    const state = store.getState();
    expect(state.instances[0]?.activeSource).toBe("store");
    expect(state.instances[0]?.models?.map((model) => model.id)).toEqual(["live-new"]);
    expect(state.diagnostics).toEqual(["new diagnostics"]);
  });

  test("a stale full-list fetch does not resurrect an instance its answer omits", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const OTHER: InstanceEntry = { ...WORK, name: "personal" };
    fake.on("evener/instance/list", () => ({ instances: [WORK, OTHER], availableProviders: [] }));
    await store.getState().fetch();

    // A read is out when a refresh for "personal" lands...
    let finishRead!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    const read = store.getState().fetch();
    await Promise.resolve();
    fake.on("evener/instance/refreshModels", () => ({
      instances: [{ ...OTHER, models: [{ id: "personal-live" }] }],
      availableProviders: [],
    }));
    await store.getState().refreshModels("personal");
    expect(store.getState().instances.map((entry) => entry.name)).toEqual(["work", "personal"]);

    // ...and the read's answer no longer carries it: the server removed it,
    // so the stale answer must not put the row back.
    finishRead({ instances: [WORK], availableProviders: [] });
    await read;
    expect(store.getState().instances.map((entry) => entry.name)).toEqual(["work"]);
  });

  test("a stale full-list fetch merges around landed refresh rows instead of wiping them", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const workModels = [{ id: "work-live-model" }];
    let finishFetch!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishFetch = resolve;
        }),
    );
    const fetchPromise = store.getState().fetch();
    await Promise.resolve();
    // Refresh lands first with the live row; the older fetch answers
    // after with the pre-refresh snapshot. The live row must survive.
    fake.on("evener/instance/refreshModels", () => ({
      instances: [{ ...WORK, models: workModels }],
      availableProviders: [],
    }));
    await store.getState().refreshModels("work");
    finishFetch(LISTING);
    await fetchPromise;
    expect(store.getState().instances).toEqual([{ ...WORK, models: workModels }]);
  });

  test("a refresh that landed before the read began is not newer than the read's answer", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const OTHER: InstanceEntry = { ...WORK, name: "personal" };
    fake.on("evener/instance/list", () => ({ instances: [WORK, OTHER], availableProviders: [] }));
    await store.getState().fetch();

    // A refresh for "work" lands BEFORE this read starts: the answer the read
    // is about to receive postdates it, so none of this row is newer than the
    // answer.
    fake.on("evener/instance/refreshModels", () => ({
      instances: [{ ...WORK, models: [{ id: "refresh-before-read" }] }],
      availableProviders: [],
    }));
    await store.getState().refreshModels("work");
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["refresh-before-read"]);

    let finishRead!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    const read = store.getState().fetch();
    await Promise.resolve();
    // A refresh for a DIFFERENT instance lands while the read is out: that is
    // what makes this answer stale for its own rows, and it is why the earlier
    // "work" refresh must not be read as one of them.
    fake.on("evener/instance/refreshModels", () => ({
      instances: [{ ...OTHER, models: [{ id: "personal-live" }] }],
      availableProviders: [],
    }));
    await store.getState().refreshModels("personal");

    // The answer carries the newer inventory for "work".
    finishRead({
      instances: [
        { ...WORK, models: [{ id: "answer-newer" }] },
        { ...OTHER, models: [{ id: "personal-old" }] },
      ],
      availableProviders: [],
    });
    await read;
    const rows = store.getState().instances;
    expect(rows.find((entry) => entry.name === "work")?.models?.map((model) => model.id)).toEqual(["answer-newer"]);
    // The row a refresh landed for during the read keeps that refresh's
    // inventory, which is the merge this read still owes.
    expect(rows.find((entry) => entry.name === "personal")?.models?.map((model) => model.id)).toEqual([
      "personal-live",
    ]);
  });

  test("a background fetch in flight does not discard a landing refresh", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const workModels = [{ id: "work-live-model" }];
    fake.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();
    // Refresh starts; a notification-driven background refetch starts
    // while it is out. The refresh must still land when it answers.
    let finishRefresh!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();
    await store.getState().fetch();
    finishRefresh({ instances: [{ ...WORK, models: workModels }], availableProviders: [] });
    await refresh;
    expect(store.getState().instances).toEqual([{ ...WORK, models: workModels }]);
  });

  test("a newer mutation wins when mutation responses arrive out of order", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    let finishOld!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/remove",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishOld = resolve;
        }),
    );
    const older = store.getState().remove("work");
    await Promise.resolve();
    fake.on("evener/instance/create", () => LISTING);
    await store.getState().create({ name: "work", base: "openai-codex", baseUrl: "" });
    finishOld({ instances: [], availableProviders: [] });
    await older;
    expect(store.getState().instances).toEqual([WORK]);
  });

  test("concurrent toggles for different models both land when the later answer omits the earlier write", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    fake.on("evener/instance/list", () => withModels([{ id: "m1" }, { id: "m2" }]));
    await store.getState().fetch();

    const gates = new Map<string, (value: InstanceListResponse) => void>();
    fake.on(
      "evener/instance/setModelDisabled",
      (params: { model: string }) =>
        new Promise<InstanceListResponse>((resolve) => {
          gates.set(params.model, resolve);
        }),
    );
    const first = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();
    const second = store.getState().setModelDisabled({ name: "work", model: "m2", disabled: true });
    await Promise.resolve();

    // The later toggle answers first, and its answer was computed before the
    // earlier write reached the server: it still shows m1 enabled.
    gates.get("m2")?.(withModels([{ id: "m1" }, { id: "m2", disabled: true }]));
    await second;
    // The earlier toggle answers second, carrying both writes — but a newer
    // request already replaced the listing, so its answer is superseded.
    gates.get("m1")?.(
      withModels([
        { id: "m1", disabled: true },
        { id: "m2", disabled: true },
      ]),
    );
    await first;

    // Both switches must read disabled: dropping the superseded answer
    // loses the first toggle until something else refetches.
    expect(store.getState().instances[0]?.models).toEqual([
      { id: "m1", disabled: true },
      { id: "m2", disabled: true },
    ]);
  });

  test("a refresh cannot overwrite a toggle that landed while it was in flight", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    fake.on("evener/instance/list", () => withModels([{ id: "m1" }, { id: "m2" }]));
    await store.getState().fetch();

    // The toggle starts first and is still out when the refresh starts, so
    // the refresh's guard has to catch a write that LANDS during its flight —
    // not one that starts after it.
    let finishToggle!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/setModelDisabled",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishToggle = resolve;
        }),
    );
    const toggle = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();
    let finishRefresh!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();

    finishToggle(withModels([{ id: "m1", disabled: true }, { id: "m2" }]));
    await toggle;
    // The refresh's snapshot predates the toggle: applying it would flip the
    // switch back.
    finishRefresh(withModels([{ id: "m1" }, { id: "m2" }]));
    await refresh;

    expect(store.getState().instances[0]?.models).toEqual([{ id: "m1", disabled: true }, { id: "m2" }]);
  });

  test("a read cannot revert a toggle that landed while it was in flight", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    fake.on("evener/instance/list", () => withModels([{ id: "m1" }]));
    await store.getState().fetch();

    // The toggle starts first...
    let finishToggle!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/setModelDisabled",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishToggle = resolve;
        }),
    );
    const toggle = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();

    // ...and a full-list refetch starts after it, before the write has been
    // applied server-side.
    let finishRead!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    const read = store.getState().fetch();
    await Promise.resolve();

    // The toggle lands; the newer read supersedes its answer, so only the
    // row it wrote is reconciled.
    finishToggle(withModels([{ id: "m1", disabled: true }]));
    await toggle;
    expect(store.getState().instances[0]?.models).toEqual([{ id: "m1", disabled: true }]);

    // The read answers with the pre-write listing: it must not flip the
    // switch back.
    finishRead(withModels([{ id: "m1" }]));
    await read;
    expect(store.getState().instances[0]?.models).toEqual([{ id: "m1", disabled: true }]);
  });

  test("a write on another instance does not discard this instance's refresh", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const OTHER: InstanceEntry = { ...WORK, name: "personal" };
    fake.on("evener/instance/list", () => ({ instances: [WORK, OTHER], availableProviders: [] }));
    await store.getState().fetch();

    // A refresh for "work" is out when the user signs a DIFFERENT instance
    // in: that write says nothing about work's live models.
    let finishRefresh!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();
    fake.on("evener/auth/apiKey/set", () => ({
      provider: "personal",
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().setApiKey("personal", "sk-personal");

    finishRefresh({ instances: [{ ...WORK, models: [{ id: "work-live" }] }], availableProviders: [] });
    await refresh;
    const work = store.getState().instances.find((entry) => entry.name === "work");
    expect(work?.models?.map((model) => model.id)).toEqual(["work-live"]);
  });

  test("refresh bookkeeping does not survive a client change", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = readyClient();
    store.connectionChanged(first, "ready");
    const OTHER: InstanceEntry = { ...WORK, name: "personal" };
    first.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "store" }, OTHER],
      availableProviders: [],
    }));
    await store.getState().fetch();
    // The first client's refresh marks "work" with its own row.
    first.on("evener/instance/refreshModels", () => ({
      instances: [{ ...WORK, activeSource: "store", models: [{ id: "old-live" }] }],
      availableProviders: [],
    }));
    await store.getState().refreshModels("work");
    expect(store.getState().instances[0]?.activeSource).toBe("store");

    // A new client takes over — a server that says "work" has no stored
    // credentials. Its read is in flight when a refresh for another
    // instance lands, which moves the generation and forces that read
    // through the merge path.
    const second = new FakeClient("ready");
    let finishRead!: (value: InstanceListResponse) => void;
    second.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    second.on("evener/instance/refreshModels", () => ({
      instances: [{ ...OTHER, models: [{ id: "personal-live" }] }],
      availableProviders: [],
    }));
    store.connectionChanged(second, "ready");
    await Promise.resolve();
    await store.getState().refreshModels("personal");

    // The old client's marked row must not be preserved into the new
    // client's listing: this answer is the only authority for its fields.
    finishRead({
      instances: [
        { ...WORK, activeSource: "none" },
        { ...OTHER, activeSource: "none" },
      ],
      availableProviders: [],
    });
    await Promise.resolve();
    await Promise.resolve();
    expect(store.getState().instances[0]?.activeSource).toBe("none");
    // The old client's marked inventory is gone with it: this answer's row
    // for "work" carries no live models, and nothing may stage them back.
    expect(store.getState().instances[0]?.models).toBeUndefined();
  });

  test("a write landing from a replaced client does not discard the new client's refresh", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = readyClient();
    store.connectionChanged(first, "ready");
    first.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();

    let finishToggle!: (value: InstanceListResponse) => void;
    first.on(
      "evener/instance/setModelDisabled",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishToggle = resolve;
        }),
    );
    const toggle = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();

    // The session reconnects on a new client while that write is still out,
    // and the new client's refresh starts.
    const second = new FakeClient("ready");
    second.on("evener/instance/list", () => LISTING);
    store.connectionChanged(second, "ready");
    await Promise.resolve();
    let finishRefresh!: (value: InstanceListResponse) => void;
    second.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();

    // The old client's write lands afterwards. It belongs to a client that is
    // gone: it must not count against the new client's refresh.
    finishToggle({ instances: [{ ...WORK, models: [{ id: "m1", disabled: true }] }], availableProviders: [] });
    await toggle;
    finishRefresh({
      instances: [{ ...WORK, models: [{ id: "m1" }, { id: "live-new" }] }],
      availableProviders: [],
    });
    await refresh;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["m1", "live-new"]);
  });

  test("a refresh landing after a newer read does not revert its metadata", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "none", models: [{ id: "m1" }] }],
      availableProviders: [],
      diagnostics: ["old diagnostics"],
    }));
    await store.getState().fetch();

    // The refresh is out when a newer read lands: the credential source and
    // the diagnostics it reports are newer than the refresh's snapshot.
    let finishRefresh!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();
    fake.on("evener/instance/list", () => ({
      instances: [{ ...WORK, activeSource: "store", models: [{ id: "m1" }] }],
      availableProviders: [],
      diagnostics: ["new diagnostics"],
    }));
    await store.getState().fetch();

    // The refresh only ever knows about live models: its older row and
    // globals must not overwrite what the newer read established.
    finishRefresh({
      instances: [{ ...WORK, activeSource: "none", models: [{ id: "m1" }, { id: "live-new" }] }],
      availableProviders: [],
      diagnostics: ["old diagnostics"],
    });
    await refresh;

    const state = store.getState();
    expect(state.instances[0]?.activeSource).toBe("store");
    expect(state.instances[0]?.models?.map((model) => model.id)).toEqual(["m1", "live-new"]);
    expect(state.diagnostics).toEqual(["new diagnostics"]);
  });

  test("a second refresh landing during a write keeps its newer inventory", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    fake.on("evener/instance/list", () => withModels([{ id: "m1" }]));
    await store.getState().fetch();

    // One refresh lands before the write starts, marking the row...
    fake.on("evener/instance/refreshModels", () => withModels([{ id: "m1" }, { id: "first-live" }]));
    await store.getState().refreshModels("work");

    // ...the write starts...
    let finishToggle!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/setModelDisabled",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishToggle = resolve;
        }),
    );
    const toggle = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();

    // ...and a SECOND refresh for the same instance lands while it is out,
    // with inventory newer than the write's answer.
    fake.on("evener/instance/refreshModels", () => withModels([{ id: "m1", disabled: true }, { id: "second-live" }]));
    await store.getState().refreshModels("work");
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["m1", "second-live"]);

    finishToggle(withModels([{ id: "m1", disabled: true }, { id: "first-live" }]));
    await toggle;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["m1", "second-live"]);
  });

  test("reconnecting lets a refresh stage a row the previous client never had", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = readyClient();
    store.connectionChanged(first, "ready");
    first.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();

    // The session reconnects — its own first read is still out — and the new
    // client's refresh starts for an instance this store has never held.
    const second = new FakeClient("ready");
    second.on("evener/instance/list", () => new Promise<InstanceListResponse>(() => {}));
    store.connectionChanged(second, "ready");
    await Promise.resolve();
    let finishRefresh!: (value: InstanceListResponse) => void;
    second.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("personal");
    await Promise.resolve();
    finishRefresh({
      instances: [{ ...WORK, name: "personal", models: [{ id: "personal-live" }] }],
      availableProviders: [],
    });
    await refresh;
    const personal = store.getState().instances.find((entry) => entry.name === "personal");
    expect(personal?.models?.map((model) => model.id)).toEqual(["personal-live"]);
  });

  test("a superseded toggle from a replaced client does not touch the new client's listing", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = readyClient();
    store.connectionChanged(first, "ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    first.on("evener/instance/list", () => withModels([{ id: "m1" }]));
    await store.getState().fetch();

    // The toggle is out when the session reconnects on a new client, whose
    // own listing says the model is enabled.
    let finishToggle!: (value: InstanceListResponse) => void;
    first.on(
      "evener/instance/setModelDisabled",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishToggle = resolve;
        }),
    );
    const toggle = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();
    const second = new FakeClient("ready");
    second.on("evener/instance/list", () => withModels([{ id: "m1" }]));
    store.connectionChanged(second, "ready");
    await Promise.resolve();
    await store.getState().fetch();

    // The old client's answer lands afterwards: it must not write its row
    // into the new client's listing.
    finishToggle(withModels([{ id: "m1", disabled: true }]));
    await toggle;
    expect(store.getState().instances[0]?.models).toEqual([{ id: "m1" }]);
  });

  test("a replaced client's refresh cannot delete the new client's refresh token", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = readyClient();
    store.connectionChanged(first, "ready");
    first.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();

    // A refresh is out on the first client...
    let finishOldRefresh!: (value: InstanceListResponse) => void;
    first.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishOldRefresh = resolve;
        }),
    );
    const oldRefresh = store.getState().refreshModels("work");
    await Promise.resolve();

    // ...when the session reconnects and the new client starts its own
    // refresh for the same instance (its version restarts at 1).
    const second = new FakeClient("ready");
    second.on("evener/instance/list", () => LISTING);
    store.connectionChanged(second, "ready");
    await Promise.resolve();
    let finishNewRefresh!: (value: InstanceListResponse) => void;
    second.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishNewRefresh = resolve;
        }),
    );
    const newRefresh = store.getState().refreshModels("work");
    await Promise.resolve();

    // The old request's cleanup must not take the new request's token with
    // it: that would discard the live inventory the new client asked for.
    finishOldRefresh({ instances: [{ ...WORK, models: [{ id: "old-live" }] }], availableProviders: [] });
    await oldRefresh;
    finishNewRefresh({ instances: [{ ...WORK, models: [{ id: "new-live" }] }], availableProviders: [] });
    await newRefresh;
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["new-live"]);
  });

  test("a refresh cannot revert an edit that landed while it was in flight", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();

    // The other side of the same guard: a write that STARTS after the
    // refresh does keep superseding it, so the refresh's older snapshot
    // never carries an edited field back to its previous value.
    let finishRefresh!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/refreshModels",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRefresh = resolve;
        }),
    );
    const refresh = store.getState().refreshModels("work");
    await Promise.resolve();
    fake.on("evener/instance/edit", () => ({
      instances: [{ ...WORK, baseUrl: "https://edited" }],
      availableProviders: [],
    }));
    await store.getState().edit({ name: "work", baseUrl: "https://edited" });
    finishRefresh({ instances: [{ ...WORK, models: [{ id: "live" }] }], availableProviders: [] });
    await refresh;

    expect(store.getState().instances).toEqual([{ ...WORK, baseUrl: "https://edited" }]);
  });

  test("a toggle cannot discard live rows a refresh landed while it was in flight", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    const withModels = (models: InstanceEntry["models"]): InstanceListResponse => ({
      instances: [{ ...WORK, models }],
      availableProviders: [],
    });
    fake.on("evener/instance/list", () => withModels([{ id: "m1" }]));
    await store.getState().fetch();

    // The toggle starts first...
    let finishToggle!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/setModelDisabled",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishToggle = resolve;
        }),
    );
    const toggle = store.getState().setModelDisabled({ name: "work", model: "m1", disabled: true });
    await Promise.resolve();

    // ...and a refresh lands while it is out, carrying a live-only row the
    // toggle's answer (computed before that fetch) cannot know about.
    fake.on("evener/instance/refreshModels", () => withModels([{ id: "m1" }, { id: "live-new" }]));
    await store.getState().refreshModels("work");
    expect(store.getState().instances[0]?.models?.map((model) => model.id)).toEqual(["m1", "live-new"]);

    // The toggle's answer arrives with the pre-refresh inventory: it is
    // authoritative for the row it wrote, not for a newer live listing.
    finishToggle(withModels([{ id: "m1", disabled: true }]));
    await toggle;

    const models = store.getState().instances[0]?.models ?? [];
    expect(models.map((model) => model.id)).toEqual(["m1", "live-new"]);
    expect(models.find((model) => model.id === "m1")?.disabled).toBe(true);
  });

  test("a failed mutation releases loading from a superseded read", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    let finishRead!: (value: InstanceListResponse) => void;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          finishRead = resolve;
        }),
    );
    const read = store.getState().fetch();
    await Promise.resolve();
    fake.on("evener/instance/remove", () => {
      throw new Error("write refused");
    });
    await expect(store.getState().remove("work")).rejects.toThrow("write refused");
    finishRead(LISTING);
    await read;
    expect(store.getState().loading).toBe(false);
  });

  test("an authoritative mutation completes loading and supersedes an older read", async () => {
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = readyClient();
    store.connectionChanged(fake, "ready");
    let resolveRead: ((response: InstanceListResponse) => void) | undefined;
    fake.on(
      "evener/instance/list",
      () =>
        new Promise<InstanceListResponse>((resolve) => {
          resolveRead = resolve;
        }),
    );
    fake.on("evener/instance/create", () => LISTING);
    const read = store.getState().fetch();
    expect(store.getState().loading).toBe(true);
    await store.getState().create({ name: "work", base: "openai-codex", baseUrl: "" });
    expect(store.getState().loading).toBe(false);
    expect(store.getState().error).toBeNull();
    resolveRead?.({ instances: [], availableProviders: [] });
    await read;
    expect(store.getState().instances).toEqual([WORK]);
  });
});

describe("credential echo rules", () => {
  test("another client's auth change still refetches after a local mutation", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await store.getState().setApiKey("work", "draft");
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "anthropic", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("a same-provider notification with no recent local mutation still refetches", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    // An unrelated client mutating the same provider is indistinguishable from
    // an echo by payload alone - only a recent LOCAL mutation suppresses.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("a same-provider change in the echo window after a successful save still refetches", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await store.getState().setApiKey("work", "draft");
    // The store's own post-save refresh runs first.
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);

    // The real echo never arrives; another client's same-provider change does,
    // inside the correlation window. The marker must not swallow it: the
    // listing has to be re-read even though the notification matched.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(2);
  });

  test("a slow save's response extends the window for its own late echo", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    let finishSave: ((value: AuthStatusResponse) => void) | undefined;
    fake.on(
      "evener/auth/apiKey/set",
      () =>
        new Promise<AuthStatusResponse>((resolve) => {
          finishSave = resolve;
        }),
    );
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);
    const before = store.getState().selfRefresh;

    const pending = store.getState().setApiKey("work", "draft");
    // A loaded host (or a slow hub) answers the save later than the fixed
    // window measured from the issue: the response lands at 2001ms. The hub's
    // broadcast follows the response it answers, so the echo arrives after
    // that - still this client's own.
    await vi.advanceTimersByTimeAsync(2001);
    finishSave?.({ provider: "work", supported: true, signedIn: true, activeSource: "store", hasStoredOAuth: false });
    await pending;
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);

    // The echo coalesces with the store's own post-save refresh into exactly
    // one read, and that read keeps the self mark: the guided flow must not
    // read its own successful save as "Connection or configuration changed".
    expect(listSpy).toHaveBeenCalledTimes(1);
    expect(store.getState().selfRefresh).toBeGreaterThan(before);
  });

  test("the echo correlation window is bounded", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await store.getState().setApiKey("work", "draft");
    await vi.advanceTimersByTimeAsync(2001);
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    // Two refreshes: the store's own post-save refresh (inside the window) and
    // this late echo's - past the window the marker is gone, so a same-provider
    // notification is an unrelated client's change again.
    expect(listSpy).toHaveBeenCalledTimes(2);
  });

  test("a failed save does not suppress a later same-provider notification", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", () => {
      throw new Error("hub refused the key");
    });
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await expect(store.getState().setApiKey("work", "draft")).rejects.toThrow("hub refused the key");
    // A failed mutation broadcasts nothing, so this same-provider notification
    // is an unrelated client's change - it must still refetch.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("a routine pending device poll does not extend the suppression window", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/device/poll", () => ({ provider: "work", state: "pending" }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await store.getState().devicePoll("work", "flow");
    // A pending poll broadcasts nothing; an unrelated same-provider change
    // arriving during the poll loop must still refetch.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("an authorized device poll refreshes the listing even with no caller left to do it", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/device/poll", () => ({ provider: "work", state: "authorized" }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await store.getState().devicePoll("work", "flow");
    // The polling dialog may already be closed by the time authorization
    // lands; the store owns the refresh, so the listing updates anyway.
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("the echo correlation is consumed, not window-wide", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    await store.getState().setApiKey("work", "draft");
    // The own echo, consumed by the correlation.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(50);
    // A second same-provider notification inside the old 2s window is an
    // unrelated client's change: the marker was consumed, so it refetches.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(300);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("an echo that names this page is consumed as its own", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);
    const before = store.getState().selfRefresh;

    await store.getState().setApiKey("work", "draft");
    // The hub echoes the id this page's mutation carried, so the broadcast
    // names this page as its originator: it is this client's own echo, and it
    // coalesces with the store's post-save refresh instead of scheduling a
    // second read on top of it.
    fake.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", activeSource: "store", originClientId: "tab-1" },
    });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
    expect(store.getState().selfRefresh).toBeGreaterThan(before);

    // Consumed by identity, not matched window-wide: the marker is gone, so a
    // second same-provider notification is an unrelated client's change again.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(2);
  });

  test("an echo that names another client leaves this page's marker alone", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);
    const before = store.getState().selfRefresh;

    await store.getState().setApiKey("work", "draft");
    // Another client's change names that client, so it is foreign however close
    // it lands to this page's own mutation: the coalesced read carries a change
    // this store did not make, so it must not take the self mark - marking it
    // self would keep the guided flow's invalidation guard from seeing it.
    fake.emitNotification({
      method: "evener/auth/updated",
      params: { provider: "work", activeSource: "store", originClientId: "tab-b" },
    });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
    expect(store.getState().selfRefresh).toBe(before);
    // Anchored after the foreign read so this assertion can only be satisfied
    // by a read the follow-up itself schedules.
    const afterForeign = store.getState().selfRefresh;

    // The marker survived that foreign notification, so this page's own echo
    // is still attributed to this page when it arrives without an id (an older
    // hub). Under the provider-plus-window rule the notification above retired
    // the marker, and this id-less echo would read as foreign - scheduling the
    // read foreign-marked, so the self mark below would not move.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(store.getState().selfRefresh).toBeGreaterThan(afterForeign);
  });

  test("a second same-provider mutation's own echo still carries the self mark", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    fake.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    // Two same-provider mutations: each one broadcasts exactly one own echo.
    // The second marker must not overwrite the first, or the first echo
    // consumes the only marker and the second self echo is misread as an
    // unrelated client's change.
    await store.getState().setApiKey("work", "first");
    await store.getState().setApiKey("work", "second");
    await vi.advanceTimersByTimeAsync(250); // the two post-save refreshes coalesce

    // First echo: consumed by the first outstanding marker.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);

    const beforeSecondEcho = store.getState().selfRefresh;
    // Second echo: still this client's own echo, so its refresh keeps the
    // self mark. With a single overwritten timestamp this notification is
    // treated as foreign and the coalesced read drops the self mark, which
    // spuriously invalidates the guided flow.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(store.getState().selfRefresh).toBeGreaterThan(beforeSecondEcho);
  });

  test("a same-provider change during a pending device poll is refetched without waiting for the poll", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    let resolvePoll: (value: { provider: string; state: string }) => void = () => {};
    const pollAnswer = new Promise<{ provider: string; state: string }>((resolve) => {
      resolvePoll = resolve;
    });
    fake.on("evener/auth/device/poll", () => pollAnswer);
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    const pending = store.getState().devicePoll("work", "flow");
    // Another client's same-provider change lands while the poll is in flight.
    // The correlation may read it as this poll's echo, but the listing is still
    // re-read: the marker must not permanently swallow a foreign change.
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
    resolvePoll({ provider: "work", state: "pending" });
    await pending;
    // A pending result proves no echo of ours was coming; that makeup read
    // coalesces with the one above.
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("a same-provider change during an in-flight save is refetched without waiting for the save", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const fake = new FakeClient("ready");
    store.connectionChanged(fake, "ready");
    fake.on("evener/instance/list", () => LISTING);
    let rejectSave: (reason: Error) => void = () => {};
    const saveAnswer = new Promise<never>((_resolve, reject) => {
      rejectSave = reject;
    });
    fake.on("evener/auth/apiKey/set", () => saveAnswer);
    await store.getState().fetch();
    const listSpy = vi.fn(() => LISTING);
    fake.on("evener/instance/list", listSpy);

    const pending = store.getState().setApiKey("work", "draft");
    fake.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
    rejectSave(new Error("hub refused the key"));
    await expect(pending).rejects.toThrow("hub refused the key");
    // The failure proves no echo of ours was coming; that makeup coalesces with
    // the notification's own read.
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy).toHaveBeenCalledTimes(1);
  });

  test("a marker from a replaced connection cannot suppress a later notification", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = new FakeClient("ready");
    store.connectionChanged(first, "ready");
    first.on("evener/instance/list", () => LISTING);
    first.on("evener/auth/apiKey/set", ({ provider }) => ({
      provider,
      supported: true,
      signedIn: true,
      activeSource: "store",
      hasStoredOAuth: false,
    }));
    await store.getState().fetch();
    await store.getState().setApiKey("work", "draft");
    // The client is replaced before the mutation's echo can arrive: whatever
    // same-provider notification comes on the NEW connection is not that lost
    // echo, so a surviving marker must not swallow it.
    const second = new FakeClient("ready");
    store.connectionChanged(second, "ready");
    const listSpy = vi.fn(() => LISTING);
    second.on("evener/instance/list", listSpy);
    // Let the reconnect's own restore fetch settle before counting.
    await vi.advanceTimersByTimeAsync(0);
    const before = listSpy.mock.calls.length;
    second.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);
    expect(listSpy.mock.calls.length).toBe(before + 1);
  });

  test("a stale save failure from a replaced connection cannot retire the new connection's marker", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = new FakeClient("ready");
    store.connectionChanged(first, "ready");
    first.on("evener/instance/list", () => LISTING);
    let rejectFirst: (reason: Error) => void = () => {};
    const firstSave = new Promise<AuthStatusResponse>((_resolve, reject) => {
      rejectFirst = reject;
    });
    first.on("evener/auth/apiKey/set", () => firstSave);
    await store.getState().fetch();

    const firstPending = store.getState().setApiKey("work", "first");
    // The connection is replaced while the first save is still in flight: the
    // old connection's callback lands after its markers were cleared.
    // The replacement answers its own restore read: a connection whose own
    // listing has not landed yet refuses writes (requireWritableClient).
    const second = new FakeClient("ready");
    second.on("evener/instance/list", () => LISTING);
    store.connectionChanged(second, "ready");
    await vi.advanceTimersByTimeAsync(0); // the reconnect's restore fetch settles

    let resolveSecond: (value: AuthStatusResponse) => void = () => {};
    const secondSave = new Promise<AuthStatusResponse>((resolve) => {
      resolveSecond = resolve;
    });
    second.on("evener/auth/apiKey/set", () => secondSave);
    const secondPending = store.getState().setApiKey("work", "second");

    // The stale rejection must be ignored whole - it belongs to a connection
    // that is gone - and must not retire the new connection's marker.
    rejectFirst(new Error("hub refused the old key"));
    await expect(firstPending).rejects.toThrow("hub refused the old key");

    resolveSecond({ provider: "work", supported: true, signedIn: true, activeSource: "store", hasStoredOAuth: false });
    await secondPending;
    const before = store.getState().selfRefresh;

    // The new connection's own echo is still consumed as its own, so the
    // coalesced read keeps the self mark.
    second.emitNotification({ method: "evener/auth/updated", params: { provider: "work", activeSource: "store" } });
    await vi.advanceTimersByTimeAsync(250);

    expect(store.getState().selfRefresh).toBeGreaterThan(before);
  });

  test("a stale save success from a replaced connection does not schedule a self-marked read", async () => {
    vi.useFakeTimers();
    const store = createCredentialInstancesStore({ ownClientId: () => "tab-1" });
    const first = new FakeClient("ready");
    store.connectionChanged(first, "ready");
    first.on("evener/instance/list", () => LISTING);
    let resolveFirst: (value: AuthStatusResponse) => void = () => {};
    const firstSave = new Promise<AuthStatusResponse>((resolve) => {
      resolveFirst = resolve;
    });
    first.on("evener/auth/apiKey/set", () => firstSave);
    await store.getState().fetch();

    const firstPending = store.getState().setApiKey("work", "first");
    // The connection is replaced before the first save's success lands.
    const second = new FakeClient("ready");
    store.connectionChanged(second, "ready");
    second.on("evener/instance/list", () => LISTING);
    await vi.advanceTimersByTimeAsync(0); // the reconnect's restore fetch settles
    const before = store.getState().selfRefresh;

    // The old connection's success must not schedule a read on the new one,
    // let alone mark it as this connection's own refresh.
    resolveFirst({ provider: "work", supported: true, signedIn: true, activeSource: "store", hasStoredOAuth: false });
    await firstPending;
    await vi.advanceTimersByTimeAsync(250);

    expect(store.getState().selfRefresh).toBe(before);
    expect(store.getState().instances).toEqual([WORK]);
  });
});
