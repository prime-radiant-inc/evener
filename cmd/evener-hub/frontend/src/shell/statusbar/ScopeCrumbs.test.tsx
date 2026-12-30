import { hydrateThread } from "@evener/appwire-client";
import { act, cleanup, render, renderHook, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Profiler } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { popAgentCascade } from "../../panes/zoom/actions";
import "../../panes/zoom";
import { activityThread } from "../../stores/sessionActivityTestUtils";
import { threadsStore } from "../../stores/threads";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { ScopeCrumbs, useScopeTitle } from "./ScopeCrumbs";
import { installFocusedScope, summaryOf } from "./scopeTestUtils";

afterEach(() => {
  cleanup();
  threadsStore.setState({ threads: new Map() });
  resetWorkspaceStoreForTests();
});

test("scope labels use known compact thread names and exact navigation titles without changing ancestry refs", () => {
  installFocusedScope("remote:child", summaryOf({ ref: "remote:root", title: "Root title" }));
  threadsStore.setState({
    threads: new Map([
      [
        "remote:child",
        { ...hydrateThread(activityThread("remote:child"), "remote:child", 1000), name: "Inspect storage" },
      ],
    ]),
  });
  render(
    <ScopeCrumbs
      path={[
        { ref: "remote:root", title: "opaque-root" },
        { ref: "remote:child", title: "full prompt" },
      ]}
      hierarchy
    />,
  );
  expect(screen.getByRole("button", { name: "Root title" })).toBeTruthy();
  expect(screen.getByText("Inspect storage").getAttribute("aria-current")).toBe("page");
  expect(screen.queryByText("full prompt")).toBeNull();
});

test("scope titles ignore model updates with unchanged names and still follow renames", () => {
  installFocusedScope("remote:child");
  const child = { ...hydrateThread(activityThread("remote:child"), "remote:child", 1000), name: "Inspect storage" };
  const other = hydrateThread(activityThread("remote:other"), "remote:other", 1000);
  threadsStore.setState({
    threads: new Map([
      [child.ref, child],
      [other.ref, other],
    ]),
  });
  const committed = vi.fn();
  render(
    <Profiler id="scope" onRender={committed}>
      <ScopeCrumbs path={[{ ref: child.ref, title: "Child fallback" }]} />
    </Profiler>,
  );
  const mounted = committed.mock.calls.length;
  act(() =>
    threadsStore.setState({
      threads: new Map([
        [child.ref, { ...child, humanNote: "Updated note" }],
        [other.ref, other],
      ]),
    }),
  );
  expect(committed).toHaveBeenCalledTimes(mounted);
  act(() =>
    threadsStore.setState({
      threads: new Map([
        [child.ref, child],
        [other.ref, { ...other, name: "Other rename" }],
      ]),
    }),
  );
  expect(committed).toHaveBeenCalledTimes(mounted);
  act(() =>
    threadsStore.setState({
      threads: new Map([
        [child.ref, { ...child, name: "Inspect indexing" }],
        [other.ref, other],
      ]),
    }),
  );
  expect(screen.getByText("Inspect indexing")).toBeTruthy();
  expect(committed.mock.calls.length).toBeGreaterThan(mounted);
  act(() =>
    threadsStore.setState({
      threads: new Map([
        [child.ref, { ...child, name: "" }],
        [other.ref, other],
      ]),
    }),
  );
  expect(screen.getByText("Child fallback")).toBeTruthy();
});

test("an unhydrated public alias keeps its own fallback instead of borrowing another ref's name", () => {
  installFocusedScope("public:child", summaryOf({ ref: "remote:child", session_id: "child", title: "Remote title" }));
  const remote = { ...hydrateThread(activityThread("remote:child"), "remote:child", 1000), name: "Remote name" };
  threadsStore.setState({ threads: new Map([[remote.ref, remote]]) });
  render(<ScopeCrumbs path={[{ ref: "public:child", title: "Public child" }]} />);
  expect(screen.getByText("Public child").getAttribute("aria-current")).toBe("page");
  expect(screen.queryByText("Remote name")).toBeNull();
  expect(screen.queryByText("Remote title")).toBeNull();
});

test("scope title eligibility preserves navigation fallback and resumes live-name precedence", () => {
  const ref = "remote:4212";
  const fallback = "fallback-4212";
  const navigationTitle = "nav-4212";
  const renamedNavigationTitle = "nav-4212-renamed";
  const liveTitle = "model-4212";
  installFocusedScope(ref, summaryOf({ ref, title: navigationTitle }));
  const model = { ...hydrateThread(activityThread(ref), ref, 1000), name: liveTitle };
  threadsStore.setState({ threads: new Map([[ref, model]]) });
  const { result, rerender } = renderHook(({ eligible }) => useScopeTitle(ref, fallback, eligible), {
    initialProps: { eligible: false },
  });
  expect.soft(result.current).toBe(navigationTitle);
  act(() => installFocusedScope(ref, summaryOf({ ref, title: renamedNavigationTitle })));
  expect.soft(result.current).toBe(renamedNavigationTitle);
  rerender({ eligible: true });
  expect(result.current).toBe(liveTitle);
  for (const name of ["session a1B2c3", ""]) {
    act(() => threadsStore.setState({ threads: new Map([[ref, { ...model, name }]]) }));
    expect(result.current).toBe(renamedNavigationTitle);
  }
  act(() => installFocusedScope(ref));
  expect(result.current).toBe(fallback);
});

test("ancestor buttons route to the live conversation pane, not a read-only leftover", async () => {
  const user = userEvent.setup();
  window.history.replaceState({}, "", "/s/local%3Aroot");
  const panes = [
    { id: "root", type: "session" as const, params: { ref: "local:root" }, slot: "main" as const },
    {
      id: "child",
      type: "session" as const,
      params: { ref: "local:child" },
      slot: "secondary" as const,
    },
    {
      id: "child-readonly",
      type: "transcript" as const,
      params: { ref: "local:child", parentRef: "local:root" },
      slot: "secondary" as const,
    },
  ];
  workspaceStore.setState({ panes, focusedPaneId: "child-readonly" });
  render(
    <ScopeCrumbs
      path={[
        { ref: "local:root", title: "Live owner" },
        { ref: "local:child", title: "Nested child" },
        { ref: "local:grandchild", title: "Current grandchild" },
      ]}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Nested child" }));
  expect(workspaceStore.getState().focusedPaneId).toBe("child");
  expect(workspaceStore.getState().panes).toEqual(panes);
  expect(window.location.pathname).toBe("/s/local%3Achild");
  await user.click(screen.getByRole("button", { name: "Live owner" }));
  expect(workspaceStore.getState().focusedPaneId).toBe("root");
  expect(workspaceStore.getState().panes).toEqual(panes);
  expect(window.location.pathname).toBe("/s/local%3Aroot");
});

test("navigation-only metadata publication and rename refresh mounted exact-ref crumbs", () => {
  installFocusedScope("remote:child");
  render(
    <ScopeCrumbs
      path={[
        { ref: "remote:parent", title: "Parent fallback" },
        { ref: "remote:child", title: "Child fallback" },
      ]}
    />,
  );
  expect(screen.getByRole("button", { name: "Parent fallback" })).toBeTruthy();
  act(() => installFocusedScope("remote:child", summaryOf({ ref: "remote:parent", title: "Published parent" })));
  expect(screen.getByRole("button", { name: "Published parent" })).toBeTruthy();
  act(() => installFocusedScope("remote:child", summaryOf({ ref: "remote:parent", title: "Renamed parent" })));
  expect(screen.getByRole("button", { name: "Renamed parent" })).toBeTruthy();
});

test("a cascade crumb pops only its owning pane instead of focusing an existing ancestor transcript", async () => {
  const user = userEvent.setup();
  const unrelated = {
    id: "ancestor-transcript",
    type: "transcript" as const,
    slot: "secondary" as const,
    params: { ref: "local:root" },
  };
  workspaceStore.setState({
    panes: [
      {
        id: "cascade",
        type: "sessionZoom",
        slot: "main",
        params: {
          ref: "local:child",
          source: { type: "session", params: { ref: "local:root" } },
          edges: [{ ownerRef: "local:root", childRef: "local:child", delegateId: "edge" }],
        },
      },
      unrelated,
    ],
    focusedPaneId: "cascade",
  });
  render(
    <ScopeCrumbs
      path={[
        { ref: "local:root", title: "Cascade root" },
        { ref: "local:child", title: "Cascade child" },
      ]}
      onNavigate={(ref) => popAgentCascade("cascade", ref)}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Cascade root" }));
  expect(workspaceStore.getState().focusedPaneId).toBe("cascade");
  expect(workspaceStore.getState().panes.find((pane) => pane.id === "cascade")?.params).toEqual({
    ref: "local:root",
    source: { type: "session", params: { ref: "local:root" } },
    edges: [],
  });
  expect(workspaceStore.getState().panes.find((pane) => pane.id === unrelated.id)).toBe(unrelated);
});
