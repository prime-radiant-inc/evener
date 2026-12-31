import type { KeybindingsOverrides, KeybindingsRule } from "@evener/appwire-client";
import {
  ACTIONS,
  CHARACTER_KEY_TRIGGER_BINDING_ID,
  ConnectionClosedError,
  DEFAULT_BINDINGS,
  friendlyErrorMessage,
  parseChord,
  RequestTimeoutError,
  registerDefaultBindings,
  SETTINGS_SCOPE,
  serializeChord,
  WireError,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { parseKeybinding } from "tinykeys";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { keybindingsRegistry } from "../../../keybindings/appRegistry";
import { createKeybindingDispatcher } from "../../../keybindings/dispatcher";
import { connectionStore } from "../../../stores/connection";
import { keybindingsStore, resetKeybindingsStoreForTests } from "../../../stores/keybindings";
import { prefsStore, resetPrefsStoreForTests } from "../../../stores/prefs";
import { KeybindingsSection } from "./keybindings";

function resetRegistryToDefaults(): void {
  for (const binding of keybindingsRegistry.getState().bindings) {
    keybindingsRegistry.getState().unregisterBinding(binding.id);
  }
  registerDefaultBindings(keybindingsRegistry);
}

function overridesPayload(revision: number, rules: KeybindingsRule[]): KeybindingsOverrides {
  return { version: 1, revision, rules };
}

/** Sets the hub's `keybindingsSettings` feature on the connected client. */
async function setSupport(client: FakeClient, supported: boolean): Promise<void> {
  await act(async () => {
    connectionStore.setState({
      features: { ...(await client.connect()).features, keybindingsSettings: supported },
    });
  });
}

async function wireClient(client: FakeClient, supported: boolean): Promise<void> {
  connectionStore.getState().connect(client);
  await setSupport(client, supported);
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
  cleanup();
  connectionStore.setState({ state: "idle", serverInfo: undefined, features: undefined, client: null });
  resetKeybindingsStoreForTests();
  resetRegistryToDefaults();
  localStorage.clear();
  resetPrefsStoreForTests();
});

function renderEditor() {
  const view = render(<KeybindingsSection />);
  fireEvent.click(screen.getByRole("button", { name: "Customize shortcuts" }));
  return view;
}

function rowFor(title: string): HTMLElement {
  const label = screen.getByText(title);
  const row = label.closest("li");
  if (row === null) throw new Error(`no row for "${title}"`);
  return row;
}

/** The key names a chord renders as, one per <kbd>, in order. */
function keysOf(element: HTMLElement): (string | null)[] {
  return [...element.querySelectorAll("kbd")].map((kbd) => kbd.textContent);
}

function isCustomized(row: HTMLElement): boolean {
  return row.hasAttribute("data-customized");
}

function isUnbound(row: HTMLElement): boolean {
  return row.hasAttribute("data-unbound");
}

function customizedActions(): (string | null)[] {
  return [...document.querySelectorAll("li[data-customized]")].map((row) => row.getAttribute("data-action"));
}

/** Why the section is read-only, from its status line. */
function readOnlyReason(): string | null {
  return screen.getByRole("status").getAttribute("data-reason");
}

/** The reason of each skipped-override warning, in list order. */
function warningReasons(): (string | null)[] {
  return [...document.querySelectorAll("[role='status'] li[data-reason]")].map((warning) =>
    warning.getAttribute("data-reason"),
  );
}

test("basic accessibility controls stay available while customization starts collapsed", async () => {
  render(<KeybindingsSection />);
  expect(screen.getByRole("switch", { name: "Character-key shortcuts" })).toBeTruthy();
  expect(screen.queryAllByRole("listitem")).toEqual([]);
  const toggle = screen.getByRole("button", { name: "Customize shortcuts" });
  expect(toggle.getAttribute("aria-expanded")).toBe("false");
  toggle.focus();
  await userEvent.setup().keyboard("{Enter}");
  expect(toggle.getAttribute("aria-expanded")).toBe("true");
  expect(screen.getAllByRole("listitem").length).toBeGreaterThan(0);
});

test("search matches action names and IDs without losing a captured edit", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  await wireClient(client, true);
  renderEditor();
  const user = userEvent.setup();
  const search = screen.getByRole("textbox", { name: "Search shortcuts" });
  await user.type(search, "COMMAND PALETTE");
  expect(screen.getAllByRole("listitem").map((row) => row.getAttribute("data-action"))).toEqual([ACTIONS.paletteOpen]);
  await user.clear(search);
  await user.type(search, ACTIONS.paletteOpen);
  expect(screen.getAllByRole("listitem").map((row) => row.getAttribute("data-action"))).toEqual([ACTIONS.paletteOpen]);
  await user.click(screen.getByRole("button", { name: "Change the shortcut for Open the command palette" }));
  await user.keyboard("{Control>}y{/Control}");
  await user.click(search);
  await user.clear(search);
  await user.type(search, "no-such-shortcut");
  expect(screen.queryAllByRole("listitem")).toEqual([]);
  await user.clear(search);
  const capture = screen.getByRole("textbox", { name: /Press the new shortcut/ });
  expect(capture.getAttribute("data-state")).toBe("captured");
  expect(keysOf(capture)).toEqual(["Ctrl", "Y"]);
  const toggle = screen.getByRole("button", { name: "Customize shortcuts" });
  await user.click(toggle);
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  await user.click(toggle);
  expect(keysOf(screen.getByRole("textbox", { name: /Press the new shortcut/ }))).toEqual(["Ctrl", "Y"]);
  expect(keybindingsStore.getState().rawOverrides).toEqual([]);
});

test.each([false, true])("retained capture can be resumed from search by keyboard after folding=%s", async (fold) => {
  const client = await wireEditableClient();
  renderEditor();
  const user = userEvent.setup();
  const search = screen.getByRole("textbox", { name: "Search shortcuts" });
  await user.type(search, ACTIONS.paletteOpen);
  const box = await enterCapture("Open the command palette");
  await user.keyboard("{Control>}y{/Control}");
  await user.click(search);
  if (fold) {
    const toggle = screen.getByRole("button", { name: "Customize shortcuts" });
    await user.click(toggle);
    await user.keyboard("{Enter}");
  } else {
    expect(document.activeElement).toBe(search);
    await user.tab();
  }
  expect(document.activeElement).toBe(box);
  await user.keyboard("{Enter}");
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]);
});

test("a folded capture survives changing another setting", async () => {
  await wireEditableClient();
  renderEditor();
  const user = userEvent.setup();
  const box = await enterCapture("Open the command palette");
  await user.keyboard("{Control>}y{/Control}");
  const toggle = screen.getByRole("button", { name: "Customize shortcuts" });
  await user.click(toggle);
  await user.click(screen.getByRole("switch", { name: "Character-key shortcuts" }));
  await user.click(toggle);
  expect(screen.getByRole("textbox", { name: /Press the new shortcut/ })).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "Y"]);
});

test("a retained capture save does not steal focus from shortcut search", async () => {
  const client = await wireEditableClient();
  const patch = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", () => patch.promise);
  renderEditor();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "y", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  const search = screen.getByRole("textbox", { name: "Search shortcuts" });
  await userEvent.setup().click(search);
  patch.resolve(overridesPayload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]));
  await waitFor(() => expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull());
  expect(document.activeElement).toBe(search);
});

test("lists every default action with its title and effective chord, none customized", () => {
  renderEditor();

  // The row list is sourced live from the keybindings module's default map,
  // never a hand-maintained copy: one row per ACTION (the cheatsheet's two
  // trigger entries share one action id), in default-map order.
  const rows = screen.getAllByRole("listitem");
  expect(rows.map((row) => row.getAttribute("data-action"))).toEqual([
    ...new Set(DEFAULT_BINDINGS.map((b) => b.actionId)),
  ]);
  expect(customizedActions()).toEqual([]);

  // jsdom resolves $mod to Control, so palette.open's effective chord renders
  // as the Ctrl + K kbd pair via the KeyHint widget.
  expect(keysOf(rowFor("Open the command palette"))).toEqual(["Ctrl", "K"]);
  // settings.close's default chord lists every modifier as optional, so only
  // the Escape key renders.
  expect(keysOf(rowFor("Close settings"))).toEqual(["Escape"]);
});

test("the cheatsheet row shows the platform $mod chord (its ? trigger is a second entry of the same action)", () => {
  renderEditor();
  const row = rowFor("Show the keyboard shortcuts overlay");
  // jsdom resolves $mod to Control; the section's single-chord display shows
  // the base entry (keybindings/display.ts's displayBindingFor); the "?" is
  // the conditional trigger's read-only note after it.
  expect(keysOf(row)).toEqual(["Ctrl", "/", "?"]);
});

test("the character-key toggle persists through the prefs store", async () => {
  renderEditor();
  const toggle = screen.getByRole("switch", { name: "Character-key shortcuts" });
  // Default ON (the WCAG 2.1.4 turn-off exists).
  expect(toggle.getAttribute("aria-checked")).toBe("true");

  await userEvent.setup().click(toggle);
  expect(prefsStore.getState().characterKeyTriggers).toBe(false);
  expect(localStorage.getItem("evener.prefs.characterKeyTriggers")).toBe("0");

  // A fresh hydration (what the next page load does) reads it back.
  resetPrefsStoreForTests();
  expect(prefsStore.getState().characterKeyTriggers).toBe(false);
});

test("with no hub connection the section waits quietly and still shows the defaults", () => {
  renderEditor();
  expect(readOnlyReason()).toBe("hub-unknown");
  expect(keysOf(rowFor("Open the command palette"))).toEqual(["Ctrl", "K"]);
});

test("an applied override marks the action customized and shows the override chord", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () =>
    overridesPayload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
  );
  await wireClient(client, true);
  renderEditor();

  const paletteRow = rowFor("Open the command palette");
  expect(isCustomized(paletteRow)).toBe(true);
  expect(within(paletteRow).getByText("P")).toBeTruthy();
  expect(within(paletteRow).queryByText("K")).toBeNull();
  // Untouched actions keep their default chords and no marker.
  const railRow = rowFor("Toggle Sessions");
  expect(isCustomized(railRow)).toBe(false);
  expect(within(railRow).getByText("B")).toBeTruthy();
});

test("an unbound action renders Unbound and counts as customized", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () =>
    overridesPayload(1, [{ action: ACTIONS.paletteOpen, chord: null }]),
  );
  await wireClient(client, true);
  renderEditor();

  const paletteRow = rowFor("Open the command palette");
  expect(isUnbound(paletteRow)).toBe(true);
  expect(isCustomized(paletteRow)).toBe(true);
});

test("a hub that predates the feature shows a quiet unsupported status and the defaults", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(3, []));
  await wireClient(client, false);
  renderEditor();

  expect(readOnlyReason()).toBe("unsupported");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(within(rowFor("Open the command palette")).getByText("K")).toBeTruthy();
});

test("a hub load failure surfaces the error honestly and keeps the defaults visible", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => {
    throw new Error("socket went away");
  });
  await wireClient(client, true);
  renderEditor();

  expect(screen.getByRole("alert").textContent).toContain(friendlyErrorMessage(new Error("socket went away")));
  expect(within(rowFor("Open the command palette")).getByText("K")).toBeTruthy();
});

test("validation warnings from the applied payload are listed quietly", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () =>
    overridesPayload(2, [
      { action: "no.such.action", chord: "Control+P" },
      { action: ACTIONS.railToggle, chord: "Control+W" }, // reserved on every platform
    ]),
  );
  await wireClient(client, true);
  renderEditor();

  // The section renders its warnings through the widened Diagnostics: one
  // item per warning, each keeping its own data-reason for tooling.
  const items = within(screen.getByTestId("diagnostics")).getAllByRole("listitem");
  expect(items).toHaveLength(2);
  expect(items.map((item) => item.getAttribute("data-reason"))).toEqual(["unknown-action", "reserved-chord"]);
  // Both bad rules were skipped: every action stays on its default.
  expect(customizedActions()).toEqual([]);
});

// --- the capture-based editor ----------------------------------------------

/** A supported hub whose patch echoes the requested rules back at the next
 * revision - the hub's real apply-and-confirm behavior, minimal. */
async function wireEditableClient(initial: KeybindingsRule[] = []): Promise<FakeClient> {
  const client = new FakeClient("ready");
  let revision = 1;
  client.on("evener/settings/keybindings/get", () => overridesPayload(revision, initial));
  client.on("evener/settings/keybindings/patch", (params) => {
    revision += 1;
    return overridesPayload(revision, params.config.rules);
  });
  await wireClient(client, true);
  return client;
}

/** Squats palette.open's default chord with a foreign binding, so a support
 * drop's un-apply restore exact-matches, throws, and rolls back. */
function squatPaletteDefault(): void {
  act(() => {
    keybindingsRegistry.getState().registerBinding({
      id: "foreign.squatter",
      actionId: "foreign.action",
      chord: "Control+[Meta]+K",
    });
  });
}

function patchCallsOf(client: FakeClient) {
  return client.calls.filter((c) => c.method === "evener/settings/keybindings/patch");
}

// Distinguish chord capture from the shortcut search field.
function captureBox(): HTMLElement {
  return screen.getByRole("textbox", { name: /Press the new shortcut/ });
}

function captureState(box: HTMLElement): string | null {
  return box.getAttribute("data-state");
}

async function enterCapture(title: string): Promise<HTMLElement> {
  await userEvent.setup().click(screen.getByRole("button", { name: `Change the shortcut for ${title}` }));
  return captureBox();
}

/** A completed press-and-release on `target`. The capture dismisses on the
 * CLICK, not the press: collapsing the in-flow box at the press re-grows the
 * row before the release and moves the control under the pointer away from it. */
function clickAway(target: Element): void {
  fireEvent.pointerDown(target);
  fireEvent.mouseDown(target);
  fireEvent.pointerUp(target);
  fireEvent.mouseUp(target);
  fireEvent.click(target);
}

/** Holds the store's write queue behind an unrelated in-flight write, so a
 * save started afterwards stays in its in-flight render until the returned
 * release runs. Clears the blocker's own call log: the test observes only what
 * the save under test sends. */
async function holdWriteQueue(client: FakeClient, user: ReturnType<typeof userEvent.setup>): Promise<() => void> {
  const held = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", () => held.promise);
  await user.click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  client.calls.length = 0;
  return () => held.resolve(overridesPayload(2, [{ action: ACTIONS.paletteOpen, chord: null }]));
}

/** A browser blurs a focused control as soon as it becomes natively disabled;
 * jsdom leaves focus on it. Performs that browser default action when the
 * in-flight Save has rendered natively disabled. */
function blurDisabledFocused(control: HTMLButtonElement): void {
  if (control.disabled && document.activeElement === control) {
    act(() => control.blur());
  }
}

// Clearing a capture when hubError/hubLoading changes loses the proposal;
// allowing Enter before the read settles can resend an uncertain mutation.
test.each(["rejected", "response-lost"] as const)(
  "%s save retains the proposal through failed reads and reconciles before another explicit write",
  async (outcome) => {
    const client = new FakeClient("ready");
    let canonical = overridesPayload(1, []);
    client.on("evener/settings/keybindings/get", () => canonical);
    let failSave = true;
    client.on("evener/settings/keybindings/patch", (params) => {
      if (failSave) {
        if (outcome === "response-lost") {
          canonical = overridesPayload(2, params.config.rules);
          throw new RequestTimeoutError("lost reply");
        }
        throw new WireError("rejected", -32000);
      }
      canonical = overridesPayload(params.expectedRevision + 1, params.config.rules);
      return canonical;
    });
    await wireClient(client, true);
    renderEditor();
    const user = userEvent.setup();
    const box = await enterCapture("Open the command palette");
    fireEvent.keyDown(box, { key: "y", ctrlKey: true });
    fireEvent.keyDown(box, { key: "Enter" });
    await waitFor(() => expect(keybindingsStore.getState().hubError).not.toBeNull());
    expect(captureBox()).toBe(box);
    expect(keysOf(box)).toEqual(["Ctrl", "Y"]);
    expect(document.activeElement).toBe(box);
    await within(rowFor("Open the command palette")).findByRole("alert");
    expect(keybindingsStore.getState().revision).toBe(1);
    expect(keybindingsStore.getState().rawOverrides).toEqual([]);
    expect(patchCallsOf(client)[0]?.params).toEqual({
      expectedRevision: 1,
      config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }] },
    });
    fireEvent.keyDown(box, { key: "Enter" });
    expect(patchCallsOf(client)).toHaveLength(1);

    client.on("evener/settings/keybindings/get", () => {
      throw new ConnectionClosedError("read failed");
    });
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(keybindingsStore.getState().hubError).not.toBeNull());
    expect(captureBox()).toBe(box);
    expect(keysOf(box)).toEqual(["Ctrl", "Y"]);

    // Another client changes an unrelated action while this proposal waits.
    canonical = overridesPayload(3, [...canonical.rules, { action: ACTIONS.railToggle, chord: "Control+J" }]);
    let resolveRead: ((value: KeybindingsOverrides) => void) | undefined;
    const pendingRead = new Promise<KeybindingsOverrides>((resolve) => {
      resolveRead = resolve;
    });
    client.on("evener/settings/keybindings/get", () => pendingRead);
    const search = screen.getByRole("textbox", { name: "Search shortcuts" });
    await user.type(search, "no-such-shortcut");
    const toggle = screen.getByRole("button", { name: "Customize shortcuts" });
    await user.click(toggle);
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(keybindingsStore.getState().hubLoading).toBe(true);
    fireEvent.keyDown(box, { key: "Enter" });
    expect(patchCallsOf(client)).toHaveLength(1);
    failSave = false;
    await act(async () => {
      resolveRead?.(canonical);
      await pendingRead;
    });
    expect(keybindingsStore.getState().revision).toBe(3);
    expect(keybindingsStore.getState().rawOverrides).toEqual(canonical.rules);
    expect(patchCallsOf(client)).toHaveLength(1);

    await user.click(toggle);
    await user.clear(search);
    expect(captureBox()).toBe(box);
    expect(keysOf(box)).toEqual(["Ctrl", "Y"]);
    await user.click(box);
    await user.keyboard("{Enter}");
    await waitFor(() => expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull());
    expect(patchCallsOf(client)).toHaveLength(2);
    expect(patchCallsOf(client)[1]?.params).toEqual({
      expectedRevision: 3,
      config: {
        version: 1,
        rules: [
          { action: ACTIONS.railToggle, chord: "Control+J" },
          { action: ACTIONS.paletteOpen, chord: "Control+Y" },
        ],
      },
    });
    expect(keybindingsStore.getState().revision).toBe(4);
    expect(document.activeElement).toBe(
      screen.getByRole("button", { name: "Change the shortcut for Open the command palette" }),
    );
  },
);

test("same-client reconnect retains a proposal but waits for the current canonical revision", async () => {
  const client = await wireEditableClient();
  client.on("evener/settings/keybindings/patch", (params) =>
    overridesPayload(params.expectedRevision + 1, params.config.rules),
  );
  renderEditor();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "y", ctrlKey: true });
  act(() => client.emitStateChange("reconnecting"));
  expect(captureBox()).toBe(box);
  fireEvent.keyDown(box, { key: "Enter" });
  expect(patchCallsOf(client)).toHaveLength(0);
  let resolveRead: ((value: KeybindingsOverrides) => void) | undefined;
  client.on(
    "evener/settings/keybindings/get",
    () =>
      new Promise((resolve) => {
        resolveRead = resolve;
      }),
  );
  const initialize = await client.connect();
  act(() => client.emitReady({ ...initialize, features: { ...initialize.features, keybindingsSettings: true } }));
  await waitFor(() => expect(resolveRead).toBeDefined());
  fireEvent.keyDown(box, { key: "Enter" });
  expect(patchCallsOf(client)).toHaveLength(0);
  await act(async () => {
    resolveRead?.(overridesPayload(8, []));
  });
  expect(captureBox()).toBe(box);
  expect(patchCallsOf(client)).toHaveLength(0);
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 8,
    config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }] },
  });
  await waitFor(() => expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull());
  expect(keybindingsStore.getState().revision).toBe(9);
});

test("replacing the connection discards a proposal and fences the old save from a new capture", async () => {
  const oldClient = await wireEditableClient();
  let resolveSave: ((value: KeybindingsOverrides) => void) | undefined;
  oldClient.on(
    "evener/settings/keybindings/patch",
    () =>
      new Promise((resolve) => {
        resolveSave = resolve;
      }),
  );
  renderEditor();
  const oldBox = await enterCapture("Open the command palette");
  fireEvent.keyDown(oldBox, { key: "y", ctrlKey: true });
  fireEvent.keyDown(oldBox, { key: "Enter" });
  await waitFor(() => expect(resolveSave).toBeDefined());
  const replacement = new FakeClient("ready");
  replacement.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  await act(() => wireClient(replacement, true));
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  const newBox = await enterCapture("Open the command palette");
  expect(captureState(newBox)).toBe("idle");
  await act(async () => {
    resolveSave?.(overridesPayload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+Y" }]));
  });
  expect(captureBox()).toBe(newBox);
  expect(captureState(newBox)).toBe("idle");
  expect(keybindingsStore.getState().rawOverrides).toEqual([]);
  expect(patchCallsOf(replacement)).toHaveLength(0);
});

test("Tab remains bindable rather than leaving the capture", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Focus the composer");
  const user = userEvent.setup();
  await user.keyboard("{Tab}");
  expect(document.activeElement).toBe(box);
  expect(keysOf(box)).toEqual(["Tab"]);
  await user.keyboard("{Enter}");
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Tab" }] },
  });
});

test("an unsupported hub keeps every row read-only (no editing affordances)", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  await wireClient(client, false);
  renderEditor();

  expect(readOnlyReason()).toBe("unsupported");
  expect(screen.queryByRole("button", { name: /shortcut for/ })).toBeNull();
  expect(screen.queryByRole("button", { name: "Unbind" })).toBeNull();
  expect(within(rowFor("Open the command palette")).getByText("K")).toBeTruthy();
});

// The stale-hub window: a supported hub whose override state has not landed
// (or failed to) for the CURRENT client must not offer editing - a PATCH
// composed there would carry the previous hub's revision and payload.
test("the section is read-only while the hub's overrides are still loading, then editing unlocks", async () => {
  const client = new FakeClient("ready");
  let resolveGet: ((value: KeybindingsOverrides) => void) | undefined;
  client.on(
    "evener/settings/keybindings/get",
    () =>
      new Promise<KeybindingsOverrides>((resolve) => {
        resolveGet = resolve;
      }),
  );
  client.on("evener/settings/keybindings/patch", (params) => overridesPayload(2, params.config.rules));
  connectionStore.getState().connect(client);
  await setSupport(client, true);
  renderEditor();

  // hubSupport is "supported" but nothing is loaded for THIS hub yet: no
  // editing affordances, and a status line says why.
  expect(screen.queryByRole("button", { name: /shortcut for/ })).toBeNull();
  expect(readOnlyReason()).toBe("loading");
  expect(within(rowFor("Open the command palette")).getByText("K")).toBeTruthy();

  // The refresh lands: editing unlocks and a save round-trips.
  // (FakeClient defers the handler to a microtask, like a real RPC.)
  await waitFor(() => expect(resolveGet).toBeDefined());
  resolveGet?.(overridesPayload(1, []));
  const chordButton = await screen.findByRole("button", {
    name: "Change the shortcut for Open the command palette",
  });
  await userEvent.setup().click(chordButton);
  fireEvent.keyDown(captureBox(), { key: "p", ctrlKey: true });
  fireEvent.keyDown(captureBox(), { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
});

test("a refresh error leaves the section read-only with a truthful status", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => {
    throw new Error("socket went away");
  });
  await wireClient(client, true);
  renderEditor();

  expect(screen.queryByRole("button", { name: /shortcut for/ })).toBeNull();
  expect(screen.getByRole("alert").textContent).toContain(friendlyErrorMessage(new Error("socket went away")));
  expect(readOnlyReason()).toBe("load-failed");
  expect(within(rowFor("Open the command palette")).getByText("K")).toBeTruthy();
});

test("a hub with unknown support keeps every row read-only", () => {
  renderEditor();
  expect(screen.queryByRole("button", { name: /shortcut for/ })).toBeNull();
  expect(within(rowFor("Open the command palette")).getByText("K")).toBeTruthy();
});

test("clicking a chord enters capture mode with the prompt focused", async () => {
  await wireEditableClient();
  renderEditor();

  const box = await enterCapture("Open the command palette");

  expect(captureState(box)).toBe("idle");
  expect(document.activeElement).toBe(box);
});

test("held modifiers render live while capturing, before any key is recorded", async () => {
  await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Focus the composer");

  fireEvent.keyDown(box, { key: "Control", ctrlKey: true });
  expect(keysOf(box)).toEqual(["Ctrl"]);
  fireEvent.keyDown(box, { key: "Shift", ctrlKey: true, shiftKey: true });
  expect(keysOf(box)).toEqual(["Ctrl", "Shift"]);
  // Releasing keeps the preview in step.
  fireEvent.keyUp(box, { key: "Shift", ctrlKey: true });
  expect(keysOf(box)).toEqual(["Ctrl"]);
  // No chord recorded yet.
  expect(captureState(box)).toBe("holding");
});

test("Enter saves the captured chord through patchOverrides and the row shows the new chord", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  expect(within(box).getByText("P")).toBeTruthy();
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+P" }] },
  });
  // The confirmed payload reconciled: capture closed, row shows the override.
  await waitFor(() => expect(within(rowFor("Open the command palette")).getByText("P")).toBeTruthy());
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  expect(isCustomized(rowFor("Open the command palette"))).toBe(true);
});

test("Escape cancels the capture without a hub write and leaves the chord unchanged", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Escape" });

  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  expect(patchCallsOf(client)).toHaveLength(0);
  const row = rowFor("Open the command palette");
  expect(within(row).getByText("K")).toBeTruthy();
  expect(isCustomized(row)).toBe(false);
  // A keyboard-ended capture returns focus to the chord button it started
  // from (a click-away cancel does not - focus went where the user put it).
  expect(document.activeElement).toBe(
    within(row).getByRole("button", { name: "Change the shortcut for Open the command palette" }),
  );
});

test("a second non-modifier key does NOT overwrite the captured chord; Enter saves the FIRST", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  expect(within(box).getByText("P")).toBeTruthy();
  // The stray press before Enter: the recorded chord stands (cancel and
  // re-capture to change it) - the box keeps showing P and W never appears.
  fireEvent.keyDown(box, { key: "w" });
  expect(within(box).getByText("P")).toBeTruthy();
  expect(within(box).queryByText("W")).toBeNull();
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+P" }] },
  });
});

test("after capture, modifier presses do not replace the preview and Escape still cancels", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  expect(within(box).getByText("P")).toBeTruthy();
  // The held-modifier echo still updates internally, but the recorded chord
  // owns the preview.
  fireEvent.keyDown(box, { key: "Shift" });
  expect(within(box).getByText("P")).toBeTruthy();
  fireEvent.keyUp(box, { key: "Shift" });
  fireEvent.keyDown(box, { key: "Escape" });

  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  expect(patchCallsOf(client)).toHaveLength(0);
  const row = rowFor("Open the command palette");
  expect(within(row).getByText("K")).toBeTruthy();
  expect(isCustomized(row)).toBe(false);
});

// Plain Escape is cancel, permanently: it cannot be assigned through the
// editor (the VS Code keybinding-editor convention), so the built-in Escape
// bindings come back via Reset, never via capture. Escape WITH a modifier is
// a normal chord and records. settings.close's own default is Escape with
// every modifier optional, so overriding THAT action with Shift+Escape
// conflicts with nothing.
test("plain Escape cancels but Shift+Escape records as a chord", async () => {
  const client = await wireEditableClient();
  renderEditor();
  let box = await enterCapture("Open the command palette");

  fireEvent.keyDown(box, { key: "Escape" });
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  expect(patchCallsOf(client)).toHaveLength(0);

  box = await enterCapture("Close settings");
  fireEvent.keyDown(box, { key: "Escape", shiftKey: true });
  expect(keysOf(box)).toEqual(["Shift", "Escape"]);
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.settingsClose, chord: "Shift+Escape" }] },
  });
});

// Uppercase normalization is ASCII-only: String.toUpperCase can change
// LENGTH on non-ASCII input ("ß" -> "SS"), which would corrupt the chord.
test("a non-ASCII character records verbatim; ASCII letters still normalize to uppercase", async () => {
  const client = await wireEditableClient();
  renderEditor();
  let box = await enterCapture("Focus the composer");

  fireEvent.keyDown(box, { key: "ß" });
  expect(within(box).getByText("ß")).toBeTruthy();
  expect(within(box).queryByText("SS")).toBeNull();
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "ß" }] },
  });

  box = await enterCapture("Quote the selection into the composer");
  fireEvent.keyDown(box, { key: "a" });
  expect(within(box).getByText("A")).toBeTruthy();
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(2));
  expect(patchCallsOf(client)[1]?.params).toEqual({
    expectedRevision: 2,
    config: {
      version: 1,
      rules: [
        { action: ACTIONS.composerFocus, chord: "ß" },
        { action: ACTIONS.selectionQuote, chord: "A" },
      ],
    },
  });
});

// The capture box is the row's IN-FLOW replacement for its buttons and is
// shorter than they are (keybindings.module.css: `.capture` is about 29px;
// the row buttons it replaces sit at the 44px --tap-min floor). Collapsing it
// at the press re-grows the row BEFORE the release, so every control below
// the box moves out from under the pointer and the control the reader aimed
// at never receives its click.
//
// jsdom evaluates no layout, so the geometry cannot be asserted here. What IS
// proven is the ordering the geometry depends on: the press does not cancel
// (nothing collapses while the button is still held down), and the completed
// click both reaches the control below - here the next row's chord button, so
// its own capture opens - and cancels the abandoned one.
test("a press outside the capture box does not cancel while the press is in flight, and its click reaches the control below", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });

  // The control below the box: the next row's chord button. A press moves
  // focus to it as mousedown's default action, after every listener, which is
  // why the onBlur path must hold for a press too.
  const target = within(rowFor("Toggle Sessions")).getByRole("button", {
    name: "Change the shortcut for Toggle Sessions",
  });
  fireEvent.pointerDown(target);
  fireEvent.mouseDown(target);
  // jsdom's fireEvent performs no default action, so the test performs the
  // focus move the browser would: without it this test would pass even with
  // the blur path collapsing the box, and would prove nothing about the hold.
  act(() => {
    target.focus();
  });

  // Still capturing, proposal intact: nothing has collapsed yet, so in a
  // browser the control under the pointer is still there to take the release.
  expect(captureBox()).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "P"]);

  // The release completes a click on that control, which runs its own handler
  // first: the pressed row is capturing now. The abandoned proposal is gone
  // and no write happened.
  fireEvent.pointerUp(target);
  fireEvent.mouseUp(target);
  fireEvent.click(target);

  const openedBox = captureBox();
  expect(openedBox).not.toBe(box);
  expect(document.activeElement).toBe(openedBox);
  expect(patchCallsOf(client)).toHaveLength(0);
  const row = rowFor("Open the command palette");
  expect(within(row).getByText("K")).toBeTruthy();
});

test("a completed click INSIDE the capture box does not cancel", async () => {
  await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.pointerDown(box);
  fireEvent.mouseDown(box);
  fireEvent.pointerUp(box);
  fireEvent.mouseUp(box);
  fireEvent.click(box);

  expect(captureState(captureBox())).toBe("idle");
});

// onBlur alone only fires when focus MOVES (to another control), so a press on
// plain text or empty space has no blur to cover it. The document listener is
// the only cover there, and it must still dismiss - on the click.
test("a press on a non-focusable target outside the box still cancels on its completed click", async () => {
  await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });

  const text = document.createElement("p");
  text.textContent = "not focusable";
  document.body.append(text);
  try {
    fireEvent.pointerDown(text);
    fireEvent.mouseDown(text);
    // Nothing has blurred, and the press alone has not cancelled.
    expect(captureBox()).toBe(box);
    fireEvent.pointerUp(text);
    fireEvent.mouseUp(text);
    fireEvent.click(text);
    expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
    // refocus:false - a click-away cancel leaves focus where the user put it,
    // unlike the keyboard cancel which returns focus to the chord button.
    expect(document.activeElement).not.toBe(
      within(rowFor("Open the command palette")).getByRole("button", {
        name: "Change the shortcut for Open the command palette",
      }),
    );
  } finally {
    text.remove();
  }
});

// A press that ends without a click (a drag, a cancelled press) is not itself
// a dismissal: the capture keeps its proposal and no write happens. jsdom
// performs no focus move, so the box still holds focus here; a real browser
// moves it away and the next test covers that case.
test("a press that never completes a click leaves the capture live", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });

  fireEvent.pointerDown(document.body);
  fireEvent.mouseDown(document.body);
  fireEvent.pointerCancel(document.body);
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

  expect(captureBox()).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "P"]);
  expect(patchCallsOf(client)).toHaveLength(0);
});

// The press hold covers THAT press's focus move only. A press that ends
// without a click must not leave it armed, or a later keyboard focus move
// would be ignored and the capture would stay live with focus elsewhere.
test("a press that ends without a click does not hold a later keyboard blur", async () => {
  await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.pointerDown(document.body);
  fireEvent.mouseDown(document.body);
  fireEvent.pointerUp(document.body);
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

  act(() => {
    box.blur();
  });
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
});

// The hold answers a press that is about to land its click. A press that never
// clicks leaves nothing to wait for, and the browser's focus move still
// happened, so the box is open and unfocused, capturing keys with no visible
// owner. It cancels. jsdom does not perform the focus move itself, so the blur
// below stands in for the browser's default action.
test("an outside press that leaves the box unfocused cancels once it ends without a click", async () => {
  await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.pointerDown(document.body);
  fireEvent.mouseDown(document.body);
  act(() => {
    box.blur();
  });
  fireEvent.pointerCancel(document.body);
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
});

// Searching or folding the editor changes visibility, not the captured chord,
// so those targets are inside the surface for both the press and its click.
test("a completed click on shortcut-navigation controls does not cancel the capture", async () => {
  await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });

  const search = screen.getByRole("textbox", { name: "Search shortcuts" });
  fireEvent.pointerDown(search);
  fireEvent.mouseDown(search);
  fireEvent.pointerUp(search);
  fireEvent.mouseUp(search);
  fireEvent.click(search);

  expect(captureBox()).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "P"]);
});

test("the outside-dismissal listener is removed when the capture closes", async () => {
  const addSpy = vi.spyOn(document, "addEventListener");
  const removeSpy = vi.spyOn(document, "removeEventListener");
  try {
    await wireEditableClient();
    renderEditor();
    await enterCapture("Open the command palette");

    // The capture's dismissal is the shared hook's capture-phase click
    // listener (see widgets/internal/useDismissOnOutsidePress.ts).
    const added = addSpy.mock.calls.filter((call) => call[0] === "click" && call[2] === true);
    expect(added).not.toHaveLength(0);
    const listener = added[added.length - 1]?.[1];

    fireEvent.keyDown(captureBox(), { key: "Escape" });
    expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();

    expect(removeSpy.mock.calls.some((call) => call[0] === "click" && call[1] === listener && call[2] === true)).toBe(
      true,
    );
  } finally {
    addSpy.mockRestore();
    removeSpy.mockRestore();
  }
});

// Whole-payload PATCHes are composed from the hub's RAW rules: a rule
// validation skipped (here: an action this client does not know, written by
// a newer one) is still the hub's state and must survive an unrelated edit.
test("an unrelated edit preserves a hub rule validation skips (unknown action survives in the PATCH payload)", async () => {
  const client = await wireEditableClient([{ action: "future.new.action", chord: "Control+Alt+9" }]);
  renderEditor();

  // The skipped rule stays a quiet warning; nothing is customized.
  expect(warningReasons()).toEqual(["unknown-action"]);
  expect(customizedActions()).toEqual([]);

  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  // The unknown-action rule passes through untouched, alongside the edit.
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: {
      version: 1,
      rules: [
        { action: "future.new.action", chord: "Control+Alt+9" },
        { action: ACTIONS.paletteOpen, chord: "Control+P" },
      ],
    },
  });
  // The preserved rule's pre-existing warning did not block the save, and
  // the confirmed payload still lists it as a (skipped) warning.
  await waitFor(() => expect(within(rowFor("Open the command palette")).getByText("P")).toBeTruthy());
  expect(warningReasons()).toEqual(["unknown-action"]);
});

test("a plain Enter with nothing captured neither saves nor cancels", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Open the command palette");

  fireEvent.keyDown(box, { key: "Enter" });

  expect(captureState(captureBox())).toBe("idle");
  expect(patchCallsOf(client)).toHaveLength(0);
});

// The spacebar's event.key is a literal " " - the tinykeys grammar's press
// SEPARATOR - so capture maps it to the canonical, matchable name "Space"
// (tinykeys' matcher also compares event.code, which IS "Space"). A literal
// " " would not survive parseChord at all.
test("capturing Space records the canonical name and the chord round-trips through the grammar", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Focus the composer");

  fireEvent.keyDown(box, { key: " " });
  expect(keysOf(box)).toEqual(["Space"]);
  fireEvent.keyDown(box, { key: "Enter" });

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Space" }] },
  });
  // The saved chord parses back to the same press (it would throw on " ").
  expect(serializeChord(parseChord(parseKeybinding, "Space"))).toBe("Space");
  // The confirmed payload reconciled onto the registry with the same chord.
  await waitFor(() => expect(keysOf(rowFor("Focus the composer"))).toEqual(["Space"]));
});

// IME composition keydowns (isComposing, key "Process"/"Unidentified") are
// not presses: they record nothing and an IME commit Enter must not save.
test("IME composition events neither record nor save; a non-composing press still works", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Focus the composer");

  // Mid-composition keydowns: no chord recorded.
  fireEvent.keyDown(box, { key: "Process", isComposing: true });
  fireEvent.keyDown(box, { key: "a", isComposing: true });
  expect(captureState(box)).toBe("idle");
  // A composition-commit Enter does NOT save...
  fireEvent.keyDown(box, { key: "Enter", isComposing: true });
  fireEvent.keyDown(box, { key: "Unidentified" });
  expect(patchCallsOf(client)).toHaveLength(0);
  expect(captureBox()).toBeTruthy();

  // ...and a real press afterwards still records and saves.
  fireEvent.keyDown(box, { key: "m", ctrlKey: true });
  expect(within(box).getByText("M")).toBeTruthy();
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Control+M" }] },
  });
});

// Browsers that signal IME input ONLY through keyCode 229 (no isComposing,
// an ordinary-looking key) hit the dispatcher's second guard; capture must
// run the same one or composition input / a commit Enter records as a chord.
test("a keydown reported only via keyCode 229 records nothing and does not save", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Focus the composer");

  fireEvent.keyDown(box, { key: "a", keyCode: 229 });
  expect(captureState(box)).toBe("idle");
  fireEvent.keyDown(box, { key: "Enter", keyCode: 229 });
  expect(patchCallsOf(client)).toHaveLength(0);
  expect(captureBox()).toBeTruthy();

  // A real press afterwards still records and saves.
  fireEvent.keyDown(box, { key: "m", ctrlKey: true });
  expect(within(box).getByText("M")).toBeTruthy();
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
});

// A save is a hub round trip; a click-away cancel closes the box while the
// PATCH is in flight. The per-capture generation token keeps the stale
// continuation from closing or repainting a capture it did not start.
test("a save resolving after a click-away cancel does not clobber a reopened capture", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  const patch = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", () => patch.promise);
  await wireClient(client, true);
  renderEditor();

  // Open a capture and start a save; the PATCH hangs.
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));

  // Click away: the capture cancels while the save is in flight...
  clickAway(document.body);
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();

  // ...and the user reopens the same row's capture.
  const reopened = await enterCapture("Open the command palette");
  expect(captureState(reopened)).toBe("idle");

  // The stale save resolves: the reopened capture stays open and untouched.
  patch.resolve(overridesPayload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
  await waitFor(() => expect(keybindingsStore.getState().revision).toBe(2));
  expect(captureBox()).toBe(reopened);
  expect(captureState(reopened)).toBe("idle");
});

test("a stale save's error does not surface into a reopened capture", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  const pendingPatch = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", () => pendingPatch.promise);
  await wireClient(client, true);
  renderEditor();

  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));

  clickAway(document.body);
  const reopened = await enterCapture("Open the command palette");
  expect(captureState(reopened)).toBe("idle");

  // The old save FAILS: its error belongs to the cancelled capture and must
  // not surface on the ROW. (The store still records the failed patch as
  // hubError - the section-level alert is the store's contract for any
  // failed patch, capture or not; what the generation token guards is the
  // row/capture continuation.)
  await act(async () => {
    pendingPatch.reject(new Error("hub exploded"));
    await expect(pendingPatch.promise).rejects.toThrow("hub exploded");
  });
  expect(within(rowFor("Open the command palette")).queryByRole("alert")).toBeNull();
  // The current capture survives the old write's failure without inheriting
  // its row error. Hub recovery still gates its eventual save.
  expect(captureBox()).toBe(reopened);
  expect(captureState(reopened)).toBe("idle");
});

// Writes serialize at the store: an edit made while ANOTHER row's write is
// in flight queues behind it (no controls are disabled - the queue absorbs
// the concurrency), composes its expectedRevision and payload from the
// first write's confirmed state, and still cannot touch a capture that was
// cancelled while it queued.
test("a save queued behind another row's in-flight write lands in order and ignores its cancelled capture", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () =>
    overridesPayload(1, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
  );
  let firstExpectedRevision: number | undefined;
  const firstPatch = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", (params) => {
    if (firstExpectedRevision === undefined) {
      firstExpectedRevision = params.expectedRevision;
      return firstPatch.promise;
    }
    return overridesPayload(params.expectedRevision + 1, params.config.rules);
  });
  await wireClient(client, true);
  renderEditor();

  // Row B (command palette) Reset starts PATCH #1, which hangs in flight.
  const resetButton = within(rowFor("Open the command palette")).getByRole("button", { name: "Reset" });
  await userEvent.setup().click(resetButton);
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));

  // While it hangs, the composer row's controls stay ENABLED (the queue
  // absorbs the concurrency - nothing is disabled during a write)...
  const chordButton = screen.getByRole("button", { name: "Change the shortcut for Focus the composer" });
  expect((chordButton as HTMLButtonElement).disabled).toBe(false);
  await userEvent.setup().click(chordButton);
  const box = captureBox();
  fireEvent.keyDown(box, { key: "m", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });
  // ...and the save QUEUES: no second PATCH has hit the wire yet.
  expect(patchCallsOf(client)).toHaveLength(1);

  // The capture is cancelled before its save executes.
  clickAway(document.body);
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();

  // PATCH #1 lands: the queued save composes against the post-Reset state
  // (expectedRevision 2, rules WITHOUT the dropped palette override) and
  // applies to the store...
  firstPatch.resolve(overridesPayload((firstExpectedRevision ?? 0) + 1, []));
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(2));
  expect(patchCallsOf(client)[1]?.params).toEqual({
    expectedRevision: 2,
    config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Control+M" }] },
  });
  await waitFor(() => expect(keybindingsStore.getState().revision).toBe(3));

  // ...but the cancelled capture is never touched: it stays closed, no row
  // error appears, focus is not stolen back to the chord button.
  expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
  expect(within(rowFor("Focus the composer")).queryByRole("alert")).toBeNull();
  expect(document.activeElement).not.toBe(
    screen.getByRole("button", { name: "Change the shortcut for Focus the composer" }),
  );
});

// "+" is tinykeys' modifier DELIMITER, so a naive read says a captured "+"
// chord ("Shift++", "Control++") cannot parse. The installed tinykeys splits
// modifiers with a lookbehind (/(?<=\w|\])\+/), so a trailing "+" parses as
// the key, and capture records the modifiers actually held - the chord
// matches the very keydown that produced it. This test pins that end-to-end
// through the REAL dispatcher so a tinykeys regression turns red here.
test("capturing + saves a chord that round-trips and fires on a real + keydown", async () => {
  const client = await wireEditableClient();
  const focusSpy = vi.fn();
  const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.composerFocus, focusSpy);
  try {
    await withDispatcher(async () => {
      renderEditor();
      const box = await enterCapture("Focus the composer");

      // US layout: "+" is Shift+=, so the keydown carries Shift.
      fireEvent.keyDown(box, { key: "+", shiftKey: true });
      // KeyHint renders "+" SEPARATORS between kbds, so assert the kbd run
      // itself rather than a bare text match.
      expect([...box.querySelectorAll("kbd")].map((kbd) => kbd.textContent)).toEqual(["Shift", "+"]);
      fireEvent.keyDown(box, { key: "Enter" });

      await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
      expect(patchCallsOf(client)[0]?.params).toEqual({
        expectedRevision: 1,
        config: { version: 1, rules: [{ action: ACTIONS.composerFocus, chord: "Shift++" }] },
      });
      // The serialized chord parses back to itself (a delimiter collision
      // would throw or misparse the key).
      expect(serializeChord(parseChord(parseKeybinding, "Shift++"))).toBe("Shift++");
      expect(serializeChord(parseChord(parseKeybinding, "Control++"))).toBe("Control++");

      // The confirmed payload reconciled, and the REAL dispatcher's matcher
      // fires the action on the + keydown.
      await waitFor(() =>
        expect([...rowFor("Focus the composer").querySelectorAll("kbd")].map((kbd) => kbd.textContent)).toEqual([
          "Shift",
          "+",
        ]),
      );
      fireEvent.keyDown(document.body, { key: "+", shiftKey: true });
      expect(focusSpy).toHaveBeenCalledTimes(1);
    });
  } finally {
    unregister();
  }
});

test("a conflicting chord is rejected pre-flight: inline message, no hub write, capture stays open", async () => {
  const client = await wireEditableClient([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
  renderEditor();
  const box = await enterCapture("Focus the composer");

  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });

  const message = await within(rowFor("Focus the composer")).findByRole("alert");
  expect(message.textContent).toContain("Ctrl+P already runs “Open the command palette”");
  expect(message.textContent).not.toContain(ACTIONS.paletteOpen);
  expect(patchCallsOf(client)).toHaveLength(0);
  // The capture stays open so the user can try another chord or cancel...
  expect(captureBox()).toBeTruthy();
  // ...and composer.focus's registry bindings never moved off the default
  // (the row itself shows the capture box while capturing, so assert the
  // registry, not the render).
  expect(
    keybindingsRegistry
      .getState()
      .bindings.filter((b) => b.actionId === ACTIONS.composerFocus)
      .map((b) => b.id),
  ).toEqual([ACTIONS.composerFocus, `${ACTIONS.composerFocus}#mod-twin`]);
  // The recorded (conflicting) chord stands while this capture lives: the
  // way to another chord is cancel and RE-CAPTURE, and the fresh capture
  // then saves clean.
  fireEvent.keyDown(captureBox(), { key: "m", ctrlKey: true });
  expect(within(captureBox()).getByText("P")).toBeTruthy();
  fireEvent.keyDown(captureBox(), { key: "Escape" });
  const box2 = await enterCapture("Focus the composer");
  fireEvent.keyDown(box2, { key: "m", ctrlKey: true });
  fireEvent.keyDown(box2, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
});

test("a platform-reserved chord is rejected pre-flight with the validation message", async () => {
  const client = await wireEditableClient();
  renderEditor();
  const box = await enterCapture("Focus the composer");

  fireEvent.keyDown(box, { key: "w", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });

  await within(rowFor("Focus the composer")).findByRole("alert");
  expect(patchCallsOf(client)).toHaveLength(0);
});

test("Unbind writes a chord:null rule and the row renders Unbound and Customized", async () => {
  const client = await wireEditableClient();
  renderEditor();

  await userEvent.setup().click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: null }] },
  });
  const row = rowFor("Open the command palette");
  await waitFor(() => expect(isUnbound(row)).toBe(true));
  expect(isCustomized(row)).toBe(true);
  // An unbound action offers capture (to set a new chord) but not Unbind.
  expect(within(row).getByRole("button", { name: "Set a shortcut for Open the command palette" })).toBeTruthy();
  expect(within(row).queryByRole("button", { name: "Unbind" })).toBeNull();
});

test("Reset removes the action's rule and restores the default chord", async () => {
  const client = await wireEditableClient([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
  renderEditor();
  const row = rowFor("Open the command palette");
  expect(within(row).getByText("P")).toBeTruthy();
  expect(isCustomized(row)).toBe(true);

  await userEvent.setup().click(within(row).getByRole("button", { name: "Reset" }));

  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  // The patch drops the action's rule entirely (the payload is the whole
  // desired rule set).
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [] },
  });
  await waitFor(() => expect(within(row).getByText("K")).toBeTruthy());
  expect(isCustomized(row)).toBe(false);
  expect(within(row).queryByRole("button", { name: "Reset" })).toBeNull();
});

test("a failed Unbind surfaces the hub error inline on the row", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  client.on("evener/settings/keybindings/patch", () => {
    throw new WireError("socket went away", -32000);
  });
  await wireClient(client, true);
  renderEditor();

  await userEvent.setup().click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));

  const row = rowFor("Open the command palette");
  await waitFor(() => expect(within(row).getByRole("alert").textContent).toContain("socket went away"));
  expect(within(row).getByText("K")).toBeTruthy();
});

// The client's own write failures (a timeout, a lost connection) show their
// friendly form on the row, never the client's wiring text.
test.each([
  ["the client's request timeout", new RequestTimeoutError('AppwireClient: "a method" timed out after 1ms')],
  ["the client's lost socket", new Error("AppwireClient: socket closed (code 1006)")],
])("a failed Unbind from %s shows its friendly form on the row", async (_name, err) => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  client.on("evener/settings/keybindings/patch", () => {
    throw err;
  });
  await wireClient(client, true);
  renderEditor();

  await userEvent.setup().click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));

  const row = rowFor("Open the command palette");
  await waitFor(() => expect(within(row).getByRole("alert").textContent).toContain(friendlyErrorMessage(err)));
  expect(screen.queryByText(/AppwireClient/)).toBeNull();
});

test("a confirmed hub payload clears a stale row error - and leaves an unrelated capture alone", async () => {
  // The hub rejects writes while it recovers; the failed PATCH never
  // confirmed, so the GET stays at revision 1 and the refresh re-confirms
  // the SAME payload (the stale guard is `<`: an equal-revision refresh
  // still applies and clears hubError).
  let failPatch = true;
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  client.on("evener/settings/keybindings/patch", (params) => {
    if (failPatch) throw new WireError("state unavailable", -32000);
    return overridesPayload(2, params.config.rules);
  });
  await wireClient(client, true);
  renderEditor();

  await userEvent.setup().click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));
  const row = rowFor("Open the command palette");
  await waitFor(() => expect(within(row).getByRole("alert").textContent).toContain("state unavailable"));
  expect(keybindingsStore.getState().hubError).not.toBeNull();

  // The hub answers a refresh again: hubError clears, and the row's stale
  // inline error clears WITH it - the bindings it described are no longer
  // the truth (the palette was never unbound).
  failPatch = false;
  await act(() => keybindingsStore.getState().refreshOverrides());
  expect(keybindingsStore.getState().hubError).toBeNull();
  await waitFor(() => expect(within(row).queryByRole("alert")).toBeNull());

  // The clearing is scoped to the stale error: a capture open on another
  // row rides through a later confirmed payload untouched.
  const box = await enterCapture("Focus the composer");
  act(() => {
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: overridesPayload(1, []),
    });
  });
  expect(captureBox()).toBe(box);
});

// The cheatsheet.toggle row is the one multi-entry action: the editor edits
// the base ($mod+/) chord only; the conditional "?" trigger is the
// character-key setting's own entry, shown read-only with a note.
test("the cheatsheet row shows the conditional ? trigger as a read-only note", async () => {
  await wireEditableClient();
  renderEditor();

  const row = rowFor("Show the keyboard shortcuts overlay");
  // One editable chord button (the base entry)...
  expect(
    within(row).getByRole("button", { name: "Change the shortcut for Show the keyboard shortcuts overlay" }),
  ).toBeTruthy();
  expect(within(row).getAllByRole("button", { name: /shortcut for/ })).toHaveLength(1);
  // ...and the "?" entry as a note, not a second editable chord.
  const note = within(row).getByTestId("conditional-trigger-note");
  expect(keysOf(note)).toEqual(["?"]);
});

test("the ? note disappears with the conditional binding (character-key setting off)", async () => {
  await wireEditableClient();
  keybindingsRegistry.getState().unregisterBinding(CHARACTER_KEY_TRIGGER_BINDING_ID);
  renderEditor();

  const row = rowFor("Show the keyboard shortcuts overlay");
  expect(within(row).queryByTestId("conditional-trigger-note")).toBeNull();
});

test("an override on cheatsheet.toggle owns the whole chord set: no ? note", async () => {
  await wireEditableClient([{ action: ACTIONS.cheatsheetToggle, chord: "Control+Slash" }]);
  renderEditor();

  const row = rowFor("Show the keyboard shortcuts overlay");
  expect(within(row).queryByTestId("conditional-trigger-note")).toBeNull();
  expect(isCustomized(row)).toBe(true);
});

// While capture is active the window-level dispatcher must not act: the
// capture box consumes every keydown (preventDefault + stopPropagation).
// These tests wire the REAL dispatcher and settings scope, the same way
// Settings.tsx does for the live pane.
async function withDispatcher(run: () => Promise<void>): Promise<void> {
  const dispatcher = createKeybindingDispatcher();
  const detach = dispatcher.attach(window);
  try {
    await run();
  } finally {
    detach();
    dispatcher.dispose();
  }
}

test("a captured chord never reaches the dispatcher (rail.toggle opts out of defaultPrevented)", async () => {
  await wireEditableClient();
  const railSpy = vi.fn();
  const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.railToggle, railSpy);
  try {
    await withDispatcher(async () => {
      renderEditor();
      const box = await enterCapture("Open the command palette");

      // Control+B is rail.toggle's live default chord; capturing it must not
      // toggle the rail - rail.toggle's binding even opts OUT of the
      // defaultPrevented gate, so only the capture box's stopPropagation
      // keeps the press from the dispatcher.
      fireEvent.keyDown(box, { key: "b", ctrlKey: true });

      expect(railSpy).not.toHaveBeenCalled();
      expect(keysOf(box)).toEqual(["Ctrl", "B"]);
    });
  } finally {
    unregister();
  }
});

test("Escape cancels the capture and does NOT fire settings.close; outside capture it closes", async () => {
  await wireEditableClient();
  const closeSpy = vi.fn();
  const popScope = keybindingsRegistry.getState().pushScope(SETTINGS_SCOPE);
  const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.settingsClose, closeSpy);
  try {
    await withDispatcher(async () => {
      renderEditor();
      const box = await enterCapture("Open the command palette");

      fireEvent.keyDown(box, { key: "Escape" });

      // Capture cancelled, pane still open.
      expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull();
      expect(closeSpy).not.toHaveBeenCalled();

      // Not capturing: Escape reaches the settings scope's close binding.
      fireEvent.keyDown(document.body, { key: "Escape" });
      expect(closeSpy).toHaveBeenCalledTimes(1);
    });
  } finally {
    unregister();
    popScope();
  }
});

// A dead generation can resolve a write with a synthesized current payload.
// That is not confirmation that this proposal saved, so keep it for review.
test("support loss retains the proposal and an old in-flight save cannot close it", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => overridesPayload(1, []));
  const pendingPatch = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", () => pendingPatch.promise);
  await wireClient(client, true);
  renderEditor();

  // Open a capture and start a save; the PATCH hangs.
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "p", ctrlKey: true });
  fireEvent.keyDown(box, { key: "Enter" });
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));

  // Support drops while the save is in flight: retain intent, not authority.
  await setSupport(client, false);
  expect(captureBox()).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "P"]);
  expect(screen.queryByRole("button", { name: /shortcut for Open the command palette/ })).toBeNull();

  // The stale save resolves: it cannot mark the retained proposal saved.
  await act(async () => {
    pendingPatch.resolve(overridesPayload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]));
    await pendingPatch.promise;
  });
  expect(captureBox()).toBe(box);
  fireEvent.keyDown(box, { key: "Enter" });
  expect(patchCallsOf(client)).toHaveLength(1);
  expect(within(rowFor("Open the command palette")).queryByRole("alert")).toBeNull();
});

test("support recovery retains the proposal and Escape cancels it with focus restored", async () => {
  const client = await wireEditableClient();
  renderEditor();

  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "y", ctrlKey: true });

  // Support drops: saving is unavailable, not the proposal itself.
  await setSupport(client, false);
  expect(captureBox()).toBe(box);
  fireEvent.keyDown(box, { key: "Enter" });
  expect(patchCallsOf(client)).toHaveLength(0);
  expect(screen.queryByRole("button", { name: /shortcut for Open the command palette/ })).toBeNull();

  // Support returns and the store reads canonical state without a write.
  await setSupport(client, true);
  await waitFor(() => expect(keybindingsStore.getState().loaded).toBe(true));
  expect(captureBox()).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "Y"]);
  expect(patchCallsOf(client)).toHaveLength(0);
  fireEvent.keyDown(box, { key: "Escape" });
  const chordButton = screen.getByRole("button", { name: "Change the shortcut for Open the command palette" });
  expect(document.activeElement).toBe(chordButton);
  await userEvent.setup().click(chordButton);
  expect(captureState(captureBox())).toBe("idle");
});

// A press on something that cannot take focus moves focus off the box with
// nowhere to go, which must not read as leaving the editor.
test.each([
  {
    name: "a disabled Save button",
    pick: (editor: HTMLElement) => within(editor).getByRole("button", { name: "Save" }),
  },
  { name: "the space around the controls", pick: (editor: HTMLElement) => editor },
])("pressing $name keeps the recorded shortcut and the keyboard", async ({ pick }) => {
  const client = await wireEditableClient();
  renderEditor();
  const user = userEvent.setup();
  const box = await enterCapture("Open the command palette");
  fireEvent.keyDown(box, { key: "y", ctrlKey: true });
  await setSupport(client, false);

  const editor = screen.getByRole("group", { name: "Edit shortcut for Open the command palette" });
  await user.click(pick(editor));

  expect(captureBox()).toBe(box);
  expect(keysOf(box)).toEqual(["Ctrl", "Y"]);
  expect(document.activeElement).toBe(box);
});

// Reset availability derives from the hub's RAW rules: a persisted rule
// validation skips (reserved here) never reaches the validated set, but
// dropping it is exactly the meaningful action - so the row must offer
// Reset even though the effective bindings never changed.
// A conflict-skip warning names the holder the way the rows do - by TITLE
// (with the action id alongside) - not by bare action id: this list is what
// the user reads to understand why a saved rule did not apply.
test("a persisted rule skipped for conflicting with a default names the holder by title in the warnings list", async () => {
  // composerFocus claiming Control+K collides with palette.open's default.
  await wireEditableClient([{ action: ACTIONS.composerFocus, chord: "Control+K" }]);
  renderEditor();

  await waitFor(() => expect(warningReasons()).toEqual(["conflict"]));
  // The skipped rule changed nothing: composer stays on its default.
  expect(isCustomized(rowFor("Focus the composer"))).toBe(false);
});

test("a persisted rule skipped by validation shows Reset, and clicking it drops the rule from the hub payload", async () => {
  // Control+W is reserved on every platform: the rule is skipped with a
  // warning and never applies.
  const client = await wireEditableClient([{ action: ACTIONS.railToggle, chord: "Control+W" }]);
  renderEditor();

  const row = rowFor("Toggle Sessions");
  const reset = within(row).getByRole("button", { name: "Reset" });
  // An action with no raw rule shows no Reset.
  expect(within(rowFor("Open the command palette")).queryByRole("button", { name: "Reset" })).toBeNull();
  // The Customized marker stays on the effective bindings: the skipped rule
  // changed nothing, so no marker.
  expect(isCustomized(row)).toBe(false);

  await userEvent.setup().click(reset);
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  // The PATCH drops the rule: the full replacement rule set without it.
  expect(patchCallsOf(client)[0]?.params).toEqual({
    expectedRevision: 1,
    config: { version: 1, rules: [] },
  });
  await waitFor(() => expect(within(rowFor("Toggle Sessions")).queryByRole("button", { name: "Reset" })).toBeNull());
});

// A preflight rejection (a Reset that would re-conflict a restored default)
// sets ONLY the row error - hubError stays null by design, so the hubError
// transition cannot clear it. The next confirmed hub payload (here a `changed`
// notification from an edit made elsewhere) supersedes the bindings the error
// described, and the apply-serial bump clears the row error.
test("a Reset preflight rejection's row error clears on the next confirmed payload", async () => {
  const client = await wireEditableClient([
    { action: ACTIONS.composerFocus, chord: "Control+K" },
    { action: ACTIONS.paletteOpen, chord: "Control+P" },
  ]);
  renderEditor();

  // Reset on the palette row drops the palette override: the simulation
  // restores palette.open's default Control+K, which composer's override
  // still claims - an introduced conflict the hub write never sees.
  const row = rowFor("Open the command palette");
  await userEvent.setup().click(within(row).getByRole("button", { name: "Reset" }));
  await within(row).findByRole("alert");
  expect(patchCallsOf(client)).toHaveLength(0);
  expect(keybindingsStore.getState().hubError).toBeNull();

  // Nothing hub-sourced follows on its own: the error persists until a
  // confirmed payload lands (the composer rule was removed through another
  // client), then clears with the apply.
  act(() => {
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: overridesPayload(2, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
    });
  });
  await waitFor(() => expect(within(row).queryByRole("alert")).toBeNull());
  expect(keybindingsStore.getState().hubError).toBeNull();
});

// A write QUEUED in a ready generation that a support flap ends rejects at
// the call-time fence - throw-only, hubError stays null by design - leaving
// a row error no hubError transition can clear. The next confirmed payload
// clears it.
test("a generation-fenced queued write's row error clears on the next confirmed payload", async () => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () =>
    overridesPayload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
  );
  const patch = deferred<KeybindingsOverrides>();
  client.on("evener/settings/keybindings/patch", () => patch.promise);
  await wireClient(client, true);
  renderEditor();

  // Write 1 (palette Unbind) hangs in flight; write 2 (composer Unbind)
  // queues behind it in the same generation.
  await userEvent.setup().click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));
  await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
  await userEvent.setup().click(within(rowFor("Focus the composer")).getByRole("button", { name: "Unbind" }));

  // A support flap ends the ready generation: the flap-back begins a NEW
  // generation and re-refreshes (revision 3 again), confirming state - that
  // apply-serial bump happens BEFORE either row error exists.
  await setSupport(client, false);
  await setSupport(client, true);
  await waitFor(() => expect(keybindingsStore.getState().loaded).toBe(true));

  // Write 1's response lands in the DEAD generation (dropped, synthesized
  // resolution); write 2 then executes and the call-time fence throws - the
  // composer row shows the error while hubError stays null.
  patch.resolve(overridesPayload(4, []));
  const composerRow = rowFor("Focus the composer");
  await within(composerRow).findByRole("alert");
  expect(keybindingsStore.getState().hubError).toBeNull();
  expect(patchCallsOf(client)).toHaveLength(1);

  // A confirmed payload for the NEW generation supersedes the bindings the
  // error described: the row error clears.
  act(() => {
    client.emitNotification({
      method: "evener/settings/keybindings/changed",
      params: overridesPayload(5, []),
    });
  });
  await waitFor(() => expect(within(composerRow).queryByRole("alert")).toBeNull());
});

// After an un-apply ROLLBACK on support loss the hubError alert reports the
// old overrides still in effect; the status line must not contradict it by
// claiming the built-in defaults. (Clean unsupported keeps the defaults
// wording - pinned by the "a hub that predates the feature shows a quiet
// unsupported status and the defaults" test.)
test("a wedged support loss keeps the overrides firing and the status does not claim the defaults are in effect", async () => {
  const client = await wireEditableClient([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
  renderEditor();

  // The wedge: a foreign binding squatting palette.open's DEFAULT chord, so
  // the support drop's un-apply restore exact-matches, throws, and rolls
  // back. palette.open's default is $mod+K with legacyEitherMod, so the
  // restored base serializes "Control+[Meta]+K" (Meta OPTIONAL).
  squatPaletteDefault();
  await setSupport(client, false);

  await screen.findByRole("alert");
  expect(readOnlyReason()).toBe("unsupported-overrides-retained");
  // ...and the listing backs it up: the palette override is still firing
  // and still marked Customized.
  const row = rowFor("Open the command palette");
  expect(isCustomized(row)).toBe(true);
  expect(within(row).getByText("P")).toBeTruthy();
});

// The gate locks editing while hubError is set, and a successful refresh
// clears it - the error block offers a Retry control that re-drives the
// refresh. The control unmounts the moment the refresh starts (refreshFor's
// entry clears hubError), so a double-click has no second target; the
// in-flight window with a PRESERVED rollback error disables it instead
// (separate test).
test("a failed patch locks editing and shows a Retry that re-drives the refresh and restores editability", async () => {
  const client = new FakeClient("ready");
  let pending: Promise<KeybindingsOverrides> | undefined;
  client.on("evener/settings/keybindings/get", () => pending ?? overridesPayload(1, []));
  let failPatch = true;
  client.on("evener/settings/keybindings/patch", (params) => {
    if (failPatch) throw new Error("hub exploded");
    return overridesPayload(2, params.config.rules);
  });
  await wireClient(client, true);
  renderEditor();

  // A transient server error: the PATCH rejects on the live generation, so
  // hubError surfaces and editing locks behind the gate.
  await userEvent.setup().click(within(rowFor("Open the command palette")).getByRole("button", { name: "Unbind" }));
  await waitFor(() =>
    expect(keybindingsStore.getState().hubError).toBe(friendlyErrorMessage(new Error("hub exploded"))),
  );
  expect(screen.queryByRole("button", { name: /shortcut for/ })).toBeNull();
  const retry = screen.getByRole("button", { name: "Retry" });

  // The hub recovers. Arm a hanging get so the in-flight window is
  // observable: clicking Retry starts the refresh, which clears hubError at
  // entry - the alert and the Retry control unmount, leaving no second
  // click target (the double-fire guard on this path).
  failPatch = false;
  let resolveGet: ((p: KeybindingsOverrides) => void) | undefined;
  pending = new Promise<KeybindingsOverrides>((resolve) => {
    resolveGet = resolve;
  });
  const getCalls = () => client.calls.filter((c) => c.method === "evener/settings/keybindings/get").length;
  const before = getCalls();
  await userEvent.setup().click(retry);
  await waitFor(() => expect(keybindingsStore.getState().hubLoading).toBe(true));
  expect(getCalls()).toBe(before + 1);
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();

  // The refresh lands: hubError clears and editability returns.
  resolveGet?.(overridesPayload(1, []));
  await waitFor(() => expect(keybindingsStore.getState().hubError).toBeNull());
  await screen.findByRole("button", { name: "Change the shortcut for Open the command palette" });
});

// On an unsupported hub a refresh cannot help (refreshFor's entry guard
// refuses it) - no Retry, even when the rollback alert is showing (that
// state's retry is connection-change-driven).
test("Retry does not appear on an unsupported hub, even with the rollback alert", async () => {
  const client = await wireEditableClient([{ action: ACTIONS.paletteOpen, chord: "Control+P" }]);
  renderEditor();
  // The wedge rolls the support drop's un-apply back: the rollback alert
  // shows, but the hub is unsupported - no Retry.
  squatPaletteDefault();
  await setSupport(client, false);
  await screen.findByRole("alert");
  expect(readOnlyReason()).toBe("unsupported-overrides-retained");
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
});

// In the in-flight window, through a rewire rollback the hubError is
// PRESERVED while the new hub's refresh is in flight (unapplyRolledBack), so
// the Retry control stays mounted - disabled while hubLoading, making a
// double-click a no-op. When the refresh lands and clears the error, the
// control unmounts.
test("Retry is disabled while a refresh is in flight through the rollback window", async () => {
  const clientA = new FakeClient("ready");
  clientA.on("evener/settings/keybindings/get", () =>
    overridesPayload(3, [{ action: ACTIONS.paletteOpen, chord: "Control+P" }]),
  );
  await wireClient(clientA, true);
  renderEditor();

  // The wedge: a foreign binding squatting palette.open's default chord, so
  // the rewire's un-apply restore throws and rolls back.
  squatPaletteDefault();
  const clientB = new FakeClient("ready");
  let resolveGet: ((p: KeybindingsOverrides) => void) | undefined;
  clientB.on(
    "evener/settings/keybindings/get",
    () =>
      new Promise<KeybindingsOverrides>((resolve) => {
        resolveGet = resolve;
      }),
  );
  act(() => connectionStore.getState().connect(clientB));
  await setSupport(clientB, true);
  await waitFor(() => expect(keybindingsStore.getState().hubLoading).toBe(true));
  expect(keybindingsStore.getState().hubError).not.toBeNull();

  // Retry is mounted (supported hub, hubError present) but disabled for the
  // flight: clicking it fires no second get.
  const retry = screen.getByRole("button", { name: "Retry" });
  expect((retry as HTMLButtonElement).disabled).toBe(true);
  const getCalls = () => clientB.calls.filter((c) => c.method === "evener/settings/keybindings/get").length;
  const before = getCalls();
  await userEvent.setup().click(retry);
  expect(getCalls()).toBe(before);

  // Unwedge; the refresh lands, clears the rollback error, and the control
  // unmounts.
  act(() => keybindingsRegistry.getState().unregisterBinding("foreign.squatter"));
  resolveGet?.(overridesPayload(1, []));
  await waitFor(() => expect(keybindingsStore.getState().hubError).toBeNull());
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
});

// The store keeps its own failure messages, and gives a hub WireError and the
// client's connection-state failure their friendly form, so the alert never
// shows the client's wiring text.
test.each([
  ["a hub-reported WireError", new WireError("keybindings.toml is being rewritten", -32000)],
  ["the client's connection-state failure", new ConnectionClosedError("AppwireClient: closed")],
  ["the client's request timeout", new RequestTimeoutError('AppwireClient: "a method" timed out after 1ms')],
])("a hub load failure from %s shows its friendly form", async (_name, err) => {
  const client = new FakeClient("ready");
  client.on("evener/settings/keybindings/get", () => {
    throw err;
  });
  await wireClient(client, true);
  renderEditor();

  expect(screen.getByRole("alert").textContent).toContain(friendlyErrorMessage(err));
  expect(screen.queryByText(/AppwireClient/)).toBeNull();
});

test("Escape clears shortcut search first and restores the list without moving focus", async () => {
  await wireEditableClient();
  renderEditor();
  const search = screen.getByRole("textbox", { name: "Search shortcuts" });
  const user = userEvent.setup();
  await user.type(search, "no matching shortcut");
  expect(screen.queryAllByRole("listitem")).toHaveLength(0);
  expect(fireEvent.keyDown(search, { key: "Escape" })).toBe(false);
  expect(screen.queryAllByRole("listitem").length).toBeGreaterThan(1);
  expect(document.activeElement).toBe(search);
  expect(fireEvent.keyDown(search, { key: "Escape" })).toBe(true);
});

test("touch controls cancel, then save a complete shortcut without physical keys", async () => {
  vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
  try {
    const client = await wireEditableClient();
    const user = userEvent.setup();
    renderEditor();
    await enterCapture("Focus the composer");
    const key = screen.getByRole("combobox", { name: "Shortcut key" });
    const modifier = screen.getByRole("button", { name: "Ctrl" });
    const save = screen.getByRole("button", { name: "Save" });
    expect(within(key).queryByRole("option", { name: "Escape" })).toBeNull();
    expect(within(key).queryByRole("option", { name: "Enter" })).toBeNull();
    await user.click(modifier);
    await user.selectOptions(key, "Escape");
    expect(keysOf(captureBox())).toEqual(["Ctrl", "Escape"]);
    await user.click(modifier);
    expect(save.hasAttribute("disabled")).toBe(true);
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(patchCallsOf(client)).toHaveLength(0);
    await enterCapture("Focus the composer");
    await user.click(screen.getByRole("button", { name: "Ctrl" }));
    await user.selectOptions(screen.getByRole("combobox", { name: "Shortcut key" }), "Y");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(keybindingsStore.getState().rawOverrides).toEqual([{ action: ACTIONS.composerFocus, chord: "Control+Y" }]),
    );
    expect(patchCallsOf(client)).toHaveLength(1);
  } finally {
    vi.unstubAllGlobals();
  }
});

test.each([
  ["1", "Digit1"],
  [".", "Period"],
  ["/", "Slash"],
])("touch Shift + %s checks conflicts before storing the physical key", async (label, code) => {
  vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
  try {
    const client = await wireEditableClient();
    const user = userEvent.setup();
    renderEditor();
    // Shift+/ conflicts, so this save never reaches the hub. Hold the write
    // queue open with an unrelated write so the save's preflight rejection is
    // delayed until its in-flight render can be inspected.
    const releaseBlocker = code === "Slash" ? await holdWriteQueue(client, user) : undefined;
    await enterCapture("Focus the composer");
    await user.click(screen.getByRole("button", { name: "Shift" }));
    const key = screen.getByRole("combobox", { name: "Shortcut key" });
    expect(within(key).queryByRole("option", { name: "?" })).toBeNull();
    expect(within(key).queryByRole("option", { name: "+" })).toBeNull();
    await user.selectOptions(key, within(key).getByRole("option", { name: label }));
    expect(keysOf(captureBox())).toEqual(["Shift", label]);
    const box = captureBox();
    const save = screen.getByRole<HTMLButtonElement>("button", { name: "Save" });
    await user.click(save);
    if (code === "Slash") {
      blurDisabledFocused(save);
      releaseBlocker?.();
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
      expect(captureBox()).toBe(box);
      const message = await within(rowFor("Focus the composer")).findByRole("alert");
      expect(message.textContent).toContain("already runs");
      expect(patchCallsOf(client)).toHaveLength(0);
      return;
    }
    await waitFor(() =>
      expect(keybindingsStore.getState().rawOverrides).toEqual([
        { action: ACTIONS.composerFocus, chord: `Shift+${code}` },
      ]),
    );
  } finally {
    vi.unstubAllGlobals();
  }
});

test.each([
  ["1", "!", "Digit1", "Digit1"],
  [".", ">", "Period", "Period"],
  ["/", "?", "Slash", "Slash"],
  ["с", "С", "KeyC", "с"],
  ["ä", "Ä", "Quote", "ä"],
  ["é", "2", "Digit2", "Digit2", "2"],
])(
  "hardware Ctrl + %s then tapped Shift saves and dispatches the shifted key",
  async (label, shiftedKey, code, storedKey, display = label) => {
    vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
    try {
      await wireEditableClient();
      const focusSpy = vi.fn();
      const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.composerFocus, focusSpy);
      try {
        await withDispatcher(async () => {
          const user = userEvent.setup();
          renderEditor();
          const box = await enterCapture("Focus the composer");
          fireEvent.keyDown(box, { key: label, code, ctrlKey: true });
          expect(keysOf(box)).toEqual(["Ctrl", label]);
          const picker = screen.getByRole<HTMLSelectElement>("combobox", { name: "Shortcut key" });
          expect(picker.value).toBe(storedKey);
          await user.click(screen.getByRole("button", { name: "Shift" }));
          expect(keysOf(box)).toEqual(["Ctrl", "Shift", display]);
          await user.click(screen.getByRole("button", { name: "Save" }));
          await waitFor(() => expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull());
          fireEvent.keyDown(document.body, { key: shiftedKey, code, ctrlKey: true, shiftKey: true });
          expect(focusSpy).toHaveBeenCalledTimes(1);
          expect(keybindingsStore.getState().rawOverrides).toEqual([
            { action: ACTIONS.composerFocus, chord: `Control+Shift+${storedKey}` },
          ]);
        });
      } finally {
        unregister();
      }
    } finally {
      vi.unstubAllGlobals();
    }
  },
);

test("removing Ctrl from a captured AZERTY question mark still checks the Help shortcut", async () => {
  vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
  try {
    const client = await wireEditableClient();
    const user = userEvent.setup();
    renderEditor();
    const releaseBlocker = await holdWriteQueue(client, user);
    const box = await enterCapture("Focus the composer");
    fireEvent.keyDown(box, { key: "?", code: "KeyM", ctrlKey: true, shiftKey: true });
    await user.click(screen.getByRole("button", { name: "Ctrl" }));
    const save = screen.getByRole<HTMLButtonElement>("button", { name: "Save" });
    await user.click(save);
    blurDisabledFocused(save);
    releaseBlocker();
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(captureBox()).toBe(box);
    const message = await within(rowFor("Focus the composer")).findByRole("alert");
    expect(message.textContent).toContain("already runs");
    expect(patchCallsOf(client)).toHaveLength(0);
    expect(keysOf(box)).toEqual(["Shift", "?"]);
  } finally {
    vi.unstubAllGlobals();
  }
});

test.each(["during capture", "after clicking away"])(
  "French Ctrl+, then Shift keeps the comma when the save finishes %s",
  async (timing) => {
    vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
    try {
      const client = await wireEditableClient();
      const confirmation = deferred<void>();
      if (timing === "after clicking away") {
        client.on("evener/settings/keybindings/patch", async (params) => {
          await confirmation.promise;
          return overridesPayload(2, params.config.rules);
        });
      }
      const focusSpy = vi.fn();
      const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.paletteOpen, focusSpy);
      try {
        await withDispatcher(async () => {
          const user = userEvent.setup();
          renderEditor();
          const box = await enterCapture("Open the command palette");
          fireEvent.keyDown(box, { key: ",", code: "KeyM", ctrlKey: true });
          expect(keysOf(box)).toEqual(["Ctrl", ","]);
          const picker = screen.getByRole<HTMLSelectElement>("combobox", { name: "Shortcut key" });
          expect(picker.selectedOptions[0]?.textContent).toBe(",");
          expect(within(picker).getAllByRole("option", { name: "," })).toHaveLength(1);
          await user.click(screen.getByRole("button", { name: "Shift" }));
          expect(keysOf(box)).toEqual(["Ctrl", "Shift", ","]);
          expect(picker.selectedOptions[0]?.textContent).toBe(",");
          expect(within(picker).getAllByRole("option", { name: "," })).toHaveLength(1);
          expect(within(picker).queryByRole("option", { name: "KeyM" })).toBeNull();
          await user.click(screen.getByRole("button", { name: "Save" }));
          if (timing === "after clicking away") {
            await waitFor(() => expect(patchCallsOf(client)).toHaveLength(1));
            clickAway(document.body);
            expect(box.isConnected).toBe(false);
            confirmation.resolve();
            await waitFor(() => expect(keybindingsStore.getState().revision).toBe(2));
          }
          await waitFor(() => expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull());
          expect(patchCallsOf(client)[0]?.params).toEqual({
            expectedRevision: 1,
            config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+Shift+KeyM" }] },
          });
          expect(keybindingsStore.getState().rawOverrides).toEqual([
            { action: ACTIONS.paletteOpen, chord: "Control+Shift+KeyM" },
          ]);
          expect(keysOf(rowFor("Open the command palette"))).toEqual(["Ctrl", "Shift", ","]);
          const search = screen.getByRole("textbox", { name: "Search shortcuts" });
          await user.type(search, "Ctrl+Shift+,");
          expect(screen.getAllByRole("listitem").map((row) => row.getAttribute("data-action"))).toEqual([
            ACTIONS.paletteOpen,
          ]);
          await user.clear(search);
          await user.type(search, "Ctrl+Shift+KeyM");
          expect(screen.getAllByRole("listitem").map((row) => row.getAttribute("data-action"))).toEqual([
            ACTIONS.paletteOpen,
          ]);
          fireEvent.keyDown(document.body, { key: "?", code: "KeyM", ctrlKey: true, shiftKey: true });
          expect(focusSpy).toHaveBeenCalledTimes(1);
        });
      } finally {
        unregister();
      }
    } finally {
      vi.unstubAllGlobals();
    }
  },
);

test("replacing the captured key in the picker does not inherit the recorded label", async () => {
  vi.stubGlobal("matchMedia", () => ({ matches: true, addEventListener() {}, removeEventListener() {} }));
  try {
    const client = await wireEditableClient();
    const user = userEvent.setup();
    renderEditor();
    const box = await enterCapture("Open the command palette");
    fireEvent.keyDown(box, { key: ",", code: "KeyM", ctrlKey: true });
    await user.click(screen.getByRole("button", { name: "Shift" }));
    const picker = screen.getByRole<HTMLSelectElement>("combobox", { name: "Shortcut key" });
    await user.selectOptions(picker, "K");
    expect(keysOf(box)).toEqual(["Ctrl", "Shift", "K"]);
    expect(picker.selectedOptions[0]?.textContent).toBe("K");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("textbox", { name: /Press the new shortcut/ })).toBeNull());
    expect(patchCallsOf(client)[0]?.params).toEqual({
      expectedRevision: 1,
      config: { version: 1, rules: [{ action: ACTIONS.paletteOpen, chord: "Control+Shift+K" }] },
    });
    expect(keysOf(rowFor("Open the command palette"))).toEqual(["Ctrl", "Shift", "K"]);
  } finally {
    vi.unstubAllGlobals();
  }
});
