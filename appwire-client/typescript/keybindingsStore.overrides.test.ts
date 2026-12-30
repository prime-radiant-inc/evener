import { beforeEach, describe, expect, test } from "vitest";
import { WireError } from "./errors";
import { ACTIONS } from "./keybindingActions";
import { serializeChord } from "./keybindingChord";
import { CHARACTER_KEY_TRIGGER_BINDING_ID } from "./keybindingDefaults";
import type { KeybindingsRegistry } from "./keybindingRegistry";
import { createKeybindingsStore, type KeybindingsStore } from "./keybindingsStore";
import { deferred } from "./testing/deferred";
import { deferRequest, FakeClient } from "./testing/fakeClient";
import { registryWithDefaults } from "./testing/keybindingRegistry";
import { bindingsFor, defaultChordOf, payload, readyStore } from "./testing/keybindingsStoreTestUtils";
import { nextMacrotask } from "./testing/macrotask";
import type { KeybindingsOverrides, KeybindingsRule } from "./types.gen";

const getMethod = "evener/settings/keybindings/get";
const patchMethod = "evener/settings/keybindings/patch";

let keybindingsRegistry!: KeybindingsRegistry;
let keybindingsStore!: KeybindingsStore;
let characterKeyTriggers = true;

beforeEach(() => {
  keybindingsRegistry = registryWithDefaults();
  characterKeyTriggers = true;
});

async function wireClient(client: FakeClient, supported: boolean): Promise<void> {
  if (supported) {
    keybindingsStore = await readyStore(client, {
      registry: keybindingsRegistry,
      characterKeyTriggers: () => characterKeyTriggers,
    });
    return;
  }
  keybindingsStore = createKeybindingsStore({
    client,
    registry: keybindingsRegistry,
    characterKeyTriggers: () => characterKeyTriggers,
  });
  keybindingsStore.setSupport("unsupported");
  keybindingsStore.beginReadyGeneration();
  await keybindingsStore.getState().refreshOverrides();
}

describe("keybindings store: changed reconciliation", () => {
  test("a changed notification rebinds the delta and leaves other bindings untouched (same object identity)", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [
        { action: ACTIONS.paletteOpen, chord: "Control+P" },
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]),
    );
    await wireClient(client, true);
    const untouched = bindingsFor(keybindingsRegistry, ACTIONS.railToggle);
    const untouchedOverride = bindingsFor(keybindingsRegistry, ACTIONS.composerFocus);

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(4, [
        { action: ACTIONS.paletteOpen, chord: "Control+U" },
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]),
    });

    const bindings = bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen);
    expect(bindings).toHaveLength(1);
    expect(serializeChord(bindings[0]?.chord ?? [])).toBe("Control+U");
    // The delta discipline: rail.toggle's binding objects were never torn down.
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle)).toEqual(untouched);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle)[0]).toBe(untouched[0]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus)).toEqual(untouchedOverride);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus)[0]).toBe(untouchedOverride[0]);
    expect(keybindingsStore.getState().revision).toBe(4);
  });

  test("a changed notification that drops an override restores the action's defaults", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen)).toHaveLength(1);

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(4, []),
    });

    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
    expect(keybindingsStore.getState().overrides).toEqual([]);
    expect(keybindingsStore.getState().revision).toBe(4);
  });

  test("a changed notification can unbind an action (chord null)", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(1, []));
    await wireClient(client, true);

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(2, [{ action: ACTIONS.paletteOpen, chord: null }]),
    });

    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen)).toHaveLength(0);
    expect(keybindingsStore.getState().overrides).toEqual([{ action: ACTIONS.paletteOpen, chord: null }]);
  });

  test("a stale changed notification (older revision) is ignored", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(5, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(2, []),
    });

    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    expect(keybindingsStore.getState().revision).toBe(5);
  });
});

describe("keybindings store: patch", () => {
  test("sends expectedRevision and applies the canonical response", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    const requested: KeybindingsRule[] = [{ action: ACTIONS.composerFocus, chord: "Control+M" }];
    client.on("evener/settings/keybindings/patch", () => payload(4, requested));
    await wireClient(client, true);

    const result = await keybindingsStore.getState().patchOverrides(requested);

    expect(result.revision).toBe(4);
    const patchCalls = client.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
    expect(patchCalls).toHaveLength(1);
    expect(patchCalls[0]?.params).toEqual({
      expectedRevision: 3,
      config: { version: 1, rules: requested },
    });
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      `${ACTIONS.composerFocus}#override`,
    ]);
    expect(keybindingsStore.getState().revision).toBe(4);
    expect(keybindingsStore.getState().conflict).toBeNull();
  });

  test("a revision conflict refreshes to the server's current state and surfaces the conflict", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    client.on("evener/settings/keybindings/patch", () => {
      throw new WireError("revision conflict", -32013, {
        evenerErrorInfo: "conflict",
        current: payload(6, [{ action: ACTIONS.railToggle, chord: "Control+R" }]),
      });
    });
    await wireClient(client, true);

    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]),
    ).rejects.toThrow("revision conflict");

    const state = keybindingsStore.getState();
    expect(state.revision).toBe(6);
    expect(state.conflict).toBe("revision conflict");
    expect(state.hubError).toBe("revision conflict");
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus)).toHaveLength(2);
  });

  test("a non-conflict patch failure surfaces hubError and changes nothing", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    client.on("evener/settings/keybindings/patch", () => {
      throw new WireError("state unavailable", -32014);
    });
    await wireClient(client, true);

    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]),
    ).rejects.toThrow("state unavailable");

    expect(keybindingsStore.getState().hubError).toBe("state unavailable");
    expect(keybindingsStore.getState().conflict).toBeNull();
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus)).toHaveLength(2);
  });

  test("a post-rename durable failure applies the carried canonical state instead of surfacing hubError", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    client.on("evener/settings/keybindings/patch", () => {
      throw new WireError("sync keybindings state directory: boom", -32603, {
        evenerErrorInfo: "keybindingsPostRename",
        applied: payload(4, [{ action: ACTIONS.railToggle, chord: "Control+R" }]),
      });
    });
    await wireClient(client, true);

    // The hub's rename already published the patch; only a follow-up durable
    // step failed. The error carries the applied canonical state, so the
    // write resolves as APPLIED - a blocking hubError here would disable
    // editing over bindings that are already live (roborev PR #884 round 2).
    const result = await keybindingsStore
      .getState()
      .patchOverrides([{ action: ACTIONS.railToggle, chord: "Control+R" }]);

    expect(result.revision).toBe(4);
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().revision).toBe(4);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);
  });

  test("patch against an unsupported server throws without a request", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    client.on("evener/settings/keybindings/patch", () => payload(4, []));
    await wireClient(client, false);

    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]),
    ).rejects.toThrow(/unavailable/);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(0);
  });

  // Pre-flight semantic validation (the parked 2b minor, made live by the
  // settings editor): a rule the reconcile would skip is rejected BEFORE the
  // hub write, with the validation layer's message. A client-side authoring
  // error is not hub-sourced - no PATCH leaves, hubError and conflict stay
  // null, and rawOverrides and the registry are untouched.
  test.each<[string, KeybindingsRule[], KeybindingsRule[], string | RegExp]>([
    // palette.open's default (Control+[Meta]+K with its twin) overlaps a
    // strict Control+K claim by another action.
    [
      "a chord conflicting with a live binding",
      [],
      [{ action: ACTIONS.composerFocus, chord: "Control+K" }],
      `chord "Control+K" in scope "global" is already bound by "Open the command palette" (${ACTIONS.paletteOpen})`,
    ],
    // Control+W is on the every-platform reserved list (the browser never
    // delivers it to the page).
    [
      "a platform-reserved chord",
      [],
      [{ action: ACTIONS.composerFocus, chord: "Control+W" }],
      'chord "Control+W" is reserved',
    ],
    [
      "an unknown action",
      [],
      [{ action: "no.such.action", chord: "Control+M" }],
      'unknown keybinding action "no.such.action"',
    ],
    // The editor submits the FULL desired rule set; two rules claiming the
    // same chord must not reach the hub at all.
    [
      "a conflicting rule inside a larger payload",
      [],
      [
        { action: ACTIONS.composerFocus, chord: "Control+M" },
        { action: ACTIONS.nextNeedsYou, chord: "Control+M" },
      ],
      "already bound by",
    ],
    // palette.open's default overlaps a strict Control+K claim: a NEW
    // warning, not one the raw set already produces.
    [
      "a conflict the edit introduces beside a preserved invalid rule",
      [{ action: "no.such.action", chord: "Control+P" }],
      [
        { action: "no.such.action", chord: "Control+P" },
        { action: ACTIONS.composerFocus, chord: "Control+K" },
      ],
      `chord "Control+K" in scope "global" is already bound by "Open the command palette" (${ACTIONS.paletteOpen})`,
    ],
    [
      "an edited action's own invalid chord beside a preserved invalid rule",
      [{ action: "no.such.action", chord: "Control+P" }],
      [
        { action: "no.such.action", chord: "Control+P" },
        { action: ACTIONS.railToggle, chord: "Control+W" }, // reserved on this platform
      ],
      'chord "Control+W" is reserved',
    ],
  ])(
    "%s is rejected pre-flight without sending a PATCH and leaves state and registry untouched",
    async (_name, raw, proposed, error) => {
      const client = new FakeClient("ready");
      client.on(getMethod, () => payload(3, raw));
      client.on(patchMethod, () => payload(4, []));
      await wireClient(client, true);
      const bindingsBefore = keybindingsRegistry.getState().bindings;

      await expect(keybindingsStore.getState().patchOverrides(proposed)).rejects.toThrow(error);

      expect(client.calls.filter((c) => c.method === patchMethod)).toHaveLength(0);
      expect(keybindingsStore.getState().hubError).toBeNull();
      expect(keybindingsStore.getState().conflict).toBeNull();
      expect(keybindingsStore.getState().rawOverrides).toEqual(raw);
      expect(keybindingsRegistry.getState().bindings).toEqual(bindingsBefore);
    },
  );

  // The store retains the hub's RAW rules (rawOverrides) so a PATCH composed
  // from them preserves rules validation skips; pre-flight then tolerates
  // warnings the current raw set already produces (baseline), rejecting only
  // what the edit itself introduced.
  test("the raw rule set is retained verbatim while the validated set drives application", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [
        { action: "no.such.action", chord: "Control+P" },
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]),
    );
    await wireClient(client, true);

    const state = keybindingsStore.getState();
    expect(state.rawOverrides).toEqual([
      { action: "no.such.action", chord: "Control+P" },
      { action: ACTIONS.composerFocus, chord: "Control+M" },
    ]);
    // Application/display still see only the validated rule.
    expect(state.overrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    expect(state.warnings.map((w) => w.message)).toEqual(['unknown keybinding action "no.such.action"']);
  });

  test("a patch carrying a preserved invalid rule passes pre-flight and the rule reaches the hub verbatim", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, [{ action: "no.such.action", chord: "Control+P" }]));
    client.on("evener/settings/keybindings/patch", (params) => payload(4, params.config.rules));
    await wireClient(client, true);

    // Composed the way the editor composes: raw rules with one swapped. The
    // unknown-action warning is baseline (the current raw set already
    // produces it), so it must NOT reject the edit.
    const result = await keybindingsStore.getState().patchOverrides([
      { action: "no.such.action", chord: "Control+P" },
      { action: ACTIONS.composerFocus, chord: "Control+M" },
    ]);

    expect(result.revision).toBe(4);
    const patchCalls = client.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
    expect(patchCalls).toHaveLength(1);
    expect(patchCalls[0]?.params).toEqual({
      expectedRevision: 3,
      config: {
        version: 1,
        rules: [
          { action: "no.such.action", chord: "Control+P" },
          { action: ACTIONS.composerFocus, chord: "Control+M" },
        ],
      },
    });
    // The preserved rule is still skipped (never applied) after the confirm.
    expect(keybindingsStore.getState().rawOverrides).toEqual([
      { action: "no.such.action", chord: "Control+P" },
      { action: ACTIONS.composerFocus, chord: "Control+M" },
    ]);
    expect(keybindingsStore.getState().overrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
  });
});

describe("keybindings store: reconcile resilience", () => {
  test("dropping an override whose default chord was reclaimed degrades to a warning and restores every action", async () => {
    // The reviewer's reproduction. Payload 1 is legal via freed-chord
    // reclaim: palette.open moves away, rail.toggle claims its default chord.
    const paletteDefault = defaultChordOf(keybindingsRegistry, ACTIONS.paletteOpen);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(1, [
        { action: ACTIONS.paletteOpen, chord: "Control+Y" },
        { action: ACTIONS.railToggle, chord: paletteDefault },
      ]),
    );
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);

    // Payload 2 drops palette.open's override: restoring its default needs
    // the chord rail.toggle is holding. The reconcile must not throw.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(2, [{ action: ACTIONS.railToggle, chord: paletteDefault }]),
    });

    const state = keybindingsStore.getState();
    expect(state.hubError).toBeNull();
    expect(state.revision).toBe(2);
    // The restore wins: the rule claiming the restored default's chord is
    // skipped with a conflict warning, so BOTH actions fall back to their
    // defaults and every action stays bound.
    expect(state.warnings).toHaveLength(1);
    expect(state.warnings[0]?.reason).toBe("conflict");
    expect(state.warnings[0]?.rule).toEqual({ action: ACTIONS.railToggle, chord: paletteDefault });
    expect(state.warnings[0]?.conflictWith).toBe(ACTIONS.paletteOpen);
    expect(state.overrides).toEqual([]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      ACTIONS.railToggle,
      `${ACTIONS.railToggle}#mod-twin`,
    ]);
  });

  test("a reconcile failure on the changed path sets hubError, keeps the revision retryable, and rolls back", async () => {
    const paletteDefault = defaultChordOf(keybindingsRegistry, ACTIONS.paletteOpen);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    expect(keybindingsStore.getState().revision).toBe(1);

    // Out-of-band wedge: a foreign binding squats palette.open's default
    // chord, so restoring it (when the override is dropped) conflicts with a
    // binding no rule can be reassigned to.
    keybindingsRegistry
      .getState()
      .registerBinding({ id: "foreign", actionId: "foreign.action", chord: paletteDefault });

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(2, []),
    });

    const failed = keybindingsStore.getState();
    // Nothing escaped the notification dispatch; the failure is surfaced.
    expect(failed.hubError).not.toBeNull();
    // The revision did NOT advance past a failed apply...
    expect(failed.revision).toBe(1);
    // ...and the registry rolled back to its last good state.
    const paletteBindings = bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen);
    expect(paletteBindings.map((b) => b.id)).toEqual([`${ACTIONS.paletteOpen}#override`]);
    expect(serializeChord(paletteBindings[0]?.chord ?? [])).toBe("Control+P");

    // Removing the wedge makes the SAME revision retryable (the stale guard
    // did not eat it).
    keybindingsRegistry.getState().unregisterBinding("foreign");
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(2, []),
    });
    const retried = keybindingsStore.getState();
    expect(retried.hubError).toBeNull();
    expect(retried.revision).toBe(2);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("reset restores defaults safely after a wedging attempt", async () => {
    const paletteDefault = defaultChordOf(keybindingsRegistry, ACTIONS.paletteOpen);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    keybindingsRegistry
      .getState()
      .registerBinding({ id: "foreign", actionId: "foreign.action", chord: paletteDefault });

    expect(() => keybindingsStore.reset()).not.toThrow();
    expect(keybindingsStore.getState().revision).toBe(0);
    expect(keybindingsStore.getState().overrides).toEqual([]);
  });
});

describe("keybindings store: hubError/conflict clear symmetry", () => {
  // The parked 2b asymmetry: conflict was cleared ONLY by a successful patch
  // while hubError cleared on any successful apply, so a revision-race notice
  // outlived the state it described. Both now clear together.
  async function stageConflict(client: FakeClient): Promise<void> {
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    client.on("evener/settings/keybindings/patch", () => {
      throw new WireError("revision conflict", -32013, {
        evenerErrorInfo: "conflict",
        current: payload(6, []),
      });
    });
    await wireClient(client, true);
    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]),
    ).rejects.toThrow("revision conflict");
    expect(keybindingsStore.getState().conflict).toBe("revision conflict");
    expect(keybindingsStore.getState().hubError).toBe("revision conflict");
  }

  test("a successful changed notification after a conflict clears BOTH conflict and hubError", async () => {
    const client = new FakeClient("ready");
    await stageConflict(client);

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(7, []),
    });

    expect(keybindingsStore.getState().conflict).toBeNull();
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().revision).toBe(7);
  });

  test("a successful refresh after a conflict clears BOTH conflict and hubError", async () => {
    const client = new FakeClient("ready");
    await stageConflict(client);
    client.on("evener/settings/keybindings/get", () => payload(7, []));

    await keybindingsStore.getState().refreshOverrides();

    expect(keybindingsStore.getState().conflict).toBeNull();
    expect(keybindingsStore.getState().hubError).toBeNull();
  });

  test("a support drop after a conflict clears BOTH conflict and hubError", async () => {
    const client = new FakeClient("ready");
    await stageConflict(client);

    // The connection losing its feature set (disconnect/reconnect without
    // the feature) makes the conflict notice as stale as hubError.
    keybindingsStore.setSupport("unknown");

    expect(keybindingsStore.getState().conflict).toBeNull();
    expect(keybindingsStore.getState().hubError).toBeNull();
  });

  test("a stale changed notification (older revision) clears NEITHER conflict nor hubError", async () => {
    const client = new FakeClient("ready");
    await stageConflict(client);

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(4, []),
    });

    expect(keybindingsStore.getState().conflict).toBe("revision conflict");
    expect(keybindingsStore.getState().hubError).toBe("revision conflict");
  });
});

describe("keybindings store: atomic un-apply", () => {
  test("client replacement un-applies a reclaimed-chord pair atomically", async () => {
    // Payload 1 is legal via freed-chord reclaim: palette.open moves away,
    // rail.toggle claims palette.open's default chord. Restoring BOTH on
    // un-apply needs the two-phase unwind: restoring palette.open while
    // rail.toggle's override still squats its default chord throws.
    const paletteDefault = defaultChordOf(keybindingsRegistry, ACTIONS.paletteOpen);
    const clientA = new FakeClient("ready");
    clientA.on("evener/settings/keybindings/get", () =>
      payload(1, [
        { action: ACTIONS.paletteOpen, chord: "Control+Y" },
        { action: ACTIONS.railToggle, chord: paletteDefault },
      ]),
    );
    await wireClient(clientA, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);

    keybindingsStore.endReadyGeneration();
    expect(keybindingsStore.detachHub()).toBe(true);

    // BOTH actions are back at their defaults: no orphaned override binding.
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      ACTIONS.railToggle,
      `${ACTIONS.railToggle}#mod-twin`,
    ]);
  });

  test("a wedged unwind rolls the registry back, keeps the applied map, and never throws", async () => {
    const paletteDefault = defaultChordOf(keybindingsRegistry, ACTIONS.paletteOpen);
    const clientA = new FakeClient("ready");
    clientA.on("evener/settings/keybindings/get", () =>
      payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]),
    );
    await wireClient(clientA, true);

    // Out-of-band wedge: free the override binding and squat palette.open's
    // default chord with a foreign binding, so restoring the default throws.
    keybindingsRegistry.getState().unregisterBinding(`${ACTIONS.paletteOpen}#override`);
    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: paletteDefault,
    });

    // Client replacement's un-apply must NOT throw and must roll back: the
    // registry keeps the wedged shape exactly. Start the replacement's new
    // generation with a hanging refresh before checking the retained shape.
    const getResponse = deferred<KeybindingsOverrides>();
    let resolveGet: ((payload: KeybindingsOverrides) => void) | undefined;
    clientA.on("evener/settings/keybindings/get", () => {
      resolveGet = getResponse.resolve;
      return getResponse.promise;
    });
    keybindingsStore.endReadyGeneration();
    expect(keybindingsStore.detachHub()).toBe(false);
    keybindingsStore.beginReadyGeneration();
    const refresh = keybindingsStore.getState().refreshOverrides();

    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen)).toEqual([]);
    expect(keybindingsRegistry.getState().bindings.some((b) => b.id === "foreign.squatter")).toBe(true);

    // Hub B's refresh lands an EMPTY payload. Because the applied map
    // survived the rolled-back unwind, the reconcile RETRIES the restore of
    // palette.open, hits the same wedge, rolls back, and surfaces hubError -
    // the revision does not advance and the state never presents as loaded.
    // (Had the unwind cleared the map, the empty payload would apply clean
    // against the wedged registry and confirm revision 1.)
    await nextMacrotask();
    expect(resolveGet).toBeDefined();
    resolveGet?.(payload(1, []));
    await refresh;
    await nextMacrotask();
    expect(keybindingsStore.getState().hubError).not.toBeNull();

    expect(keybindingsStore.getState().revision).toBe(0);
    expect(keybindingsStore.getState().loaded).toBe(false);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen)).toEqual([]);
    expect(keybindingsRegistry.getState().bindings.some((b) => b.id === "foreign.squatter")).toBe(true);
  });
});

describe("keybindings store: patch gating", () => {
  test("a patch attempted while a refresh is in flight throws before any wire request", async () => {
    let pending: Promise<KeybindingsOverrides> | undefined;
    const client = new FakeClient("ready");
    client.on(
      "evener/settings/keybindings/get",
      () => pending ?? payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    client.on("evener/settings/keybindings/patch", (params) => payload(2, params.config.rules));
    await wireClient(client, true);
    expect(keybindingsStore.getState().loaded).toBe(true);

    // A refresh is in flight (hubLoading): its payload can land at ANY
    // revision, so a concurrent PATCH's expectedRevision would race it.
    const pendingRefresh = deferred<KeybindingsOverrides>();
    pending = pendingRefresh.promise;
    const refresh = keybindingsStore.getState().refreshOverrides();
    await nextMacrotask();
    expect(keybindingsStore.getState().hubLoading).toBe(true);

    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]),
    ).rejects.toThrow(/unavailable/);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(0);
    // The rejection applies to the CURRENT generation (the loading-window
    // race), so hubError still surfaces: the fence's throw-only posture is
    // only for writes whose generation has ended (finding 22).
    expect(keybindingsStore.getState().hubError).toBe("Hub keybindings settings are unavailable.");

    pendingRefresh.resolve(payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    await refresh;
    expect(keybindingsStore.getState().hubLoading).toBe(false);
  });
});

describe("keybindings store: character-key pref in the restore simulation", () => {
  /** What the cheatsheetController does while the pref is off. */
  function turnCharacterKeyPrefOff(): void {
    characterKeyTriggers = false;
    keybindingsRegistry.getState().unregisterBinding(CHARACTER_KEY_TRIGGER_BINDING_ID);
  }

  function wireCharacterKeyPayload(): Promise<FakeClient> {
    // composer.focus takes "Shift+?" (the character-key chord with a
    // REQUIRED shift); cheatsheet.toggle moves to Control+Slash. With the
    // pref OFF there is no "?" binding to conflict with, so this payload
    // must apply clean.
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(1, [
        { action: ACTIONS.composerFocus, chord: "Shift+?" },
        { action: ACTIONS.cheatsheetToggle, chord: "Control+Slash" },
      ]),
    );
    client.on("evener/settings/keybindings/patch", (params) => payload(2, params.config.rules));
    return wireClient(client, true).then(() => client);
  }

  test("with the pref off, resetting cheatsheet.toggle past a composer Shift+? override is accepted", async () => {
    turnCharacterKeyPrefOff();
    const client = await wireCharacterKeyPayload();
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().revision).toBe(1);

    // The Reset: the PATCH payload drops cheatsheet.toggle's override, so
    // its defaults restore. The restore simulation must mirror the pref -
    // with the "?" trigger absent from the live registry, the restored set
    // must not claim it either, so it cannot phantom-conflict with the
    // composer override that survives the patch.
    const result = await keybindingsStore
      .getState()
      .patchOverrides([{ action: ACTIONS.composerFocus, chord: "Shift+?" }]);
    expect(result.revision).toBe(2);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(1);
    expect(serializeChord(bindingsFor(keybindingsRegistry, ACTIONS.cheatsheetToggle)[0]?.chord ?? [])).toBe(
      "Control+/",
    );
  });

  test("with the pref on, the same reset still rejects: the restored ? binding would conflict", async () => {
    const client = await wireCharacterKeyPayload();
    expect(keybindingsStore.getState().hubError).toBeNull();

    // Pref ON: the restore legitimately reclaims "?", which overlaps the
    // surviving composer Shift+? - the preflight must still reject.
    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.composerFocus, chord: "Shift+?" }]),
    ).rejects.toThrow(/already bound by/);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(0);
  });

  test("with the pref off, a hub notification that drops an override restores defaults WITHOUT reclaiming the ? trigger", async () => {
    // Pref off BEFORE the initial load: railToggle holds "Shift+?" (the
    // character-key chord with a required shift), cheatsheet.toggle is
    // overridden away. Both validate clean because the "?" entry is absent.
    turnCharacterKeyPrefOff();
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(1, [
        { action: ACTIONS.cheatsheetToggle, chord: "Control+Shift+/" },
        { action: ACTIONS.railToggle, chord: "Shift+?" },
      ]),
    );
    await wireClient(client, true);
    expect(keybindingsStore.getState().hubError).toBeNull();

    // The notification drops cheatsheet.toggle's override, so its defaults
    // restore. The restore MUTATION must mirror the pref just like the
    // preflight does: re-registering "?" would exact-match railToggle's
    // surviving "Shift+?" override ("[Shift]+?" and "Shift+?" both serialize
    // "Shift+?") and registerBinding would throw, surfacing a hubError from
    // a payload the preflight already accepted.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(2, [{ action: ACTIONS.railToggle, chord: "Shift+?" }]),
    });

    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().revision).toBe(2);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.cheatsheetToggle).map((b) => b.id)).toEqual([
      ACTIONS.cheatsheetToggle,
      `${ACTIONS.cheatsheetToggle}#mod-twin`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);
  });
});

describe("keybindings store: support loss", () => {
  test("support resolving to UNSUPPORTED un-applies the hub's overrides from the registry", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // The feature set is KNOWN and no longer advertises keybindings: the
    // section claims "the built-in defaults are in effect", so the registry
    // must stop firing the override.
    keybindingsStore.setSupport("unsupported");

    expect(keybindingsStore.getState().hubSupport).toBe("unsupported");
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("support loss against a WEDGED registry RETAINS the hub state with a retryable hubError, and the retry after unwedging resets", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // The wedge: a foreign binding squatting palette.open's DEFAULT chord,
    // so the un-apply's restore exact-matches, throws, and rolls back - the
    // registry keeps firing the override. palette.open's default is $mod+K
    // with legacyEitherMod, so the restored base serializes
    // "Control+[Meta]+K" (Meta OPTIONAL) - the squatter must hold exactly
    // that, not bare "Control+K".
    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: "Control+[Meta]+K",
    });
    keybindingsStore.setSupport("unsupported");

    expect(keybindingsStore.getState().hubSupport).toBe("unsupported");
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    // The store must not claim "defaults in effect" against live user
    // behavior: the hub payload is RETAINED (it re-drives reconciliation
    // once the wedge clears) and the error says so, retryably.
    const retained = keybindingsStore.getState();
    // loaded drops even on the rollback (finding 36): the retained payload
    // is retained-but-UNCONFIRMED, so a changed-notification landing
    // between a flap-back and its refresh must take the finding-25
    // dirty-flag path instead of applying against the pre-flap state.
    expect(retained.loaded).toBe(false);
    // revision RESETS to 0 even on the rollback (finding 34): revision
    // numbering is hub-scoped, and a retained old-hub revision would let
    // the stale guard discard a flap-back refresh carrying a LOWER
    // revision, stranding the rollback state. The raw set stays retained -
    // it is what re-drives the retry.
    expect(retained.revision).toBe(0);
    expect(retained.rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    expect(retained.hubError).toContain("still in effect");

    // Unwedge; the next connection change re-runs the unsupported branch,
    // the restore succeeds, and the drop proceeds exactly as on the clean
    // path (the regression test above).
    keybindingsRegistry.getState().unregisterBinding("foreign.squatter");
    keybindingsStore.setSupport("unsupported");

    const reset = keybindingsStore.getState();
    expect(reset.hubError).toBeNull();
    expect(reset.loaded).toBe(false);
    expect(reset.revision).toBe(0);
    expect(reset.rawOverrides).toEqual([]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a same-client reconnect serving a LOWER revision (hub restarted, state reset) applies authoritatively", async () => {
    let current = payload(5, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => current);
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    expect(keybindingsStore.getState().revision).toBe(5);

    // The hub restarted behind the SAME client connection: its state file is
    // fresh, so the reconnect's refresh legitimately serves revision 0. The
    // ready flap invalidates the generation, and the revision baseline must
    // reset with it - otherwise applyHubOverrides' stale guard rejects the
    // authoritative payload on every refresh, the old shortcut stays live,
    // and editing stays silently disabled (roborev PR #884 round 11). This
    // is the finding-34 reset extended to the plain ready flap.
    current = payload(0, []);
    keybindingsStore.endReadyGeneration();
    keybindingsStore.beginReadyGeneration();
    await keybindingsStore.getState().refreshOverrides();
    expect(keybindingsStore.getState().loaded).toBe(true);

    expect(keybindingsStore.getState().revision).toBe(0);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a support-loss rollback resets revision, so a LOWER-revision flap-back refresh applies and reconciles (finding 34)", async () => {
    let current = payload(5, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => current);
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // The wedge (a foreign binding squatting palette.open's default chord)
    // rolls the support drop's un-apply back: the override keeps firing.
    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: "Control+[Meta]+K",
    });
    keybindingsStore.setSupport("unsupported");
    const rolled = keybindingsStore.getState();
    expect(rolled.hubSupport).toBe("unsupported");
    expect(rolled.hubError).toContain("still in effect");
    expect(rolled.rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    expect(rolled.revision).toBe(0);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // Unwedge, then flap back: the hub's state was reset elsewhere, so the
    // refresh carries a LOWER revision than the pre-drop state. It must
    // APPLY (not be eaten by the stale guard against the retained
    // revision), clearing the rollback error and reconciling the registry.
    keybindingsRegistry.getState().unregisterBinding("foreign.squatter");
    current = payload(2, []);
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().revision).toBe(2);
    expect(keybindingsStore.getState().rawOverrides).toEqual([]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a flap-back refresh with a HIGHER revision still applies after a support-loss rollback (regression)", async () => {
    let current = payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => current);
    await wireClient(client, true);

    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: "Control+[Meta]+K",
    });
    keybindingsStore.setSupport("unsupported");
    expect(keybindingsStore.getState().hubError).toContain("still in effect");

    keybindingsRegistry.getState().unregisterBinding("foreign.squatter");
    current = payload(7, []);
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().revision).toBe(7);
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a notification landing between flap-back and its refresh is dropped to the dirty-flag path, and the refresh converges to the hub's truth (finding 36)", async () => {
    let current = payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    let pending: Promise<KeybindingsOverrides> | undefined;
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => pending ?? current);
    await wireClient(client, true);

    // Wedge + support drop: the un-apply rolls back, retaining the payload
    // UNCONFIRMED (loaded false) with revision reset.
    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: "Control+[Meta]+K",
    });
    keybindingsStore.setSupport("unsupported");
    expect(keybindingsStore.getState().hubError).toContain("still in effect");
    expect(keybindingsStore.getState().loaded).toBe(false);
    keybindingsRegistry.getState().unregisterBinding("foreign.squatter");

    // Support returns; the flap-back refresh hangs in flight.
    const pendingGet = deferred<KeybindingsOverrides>();
    pending = pendingGet.promise;
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().hubLoading).toBe(true);

    // The hub changes the override to Control+Y (revision 4); the
    // notification arrives BEFORE the refresh lands. With loaded false it
    // must NOT apply against the pre-flap state - it marks the generation
    // dirty instead.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(4, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]),
    });
    expect(keybindingsStore.getState().revision).toBe(0);
    expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // The in-flight get's response PREDATES the change (revision 3): it
    // confirms the state (loaded flips true) and the dirty flag fires ONE
    // follow-up fetch, which lands the hub's truth (revision 4).
    current = payload(4, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]);
    const getCalls = () => client.calls.filter((c) => c.method === "evener/settings/keybindings/get").length;
    pendingGet.resolve(payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    pending = undefined;
    await nextMacrotask();
    expect(keybindingsStore.getState().revision).toBe(4);
    // The initial load, the flap-back refresh, and the dirty-flag follow-up.
    // Without the finding-36 gate the notification applies and no follow-up
    // fires (2 calls).
    expect(getCalls()).toBe(3);
    expect(keybindingsStore.getState().loaded).toBe(true);
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => serializeChord(b.chord))).toEqual([
      "Control+Y",
    ]);
  });

  test("a notification landing AFTER the confirmed flap-back refresh applies normally (regression)", async () => {
    let current = payload(5, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => current);
    await wireClient(client, true);

    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: "Control+[Meta]+K",
    });
    keybindingsStore.setSupport("unsupported");
    expect(keybindingsStore.getState().loaded).toBe(false);
    keybindingsRegistry.getState().unregisterBinding("foreign.squatter");

    // Flap back; the refresh confirms revision 6, flipping loaded back.
    current = payload(6, []);
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().loaded).toBe(true);
    expect(keybindingsStore.getState().hubError).toBeNull();

    // A notification on the CONFIRMED state applies directly.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(7, [{ action: ACTIONS.paletteOpen, chord: "Control+M" }]),
    });
    expect(keybindingsStore.getState().revision).toBe(7);
    expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+M" }]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => serializeChord(b.chord))).toEqual([
      "Control+M",
    ]);
  });
});

describe("keybindings store: support flap discards hub state", () => {
  test("a lower-revision refresh after an unsupported flap is ACCEPTED, and edits compose from the new payload", async () => {
    const client = new FakeClient("ready");
    let current = payload(7, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    client.on("evener/settings/keybindings/get", () => current);
    client.on("evener/settings/keybindings/patch", (params) =>
      payload(params.expectedRevision + 1, params.config.rules),
    );
    await wireClient(client, true);
    expect(keybindingsStore.getState().revision).toBe(7);

    // Support drops: the registry un-applies AND the hub payload state
    // resets - a retained revision 7 would eat the returning hub's
    // lower-revision refresh via the stale guard.
    keybindingsStore.setSupport("unsupported");
    const dropped = keybindingsStore.getState();
    expect(dropped.hubSupport).toBe("unsupported");
    expect(dropped.loaded).toBe(false);
    expect(dropped.revision).toBe(0);
    expect(dropped.overrides).toEqual([]);
    expect(dropped.rawOverrides).toEqual([]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);

    // The same hub returns at a LOWER revision (restored backup, reset
    // state file): the refresh must not be discarded as stale.
    current = payload(3, [{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().loaded).toBe(true);
    expect(keybindingsStore.getState().revision).toBe(3);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      `${ACTIONS.composerFocus}#override`,
    ]);

    // An edit composes from the NEW hub's payload with the NEW revision.
    await keybindingsStore
      .getState()
      .patchOverrides([
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.paletteOpen, chord: "Control+Y" },
      ]);
    const patchCalls = client.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
    expect(patchCalls).toHaveLength(1);
    expect(patchCalls[0]?.params).toEqual({
      expectedRevision: 3,
      config: {
        version: 1,
        rules: [
          { action: ACTIONS.composerFocus, chord: "Control+M" },
          { action: ACTIONS.paletteOpen, chord: "Control+Y" },
        ],
      },
    });
  });

  test("a changed notification arriving while UNSUPPORTED does not touch the registry or the store", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    keybindingsStore.setSupport("unsupported");
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);

    // A late notification from before the support drop must not re-install
    // overrides into the registry that was just un-applied.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(9, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]),
    });

    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
    const state = keybindingsStore.getState();
    expect(state.revision).toBe(0);
    expect(state.loaded).toBe(false);
    expect(state.hubError).toBeNull();
  });

  test("a changed notification arriving during transient unknown support is ignored", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    await wireClient(client, true);
    keybindingsStore.setSupport("unknown");

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(8, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]),
    });

    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    expect(serializeChord(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen)[0]?.chord ?? [])).toBe("Control+P");
    const state = keybindingsStore.getState();
    expect(state.revision).toBe(3);
    expect(state.loaded).toBe(true);
    expect(state.hubError).toBeNull();
  });

  test("a patch response landing after support loss does not apply", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(1, []));
    const patchResponse = deferred<KeybindingsOverrides>();
    let resolvePatch: ((value: KeybindingsOverrides) => void) | undefined;
    client.on("evener/settings/keybindings/patch", () => {
      resolvePatch = patchResponse.resolve;
      return patchResponse.promise;
    });
    await wireClient(client, true);

    const patch = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    await nextMacrotask();
    expect(resolvePatch).toBeDefined();

    // Support drops while the PATCH is in flight: the response must not
    // re-apply over the un-applied registry and reset hub state.
    keybindingsStore.setSupport("unsupported");
    resolvePatch?.(payload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    const result = await patch;

    expect(result.revision).toBe(0);
    expect(keybindingsStore.getState().revision).toBe(0);
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a refresh rejecting after support loss leaves the state clean (no hubError)", async () => {
    // The FIRST get lands normally; the second hangs so support can drop
    // while the refresh is in flight.
    const client = new FakeClient("ready");
    const getResponse = deferred<KeybindingsOverrides>();
    let hang = false;
    client.on("evener/settings/keybindings/get", () => {
      if (!hang) return payload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
      return getResponse.promise;
    });
    await wireClient(client, true);
    expect(keybindingsStore.getState().loaded).toBe(true);

    hang = true;
    const refresh = keybindingsStore.getState().refreshOverrides();
    await nextMacrotask();
    expect(keybindingsStore.getState().hubLoading).toBe(true);

    // Support drops mid-flight: the cleanup un-applies and resets the hub
    // state (hubLoading false, hubError null).
    keybindingsStore.setSupport("unsupported");
    expect(keybindingsStore.getState().hubSupport).toBe("unsupported");
    expect(keybindingsStore.getState().hubLoading).toBe(false);

    // The in-flight refresh now rejects: the catch/finally must not
    // overwrite the support-drop cleanup with a stale "could not load"
    // hubError - the section claims the built-in defaults are in effect
    // (finding 23).
    getResponse.reject(new Error("socket went away"));
    await refresh;

    const state = keybindingsStore.getState();
    expect(state.hubError).toBeNull();
    expect(state.hubLoading).toBe(false);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });
});

// A support flap (supported -> unsupported -> supported, SAME client) begins
// a new ready generation on the flap-BACK (finding 24): every token captured
// under the pre-flap generation dies with it, while the new generation's own
// refresh - fired after the bump - applies normally.
describe("keybindings store: support flap generation fence", () => {
  test("a patch response landing after a support flap is dropped, leaving the refreshed state", async () => {
    const client = new FakeClient("ready");
    let current = payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    client.on("evener/settings/keybindings/get", () => current);
    const patchResponse = deferred<KeybindingsOverrides>();
    let resolvePatch: ((value: KeybindingsOverrides) => void) | undefined;
    client.on("evener/settings/keybindings/patch", () => {
      resolvePatch = patchResponse.resolve;
      return patchResponse.promise;
    });
    await wireClient(client, true);

    const patch = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]);
    await nextMacrotask();
    expect(resolvePatch).toBeDefined();

    // The flap: down (un-apply + reset), then back - the hub now serves
    // revision 5 with a DIFFERENT override, and the flap-back refresh lands
    // it under the new generation.
    keybindingsStore.setSupport("unsupported");
    current = payload(5, [{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().loaded).toBe(true);
    expect(keybindingsStore.getState().revision).toBe(5);

    // The pre-flap patch's response lands now: composed against the pre-flap
    // revision, it must not re-apply over the refreshed state.
    resolvePatch?.(payload(4, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]));
    const result = await patch;

    expect(result.revision).toBe(5);
    const state = keybindingsStore.getState();
    expect(state.revision).toBe(5);
    expect(state.rawOverrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      `${ACTIONS.composerFocus}#override`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });

  test("a write queued pre-flap rejects after the flap with no wire request", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(1, []));
    const releasePatch = deferRequest<KeybindingsOverrides>(client, "evener/settings/keybindings/patch");
    await wireClient(client, true);

    const first = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    await nextMacrotask();
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(1);
    // Write #2 queues behind the in-flight write, created under the pre-flap
    // generation.
    const second = keybindingsStore
      .getState()
      .patchOverrides(() => [
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]);

    // The flap: the same client loses and regains support; the flap-back
    // refresh (revision 1, empty) lands under the new generation.
    keybindingsStore.setSupport("unsupported");
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().loaded).toBe(true);

    // The first write's response is dropped (pre-flap generation); write #2
    // must REJECT at the call-time fence - its generation ended with the
    // flap - having sent no request, and (finding 22) without stamping
    // hubError onto the refreshed state.
    releasePatch(payload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    await first;
    await expect(second).rejects.toThrow(/unavailable/);

    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(1);
    expect(keybindingsStore.getState().hubError).toBeNull();
    expect(keybindingsStore.getState().revision).toBe(1);
  });

  test("a notification landing in the post-flap pre-refresh window is dropped; the refresh and later notifications apply", async () => {
    // The first get lands; the flap-back get hangs so a notification can
    // arrive inside the post-flap pre-refresh window.
    const client = new FakeClient("ready");
    const getResponse = deferred<KeybindingsOverrides>();
    let hang = false;
    client.on("evener/settings/keybindings/get", () => {
      if (!hang) return payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
      return getResponse.promise;
    });
    await wireClient(client, true);

    keybindingsStore.setSupport("unsupported");
    hang = true;
    keybindingsStore.setSupport("supported");
    await nextMacrotask();
    expect(keybindingsStore.getState().hubLoading).toBe(true);

    // Pre-flap cargo (revision 9, higher than anything the returning hub
    // will serve) lands before the new generation's refresh has confirmed
    // state: dropped. Applied, it would also eat the refresh's lower-but-
    // current revision 5 via the stale guard.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(9, [{ action: ACTIONS.railToggle, chord: "Control+R" }]),
    });
    expect(keybindingsStore.getState().revision).toBe(0);
    expect(keybindingsStore.getState().loaded).toBe(false);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      ACTIONS.railToggle,
      `${ACTIONS.railToggle}#mod-twin`,
    ]);

    // The new generation's own refresh is NOT fenced out by the transition
    // bump: revision 5 applies ...
    getResponse.resolve(payload(5, [{ action: ACTIONS.composerFocus, chord: "Control+M" }]));
    await nextMacrotask();
    expect(keybindingsStore.getState().loaded).toBe(true);
    expect(keybindingsStore.getState().revision).toBe(5);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      `${ACTIONS.composerFocus}#override`,
    ]);

    // ... and post-refresh notifications apply normally.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(6, [{ action: ACTIONS.railToggle, chord: "Control+R" }]),
    });
    expect(keybindingsStore.getState().revision).toBe(6);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);
  });

  test("a same-value support re-notification does NOT fence in-flight work", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () =>
      payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    );
    const patchResponse = deferred<KeybindingsOverrides>();
    let resolvePatch: ((value: KeybindingsOverrides) => void) | undefined;
    client.on("evener/settings/keybindings/patch", () => {
      resolvePatch = patchResponse.resolve;
      return patchResponse.promise;
    });
    await wireClient(client, true);

    const patch = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]);
    await nextMacrotask();
    expect(resolvePatch).toBeDefined();

    // The features object is re-set with the SAME supported value: not a
    // transition, so no generation bump - the in-flight patch's response
    // must still apply.
    keybindingsStore.setSupport("supported");
    resolvePatch?.(payload(4, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]));
    const result = await patch;

    expect(result.revision).toBe(4);
    expect(keybindingsStore.getState().revision).toBe(4);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
  });
});

describe("keybindings store: write serialization", () => {
  test("concurrent patches serialize: each composes expectedRevision and payload after the previous lands", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(1, []));
    client.on("evener/settings/keybindings/patch", (params) =>
      payload(params.expectedRevision + 1, params.config.rules),
    );
    await wireClient(client, true);

    // Two edits in the SAME tick. Both thunks compose against the raw set,
    // but the second runs only after the first has fully landed, so it
    // folds the first edit's confirmed payload in instead of racing it with
    // the same expectedRevision (a self-inflicted conflict).
    const first = keybindingsStore
      .getState()
      .patchOverrides(() => [
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.paletteOpen, chord: "Control+P" },
      ]);
    const second = keybindingsStore
      .getState()
      .patchOverrides(() => [
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]);
    const [firstResult, secondResult] = await Promise.all([first, second]);

    expect(firstResult.revision).toBe(2);
    expect(secondResult.revision).toBe(3);
    const patchCalls = client.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
    expect(patchCalls).toHaveLength(2);
    expect(patchCalls[0]?.params).toEqual({
      expectedRevision: 1,
      config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+P" }] },
    });
    expect(patchCalls[1]?.params).toEqual({
      expectedRevision: 2,
      config: {
        version: 1,
        rules: [
          { action: ACTIONS.paletteOpen, chord: "Control+P" },
          { action: ACTIONS.composerFocus, chord: "Control+M" },
        ],
      },
    });
    expect(keybindingsStore.getState().revision).toBe(3);
    expect(keybindingsStore.getState().conflict).toBeNull();
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus).map((b) => b.id)).toEqual([
      `${ACTIONS.composerFocus}#override`,
    ]);
  });

  test("a failed write does not block the queue: the next write runs against the post-failure state", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(1, []));
    let failFirst = true;
    client.on("evener/settings/keybindings/patch", (params) => {
      if (failFirst) {
        failFirst = false;
        throw new Error("socket went away");
      }
      return payload(params.expectedRevision + 1, params.config.rules);
    });
    await wireClient(client, true);

    const first = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    const second = keybindingsStore
      .getState()
      .patchOverrides(() => [
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]);

    await expect(first).rejects.toThrow("socket went away");
    // The first write failed WITHOUT touching the hub: the second still
    // composes from revision 1 and lands.
    const secondResult = await second;
    expect(secondResult.revision).toBe(2);
    const patchCalls = client.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
    expect(patchCalls).toHaveLength(2);
    expect(patchCalls[1]?.params).toEqual({
      expectedRevision: 1,
      config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Control+M" }] },
    });
  });
});

// A queued write is fenced to the ready generation it was CREATED under:
// compose-at-execution (finding 16) is right within one generation, but a
// write whose generation ended while it queued carries edit intent made
// against the hub the user was looking at - it must die with that
// generation, never land on the new hub.
describe("keybindings store: write generation fence", () => {
  test("a queued write rejects after a mid-flight client replacement without touching the new hub's clean state", async () => {
    // Hub A: get lands immediately; the PATCH hangs so a second write queues.
    const client = new FakeClient("ready");
    let current = payload(1, []);
    client.on(getMethod, () => current);
    const releasePatchA = deferRequest<KeybindingsOverrides>(client, patchMethod);
    await wireClient(client, true);

    const first = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    await nextMacrotask();
    expect(client.calls.filter((c) => c.method === patchMethod)).toHaveLength(1);
    // Write #2 queues behind the in-flight write, created while hub A's state
    // is the displayed state.
    const second = keybindingsStore
      .getState()
      .patchOverrides(() => [
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]);

    // The client is replaced mid-flight: hub B loads cleanly at revision 1.
    current = payload(1, []);
    keybindingsStore.endReadyGeneration();
    expect(keybindingsStore.detachHub()).toBe(true);
    keybindingsStore.beginReadyGeneration();
    await keybindingsStore.getState().refreshOverrides();
    expect(keybindingsStore.getState().loaded).toBe(true);

    // A's hanging PATCH resolves: its response must not apply (the
    // post-response staleness branch), and write #2 - created under A's
    // generation - must REJECT with the unavailable-class error having sent
    // NO request to B. Without the call-time fence, run #2 would recompute
    // against B's now-loaded state, pass every execution-time guard, and
    // land the A-era edit on B.
    releasePatchA(payload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    await first;
    await expect(second).rejects.toThrow(/unavailable/);

    expect(client.calls.filter((c) => c.method === patchMethod)).toHaveLength(1);
    expect(keybindingsStore.getState().revision).toBe(1);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.composerFocus)).toHaveLength(2);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen)).toHaveLength(2);

    // The rejection belonged to the DEAD generation: setting hubError would
    // land "settings are unavailable" on hub B's freshly-loaded state, and
    // the editing gate would read the clean new hub read-only until something
    // cleared it (finding 22). hubError stays null and the new hub stays
    // editable: a fresh write under B's generation composes and lands.
    const state = keybindingsStore.getState();
    expect(state.hubError).toBeNull();
    expect(state.loaded).toBe(true);
    client.on(patchMethod, (params) => payload(params.expectedRevision + 1, params.config.rules));
    const result = await keybindingsStore
      .getState()
      .patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]);
    expect(result.revision).toBe(2);
  });

  // The same-generation half is pinned by "concurrent patches serialize"
  // (write serialization describe): two writes created in one tick under one
  // generation both land in order - the fence must not reject them.
});

// A changed-notification dropped by the loaded gate during the INITIAL load
// must not be lost (finding 25): the in-flight get's response may predate
// the change, so the drop marks the generation dirty and the refresh that
// confirms its state fires ONE follow-up fetch.
describe("keybindings store: notifications during the initial load", () => {
  test("a notification dropped mid-initial-refresh is converged by one follow-up refresh", async () => {
    // The FIRST get hangs so the notification lands inside the initial-load
    // window; its resolved response (revision 3) PREDATES the change
    // (revision 4) the notification announced. Follow-up gets serve the
    // latest.
    const client = new FakeClient("ready");
    const getResponse = deferred<KeybindingsOverrides>();
    let hang = true;
    const current = payload(4, [{ action: ACTIONS.railToggle, chord: "Control+R" }]);
    client.on("evener/settings/keybindings/get", () => {
      if (hang) return getResponse.promise;
      return current;
    });
    keybindingsStore = createKeybindingsStore({
      client,
      registry: keybindingsRegistry,
      characterKeyTriggers: () => characterKeyTriggers,
    });
    keybindingsStore.setSupport("supported");
    keybindingsStore.beginReadyGeneration();
    const initial = keybindingsStore.getState().refreshOverrides();
    await nextMacrotask();
    expect(keybindingsStore.getState().hubLoading).toBe(true);

    // The change arrives mid-load: dropped by the loaded gate (finding 24),
    // marked dirty.
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: current,
    });

    // The get's response predates the change: the store settles on revision
    // 3 momentarily, then the follow-up fetch converges to revision 4. The
    // pin is exactly ONE additional get (the dirty-flag refetch).
    const getsBefore = client.calls.filter((c) => c.method === "evener/settings/keybindings/get").length;
    hang = false;
    getResponse.resolve(payload(3, []));
    await initial;
    await nextMacrotask();
    expect(keybindingsStore.getState().revision).toBe(4);

    const state = keybindingsStore.getState();
    expect(state.loaded).toBe(true);
    expect(state.hubLoading).toBe(false);
    expect(state.rawOverrides).toEqual([{ action: ACTIONS.railToggle, chord: "Control+R" }]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/get")).toHaveLength(getsBefore + 1);
  });

  test("a notification arriving when loaded applies once, with no follow-up refresh", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(3, []));
    await wireClient(client, true);
    const getsBefore = client.calls.filter((c) => c.method === "evener/settings/keybindings/get").length;

    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: payload(4, [{ action: ACTIONS.railToggle, chord: "Control+R" }]),
    });

    expect(keybindingsStore.getState().revision).toBe(4);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.railToggle).map((b) => b.id)).toEqual([
      `${ACTIONS.railToggle}#override`,
    ]);
    // No drop, no dirty flag, no refetch: the new path must not double-apply.
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/get")).toHaveLength(getsBefore);
  });
});

// A write rejected because support resolved to UNSUPPORTED throws WITHOUT
// setting hubError (finding 26): the unsupported state is deliberately
// clean - the section says the built-in defaults are in effect - and the
// write no longer owns it. Both orderings: queued while supported and
// executing after the drop, and composed while unsupported.
describe("keybindings store: unsupported write rejection", () => {
  test("rejection due to unsupported support leaves hubError null, whether queued across the drop or composed in it", async () => {
    const client = new FakeClient("ready");
    client.on("evener/settings/keybindings/get", () => payload(1, []));
    const releasePatch = deferRequest<KeybindingsOverrides>(client, "evener/settings/keybindings/patch");
    await wireClient(client, true);

    const first = keybindingsStore.getState().patchOverrides([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    await nextMacrotask();
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(1);
    // Write #2 queues behind the in-flight write, created while supported.
    const second = keybindingsStore
      .getState()
      .patchOverrides(() => [
        ...keybindingsStore.getState().rawOverrides,
        { action: ACTIONS.composerFocus, chord: "Control+M" },
      ]);

    // Support drops (no flap-back): a plain unsupported transition does not
    // bump the generation, so write #2 reaches the guard - and rejects via
    // the unsupported branch, throwing without hubError.
    keybindingsStore.setSupport("unsupported");
    releasePatch(payload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    await first;
    await expect(second).rejects.toThrow(/unavailable/);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(1);
    expect(keybindingsStore.getState().hubError).toBeNull();

    // Composed while unsupported: the same clean rejection.
    await expect(
      keybindingsStore.getState().patchOverrides([{ action: ACTIONS.composerFocus, chord: "Control+M" }]),
    ).rejects.toThrow(/unavailable/);
    expect(client.calls.filter((c) => c.method === "evener/settings/keybindings/patch")).toHaveLength(1);
    expect(keybindingsStore.getState().hubError).toBeNull();
  });
});

describe("keybindings store: rewire rollback retention (finding 32)", () => {
  test("a wedged un-apply on client replacement retains the old hub's payload, resets revision, and reconciles after the wedge clears", async () => {
    const paletteDefault = defaultChordOf(keybindingsRegistry, ACTIONS.paletteOpen);
    const client = new FakeClient("ready");
    client.on(getMethod, () => payload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    await wireClient(client, true);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // Out-of-band wedge: squat palette.open's default chord with a foreign
    // binding, so restoring the default during the replacement's un-apply
    // throws and the unwind rolls back - the OLD hub's override keeps firing.
    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: paletteDefault,
    });

    // The replacement's refresh hangs, so the ONLY hubError in the first
    // phase is the un-apply's own rollback signal.
    const getResponse = deferred<KeybindingsOverrides>();
    let resolveGet: ((payload: KeybindingsOverrides) => void) | undefined;
    client.on(getMethod, () => {
      resolveGet = getResponse.resolve;
      return getResponse.promise;
    });
    keybindingsStore.endReadyGeneration();
    expect(keybindingsStore.detachHub()).toBe(false);
    keybindingsStore.beginReadyGeneration();
    const refresh = keybindingsStore.getState().refreshOverrides();

    const retained = keybindingsStore.getState();
    // The display stays truthful: the payload that is STILL FIRING is the
    // one shown (rawOverrides/overrides/warnings retained). revision resets
    // to 0 regardless: revision sequences are per-hub, and carrying the old
    // hub's revision would eat the new hub's lower revisions via
    // applyHubOverrides' stale guard.
    expect(retained.revision).toBe(0);
    expect(retained.rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
    // loaded still drops: the retained payload is the OLD hub's, so editing
    // must wait for the NEW hub's own confirmation - but the retained raw set
    // keeps the display truthful about what is still firing.
    expect(retained.loaded).toBe(false);
    expect(retained.hubError).toContain("still in effect");
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      `${ACTIONS.paletteOpen}#override`,
    ]);

    // The wedge clears; the new generation's refresh lands an EMPTY payload.
    // The intact applied map lets the reconcile restore palette.open's default.
    keybindingsRegistry.getState().unregisterBinding("foreign.squatter");
    await nextMacrotask();
    expect(resolveGet).toBeDefined();
    resolveGet?.(payload(1, []));
    await refresh;
    await nextMacrotask();
    expect(keybindingsStore.getState().hubError).toBeNull();

    expect(keybindingsStore.getState().revision).toBe(1);
    expect(keybindingsStore.getState().rawOverrides).toEqual([]);
    expect(bindingsFor(keybindingsRegistry, ACTIONS.paletteOpen).map((b) => b.id)).toEqual([
      ACTIONS.paletteOpen,
      `${ACTIONS.paletteOpen}#mod-twin`,
    ]);
  });
});
