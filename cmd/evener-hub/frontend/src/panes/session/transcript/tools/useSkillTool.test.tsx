import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { toolRendererFor } from "../toolRenderers";
import "./useSkillTool";
import type { ItemModel } from "@evener/appwire-client";
import { toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

test("summary names the activated skill", () => {
  const d = toolRendererFor("use_skill");
  const args = JSON.stringify({ skill_name: "test-driven-development" });
  expect(d.summary(item({ toolName: "use_skill", argumentsJSON: args }))).toBe(
    "Activated skill: test-driven-development",
  );
});

test("body shows the skill's own output text (Skill:/Location:/body, per agent/session_tools_communicate.go)", () => {
  const d = toolRendererFor("use_skill");
  const Body = d.body!;
  const output = [
    "Skill: test-driven-development",
    "Location: /skills/tdd",
    "",
    "---",
    "",
    "# Test-driven development",
    "",
    "- Write the failing test",
    "- Run it and watch it fail",
    "",
    "```go",
    "func TestExample(t *testing.T) {}",
    "```",
  ].join("\n");
  render(<Body item={item({ toolName: "use_skill", output })} live={false} />);
  expect(screen.getByRole("heading", { name: "Test-driven development" })).toBeTruthy();
  expect(screen.getByRole("list")).toBeTruthy();
  expect(screen.getByText("Write the failing test")).toBeTruthy();
  expect(screen.getByText("func TestExample(t *testing.T) {}")).toBeTruthy();
  expect(screen.queryByText("# Test-driven development")).toBeNull();
});

test("body renders nothing when output is blank (the started-before-activated race, agent/internal/appprojector)", () => {
  const d = toolRendererFor("use_skill");
  const Body = d.body!;
  const { container } = render(<Body item={item({ toolName: "use_skill", output: "" })} live={false} />);
  expect(container.textContent).toBe("");
});

test("the skill name reads straight from a settled item's own argumentsJSON (the model preserves it through item/completed - see R2)", () => {
  const d = toolRendererFor("use_skill");
  const settled = item({ toolName: "use_skill", argumentsJSON: JSON.stringify({ skill_name: "brainstorming" }) });
  expect(d.summary(settled)).toBe("Activated skill: brainstorming");
});

// What use_skill really returns (agent/testdata/toolwire): a <skill-context>
// block of JSON. The body shows the skill's instructions as markdown, never
// the JSON around them.
test("body shows the loaded skill's instructions, not its <skill-context> JSON", () => {
  const Body = toolRendererFor("use_skill").body!;
  render(<Body item={toolWireStep("call_use_skill")} live={false} />);
  expect(screen.getByRole("heading", { name: "Systematic debugging" })).toBeTruthy();
  expect(screen.getByText("Find the root cause first.")).toBeTruthy();
  expect(screen.queryByText(/skill-context|"instructions"/)).toBeNull();
});

// A companion doc read returns a <skill-doc> block of JSON: the row names the
// skill and doc, and the body shows the doc's content as markdown, never the
// JSON around it.
test("names the doc a use_skill read and shows its content, not its <skill-doc> JSON", () => {
  const d = toolRendererFor("use_skill");
  const args = JSON.stringify({ skill_name: "using-code-mode", doc: "references/api-reference.md" });
  const output = `<skill-doc>\n${JSON.stringify({
    skill: "using-code-mode",
    doc: "references/api-reference.md",
    source: "bundled:using-code-mode/references/api-reference.md",
    content: "# API reference\n\nCall a script through codemode.\n",
  })}\n</skill-doc>`;
  const step = item({ toolName: "use_skill", argumentsJSON: args, output });
  expect(d.summary(step)).toBe("Read skill doc: using-code-mode/references/api-reference.md");
  const Body = d.body;
  if (!Body) throw new Error("expected use_skill body renderer");
  const { container } = render(<Body item={step} live={false} />);
  expect(screen.getByRole("heading", { name: "API reference" })).toBeTruthy();
  expect(screen.getByText("Call a script through codemode.")).toBeTruthy();
  expect(container.textContent).not.toContain("<skill-doc>");
  expect(container.textContent).not.toContain('"content"');
  expect(screen.queryByTestId("use-skill-notice")).toBeNull();
});

test("body displays a companion doc's window notice distinctly from its markdown", () => {
  const d = toolRendererFor("use_skill");
  const args = JSON.stringify({ skill_name: "local-guide", doc: "references/long.md" });
  const output = `<skill-doc>\n${JSON.stringify({
    skill: "local-guide",
    doc: "references/long.md",
    source: "/repo/.agents/skills/local-guide/references/long.md",
    content: "# Long guide\n\nFirst section.\n",
    notice: "[lines 1-3/120; offset=4]",
  })}\n</skill-doc>`;
  const Body = d.body;
  if (!Body) throw new Error("expected use_skill body renderer");
  render(<Body item={item({ toolName: "use_skill", argumentsJSON: args, output })} live={false} />);
  expect(screen.getByRole("heading", { name: "Long guide" })).toBeTruthy();
  expect(screen.getByTestId("use-skill-notice").textContent).toBe("[lines 1-3/120; offset=4]");
});
