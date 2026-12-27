import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";

export function discoveredBlock(): Element | null {
  return document.querySelector("[data-section='mcp-discovered']");
}

export function forwardedMcpOverviewCalls(fake: FakeClient, host: string): number {
  return fake.calls.filter((call) => {
    if (call.method !== "evener/host/request") return false;
    const forwarded = call.params as { host: string; method: string };
    return forwarded.host === host && forwarded.method === "evener/mcp/overview";
  }).length;
}
