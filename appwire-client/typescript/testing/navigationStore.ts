// Shared harness and fixtures for the navigation store contract tests.

import { afterEach, beforeEach, vi } from "vitest";
import { APPWIRE_PROTOCOL_VERSION } from "../client";
import { createNavigationStore, type NavigationStore } from "../state/navigation/store";
import type {
  InitializeResponse,
  NavigationCapability,
  NavigationReadParams,
  NavigationReadResponse,
} from "../types.gen";
import { FakeClient } from "./fakeClient";
import { capability, manifest } from "./navigation";
import { memoryNavigationPersistence } from "./navigationPersistence";

// One store per test: the contract is about a store instance, not a singleton.
export let store: NavigationStore;

export const generation = "generation_test";

export const flush = async () => {
  for (let i = 0; i < 64; i++) await Promise.resolve();
};

export const emptyManifest = (overrides = {}) => manifest(overrides);

export type NavigationScript = (
  params: NavigationReadParams,
) => NavigationReadResponse | Promise<NavigationReadResponse>;

export const init = async (script: NavigationScript) => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", script);
  store.init(client, capability());
  await flush();
  return client;
};

export const initialize = (navigation: NavigationCapability): InitializeResponse => ({
  serverInfo: { name: "fake", version: "1" },
  protocolVersion: APPWIRE_PROTOCOL_VERSION,
  sourceId: "fake",
  features: {
    threadList: false,
    threadTurnsList: false,
    turnStart: false,
    turnSteer: false,
    threadClear: false,
    threadShutdown: false,
    forkFromTurn: false,
    tasks: false,
    transcriptList: false,
    modelList: false,
    directoryComplete: false,
    auth: false,
  },
  navigation,
});

export const registerNavigationStoreLifecycle = () => {
  beforeEach(() => {
    store = createNavigationStore({ persistence: memoryNavigationPersistence() });
  });

  afterEach(() => {
    store.reset();
    vi.unstubAllGlobals();
  });
};
