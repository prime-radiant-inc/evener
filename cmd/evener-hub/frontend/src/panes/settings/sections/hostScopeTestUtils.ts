import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { cleanup } from "@testing-library/react";
import { expect } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetExtensionsStoreForTests } from "../../../stores/extensions";
import { hostsStore } from "../../../stores/hosts";
import { hostRow } from "../../../stores/hostsTestUtils";
import { resetSettingsHostForTests, setSettingsHost } from "../../../stores/settingsHost";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { resetToastStoreForTests } from "../../../widgets/toast/store";

type HostScopeHandler = (params: unknown) => unknown;

/** Resets the stores a host-scoped settings section reads, plus any stores
 * specific to the calling section, and places the settings host on local. */
export function resetHostScopeForTests(sectionPath: string, resetStores?: () => void): void {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
  resetToastStoreForTests();
  resetStores?.();
  hostsStore.getState().resetForTests();
  resetSettingsHostForTests();
  window.history.pushState({}, "", sectionPath);
  setSettingsHost("local");
}

export function cleanupHostScopeForTests(resetStores?: () => void): void {
  cleanup();
  resetConnectionStoreForTests();
  resetStores?.();
  window.history.pushState({}, "", "/");
}

/** The calls this section makes about the launch layer and the path helpers it
 * uses to validate an entry - the controller's own, i.e. NOT via the proxy. */
export function controllerLayerCalls(fake: FakeClient): string[] {
  return fake.calls
    .map((call) => call.method)
    .filter((method) => method.startsWith("evener/launch/") || method.startsWith("evener/path"));
}

export interface ForwardedHostRequest {
  host: string;
  method: string;
  params: unknown;
}

export function forwardedRequests(fake: FakeClient): ForwardedHostRequest[] {
  return fake.calls
    .filter((call) => call.method === "evener/host/request")
    .map((call) => call.params as ForwardedHostRequest);
}

export function hasForwardedMethod(fake: FakeClient, method: string): boolean {
  return forwardedRequests(fake).some((call) => call.method === method);
}

/** Asserts at least one request was proxied and every proxied request targeted `host`. */
export function expectForwardedHost(fake: FakeClient, host: string): ForwardedHostRequest[] {
  const calls = forwardedRequests(fake);
  expect(calls.length).toBeGreaterThan(0);
  expect(calls.map((call) => call.host)).toEqual(calls.map(() => host));
  return calls;
}

/** A ready client with an attached beta host. Local handlers answer the
 * controller directly; forwarded requests carry the beta host and route only to
 * the listed beta methods. Any other forwarded host or method throws; tests
 * should also assert `expectForwardedHost(fake, "beta")` in the test body so a
 * swallowed RPC rejection cannot hide a wrong host. */
export function connectWithBeta({
  local = {},
  beta = {},
}: {
  local?: Record<string, HostScopeHandler>;
  beta?: Record<string, HostScopeHandler>;
} = {}): FakeClient {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
  for (const [method, handler] of Object.entries(local)) {
    (fake.on as (method: string, handler: HostScopeHandler) => void)(method, handler);
  }
  fake.on("evener/host/request", (params) => {
    const forwarded = params as ForwardedHostRequest;
    if (forwarded.host !== "beta") throw new Error(`unexpected forwarded host ${forwarded.host}`);
    const handler = beta[forwarded.method];
    if (handler === undefined) throw new Error(`unexpected forwarded method ${forwarded.method}`);
    return handler(forwarded.params) as never;
  });
  return fake;
}
