import type { ItemModel } from "@evener/appwire-client";
import { render, screen } from "@testing-library/react";
import { toolRendererFor } from "../toolRenderers";
import "../tools";
import "./jobWatch";

// watchBody renders the job_watch body for one call and returns the text of
// its structured card, so body checks can be table rows over (args, raw).
export function watchBody(args: Record<string, unknown> | "", raw: unknown, output = ""): string {
  const Body = toolRendererFor("job_watch").body;
  if (!Body) throw new Error("job_watch body is not registered");
  const item: ItemModel = {
    id: "item_1",
    turnId: "turn_1",
    type: "commandExecution",
    text: "",
    toolName: "job_watch",
    argumentsJSON: typeof args === "string" ? args : JSON.stringify(args),
    raw,
    output,
  };
  render(<Body item={item} live={false} />);
  return screen.getByTestId("job-watch-body").textContent ?? "";
}
