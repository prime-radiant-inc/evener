import { hydrateThread } from "@evener/appwire-client";
import { createNavigationStore } from "@evener/appwire-client/state/navigation";
import { memoryNavigationPersistence } from "@evener/appwire-client/testing/navigationPersistence";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, test } from "vitest";
import { resetWorkspaceStoreForTests } from "../../shell/workspace";
import { resetConnectionStoreForTests } from "../../stores/connection";
import { activityThread } from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { deriveScope } from "../statusbar/statusScope";
import { LinksTab } from "./LinksTab";

const REF = "local:links-tab-test";

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
});

test("LinksTab stays pending while the thread model is an unconfirmed cached preview, then renders confirmed links", async () => {
  const scope = deriveScope(
    createNavigationStore({ persistence: memoryNavigationPersistence() }).getState(),
    REF,
    null,
    null,
  );
  const confirmed = hydrateThread(activityThread(REF), REF, 1000);
  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(REF, { ...confirmed, status: { type: "" } }),
    }));
  });

  render(<LinksTab scope={scope} now={1000} />);

  expect(screen.queryByTestId("empty-state")).toBeNull();
  expect(screen.queryByRole("link")).toBeNull();

  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(REF, {
        ...confirmed,
        status: { type: "" },
        history: {
          ...(confirmed.history ?? {
            bootGeneration: "1",
            epoch: 1,
            length: 0,
            appliedGeneration: 1,
            issuedGeneration: 1,
            deferredPages: [],
            turns: [],
          }),
          failed: "history corrupt",
        },
      }),
    }));
  });

  expect(screen.getByTestId("empty-state").getAttribute("data-reason")).toBe("unavailable");

  await act(async () => {
    threadsStore.setState((state) => ({
      threads: new Map(state.threads).set(REF, {
        ...confirmed,
        status: { type: "idle" },
        sessionUrls: [{ id: "url_1", url: "https://github.com/prime-radiant-inc/evener/pull/8322", label: "PR #8322" }],
      }),
    }));
  });

  const link = screen.getByRole("link", { name: /PR #8322/ });
  const icon = link.querySelector("img");
  expect(icon?.getAttribute("src")).toBe("https://github.com/favicon.ico");
  expect(icon?.getAttribute("referrerpolicy")).toBe("no-referrer");
  fireEvent.error(icon as HTMLImageElement);
  expect(link.querySelector("img")).toBeNull();
  expect(link.querySelector("svg")).toBeTruthy();
});
