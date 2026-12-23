// @vitest-environment node

import type { ItemModel } from "@evener/appwire-client";
import { fallbackToolSummary } from "@evener/appwire-client";
import { expect, test } from "vitest";
import { RawToolOutput } from "./RawToolOutput";
import { registerToolRenderer, toolRendererFor } from "./toolRenderers";

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

// No parameter declared: a zero-arg function is structurally assignable to
// ToolRendererDescriptor.body's ComponentType<ToolRenderProps> (it simply
// ignores whatever props it's given) - this dummy's only job is to prove
// "the resolved descriptor's body slot is populated with THIS component",
// not to read its props.
function DummyBody() {
  return null;
}

test("an unregistered tool name falls back to the default descriptor (raw output body)", () => {
  const d = toolRendererFor("tt-unregistered-tool");
  expect(d.body).not.toBe(RawToolOutput);
  expect(d.body).toBeTypeOf("function");
});

// A tool no descriptor covers reads as words, never its raw name
// (@evener/appwire-client's fallbackToolSummary, which the phone uses too).
test("the default descriptor's summary says the tool in words", () => {
  const d = toolRendererFor("tt_unregistered_tool_2");
  const plain = d.summary(item({ toolName: "tt_unregistered_tool_2" }));
  expect(plain).not.toContain("tt_unregistered_tool_2");
  expect(plain).toContain("tt unregistered tool 2");
  // An MCP tool keeps its server and tool apart, each in words.
  const mcp = d.summary(item({ toolName: "github__create_issue" }));
  expect(mcp).not.toContain("__");
  expect(mcp).toContain("github");
  expect(mcp).toContain("create issue");
  expect(mcp.indexOf("github")).toBeLessThan(mcp.indexOf("create issue"));
});

// A tool the package has words for, with no descriptor of its own, reads in
// those words, as it does on the phone.
test("the default descriptor's summary says a housekeeping tool in its own words", () => {
  const d = toolRendererFor("notes_agent_set");
  // Its own words: neither the raw name nor the generic in-words fallback.
  for (const housekeeping of [
    item({ toolName: "notes_agent_set", argumentsJSON: JSON.stringify({ note: "Drain first." }) }),
    item({ toolName: "communicate", argumentsJSON: JSON.stringify({ end_turn: true }) }),
  ]) {
    const summary = d.summary(housekeeping);
    expect(summary).not.toContain(housekeeping.toolName as string);
    expect(summary).not.toBe(fallbackToolSummary(housekeeping));
  }
});

test("the default descriptor's summary falls back to a literal label when toolName is (unusually) absent", () => {
  const d = toolRendererFor("tt-unregistered-tool-3");
  expect(d.summary(item({ toolName: undefined }))).toBe("Used a tool");
});

test("registerToolRenderer with an exact string match resolves for that tool name", () => {
  registerToolRenderer({ match: "tt_exact_a", summary: () => "exact a", body: DummyBody });
  expect(toolRendererFor("tt_exact_a").summary(item())).toBe("exact a");
});

test("an exact match does not leak to a different, unregistered tool name", () => {
  registerToolRenderer({ match: "tt_exact_b", summary: () => "exact b" });
  expect(toolRendererFor("tt_exact_b_other").summary(item())).not.toBe("exact b");
});

test("lookups use the first exact registration without rereading exact names on hits or misses", () => {
  const fallback = toolRendererFor("tt_unknown");
  let reads = 0;
  const first = {
    get match() {
      reads++;
      return "tt_indexed";
    },
    summary: fallback.summary,
  };
  registerToolRenderer(first);
  registerToolRenderer({ match: "tt_indexed" });

  reads = 0;
  expect(toolRendererFor("tt_indexed")).toBe(first);
  expect(toolRendererFor("tt_other")).toBe(fallback);
  expect(reads).toBe(0);
});

test("a name follows live predicates until an exact renderer registers", () => {
  const name = "tt_late";
  const fallback = toolRendererFor(name);
  let enabled = true;
  const family = { match: (tool: string) => enabled && tool === name, summary: fallback.summary };
  registerToolRenderer(family);
  expect(toolRendererFor(name)).toBe(family);
  enabled = false;
  expect(toolRendererFor(name)).toBe(fallback);
  enabled = true;
  registerToolRenderer({ match: name, body: DummyBody });
  expect(toolRendererFor(name).body).toBe(DummyBody);
});

test("registerToolRenderer with a predicate match resolves for any matching tool name (job_* family)", () => {
  registerToolRenderer({ match: (name) => name.startsWith("tt_job_"), summary: (i) => `job:${i.toolName}` });
  expect(toolRendererFor("tt_job_read_output").summary(item({ toolName: "tt_job_read_output" }))).toBe(
    "job:tt_job_read_output",
  );
  expect(toolRendererFor("tt_job_list").summary(item({ toolName: "tt_job_list" }))).toBe("job:tt_job_list");
});

test("a predicate that does not match falls through to the default descriptor", () => {
  registerToolRenderer({ match: (name) => name.startsWith("tt_neverseen_"), summary: () => "should not resolve" });
  expect(toolRendererFor("tt_completely_different").body).not.toBe(RawToolOutput);
  expect(toolRendererFor("tt_completely_different").body).toBeTypeOf("function");
});

// Every unregistered tool - which includes every MCP tool - wears the generic
// tool glyph rather than rendering icon-less (Jesse's ask: "for mcps a
// generic tool icon").
test("the default descriptor's icon is the generic wrench", () => {
  expect(toolRendererFor("tt_mcp_server__some_tool").icon).toBe("wrench");
});

test("an exact match wins over a predicate that would also match, registered exact-first", () => {
  registerToolRenderer({ match: "tt_precedence_a", summary: () => "exact wins" });
  registerToolRenderer({ match: (name) => name.startsWith("tt_precedence_"), summary: () => "predicate" });
  expect(toolRendererFor("tt_precedence_a").summary(item())).toBe("exact wins");
});

test("an exact match wins over a predicate that would also match, registered predicate-first", () => {
  registerToolRenderer({ match: (name) => name.startsWith("tt_precedence2_"), summary: () => "predicate" });
  registerToolRenderer({ match: "tt_precedence2_a", summary: () => "exact wins" });
  expect(toolRendererFor("tt_precedence2_a").summary(item())).toBe("exact wins");
});

test("autoExpand is optional - a descriptor without one has it undefined, not a crashing default", () => {
  registerToolRenderer({ match: "tt_no_autoexpand", summary: () => "s" });
  expect(toolRendererFor("tt_no_autoexpand").autoExpand).toBeUndefined();
});

test("autoExpand, when provided, is reachable off the resolved descriptor", () => {
  registerToolRenderer({ match: "tt_autoexpand", summary: () => "s", autoExpand: (i) => i.status === "failed" });
  const d = toolRendererFor("tt_autoexpand");
  expect(d.autoExpand?.(item({ status: "failed" }))).toBe(true);
  expect(d.autoExpand?.(item({ status: "completed" }))).toBe(false);
});

test("body is optional on a registered descriptor (no expand affordance) - only the default guarantees one", () => {
  registerToolRenderer({ match: "tt_no_body", summary: () => "s" });
  expect(toolRendererFor("tt_no_body").body).toBeUndefined();
});

// summary is optional the way body is: a descriptor that wants exactly the
// default row words omits it and inherits DEFAULT_DESCRIPTOR's own, rather than
// copying the lambda and drifting from it. "Wants the default" becomes
// expressible, and the default's plumbing (e.g. ctx threading) lives in one
// place. The test proves the inheritance and the rendering, never the copy: a
// wording change in the shared default cannot fail it.
test("a descriptor that omits summary inherits the DEFAULT descriptor's own summary", () => {
  registerToolRenderer({ match: "tt_omits_summary", icon: "file" });
  const omitted = toolRendererFor("tt_omits_summary");
  const fallback = toolRendererFor("tt_never_registered");
  const call = item({ toolName: "tt_omits_summary" });
  // Inherited by reference, so it renders the default's own words...
  expect(omitted.summary).toBe(fallback.summary);
  expect(omitted.summary(call)).toBe(fallback.summary(call));
  // ...while the fields the descriptor did supply survive registration.
  expect(omitted.icon).toBe("file");
});

// A descriptor that supplies its own summary keeps it - the default fills an
// omission, it never clobbers a real summary.
test("a descriptor that supplies its own summary keeps it", () => {
  registerToolRenderer({ match: "tt_keeps_summary", summary: () => "chose these words" });
  expect(toolRendererFor("tt_keeps_summary").summary(item({ toolName: "tt_keeps_summary" }))).toBe("chose these words");
});
