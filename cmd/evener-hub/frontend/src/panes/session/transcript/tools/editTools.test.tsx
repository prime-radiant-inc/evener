import type { ItemModel } from "@evener/appwire-client";
import { toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import rawDiffStyles from "../../../../widgets/diffblock/diffblock.module.css";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { clipCodePoints } from "../clipCodePoints";
import { toolRendererFor } from "../toolRenderers";
import "./editTools";

const diffStyles = {
  line: requireClass(rawDiffStyles.line, "diffblock.module.css", "line"),
  content: requireClass(rawDiffStyles.content, "diffblock.module.css", "content"),
  header: requireClass(rawDiffStyles.header, "diffblock.module.css", "header"),
  add: requireClass(rawDiffStyles.add, "diffblock.module.css", "add"),
  del: requireClass(rawDiffStyles.del, "diffblock.module.css", "del"),
  meta: requireClass(rawDiffStyles.meta, "diffblock.module.css", "meta"),
};

function diffLines(container: HTMLElement): Element[] {
  return Array.from(container.querySelectorAll(`.${diffStyles.line}`));
}

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

// --- edit_file --------------------------------------------------------
// Ground truth: agent/execenv/local.go's EditFile returns a plain
// confirmation string ("edited <path>: N replacement(s)"), not a diff - so
// the diff shown here is SYNTHESIZED from the old_string/new_string INPUT
// args, exactly as the legacy editDiffText did (it never trusted raw
// output for this either).

test("edit_file: summary shows the target and a +added/-removed line stat", () => {
  const d = toolRendererFor("edit_file");
  const args = JSON.stringify({ file_path: "a.ts", old_string: "one\ntwo", new_string: "uno" });
  expect(d.summary(item({ toolName: "edit_file", argumentsJSON: args }))).toBe("Edited a.ts · +1 -2");
});

test("edit_file: an edit with identical line counts still reports both sides", () => {
  const d = toolRendererFor("edit_file");
  const args = JSON.stringify({ file_path: "a.ts", old_string: "x", new_string: "y" });
  expect(d.summary(item({ toolName: "edit_file", argumentsJSON: args }))).toBe("Edited a.ts · +1 -1");
});

test.each([
  { newString: "", counts: [] },
  { newString: "\n", counts: ["+1", "-0"] },
])("edit_file: summary distinguishes inserting empty text from a blank line ($counts)", ({ newString, counts }) => {
  const d = toolRendererFor("edit_file");
  const args = JSON.stringify({ file_path: "a.ts", old_string: "", new_string: newString });
  const summary = d.summary(item({ toolName: "edit_file", argumentsJSON: args }));
  expect(summary.match(/[+-]\d+/g) ?? []).toEqual(counts);
});

test("edit_file: body renders a synthesized unified-style diff via DiffBlock", () => {
  const d = toolRendererFor("edit_file");
  const Body = d.body!;
  const args = JSON.stringify({ file_path: "a.ts", old_string: "old line", new_string: "new line" });
  const { container, rerender } = render(
    <Body item={item({ toolName: "edit_file", argumentsJSON: args })} live={false} />,
  );
  expect(screen.getByText("old line")).toBeTruthy();
  expect(screen.getByText("new line")).toBeTruthy();

  const newlineOnly = JSON.stringify({ file_path: "a.ts", edits: [{ old_string: "line", new_string: "line\n" }] });
  rerender(<Body item={item({ toolName: "edit_file", argumentsJSON: newlineOnly })} live={false} />);
  const rows = diffLines(container).slice(2);
  expect(rows).toHaveLength(3);
  expect(rows[0]?.classList.contains(diffStyles.del)).toBe(true);
  expect(rows[1]?.classList.contains(diffStyles.meta)).toBe(true);
  expect(rows[2]?.classList.contains(diffStyles.add)).toBe(true);
});

test("edit_file never auto-expands (no autoExpand on this descriptor)", () => {
  const d = toolRendererFor("edit_file");
  expect(d.autoExpand).toBeUndefined();
});

test("edit_file: old_string/new_string read straight from a settled item's own argumentsJSON (the model preserves it through item/completed - see R2)", () => {
  const d = toolRendererFor("edit_file");
  const args = JSON.stringify({ file_path: "a.ts", old_string: "one\ntwo", new_string: "uno" });
  const settled = item({ toolName: "edit_file", argumentsJSON: args, output: "edited a.ts: 1 replacement" });
  expect(d.summary(settled)).toBe("Edited a.ts · +1 -2");
});

test("edit_file: body renders multi-edit edits[] with all hunks and @@ edit N @@ headers", () => {
  const d = toolRendererFor("edit_file");
  const Body = d.body!;
  const args = JSON.stringify({
    file_path: "a.ts",
    edits: [
      { old_string: "first old", new_string: "first new" },
      { old_string: "second old", new_string: "second new" },
    ],
  });
  render(<Body item={item({ toolName: "edit_file", argumentsJSON: args })} live={false} />);
  expect(screen.getByText("@@ edit 1 @@")).toBeTruthy();
  expect(screen.getByText("@@ edit 2 @@")).toBeTruthy();
  expect(screen.getByText("first old")).toBeTruthy();
  expect(screen.getByText("first new")).toBeTruthy();
  expect(screen.getByText("second old")).toBeTruthy();
  expect(screen.getByText("second new")).toBeTruthy();
});

test("edit_file: malformed edit_file renders null", () => {
  const d = toolRendererFor("edit_file");
  const Body = d.body!;
  for (const malformed of [
    { file_path: "a.ts" },
    { file_path: "a.ts", edits: [] },
    { file_path: "a.ts", edits: "not-json" },
    { file_path: "a.ts", edits: [{ old_str: "a", new_str: "b" }] },
  ]) {
    const { container, unmount } = render(
      <Body item={item({ toolName: "edit_file", argumentsJSON: JSON.stringify(malformed) })} live={false} />,
    );
    expect(container.firstChild).toBeNull();
    unmount();
  }
});

test("edit_file: removing a Markdown --- line renders with del class in flat single-edit and multi-edit diffs", () => {
  const d = toolRendererFor("edit_file");
  const Body = d.body!;

  const flatArgs = JSON.stringify({ file_path: "doc.md", old_string: "--", new_string: "++" });
  const flat = render(<Body item={item({ toolName: "edit_file", argumentsJSON: flatArgs })} live={false} />);
  const flatLines = diffLines(flat.container);
  expect(flatLines).toHaveLength(4);
  expect(flatLines[0]!.classList.contains(diffStyles.header)).toBe(true);
  expect(flatLines[1]!.classList.contains(diffStyles.header)).toBe(true);
  expect(flatLines[2]!.classList.contains(diffStyles.del)).toBe(true);
  expect(flatLines[2]!.querySelector(`.${diffStyles.content}`)?.textContent).toBe("--");
  expect(flatLines[3]!.classList.contains(diffStyles.add)).toBe(true);
  expect(flatLines[3]!.querySelector(`.${diffStyles.content}`)?.textContent).toBe("++");
  flat.unmount();

  const batchArgs = JSON.stringify({
    file_path: "doc.md",
    edits: [
      { old_string: "--", new_string: "kept" },
      { old_string: "old", new_string: "++" },
    ],
  });
  const batch = render(<Body item={item({ toolName: "edit_file", argumentsJSON: batchArgs })} live={false} />);
  const batchLines = diffLines(batch.container);
  expect(batchLines).toHaveLength(8);
  expect(batchLines[0]!.classList.contains(diffStyles.header)).toBe(true);
  expect(batchLines[1]!.classList.contains(diffStyles.header)).toBe(true);
  expect(batchLines[2]!.classList.contains(diffStyles.header)).toBe(true);
  expect(batchLines[3]!.classList.contains(diffStyles.del)).toBe(true);
  expect(batchLines[3]!.querySelector(`.${diffStyles.content}`)?.textContent).toBe("--");
  expect(batchLines[5]!.classList.contains(diffStyles.header)).toBe(true);
  expect(batchLines[7]!.classList.contains(diffStyles.add)).toBe(true);
  expect(batchLines[7]!.querySelector(`.${diffStyles.content}`)?.textContent).toBe("++");
});

// --- write_file -------------------------------------------------------
// Ground truth: agent/execenv/local.go's WriteFile returns a plain
// confirmation string ("wrote N bytes to path"), never a diff (there's no
// previous-content signal anywhere on the wire to synthesize one from) -
// this is a deliberate parity DEVIATION from the legacy diffRenderer, which
// assumed the raw tool output itself was already diff text; that
// assumption no longer holds against the current tool implementation.

test("write_file: summary names the target file, no fabricated diff stat", () => {
  const d = toolRendererFor("write_file");
  const args = JSON.stringify({ file_path: "new.ts" });
  expect(d.summary(item({ toolName: "write_file", argumentsJSON: args }))).toBe("Wrote new.ts");
});

test("write_file: falls back to `path` when `file_path` is absent", () => {
  const d = toolRendererFor("write_file");
  const args = JSON.stringify({ path: "new.ts" });
  expect(d.summary(item({ toolName: "write_file", argumentsJSON: args }))).toBe("Wrote new.ts");
});

test("write_file: body shows the tool's own confirmation output verbatim", () => {
  const d = toolRendererFor("write_file");
  const Body = d.body!;
  render(<Body item={item({ toolName: "write_file", output: "wrote 128 bytes to new.ts" })} live={false} />);
  expect(screen.getByText("wrote 128 bytes to new.ts")).toBeTruthy();
});

test("write_file: the recorded call's body shows the submitted source literally alongside its recorded result", () => {
  const Body = toolRendererFor("write_file").body!;
  const step = toolWireStep("call_write_file");
  const recorded = JSON.parse(step.argumentsJSON ?? "{}") as { content?: string };
  const recordedResult =
    "[WARNING: Writing to file that has not been read in this session. Consider reading first.]\n" +
    "wrote 14 bytes to agent/tree_order.go";
  const { container } = render(<Body item={{ ...step, output: recordedResult }} live={false} />);

  expect(recorded.content).toBeDefined();
  expect(container.querySelectorAll("pre code")).toHaveLength(1);
  expect(container.querySelector("pre code")?.textContent).toBe(recorded.content);
  expect(container.textContent?.split(recordedResult)).toHaveLength(2);
});

test("write_file: a successful empty write is marked empty, distinct from a missing legacy source", () => {
  const Body = toolRendererFor("write_file").body!;
  const emptyResult =
    "[WARNING: Writing to file that has not been read in this session. Consider reading first.]\n" +
    "wrote 0 bytes to empty.txt";
  const empty = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "empty.txt", content: "" }),
        output: emptyResult,
        status: "completed",
      })}
      live={false}
    />,
  );
  expect(empty.container.querySelector("[data-empty-source]")).toBeTruthy();
  expect(empty.container.querySelector("pre")).toBeNull();
  expect(empty.container.textContent?.split(emptyResult)).toHaveLength(2);
  empty.unmount();

  const legacy = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "empty.txt" }),
        output: "wrote 0 bytes to empty.txt",
        status: "completed",
      })}
      live={false}
    />,
  );
  expect(legacy.container.querySelector("[data-empty-source]")).toBeNull();
  expect(legacy.container.querySelector("pre")).toBeNull();
  expect(legacy.container.textContent).toBe("wrote 0 bytes to empty.txt");
});

test("write_file: source past the inline budget is clipped visibly without splitting a code point", () => {
  const Body = toolRendererFor("write_file").body!;
  const content = "x".repeat(8_001);
  const { container, unmount } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "long.txt", content }),
        output: "wrote 8001 bytes to long.txt",
        status: "completed",
      })}
      live={false}
    />,
  );

  expect(container.querySelector("pre code")?.textContent).toBe(`${"x".repeat(8_000)}…`);
  unmount();

  const boundary = `${"a".repeat(7_999)}🦊z`;
  const { container: boundaryContainer } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "long.txt", content: boundary }),
        output: "wrote 8001 code points to long.txt",
        status: "completed",
      })}
      live={false}
    />,
  );

  expect(boundaryContainer.querySelector("pre code")?.textContent).toBe(`${"a".repeat(7_999)}🦊…`);
});

test("write_file: an all-astral source is shown whole at the budget and clipped one code point past it", () => {
  const Body = toolRendererFor("write_file").body!;
  const renderSource = (content: string) =>
    render(
      <Body
        item={item({
          toolName: "write_file",
          argumentsJSON: JSON.stringify({ file_path: "long.txt", content }),
          output: "wrote long.txt",
          status: "completed",
        })}
        live={false}
      />,
    );

  // 8,000 code points occupy exactly 16,000 UTF-16 units: the largest prefix
  // that is still at the budget, so it must come back verbatim.
  const atBudget = "😀".repeat(8_000);
  const exact = renderSource(atBudget);
  expect(exact.container.querySelector("pre code")?.textContent).toBe(atBudget);
  exact.unmount();

  const overBudget = renderSource("😀".repeat(8_001));
  expect(overBudget.container.querySelector("pre code")?.textContent).toBe(`${"😀".repeat(8_000)}…`);
});

test("write_file: mixed and unpaired Unicode previews as the full clip does, and Copy keeps every code unit", async () => {
  const Body = toolRendererFor("write_file").body!;
  // A lone high surrogate before the cutoff and an astral character straddling
  // it: the bounded preview must match clipping the whole source.
  const content = `${"🦊".repeat(3_999)}\uD83E${"🦊".repeat(4_001)}${"b".repeat(500)}`;
  // user-event installs the clipboard stub; spy on that rather than a mock of
  // our own (see CodeBlock's own copy test).
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const { container } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "mixed.txt", content }),
        output: "wrote mixed.txt",
        status: "completed",
      })}
      live={false}
    />,
  );

  expect(container.querySelector("pre code")?.textContent).toBe(clipCodePoints(content, 8_000));
  await user.click(screen.getByRole("button", { name: "Copy source" }));
  expect(writeText).toHaveBeenCalledExactlyOnceWith(content);
});

test("write_file: a long multiline source shows its first and last lines without a second reveal", () => {
  const Body = toolRendererFor("write_file").body!;
  const content = Array.from({ length: 101 }, (_, i) => `line ${i + 1}`).join("\n");
  const { container } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "long.ts", content }),
        output: "wrote 101 lines to long.ts",
        status: "completed",
      })}
      live={false}
    />,
  );

  const text = container.querySelector("pre code")?.textContent ?? "";
  expect(text.startsWith("line 1\n")).toBe(true);
  expect(text.endsWith("\nline 101")).toBe(true);
});

test.each<{ name: string; live: boolean; overrides: Partial<ItemModel> }>([
  {
    name: "a failed write shows no source",
    live: false,
    overrides: {
      argumentsJSON: JSON.stringify({ file_path: "secret.ts", content: "secret source" }),
      error: "permission denied",
      status: "failed",
    },
  },
  {
    name: "an interrupted write shows no source",
    live: false,
    overrides: {
      argumentsJSON: JSON.stringify({ file_path: "new.ts", content: "const ready = true;\n" }),
      output: "write interrupted",
      status: "interrupted",
    },
  },
  {
    name: "an inProgress write without live context shows no source",
    live: false,
    overrides: {
      argumentsJSON: JSON.stringify({ file_path: "new.ts", content: "const ready = true;\n" }),
      status: "inProgress",
    },
  },
  {
    name: "a pending live write shows no source",
    live: true,
    overrides: {
      argumentsJSON: JSON.stringify({ file_path: "new.ts", content: "const ready = true;\n" }),
      status: "inProgress",
    },
  },
])("write_file: $name", ({ live, overrides }) => {
  const Body = toolRendererFor("write_file").body!;
  const { container } = render(<Body item={item({ toolName: "write_file", ...overrides })} live={live} />);
  expect(container.querySelector("pre")).toBeNull();
  expect(container.querySelector("[data-empty-source]")).toBeNull();
});

test("write_file: a failed write does not present its input as saved source", () => {
  const Body = toolRendererFor("write_file").body!;
  const { container } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "secret.ts", content: "secret source" }),
        error: "permission denied",
        status: "failed",
      })}
      live={false}
    />,
  );

  expect(container.querySelector("pre")).toBeNull();
  expect(container.querySelector("[data-empty-source]")).toBeNull();
});

test("write_file: an interrupted write does not present its input as saved source", () => {
  const Body = toolRendererFor("write_file").body!;
  const { container } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "new.ts", content: "const ready = true;\n" }),
        output: "write interrupted",
        status: "interrupted",
      })}
      live={false}
    />,
  );

  expect(container.querySelector("pre")).toBeNull();
  expect(container.querySelector("[data-empty-source]")).toBeNull();
});

test("write_file: an inProgress write seen without live context still shows no source", () => {
  const Body = toolRendererFor("write_file").body!;
  const { container } = render(
    <Body
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "new.ts", content: "const ready = true;\n" }),
        status: "inProgress",
      })}
      live={false}
    />,
  );

  expect(container.querySelector("pre")).toBeNull();
  expect(container.querySelector("[data-empty-source]")).toBeNull();
});

test("write_file: a pending call shows no source preview until it settles", () => {
  const Body = toolRendererFor("write_file").body!;
  const pending = item({
    toolName: "write_file",
    argumentsJSON: JSON.stringify({ file_path: "new.ts", content: "const ready = true;\n" }),
    status: "inProgress",
  });
  const view = render(<Body item={pending} live={true} />);
  expect(view.container.querySelector("pre")).toBeNull();

  view.rerender(<Body item={{ ...pending, status: "completed", output: "wrote 19 bytes to new.ts" }} live={false} />);
  expect(view.container.querySelector("pre code")?.textContent).toBe("const ready = true;\n");
});

// --- apply_patch ------------------------------------------------------

test("apply_patch: summary lists the touched files from the v4a patch envelope", () => {
  const d = toolRendererFor("apply_patch");
  const patch = [
    "*** Begin Patch",
    "*** Update File: a.ts",
    "@@",
    "-old",
    "+new",
    "*** Delete File: b.ts",
    "*** End Patch",
  ].join("\n");
  expect(d.summary(item({ toolName: "apply_patch", argumentsJSON: JSON.stringify({ patch }) }))).toBe(
    "Patched a.ts, b.ts · +1 -1",
  );
});

test("apply_patch: preserves first-seen file order and de-duplicates repeats", () => {
  const d = toolRendererFor("apply_patch");
  const patch = [
    "*** Begin Patch",
    "*** Update File: a.ts",
    "@@",
    "+x",
    "*** Update File: a.ts",
    "@@",
    "+y",
    "*** End Patch",
  ].join("\n");
  const summary = d.summary(item({ toolName: "apply_patch", argumentsJSON: JSON.stringify({ patch }) }));
  expect(summary.startsWith("Patched a.ts ·")).toBe(true);
});

test("apply_patch: body renders the raw v4a patch text through DiffBlock", () => {
  const d = toolRendererFor("apply_patch");
  const Body = d.body!;
  const patch = ["*** Begin Patch", "*** Update File: a.ts", "@@", "-old line", "+new line", "*** End Patch"].join(
    "\n",
  );
  render(<Body item={item({ toolName: "apply_patch", argumentsJSON: JSON.stringify({ patch }) })} live={false} />);
  expect(screen.getByText("old line")).toBeTruthy();
  expect(screen.getByText("new line")).toBeTruthy();
});
