import type { LaunchConfigResolved } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { resetLaunchConfigHostStoresForTests } from "../../../stores/launchConfig";
import { setSettingsHost } from "../../../stores/settingsHost";
import { HostScopedSurface } from "./hostScopedSurface";
import {
  cleanupHostScopeForTests,
  connectWithBeta,
  controllerLayerCalls,
  expectForwardedHost,
  hasForwardedMethod,
  resetHostScopeForTests,
} from "./hostScopeTestUtils";
import { RepositoryConfigSection } from "./inrepo";

function RepositoryHostScope() {
  return <HostScopedSurface>{(host) => <RepositoryConfigSection host={host} cwd="/repo" />}</HostScopedSurface>;
}

// Repository review uses the shared settings host surface and launch gateway.
function resolvedWithRepo(repo: LaunchConfigResolved["repo"]): LaunchConfigResolved {
  return { effective: {}, layers: {}, provenance: {}, repo };
}

beforeEach(() => {
  localStorage.clear();
  resetHostScopeForTests("/settings/project?cwd=/repo", resetLaunchConfigHostStoresForTests);
});

afterEach(() => {
  cleanupHostScopeForTests(resetLaunchConfigHostStoresForTests);
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

test("with this hub selected the section issues the plain launch calls and never the proxy", async () => {
  localStorage.setItem("lastCwd", "/repo");
  const fake = connectWithBeta({
    local: {
      "evener/launch/resolve": () =>
        resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "controller-hash" }),
      "evener/path/validate": (params) => ({ valid: true, path: (params as { path: string }).path }),
      "evener/paths/complete": () => ({ data: [] }),
    },
  });
  fake.on("evener/host/request", () => {
    throw new Error("the local hub must never route through the proxy");
  });

  render(<RepositoryHostScope />);

  await screen.findByText("controller-hash");
  expect(fake.calls.some((call) => call.method === "evener/host/request")).toBe(false);
  expect(controllerLayerCalls(fake)).toContain("evener/launch/resolve");
});

test("selecting a remote host resolves THAT host's in-repo config, never the controller's", async () => {
  localStorage.setItem("lastCwd", "/repo");
  const fake = connectWithBeta({
    local: {
      // The controller's own handlers are booby-trapped: reaching any of them while
      // beta is selected is a host-scoping bug.
      "evener/launch/resolve": () => {
        throw new Error("a remote selection must not resolve against this hub");
      },
      "evener/path/validate": () => {
        throw new Error("a remote selection must not validate a path on this hub");
      },
      "evener/paths/complete": () => {
        throw new Error("a remote selection must not complete a path on this hub");
      },
    },
    beta: {
      "evener/launch/resolve": () =>
        resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "beta-hash" }),
    },
  });

  setSettingsHost("beta");
  render(<RepositoryHostScope />);

  await screen.findByText("beta-hash");
  expectForwardedHost(fake, "beta");
  expect(controllerLayerCalls(fake)).toEqual([]);
});

test("trusting a file on a remote host writes through the proxy, never this hub's trustRepo", async () => {
  localStorage.setItem("lastCwd", "/repo");
  const fake = connectWithBeta({
    local: {
      "evener/launch/trustRepo": () => {
        throw new Error("a remote selection must not trust a file on this hub");
      },
    },
    beta: {
      "evener/launch/resolve": () =>
        resolvedWithRepo({ path: ".evener/launch.toml", trust: "untrusted", hash: "beta-hash" }),
      "evener/launch/trustRepo": () =>
        resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "beta-hash" }),
    },
  });

  setSettingsHost("beta");
  render(<RepositoryHostScope />);
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: /trust this file/i }));

  await waitFor(() => expect(hasForwardedMethod(fake, "evener/launch/trustRepo")).toBe(true));
  expect(fake.calls.some((call) => call.method === "evener/launch/trustRepo")).toBe(false);
});

test("a pending remote approval cannot refresh or change the newly selected local scope", async () => {
  let release: (value: LaunchConfigResolved) => void = () => {
    throw new Error("approval not started");
  };
  const fake = connectWithBeta({
    local: {
      "evener/launch/resolve": () =>
        resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "local-hash" }),
    },
    beta: {
      "evener/launch/resolve": () =>
        resolvedWithRepo({ path: ".evener/launch.toml", trust: "untrusted", hash: "beta-hash" }),
      "evener/launch/trustRepo": () =>
        new Promise<LaunchConfigResolved>((resolve) => {
          release = resolve;
        }),
    },
  });
  setSettingsHost("beta");
  render(<RepositoryHostScope />);
  await userEvent.setup().click(await screen.findByRole("button", { name: /trust this file/i }));
  act(() => setSettingsHost("local"));
  await screen.findByText("local-hash");
  const trustCalls = expectForwardedHost(fake, "beta").filter((call) => call.method === "evener/launch/trustRepo");
  expect(trustCalls.map((call) => call.params)).toEqual([{ cwd: "/repo", hash: "beta-hash" }]);
  const reads = forwardedResolveCalls(fake, "beta");
  await act(async () =>
    release(resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash: "beta-hash" })),
  );
  expect(screen.queryByText("beta-hash")).toBeNull();
  expect(screen.getByText("local-hash")).toBeTruthy();
  expect(forwardedResolveCalls(fake, "beta")).toBe(reads);
});

/** The resolve() reads the pane forwarded to `host` through the proxy. */
function forwardedResolveCalls(fake: FakeClient, host: string): number {
  return fake.calls.filter(
    (call) =>
      call.method === "evener/host/request" &&
      (call.params as { host: string }).host === host &&
      (call.params as { method: string }).method === "evener/launch/resolve",
  ).length;
}

// The in-repo pane converges too: the SELECTED host's own evener/launch/updated
// re-resolves this working directory, so a launch.toml that changed on the host
// (or a trust decision made elsewhere) reaches the pane.
test("a launch-config change for the selected host re-resolves the in-repo config", async () => {
  // The re-read waits out a 250ms debounce (useConnectedEffect.ts). Fake
  // timers own that clock, and the stubbed `jest` global lets Testing
  // Library's findBy/waitFor polls advance it, so the wait costs no real time.
  vi.stubGlobal("jest", { advanceTimersByTime: vi.advanceTimersByTime });
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
  localStorage.setItem("lastCwd", "/repo");
  let hash = "beta-hash";
  const fake = connectWithBeta({
    beta: {
      "evener/launch/resolve": () => resolvedWithRepo({ path: ".evener/launch.toml", trust: "trusted", hash }),
    },
  });

  setSettingsHost("beta");
  render(<RepositoryHostScope />);
  await screen.findByText("beta-hash");
  const reads = forwardedResolveCalls(fake, "beta");

  hash = "beta-hash-2";
  fake.emitNotification({
    method: "evener/host/notification",
    params: { host: "beta", method: "evener/launch/updated", params: {} },
  });

  await screen.findByText("beta-hash-2");
  expect(forwardedResolveCalls(fake, "beta")).toBe(reads + 1);
});
