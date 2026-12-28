import type { ItemModel } from "@evener/appwire-client";
import { render, screen } from "@testing-library/react";
import { type ToolRenderProps, toolRendererFor } from "../toolRenderers";
import "../tools";
import "./jobWatch";

// toolItem is the standard commandExecution transcript item every tool-body
// test starts from; overrides fill the fields the case under test sets.
export function toolItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

type ToolBodyProps = Partial<Omit<ToolRenderProps, "item">>;

// renderToolBody renders one tool's body for an item carrying that tool's
// name and the given overrides, with live defaulting to false like a settled
// transcript row.
export function renderToolBody(name: string, overrides: Partial<ItemModel> = {}, props: ToolBodyProps = {}) {
  const Body = toolRendererFor(name).body;
  if (!Body) throw new Error(`${name} body is not registered`);
  const { live = false, ...rest } = props;
  return render(<Body item={toolItem({ toolName: name, ...overrides })} live={live} {...rest} />);
}

// watchBody renders the job_watch body for one call and returns the text of
// its structured card, so body checks can be table rows over (args, raw).
export function watchBody(args: Record<string, unknown> | "", raw: unknown, output = ""): string {
  const Body = toolRendererFor("job_watch").body;
  if (!Body) throw new Error("job_watch body is not registered");
  const item = toolItem({
    toolName: "job_watch",
    argumentsJSON: typeof args === "string" ? args : JSON.stringify(args),
    raw,
    output,
  });
  render(<Body item={item} live={false} />);
  return screen.getByTestId("job-watch-body").textContent ?? "";
}
