// Edge cases for SessionChrome.tsx that close the remaining uncovered lines:
// - onRename error catch (171-172)
// - onShutdown error catch (179-180)
// - onPin error catch (188-189)
// - onToggleArchive error catch (207-208)
// - onDelete error catch (221-222) + skipped warning (216-218)

import type { NavigationSessionLocation, Thread, ThreadReadResponse } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ComponentProps } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ClientProvider } from "../../../shell/clientContext";
import { resetWorkspaceStoreForTests } from "../../../shell/workspace";
import { setCacheChannelFactoryForTests } from "../../../stores/cacheLifetime";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import * as navigationModule from "../../../stores/navigation/store";
import { navigationStore, resetNavigationStoreForTests } from "../../../stores/navigation/store";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../../threadTestUtils";
import { Toast } from "../../../widgets";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import "../../sessionPanels";
import { flushPendingTurnsProjectionForTests } from "../composer/queue/testing/flushPendingTurnsProjection";
import { SessionChrome as SessionChromeView } from "./SessionChrome";

function testThread(ref: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id: `thr_${ref}`,
    sessionId: `sess_${ref}`,
    preview: "test",
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 } },
    ...overrides,
  };
}

function readResponse(ref: string, overrides: Partial<Thread> = {}): ThreadReadResponse {
  return { thread: testThread(ref, overrides) };
}

function setLocation(
  ref: string,
  sessionOverrides: Partial<NonNullable<NavigationSessionLocation["session"]>> = {},
): void {
  const key = { kind: "location", ref } as const;
  const data: NavigationSessionLocation = {
    generation_id: "generation_test",
    revision: 1,
    ref,
    top_level_ref: ref,
    top_level: true,
    tier: "current",
    session: {
      ref,
      host_id: "local",
      session_id: `sess_${ref}`,
      title: `Session ${ref}`,
      project: "",
      state: "idle",
      kind: "session",
      live: true,
      children: [],
      ...sessionOverrides,
    },
  };
  navigationStore.setState({
    mode: "v3",
    clientGenerationID: "generation_test",
    resources: new Map([
      [
        keyID(key),
        {
          key,
          data,
          loadedRevision: 1,
          targetRevision: null,
          forceToken: 0,
          etag: "etag",
          loading: false,
          stale: false,
          error: null,
          generationID: "generation_test",
        },
      ],
    ]),
  });
}

let chromeClient = new FakeClient("ready");

function SessionChrome(props: ComponentProps<typeof SessionChromeView>) {
  return (
    <ClientProvider client={chromeClient}>
      <SessionChromeView {...props} />
    </ClientProvider>
  );
}

function connectFakeClient(): FakeClient {
  return connectReadyFakeClient((fake) => {
    chromeClient = fake;
  });
}

// We can't easily spy on the toast store from outside, so we mount Toast
// and observe DOM output instead.
function renderWithToast(ui: React.ReactElement) {
  const client = connectionStore.getState().client ?? new FakeClient("ready");
  return render(
    <ClientProvider client={client}>
      {ui}
      <Toast />
    </ClientProvider>,
  );
}

beforeEach(() => {
  chromeClient = new FakeClient("ready");
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetNavigationStoreForTests();
  resetToastStoreForTests();
});

afterEach(() => {
  cleanup();
  // @ts-expect-error jsdom has no matchMedia by default
  delete window.matchMedia;
  resetThreadsStoreForTests();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

// --- onRename error (lines 171-172) ---

test("rename failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_rename", { name: "Old Name" }));
  fake.on("evener/thread/name/set", () => {
    throw new Error("name already taken");
  });
  await threadsStore.getState().ensureThread("ref_rename");

  renderWithToast(<SessionChrome ref="ref_rename" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Rename" }));
  const dialog = await screen.findByRole("dialog");
  const input = dialog.querySelector("input");
  if (!input) throw new Error("rename dialog missing its input");
  await user.clear(input);
  await user.type(input, "New Name");
  await user.click(screen.getByRole("button", { name: "Rename" }));

  expect(await screen.findByText("Couldn't rename session: name already taken")).toBeTruthy();
  const openDialog = screen.getByRole("dialog", { name: "Rename session" });
  expect(within(openDialog).getByRole("button", { name: "Rename" }).hasAttribute("disabled")).toBe(false);
});

// --- onShutdown error (lines 179-180) ---

test("shutdown failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_shutdown"));
  fake.on("thread/shutdown", () => {
    throw new Error("shutdown failed");
  });
  await threadsStore.getState().ensureThread("ref_shutdown");

  renderWithToast(<SessionChrome ref="ref_shutdown" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Shut down" }));

  // Find and click the confirm button in the shutdown dialog
  const dialog = await screen.findByRole("dialog");
  const buttons = dialog.querySelectorAll("button");
  for (const btn of buttons) {
    if (btn.textContent?.match(/shut down/i)) {
      await user.click(btn);
      break;
    }
  }

  expect(await screen.findByText("Couldn't shut down session: shutdown failed")).toBeTruthy();
  expect(screen.getByRole("dialog", { name: "Shut down this session?" })).toBeTruthy();
});

// --- v1 rename transport ---

test("v1 navigation mode still renames through AppWire", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_v1rename", { name: "Old" }));
  fake.on("evener/thread/name/set", () => ({}));
  await threadsStore.getState().ensureThread("ref_v1rename");
  setLocation("ref_v1rename");

  renderWithToast(<SessionChrome ref="ref_v1rename" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Rename" }));
  const dialog = await screen.findByRole("dialog");
  const input = dialog.querySelector("input");
  if (!input) throw new Error("rename dialog missing its input");
  await user.clear(input);
  await user.type(input, "New Name");
  await user.click(screen.getByRole("button", { name: "Rename" }));

  await waitFor(() => {
    expect(fake.calls).toContainEqual({
      method: "evener/thread/name/set",
      params: { ref: "ref_v1rename", name: "New Name" },
    });
  });
});

// --- v2 shutdown convergence (R49 finding 1) ---

test("v2 shutdown installs an invalidation waiter and converges after the RPC", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_v1sd"));
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread("ref_v1sd");
  setLocation("ref_v1sd");

  // Spy on the invalidation waiter: capture the predicate but never resolve,
  // so we can prove the shutdown promise waits and then resolves when we
  // deliver a matching payload.
  let waiterPredicate: ((payload: { targets: unknown[]; generationId: string }) => boolean) | undefined;
  let resolveWaiter!: () => void;
  const awaitNavigationInvalidation = vi.fn(
    (predicate?: (payload: { targets: unknown[]; generationId: string }) => boolean) => {
      waiterPredicate = predicate;
      return {
        promise: new Promise<{ targets: unknown[]; generationId: string }>((resolve) => {
          resolveWaiter = () =>
            resolve({ targets: [{ kind: "section", section: "live" }], generationId: "generation_test" });
        }),
        cancel: vi.fn(),
      };
    },
  );
  const awaitNavigationTargets = vi.fn(() => Promise.resolve());
  const applyNavigationMutation = vi.fn<ReturnType<typeof navigationStore.getState>["applyNavigationMutation"]>(() =>
    Promise.resolve(),
  );
  // Convergence is now exported directly, rather than dispatched through the
  // state method. Keep the same mocked navigation boundary and receipt checks.
  vi.spyOn(navigationModule, "awaitNavigationConvergence").mockImplementation(async (waiter) => {
    const payload = await waiter.promise;
    await applyNavigationMutation({ generation_id: payload.generationId, targets: payload.targets });
  });
  navigationStore.setState({
    mode: "v3",
    awaitNavigationInvalidation: awaitNavigationInvalidation as never,
    awaitNavigationTargets: awaitNavigationTargets as never,
    applyNavigationMutation: applyNavigationMutation as never,
  });

  renderWithToast(<SessionChrome ref="ref_v1sd" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Shut down" }));
  const dialog = await screen.findByRole("dialog");
  const buttons = dialog.querySelectorAll("button");
  for (const btn of buttons) {
    if (btn.textContent?.match(/shut down/i)) {
      await user.click(btn);
      break;
    }
  }

  // The invalidation waiter was installed before the RPC fired.
  await waitFor(() => expect(awaitNavigationInvalidation).toHaveBeenCalledTimes(1));
  expect(waiterPredicate).toBeDefined();
  // An unrelated invalidation (no matching targets) must NOT resolve the waiter.
  expect(
    waiterPredicate!({ targets: [{ kind: "pin_section", sectionId: "other" }], generationId: "generation_test" }),
  ).toBe(false);
  // A matching invalidation resolves it, and the receipt targets converge.
  resolveWaiter();
  await waitFor(() => expect(applyNavigationMutation).toHaveBeenCalledTimes(1));
  expect(applyNavigationMutation).toHaveBeenCalledWith({
    generation_id: "generation_test",
    targets: [{ kind: "section", section: "live" }],
  });
});

test("v2 shutdown cancels the invalidation waiter on RPC failure", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_v1sdf"));
  fake.on("thread/shutdown", () => {
    throw new Error("v1 shutdown failed");
  });
  await threadsStore.getState().ensureThread("ref_v1sdf");
  setLocation("ref_v1sdf");

  const cancel = vi.fn();
  const awaitNavigationInvalidation = vi.fn(() => ({
    promise: new Promise<never>(() => undefined),
    cancel,
  }));
  const awaitNavigationTargets = vi.fn(() => Promise.resolve());
  const applyNavigationMutation = vi.fn(() => Promise.resolve());
  navigationStore.setState({
    mode: "v3",
    awaitNavigationInvalidation: awaitNavigationInvalidation as never,
    awaitNavigationTargets: awaitNavigationTargets as never,
    applyNavigationMutation: applyNavigationMutation as never,
  });

  renderWithToast(<SessionChrome ref="ref_v1sdf" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Shut down" }));
  const dialog = await screen.findByRole("dialog");
  const buttons = dialog.querySelectorAll("button");
  for (const btn of buttons) {
    if (btn.textContent?.match(/shut down/i)) {
      await user.click(btn);
      break;
    }
  }

  expect(await screen.findByText("Couldn't shut down session: v1 shutdown failed")).toBeTruthy();
  await waitFor(() => expect(cancel).toHaveBeenCalledTimes(1));
  expect(awaitNavigationTargets).not.toHaveBeenCalled();
  expect(applyNavigationMutation).not.toHaveBeenCalled();
});

// --- onToggleArchive error (lines 207-208) ---

test("archive toggle failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_archive"));
  fake.on("evener/archive/set", (params) => {
    // Round seven: the canonical ref, not the bare session_id. A remote row's
    // decision is read back under its host-qualified ref, and the hub
    // normalizes a local ref to the bare ID, so this row's key is unchanged.
    expect(params).toEqual({ kind: "session", id: "ref_archive", archived: true });
    throw new Error("archive failed");
  });
  await threadsStore.getState().ensureThread("ref_archive");
  setLocation("ref_archive");

  renderWithToast(<SessionChrome ref="ref_archive" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Archive" }));

  expect(await screen.findByText("Couldn't update archive state: archive failed")).toBeTruthy();
});

// --- onDelete error (lines 221-222) ---

test.each(["resolve", "reject"])(
  "chrome fences deletion before held navigation can %s",
  { timeout: 3_000 },
  async (outcome) => {
    const user = userEvent.setup();
    const fake = connectFakeClient();
    const ref = "local:chrome-delete";
    fake.on("thread/read", () => readResponse(ref, { name: "Delete target", status: { type: "ended" } }));
    await threadsStore.getState().ensureThread(ref);
    setLocation(ref);
    let finish: (() => void) | undefined;
    const convergence = new Promise<void>((resolve, reject) => {
      finish = () => (outcome === "reject" ? reject(new Error("navigation unavailable")) : resolve());
    });
    const applyNavigationMutation = vi.fn(() => convergence);
    navigationStore.setState({ applyNavigationMutation });
    const postMessage = vi.fn();
    setCacheChannelFactoryForTests(
      () => Object.assign(new EventTarget(), { postMessage, close() {} }) as unknown as BroadcastChannel,
    );
    fake.on("evener/session/delete", () => ({
      deleted: ["chrome-delete", ref],
      skipped: [],
      navigation: { generation_id: "generation_test", targets: [] },
    }));
    renderWithToast(<SessionChrome ref={ref} />);
    try {
      await user.click(screen.getByRole("button", { name: /session actions/i }));
      await user.click(screen.getByRole("menuitem", { name: /Delete/ }));
      await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
      expect(applyNavigationMutation).toHaveBeenCalledTimes(1);
      expect(threadsStore.getState().deletedRefs.has(ref)).toBe(true);
      expect(postMessage).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ kind: "deletion", refs: [ref] }));
      await act(async () => {
        finish?.();
      });
      expect(postMessage).toHaveBeenCalledTimes(1);
      if (outcome === "reject")
        expect(screen.getByText('Couldn\'t delete "Delete target": navigation unavailable')).toBeTruthy();
    } finally {
      await act(async () => {
        finish?.();
      });
    }
  },
);

test("delete failure toasts an error", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_del", { name: "Del Session", status: { type: "ended" } }));
  fake.on("evener/session/delete", (params) => {
    expect(params).toEqual({ ref: "ref_del" });
    throw new Error("delete failed");
  });
  await threadsStore.getState().ensureThread("ref_del");
  setLocation("ref_del");

  renderWithToast(<SessionChrome ref="ref_del" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: /Delete/ }));

  // Confirm the delete dialog
  const dialog = await screen.findByRole("dialog");
  const buttons = dialog.querySelectorAll("button");
  for (const btn of buttons) {
    if (btn.textContent?.match(/delete/i)) {
      await user.click(btn);
      break;
    }
  }

  expect(await screen.findByText('Couldn\'t delete "Del Session": delete failed')).toBeTruthy();
  expect(screen.getByRole("dialog", { name: "Delete session?" })).toBeTruthy();
});

// --- onDelete with skipped sessions (lines 216-218) ---

test("delete with skipped sessions shows a warning toast", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_skip", { name: "Skip Session", status: { type: "ended" } }));
  fake.on("evener/session/delete", (params) => {
    expect(params).toEqual({ ref: "ref_skip" });
    return {
      deleted: ["other_ref"],
      skipped: [{ id: "ref_skip", reason: "still in use" }],
      navigation: { generation_id: "generation_test", targets: [] },
    };
  });
  await threadsStore.getState().ensureThread("ref_skip");
  setLocation("ref_skip");
  navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });

  renderWithToast(<SessionChrome ref="ref_skip" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: /Delete/ }));

  const dialog = await screen.findByRole("dialog");
  const buttons = dialog.querySelectorAll("button");
  for (const btn of buttons) {
    if (btn.textContent?.match(/delete/i)) {
      await user.click(btn);
      break;
    }
  }

  expect(await screen.findByText('Couldn\'t delete "Skip Session": still in use')).toBeTruthy();
});

test("a delete that showed the tree confirmation sends includeChildren", async () => {
  const user = userEvent.setup();
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse("ref_tree", { name: "Tree", status: { type: "ended" } }));
  const params = vi.fn();
  fake.on("evener/session/delete", (sent) => {
    params(sent);
    return {
      deleted: ["ref_tree"],
      skipped: [],
      navigation: { generation_id: "generation_test", targets: [] },
    };
  });
  await threadsStore.getState().ensureThread("ref_tree");
  setLocation("ref_tree", { deletes_children: true });
  navigationStore.setState({ applyNavigationMutation: vi.fn().mockResolvedValue(undefined) });

  renderWithToast(<SessionChrome ref="ref_tree" />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: /Delete/ }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));

  await waitFor(() => expect(params).toHaveBeenCalledWith({ ref: "ref_tree", includeChildren: true }));
});

test.each(["success", "failure"])("force stop requires confirmation and waits for exit: %s", async (outcome) => {
  const user = userEvent.setup();
  const ref = "local:force-stop";
  const fake = connectFakeClient();
  setLocation(ref);
  let stopped = false;
  fake.on("thread/read", () =>
    readResponse(ref, {
      status: { type: stopped ? "notLoaded" : "restartRequired" },
      evener: { ref, capabilities: { ...CAPABILITIES, shutdown: false }, queue: { revision: 0 } },
    }),
  );
  let finish: (() => void) | undefined;
  fake.on(
    "evener/thread/forceStop",
    () =>
      new Promise((resolve, reject) => {
        finish = () => {
          if (outcome === "failure") reject(new Error("exit not confirmed"));
          else {
            stopped = true;
            resolve({});
          }
        };
      }),
  );
  await threadsStore.getState().ensureThread(ref);
  renderWithToast(<SessionChrome ref={ref} />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Force shutdown…" }));
  expect(fake.calls.filter((call) => call.method === "evener/thread/forceStop")).toHaveLength(0);
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel" }));
  expect(fake.calls.filter((call) => call.method === "evener/thread/forceStop")).toHaveLength(0);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  await user.click(screen.getByRole("menuitem", { name: "Force shutdown…" }));
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }));
  // forceStop writes its cancellation durably before the RPC, so the call can
  // land after the click resolves; wait for it rather than racing the write.
  await flushPendingTurnsProjectionForTests();
  expect(fake.calls.filter((call) => call.method === "evener/thread/forceStop")).toEqual([
    expect.objectContaining({ params: { ref } }),
  ]);
  expect(
    (within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("restartRequired");
  finish?.();
  if (outcome === "success") {
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("notLoaded");
  } else {
    expect(await screen.findByText("Couldn't force shutdown session: exit not confirmed")).toBeTruthy();
    expect(
      (within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }) as HTMLButtonElement)
        .disabled,
    ).toBe(false);
  }
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
});

test("Delete stays hidden for a live session", async () => {
  const user = userEvent.setup();
  const ref = "local:live-delete";
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse(ref, { status: { type: "idle" } }));
  setLocation(ref, { state: "idle", live: true });
  await threadsStore.getState().ensureThread(ref);

  renderWithToast(<SessionChrome ref={ref} />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: "Delete…" })).toBeNull();
});

test("Delete stays hidden for an ordinary non-crashed error", async () => {
  const user = userEvent.setup();
  const ref = "local:failed-delete";
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse(ref, { status: { type: "errored" } }));
  setLocation(ref, { state: "errored", live: false, failure: { cause_kind: "provider" } });
  await threadsStore.getState().ensureThread(ref);

  renderWithToast(<SessionChrome ref={ref} />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.queryByRole("menuitem", { name: "Delete…" })).toBeNull();
});

test("Delete is offered for a confirmed-crashed session", async () => {
  const user = userEvent.setup();
  const ref = "local:crashed-delete";
  const fake = connectFakeClient();
  fake.on("thread/read", () => readResponse(ref, { status: { type: "errored" } }));
  setLocation(ref, { state: "errored", live: false, failure: { cause_kind: "crashed" } });
  await threadsStore.getState().ensureThread(ref);

  renderWithToast(<SessionChrome ref={ref} />);
  await user.click(screen.getByRole("button", { name: /session actions/i }));
  expect(screen.getByRole("menuitem", { name: "Delete…" })).toBeTruthy();
});

// The original inline footer button offered force stop to nested sessions
// too: its gate was just `local: && !recoveryOwnerRef && !closed`, with no
// parentRef check. The hub's force-stop contract rejects a descendant with
// "no direct daemon ownership claim" once its parent is gone, and the dialog
// surfaces that error — that was the accepted recovery path for a nested
// fork whose owning session is unresponsive. This pins that behavior: the
// menu still offers the action for a nested session, and confirming surfaces
// the hub's rejection.
test.each(["subagent", "fork"])(
  "a nested %s session still offers Force shutdown and surfaces rejection",
  async (kind) => {
    const user = userEvent.setup();
    const ref = `local:nested-${kind}`;
    const fake = connectFakeClient();
    fake.on("thread/read", () =>
      readResponse(ref, {
        status: { type: "restartRequired" },
        evener: {
          ref,
          kind,
          parentRef: "local:parent",
          capabilities: { ...CAPABILITIES, shutdown: false },
          queue: { revision: 0 },
        },
      }),
    );
    fake.on("evener/thread/forceStop", () => {
      throw new Error("no direct daemon ownership claim");
    });
    setLocation(ref);
    await threadsStore.getState().ensureThread(ref);
    renderWithToast(<SessionChromeView ref={ref} />);
    await user.click(screen.getByRole("button", { name: /session actions/i }));
    await user.click(screen.getByRole("menuitem", { name: "Force shutdown…" }));
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }));
    // The refused stop has settled once the confirm button is usable again.
    await waitFor(() =>
      expect(
        (within(screen.getByRole("dialog")).getByRole("button", { name: "Force shutdown" }) as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    expect(screen.getAllByText("Couldn't force shutdown session: no direct daemon ownership claim")).toHaveLength(1);
  },
);
