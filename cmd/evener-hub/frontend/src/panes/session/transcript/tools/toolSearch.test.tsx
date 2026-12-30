import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { toolRendererFor } from "../toolRenderers";
import "./toolSearch";

function show(output: string) {
  const Body = toolRendererFor("tool_search").body!;
  render(
    <Body
      item={{
        id: "tool",
        turnId: "turn",
        type: "commandExecution",
        text: "",
        toolName: "tool_search",
        output,
        argumentsJSON: '{"query":"notes"}',
      }}
      live={false}
    />,
  );
}

test("tool discovery lists the returned names with the complete response available", () => {
  show('[{"name":"notes_read","description":"Read notes"}]');
  expect(screen.getByRole("listitem").textContent).toBe("notes_read");
  screen.getByText("Arguments and definitions").click();
  expect(screen.getByRole("button", { name: "Copy output" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Copy arguments" })).toBeTruthy();
});

test("unrecognized discovery output stays readable", () => {
  show("partial response");
  expect(screen.getByText("partial response")).toBeTruthy();
});
