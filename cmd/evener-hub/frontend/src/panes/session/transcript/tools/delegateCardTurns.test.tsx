import type { ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import { act, cleanup, render, screen } from "@testing-library/react";
import type { ComponentType } from "react";
import { afterEach, expect, it } from "vitest";
import { threadsStore } from "../../../../stores/threads";
import { type ToolRenderProps, toolRendererFor } from "../toolRenderers";
import "./subagentModule";

const CHILD = "local:child";

const call = (id: string, turnId: string): ItemModel =>
  ({ id, turnId, type: "commandExecution", toolName: "shell", status: "completed" }) as unknown as ItemModel;
const turn = (id: string, items: ItemModel[]): TurnModel =>
  ({ id, status: "completed", items }) as unknown as TurnModel;

function childShows(turns: TurnModel[]): void {
  threadsStore.setState({ watchedThreads: new Map([[CHILD, { ref: CHILD, turns } as unknown as ThreadModel]]) });
}

function counts(): [string | undefined, string | undefined] {
  const { turns, calls } = screen.getByTestId("subagent-stats").dataset;
  return [turns, calls];
}

afterEach(() => {
  cleanup();
  threadsStore.setState({ watchedThreads: new Map() });
});

// A page of history that is read anew has no turn without a recorded item, so
// a page that heard of one live must not count it either.
it("counts the same turns whether or not it heard of one that recorded nothing", () => {
  const item = {
    id: "delegate",
    turnId: "parent",
    type: "commandExecution",
    toolName: "delegate",
    status: "completed",
    output: JSON.stringify({ delegate_id: "dlg_1", transcript_ref: CHILD }),
  } as unknown as ItemModel;
  const Body = toolRendererFor("delegate").body as ComponentType<ToolRenderProps>;
  const recorded = [turn("t1", [call("a", "t1")]), turn("t3", [call("b", "t3"), call("c", "t3")])];

  childShows(recorded);
  render(<Body item={item} live={false} sessionRef="local:parent" />);
  const anew = counts();
  expect(anew).toEqual(["2", "3"]);

  act(() => childShows([recorded[0], turn("t2", []), recorded[1]] as TurnModel[]));
  expect(counts()).toEqual(anew);
});
