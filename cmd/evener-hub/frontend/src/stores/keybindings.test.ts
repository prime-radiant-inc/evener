import type { KeybindingsOverrides, KeybindingsRule } from "@evener/appwire-client";
import {
  ACTIONS,
  type Binding,
  friendlyErrorMessage,
  registerDefaultBindings,
  serializeChord,
} from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { afterEach, beforeAll, beforeEach, describe, expect, test, vi } from "vitest";
import { keybindingsRegistry } from "../keybindings/appRegistry";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import { connectionStore } from "./connection";
import { keybindingsStore, resetKeybindingsStoreForTests } from "./keybindings";
import { prefsStore, resetPrefsStoreForTests } from "./prefs";

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
});

function resetRegistryToDefaults(): void {
  for (const binding of keybindingsRegistry.getState().bindings) {
    keybindingsRegistry.getState().unregisterBinding(binding.id);
  }
  registerDefaultBindings(keybindingsRegistry);
}

function bindingsFor(actionId: string): Binding[] {
  return keybindingsRegistry.getState().bindings.filter((b) => b.actionId === actionId);
}

function overridesPayload(revision: number, rules: KeybindingsRule[]): KeybindingsOverrides {
  return { version: 1, revision, rules };
}

async function wireClient(client: FakeClient, supported: boolean): Promise<void> {
  connectionStore.getState().connect(client);
  connectionStore.setState({
    features: { ...(await client.connect()).features, keybindingsSettings: supported },
  });
  await keybindingsStore.getState().refreshOverrides();
}

beforeEach(() => {
  connectionStore.setState({ state: "idle", serverInfo: undefined, features: undefined, client: null });
  resetKeybindingsStoreForTests();
  resetRegistryToDefaults();
  localStorage.clear();
  resetPrefsStoreForTests();
});

afterEach(() => {
  connectionStore.setState({ state: "idle", serverInfo: undefined, features: undefined, client: null });
  resetKeybindingsStoreForTests();
  resetRegistryToDefaults();
  localStorage.clear();
  resetPrefsStoreForTests();
  vi.restoreAllMocks();
});

describe("keybindings store: startup", () => {
  test("a GET carrying loadError applies the fallback rules but lands hubError so editing stays read-only", async () => {
    // The hub's persisted state failed to load: rules are the shipped-default
    // fallback (what is actually in effect), loadError is the diagnostic. The
    // store must show the fallback AND keep the editing gate closed - PATCH
    // rejects in this state, so a writable editor would fail every save
    // (roborev PR #884 round 6).
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => ({
      ...overridesPayload(0, []),
      loadError: "keybindings state is unavailable: decode keybindings state: unexpected end",
    }));
    await wireClient(client, true);

    expect(keybindingsStore.getState().loaded).toBe(true);
    expect(keybindingsStore.getState().hubError).toBe(
      "keybindings state is unavailable: decode keybindings state: unexpected end",
    );
    // A repeat refresh re-carries the diagnostic: no flap back to writable.
    await keybindingsStore.getState().refreshOverrides();
    expect(keybindingsStore.getState().hubError).not.toBeNull();
  });

  test("applies the hub overrides to the registry on connect", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      overridesPayload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);

    const bindings = bindingsFor(ACTIONS.paletteOpen);
    expect(bindings).toHaveLength(1);
    expect(bindings[0]?.id).toBe(`${ACTIONS.paletteOpen}#override`);
    expect(serializeChord(bindings[0]?.chord ?? [])).toBe("Control+P");

    const state = keybindingsStore.getState();
    expect(state.hubSupport).toBe("supported");
    expect(state.revision).toBe(3);
    expect(state.overrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    expect(state.warnings).toEqual([]);
    expect(state.hubError).toBeNull();
  });

  test("defaults only when the server predates the feature: no request, unsupported state, no crash", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => overridesPayload(3, []));
    await wireClient(client, false);

    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/get")).toHaveLength(0);
    expect(keybindingsStore.getState().hubSupport).toBe("unsupported");
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("an unreachable hub surfaces hubError and leaves defaults in place", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => {
      throw new Error("socket went away");
    });
    await wireClient(client, true);

    expect(keybindingsStore.getState().hubError).toBe(friendlyErrorMessage(new Error("socket went away")));
    expect(bindingsFor(ACTIONS.paletteOpen)).toHaveLength(2);
  });

  test("malformed get payloads surface hubError and leave defaults in place", async () => {
    const client = new FakeClient("ready");
    client.on(
      "evener/settings/keybindings/get",
      () => ({ version: 2, revision: "three", rules: "nope" }) as unknown as KeybindingsOverrides,
    );
    await wireClient(client, true);

    expect(keybindingsStore.getState().hubError).not.toBeNull();
    expect(bindingsFor(ACTIONS.paletteOpen)).toHaveLength(2);
  });

  test("semantically invalid rules are skipped with warnings; valid rules still apply", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      overridesPayload(2, [
        { action: "no.such.action", chord: "Control+P" },
        { action: ACTIONS.railToggle, chord: "Control+W" }, // reserved on this platform
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]),
    );
    await wireClient(client, true);

    const state = keybindingsStore.getState();
    expect(state.warnings.map((w) => w.reason)).toEqual(["unknown-action", "reserved-chord"]);
    expect(state.overrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    expect(bindingsFor(ACTIONS.composerFocus).map((b) => b.id)).toEqual([`${ACTIONS.composerFocus}#override`]);
    expect(bindingsFor(ACTIONS.railToggle)).toHaveLength(2);
  });
});

// The stale-hub window: replacing the client must not let the previous
// hub's payload present as current (a PATCH composed from it would carry
// the old expectedRevision and rules to the NEW hub), and the registry must
// not keep firing the old hub's overrides one layer down.
describe("keybindings store: client replacement (stale-hub window)", () => {
  /** Replaces the wired client with one whose get never resolves: the
   * refresh starts (hubLoading) but never lands, holding the store in the
   * stale window. */
  async function rewireToHangingClient(): Promise<FakeClient> {
    const client = new FakeClient("ready");
    const initialize = client.initializeResult;
    if (initialize === null) throw new Error("FakeClient has no cached initialize result");
    client.scriptHandshake({
      ...initialize,
      features: { ...initialize.features, keybindingsSettings: true },
    });
    client.on("evener/settings/keybindings/get", () => new Promise<KeybindingsOverrides>(() => {}));
    connectionStore.getState().connect(client);
    connectionStore.setState({
      features: { ...(await client.connect()).features, keybindingsSettings: true },
    });
    return client;
  }

  async function wireClientAWithPaletteOverride(): Promise<FakeClient> {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      overridesPayload(7, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([`${ACTIONS.paletteOpen}#override`]);
    expect(keybindingsStore.getState().revision).toBe(7);
    expect(keybindingsStore.getState().loaded).toBe(true);
    return client;
  }

  test("client replacement un-applies the old hub's overrides from the registry and resets the hub state", async () => {
    await wireClientAWithPaletteOverride();

    await rewireToHangingClient();

    // Immediately - hub B's refresh is still in flight - the registry is
    // back on defaults and the store carries none of hub A's payload.
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
    const state = keybindingsStore.getState();
    expect(state.revision).toBe(0);
    expect(state.overrides).toEqual([]);
    expect(state.rawOverrides).toEqual([]);
    expect(state.warnings).toEqual([]);
    expect(state.loaded).toBe(false);
  });

  test("a patch attempted in the stale window throws before any wire request", async () => {
    await wireClientAWithPaletteOverride();
    const clientB = await rewireToHangingClient();

    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]),
    ).rejects.toThrow(/unavailable/);

    expect(clientB.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(0);
    // Hub A's override stays un-applied: the rejected patch changed nothing.
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("after the new hub's refresh lands, patching works with the NEW hub's revision and rules", async () => {
    const clientA = await wireClientAWithPaletteOverride();

    // Hub B holds its own state at a COLLIDING revision (the overwrite the
    // stale window would have caused): the patch must compose from B's
    // (empty) rule set with B's expectedRevision, never A's payload.
    const clientB = new FakeClient("ready");
    clientB.on("evener/settings/keybindings/get", () => overridesPayload(7, []));
    clientB.on("evener/settings/keybindings/patch", (params) => overridesPayload(8, params.config.rules));
    connectionStore.getState().connect(clientB);
    connectionStore.setState({
      features: { ...(await clientB.connect()).features, keybindingsSettings: true },
    });
    await keybindingsStore.getState().refreshOverrides();

    expect(keybindingsStore.getState().loaded).toBe(true);
    const result = await keybindingsStore
      .getState()
      .patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    expect(result.revision).toBe(8);
    const patchCalls = clientB.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
    expect(patchCalls).toHaveLength(1);
    expect(patchCalls[0]?.params).toEqual({
      expectedRevision: 7,
      config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Control+M" }] },
    });
    // Hub A never saw a patch.
    expect(clientA.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(0);
  });

  test("a stale client's ready callback cannot begin a generation once it has been replaced", async () => {
    const stale = new FakeClient("connecting");
    const current = new FakeClient("ready");
    current.on("evener/settings/keybindings/get", () => overridesPayload(3, []));
    const staleReady = vi.spyOn(stale, "onReady");
    connectionStore.getState().connect(stale);
    connectionStore.setState({
      features: { ...(await stale.connect()).features, keybindingsSettings: true },
    });
    // The callback the module registered on `stale`, captured before it ever
    // fires - `stale` is still mid-handshake, so nothing has begun yet.
    const staleReadyCallback = staleReady.mock.calls[0]?.[0];
    expect(staleReadyCallback).toBeDefined();

    connectionStore.getState().connect(current);
    connectionStore.setState({
      features: { ...(await current.connect()).features, keybindingsSettings: true },
    });
    const callsAfterCurrentWired = current.calls.length;

    // The race this fixes: `stale`'s own dispatch can snapshot its ready
    // handlers before rewireClient's unsubscribe removes this one, so it
    // still runs - after `current` is already the wired client.
    staleReadyCallback?.(await stale.connect());

    expect(current.calls.length).toBe(callsAfterCurrentWired);
  });
});

describe("keybindings store: support loss", () => {
  test("a same-client reconnect serving a LOWER revision (hub restarted, state reset) applies authoritatively", async () => {
    let payload = overridesPayload(5, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload);
    await wireClient(client, true);
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([`${ACTIONS.paletteOpen}#override`]);
    expect(keybindingsStore.getState().revision).toBe(5);

    // The hub restarted behind the SAME client connection: its state file is
    // fresh, so the reconnect's refresh legitimately serves revision 0. The
    // ready flap invalidates the generation, and the revision baseline must
    // reset with it - otherwise applyHubOverrides' stale guard rejects the
    // authoritative payload on every refresh, the old shortcut stays live,
    // and editing stays silently disabled (roborev PR #884 round 11). This
    // is the finding-34 reset extended to the plain ready flap.
    payload = overridesPayload(0, []);
    const initialize = await client.connect();
    client.emitStateChange("idle");
    client.emitReady({ ...initialize, features: { ...initialize.features, keybindingsSettings: true } });
    await nextMacrotask();
    expect(keybindingsStore.getState().loaded).toBe(true);

    expect(keybindingsStore.getState().revision).toBe(0);
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a transient disconnect of a SUPPORTED hub keeps the overrides applied", async () => {
    // The ruled behavior, pinned: while a supported hub is temporarily
    // unreachable the feature set is unknown, not contradicted - the rows
    // show the overrides read-only and the chords keep firing.
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      overridesPayload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([`${ACTIONS.paletteOpen}#override`]);

    connectionStore.setState({ state: "idle", features: undefined });

    expect(keybindingsStore.getState().hubSupport).toBe("unknown");
    expect(bindingsFor(ACTIONS.paletteOpen).map((b) => b.id)).toEqual([`${ACTIONS.paletteOpen}#override`]);
    expect(serializeChord(bindingsFor(ACTIONS.paletteOpen)[0]?.chord ?? [])).toBe("Control+P");
  });
});

// A characterKeyTriggers flip re-validates the persisted rules against the
// new pref: the simulation treats the "?" entry as pref-authoritative (the
// re-apply runs in the flip instant, before the controller's reconcile has
// re-registered/unregistered it), so a rule skipped under one pref applies
// under the other - and vice versa - with the warnings list following.
describe("keybindings store: pref flips re-validate persisted overrides", () => {
  test("a Shift+? override skipped while the pref is on applies when the pref flips off, and is skipped again when it flips back on", async () => {
    // Pref ON (default), "?" live: the claim conflicts with the built-in
    // trigger and is skipped with a conflict warning.
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      overridesPayload(1, [{ action: ACTIONS.composerFocus, chord: "Shift+?" }]),
    );
    await wireClient(client, true);
    expect(bindingsFor(ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      ACTIONS.composerFocus,
      `${ACTIONS.composerFocus}#mod-twin`,
    ]);
    const skipped = keybindingsStore.getState().warnings;
    expect(skipped).toHaveLength(1);
    expect(skipped[0]?.reason).toBe("conflict");
    expect(skipped[0]?.conflictWith).toBe(ACTIONS.cheatsheetToggle);
    // The RAW set retains the skipped rule - it is still the hub's state.
    expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Shift+?" }]);

    // Pref OFF: the re-apply simulates "?" as absent (it is still live in
    // the registry for this instant - the controller's reconcile has not
    // unregistered it yet, and in this test file no reconcile is installed
    // at all), so the claim validates clean and APPLIES; the warning clears.
    prefsStore.getState().setCharacterKeyTriggers(false);
    expect(bindingsFor(ACTIONS.composerFocus).map((b) => b.id)).toEqual([`${ACTIONS.composerFocus}#override`]);
    expect(keybindingsStore.getState().warnings).toEqual([]);
    expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Shift+?" }]);

    // Pref ON again: symmetric - the claim stops validating (the simulated
    // map claims "?" again), the restore wins, and the warning returns.
    prefsStore.getState().setCharacterKeyTriggers(true);
    expect(bindingsFor(ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      ACTIONS.composerFocus,
      `${ACTIONS.composerFocus}#mod-twin`,
    ]);
    const reskipped = keybindingsStore.getState().warnings;
    expect(reskipped).toHaveLength(1);
    expect(reskipped[0]?.reason).toBe("conflict");
    expect(reskipped[0]?.conflictWith).toBe(ACTIONS.cheatsheetToggle);
  });

  test("a pref flip with no ?-related overrides changes nothing", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      overridesPayload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    const before = bindingsFor(ACTIONS.paletteOpen);
    expect(before.map((b) => b.id)).toEqual([`${ACTIONS.paletteOpen}#override`]);

    prefsStore.getState().setCharacterKeyTriggers(false);
    prefsStore.getState().setCharacterKeyTriggers(true);

    // Same effective map - same binding OBJECTS, nothing torn down - and no
    // warnings appeared.
    expect(bindingsFor(ACTIONS.paletteOpen)).toEqual(before);
    expect(bindingsFor(ACTIONS.paletteOpen)[0]).toBe(before[0]);
    expect(keybindingsStore.getState().warnings).toEqual([]);
    expect(keybindingsStore.getState().overrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    expect(keybindingsStore.getState().revision).toBe(1);
  });
});
