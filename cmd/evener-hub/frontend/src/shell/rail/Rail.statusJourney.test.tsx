import type { NavigationSessionSummary } from "@evener/appwire-client";
import { keyID } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { capability, manifest, wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { navigationInvalidatedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import "../../panes/session";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import { resetPrefsStoreForTests } from "../../stores/prefs";
import { resetThreadsStoreForTests } from "../../stores/threads";
import { hoverForTooltip } from "../../widgets/tooltip/tooltipTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../activitybar/activitySidebarStore";
import { ClientProvider } from "../clientContext";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { Rail } from "./Rail";

beforeEach(() => {
  localStorage.clear();
  resetNavigationStoreForTests();
  resetPrefsStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
});

afterEach(() => {
  cleanup();
  resetNavigationStoreForTests();
  resetConnectionStoreForTests();
});

test("parent status recovers through navigation updates without losing failed-child access", async () => {
  let parent: NavigationSessionSummary = {
    ref: "local:parent",
    host_id: "local",
    session_id: "parent",
    title: "Parent work",
    project: "",
    state: "idle",
    kind: "session",
    live: true,
    children: [],
    subagents: { running: 1, failed: 1, done: 0 },
  };
  let revision = 1;
  const client = new FakeClient("ready");
  // Only the hub boundary is scripted. Decoding, reconciliation, selectors,
  // row projection, menus and workspace navigation are the production code.
  client.on("evener/navigation/read", (params) => {
    let data: unknown;
    if (params.resource === "manifest") {
      data = manifest({
        revision,
        sources: [{ id: "local", label: "This host", kind: "local", online: true }],
        sections: { live: { count: 1 }, needs_you: { count: parent.ask_pending ? 1 : 0 }, pin_sections: { count: 0 } },
      });
    } else if (params.resource === "section") {
      data = { sessions: params.section === "live" || parent.ask_pending ? [parent] : [], remaining: 0 };
    } else if (params.resource === "catalog") {
      data = { projects: [], remaining: 0 };
    } else if (params.resource === "pin_catalog") {
      data = { pin_sections: [], remaining: 0 };
    } else {
      throw new Error(`Unexpected status-journey resource: ${params.resource}`);
    }
    return wireSnapshot(params, data, `"status-${revision}"`, revision);
  });
  const initialize = { ...(await client.connect()), navigation: capability() };
  await act(async () => initNavigation(client, capability()));
  render(
    <ClientProvider client={client}>
      <Rail />
    </ClientProvider>,
  );

  const row = () => {
    const found = document.querySelector<HTMLElement>('[data-session-ref="local:parent"]');
    if (!found) throw new Error("Parent work has not rendered");
    return found;
  };
  const status = async (state: "question" | "idle") => {
    await waitFor(() => {
      const rendered = within(row());
      expect(row().dataset.liveState).toBe(state);
      expect(rendered.queryByTestId("rail-row-signal")).toBeNull();
      if (state === "question") expect(rendered.getByTestId("rail-row-why-text").dataset.hue).toBe("attention");
      expect(rendered.queryByRole("img", { name: "Failed" })).toBeNull();
    });
  };
  // A rest waiting on running children has work in flight on its behalf: it
  // draws the working signal, its why line naming what will wake it.
  const waitingRest = async (kind: string) => {
    await waitFor(() => {
      const rendered = within(row());
      const signal = rendered.getByTestId("rail-row-signal").querySelector("[data-state]");
      expect(signal?.getAttribute("data-state")).toBe("working");
      expect(rendered.getByTestId("rail-row-why-text").dataset.whyKind).toBe(kind);
      expect(rendered.queryByRole("img", { name: "Failed" })).toBeNull();
    });
  };
  const settled = async () => {
    await waitFor(() => {
      for (const section of ["live", "needs_you"] as const) {
        const resource = navigationStore
          .getState()
          .resources.get(keyID({ kind: "section", section, offset: 0, limit: 50 }));
        if (section === "needs_you" && !parent.ask_pending && !resource) continue;
        expect(resource?.loadedRevision).toBe(revision);
        expect(resource?.loading).toBe(false);
        expect(resource?.error).toBeNull();
      }
    });
  };
  const update = async (change: Partial<NavigationSessionSummary>) => {
    await act(async () => {
      parent = { ...parent, ...change };
      revision++;
      client.emitNotification(
        navigationInvalidatedNotification({
          generationId: "generation_test",
          sequence: revision - 1,
          targets: [
            { kind: "manifest", revision },
            { kind: "section", section: "live", revision },
            { kind: "section", section: "needs_you", revision },
          ],
        }),
      );
    });
    await settled();
  };

  await settled();
  await waitingRest("subagents");
  await update({ state: "awaiting", ask_pending: true });
  await status("question");
  await update({ state: "idle", ask_pending: false });
  await waitingRest("subagents");
  await update({ subagents: { running: 0, failed: 1, done: 1 } });
  await status("idle");

  // An explicit refresh and a reconnect preserve the settled quiet status.
  await update({});
  await status("idle");
  await act(async () => {
    client.emitStateChange("reconnecting");
    revision++;
    client.emitReady({ ...initialize, navigation: { ...capability(), sequence: revision - 1 } });
  });
  await settled();
  await status("idle");

  const panel = hoverForTooltip(within(row()).getByTestId("rail-row-title"));
  expect(within(panel).getByTestId("session-progress-subagents").textContent?.match(/\d+/g)).toEqual(["2"]);
  fireEvent.click(within(row()).getByRole("button", { name: "Actions for Parent work" }));
  fireEvent.click(screen.getByRole("menuitem", { name: "Overview" }));
  await waitFor(() => {
    expect(activitySidebarStore.getState().open).toBe(true);
    expect(activitySidebarStore.getState().ref).toBe("local:parent");
    expect(activitySidebarStore.getState().tab).toBe("about");
  });
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:parent" } })]),
  );
});
