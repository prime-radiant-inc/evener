// Shared store-test setup for keybindingsStore test files: payload builders,
// binding lookup helpers, and a ready-store builder wired through the package
// factory. In-repo test support, not shipped.

import { serializeChord } from "../keybindingChord";
import type { Binding, KeybindingsRegistry } from "../keybindingRegistry";
import { createKeybindingsStore, type KeybindingsStore, type KeybindingsStoreDeps } from "../keybindingsStore";
import type { KeybindingsOverrides } from "../types.gen";
import type { FakeClient } from "./fakeClient";

export function payload(revision: number, rules: KeybindingsOverrides["rules"]): KeybindingsOverrides {
  return { version: 1, revision, rules };
}

export function bindingsFor(registry: KeybindingsRegistry, actionId: string): Binding[] {
  return registry.getState().bindings.filter((b) => b.actionId === actionId);
}

export function bindingIdsFor(registry: KeybindingsRegistry, actionId: string): string[] {
  return bindingsFor(registry, actionId).map((b) => b.id);
}

export function defaultChordOf(registry: KeybindingsRegistry, bindingId: string): string {
  const binding = registry.getState().bindings.find((b) => b.id === bindingId);
  if (binding === undefined) throw new Error(`test setup: no binding ${bindingId}`);
  return serializeChord(binding.chord);
}

/** A store wired the way an app's adapter wires it: supported, one ready
 * generation begun, refreshed once. */
export async function readyStore(
  client: FakeClient,
  deps: Partial<KeybindingsStoreDeps> = {},
): Promise<KeybindingsStore> {
  const store = createKeybindingsStore({ client, ...deps });
  store.setSupport("supported");
  store.beginReadyGeneration();
  await store.getState().refreshOverrides();
  return store;
}
