import type { ItemModel } from "@evener/appwire-client";
import { makeTranscriptDisplayConfig, toolStepSummary } from "@evener/appwire-client";
import { toolWireCwd, toolWireStep } from "@evener/appwire-client/testing/toolWireFixtures";
import { fireEvent, render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { createTranscriptRenderContext, TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { ToolRow } from "../ToolRow";
import { toolRendererFor } from "../toolRenderers";
import "./index";

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

test("urls_add and urls_remove register through the production barrel with the shared words, a link glyph and consequential folding", () => {
  const add = toolRendererFor("urls_add");
  const remove = toolRendererFor("urls_remove");
  const addStep = toolWireStep("call_urls_add");
  const removeStep = toolWireStep("call_urls_remove");

  expect(add.match).toBe("urls_add");
  expect(remove.match).toBe("urls_remove");
  expect(add.icon).toBe("link");
  expect(remove.icon).toBe("link");
  expect(add.fold).toBe("consequential");
  expect(remove.fold).toBe("consequential");
  // The row keeps the shared housekeeping words the phone and run lines use.
  expect(add.summary(addStep)).toBe(toolStepSummary(addStep));
  expect(remove.summary(removeStep)).toBe(toolStepSummary(removeStep));
});

test("a labelled link renders its visible destination as an external anchor, never a label alone", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  render(<Body item={toolWireStep("call_urls_add")} live={false} sessionRef="ref_a" cwd={toolWireCwd()} />);

  const link = screen.getByRole("link", { name: "https://example.com/ci/42" });
  expect(link.getAttribute("href")).toBe("https://example.com/ci/42");
  expect(link.getAttribute("target")).toBe("_blank");
  expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  expect(screen.getByText("CI run")).toBeTruthy();
  expect(screen.getByText(/url_fixture_1/)).toBeTruthy();
});

test("a live add renders the link from its arguments before the settled entry exists", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  render(
    <Body
      item={item({
        toolName: "urls_add",
        argumentsJSON: JSON.stringify({ url: "https://example.com/notes-spec", label: "spec" }),
      })}
      live={true}
    />,
  );

  expect(screen.getByRole("link", { name: "https://example.com/notes-spec" }).getAttribute("href")).toBe(
    "https://example.com/notes-spec",
  );
  expect(screen.getByText("spec")).toBeTruthy();
});

test("a file link keeps its visible path and offers the in-app open-beside control", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  resetWorkspaceStoreForTests();
  const sourcePaneId = workspaceStore.getState().openPane("transcript", { ref: "ref_a" });
  const context = createTranscriptRenderContext({
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    sourcePaneId,
  });
  render(
    <TranscriptRenderProvider value={context}>
      <Body
        item={item({
          toolName: "urls_add",
          argumentsJSON: JSON.stringify({ url: "file:///home/proj/docs/x.md" }),
        })}
        live={false}
        sessionRef="ref_a"
        cwd="/home/proj"
      />
    </TranscriptRenderProvider>,
  );

  expect(screen.getByText("file:///home/proj/docs/x.md")).toBeTruthy();
  expect(screen.queryByRole("link", { name: "file:///home/proj/docs/x.md" })).toBe(null);
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!document) throw new Error("the open-beside control did not open a document pane");
  expect(document.params).toEqual({ session: "ref_a", path: "docs/x.md", kind: "file" });
  expect(documentPaneState(document)?.origin?.id).toBe(sourcePaneId);
});

test("a file link outside the session cwd, or without a session, offers no open-beside action", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  const context = createTranscriptRenderContext({
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    sourcePaneId: "pane_a",
  });
  const { rerender } = render(
    <TranscriptRenderProvider value={context}>
      <Body
        item={item({
          toolName: "urls_add",
          argumentsJSON: JSON.stringify({ url: "file:///home/elsewhere/x.md" }),
        })}
        live={false}
        sessionRef="ref_a"
        cwd="/home/proj"
      />
    </TranscriptRenderProvider>,
  );
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);

  rerender(
    <TranscriptRenderProvider value={context}>
      <Body
        item={item({
          toolName: "urls_add",
          argumentsJSON: JSON.stringify({ url: "file:///home/proj/docs/x.md" }),
        })}
        live={false}
        cwd="/home/proj"
      />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByText("file:///home/proj/docs/x.md")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

test.each([
  { root: "artifacts", dir: "/state/p/sessions/s1/artifacts", path: "reports/audit.md" },
  { root: "scratch", dir: "/tmp/evener-scratch-s1/s1", path: "notes/report.md" },
] as const)(
  "a file link inside the session's $root root offers the in-app open-beside control",
  ({ root, dir, path }) => {
    const Body = toolRendererFor("urls_add").body;
    if (Body === undefined) throw new Error("urls_add has no body");
    resetWorkspaceStoreForTests();
    const sourcePaneId = workspaceStore.getState().openPane("transcript", { ref: "ref_a" });
    const context = createTranscriptRenderContext({
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
      sourcePaneId,
    });
    const artifactsDir = root === "artifacts" ? dir : undefined;
    const scratchDir = root === "scratch" ? dir : undefined;
    const target = `${dir}/${path}`;
    render(
      <TranscriptRenderProvider value={context}>
        <Body
          item={item({
            toolName: "urls_add",
            argumentsJSON: JSON.stringify({ url: `file://${target}` }),
          })}
          live={false}
          sessionRef="ref_a"
          cwd="/home/proj"
          artifactsDir={artifactsDir}
          scratchDir={scratchDir}
        />
      </TranscriptRenderProvider>,
    );

    expect(screen.queryByRole("link", { name: `file://${target}` })).toBe(null);
    fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
    const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
    if (!document) throw new Error("the open-beside control did not open a document pane");
    expect(document.params).toMatchObject({
      session: "ref_a",
      path,
      root,
      ...(root === "artifacts" ? { artifactTarget: target } : { scratchTarget: target }),
      kind: "file",
    });
    expect(documentPaneState(document)?.reference).toMatchObject({ root, readTarget: target });
  },
);

test("an unlabelled add links the URL its own summary names", () => {
  const namedURL = "https://example.com/ci/42";
  const descriptor = toolRendererFor("urls_add");
  const step = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: namedURL }),
  });
  render(
    <ToolRow
      summary={descriptor.summary(step)}
      summaryLink={descriptor.summaryLink?.(step)}
      failed={false}
      expandable={false}
      expanded={false}
    />,
  );
  expect(screen.getByRole("link", { name: namedURL }).getAttribute("href")).toBe(namedURL);
});

test("a labelled add's summary names the label, so the collapsed row leaves the URL to the body", () => {
  const descriptor = toolRendererFor("urls_add");
  const step = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: "https://example.com/ci/42", label: "CI run" }),
  });
  const summary = descriptor.summary(step);
  render(
    <ToolRow
      summary={summary}
      summaryLink={descriptor.summaryLink?.(step)}
      failed={false}
      expandable={false}
      expanded={false}
    />,
  );
  expect(screen.queryByRole("link")).toBe(null);
  expect(summary).toContain("CI run");
});

test("urls_remove renders the removed entry id and the tool's own result", () => {
  const Body = toolRendererFor("urls_remove").body;
  if (Body === undefined) throw new Error("urls_remove has no body");
  render(<Body item={toolWireStep("call_urls_remove")} live={false} />);

  expect(screen.getByText(/url_fixture_1/)).toBeTruthy();
  expect(screen.getByText("URL removed.")).toBeTruthy();
});

test("a malformed add with no URL keeps the generic arguments and output evidence", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  render(
    <Body
      item={item({
        toolName: "urls_add",
        argumentsJSON: JSON.stringify({ label: "orphan" }),
        output: "urls/add: url is required",
      })}
      live={false}
    />,
  );

  expect(screen.getByText(/urls\/add: url is required/)).toBeTruthy();
  expect(screen.getByText(/orphan/)).toBeTruthy();
});

test("the descriptor's summaryLink names only web URLs", () => {
  const add = toolRendererFor("urls_add");
  expect(
    add.summaryLink?.(
      item({ toolName: "urls_add", argumentsJSON: JSON.stringify({ url: "https://example.com/ci/42" }) }),
    ),
  ).toBe("https://example.com/ci/42");
  expect(
    add.summaryLink?.(item({ toolName: "urls_add", argumentsJSON: JSON.stringify({ url: "file:///home/proj/a.md" }) })),
  ).toBeUndefined();
});

test("Find is told about every field the add body paints", () => {
  const texts = toolRendererFor("urls_add").bodyTexts?.(toolWireStep("call_urls_add")) ?? [];
  expect(texts).toContain("https://example.com/ci/42");
  expect(texts).toContain("CI run");
  expect(texts.join("\n")).toContain("url_fixture_1");
});

test("Find is told about the removed id and the tool's own result", () => {
  const texts = toolRendererFor("urls_remove").bodyTexts?.(toolWireStep("call_urls_remove")) ?? [];
  expect(texts.join("\n")).toContain("url_fixture_1");
  expect(texts).toContain("URL removed.");
});

test("a malformed add tells Find about the generic arguments and output it falls back to", () => {
  const texts =
    toolRendererFor("urls_add").bodyTexts?.(
      item({
        toolName: "urls_add",
        argumentsJSON: JSON.stringify({ label: "orphan" }),
        output: "urls/add: url is required",
      }),
    ) ?? [];
  expect(texts.join("\n")).toContain("orphan");
  expect(texts.join("\n")).toContain("urls/add: url is required");
});

test("a rejected add falls back to the generic body, with no anchor or file action", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  const rejected = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: "file:///repo/README.md#setup" }),
    error: "urls/add: file URLs may not carry a fragment",
    output: "urls/add: file URLs may not carry a fragment",
  });
  render(<Body item={rejected} live={false} sessionRef="ref_a" cwd="/repo" />);

  expect(screen.getByText(/may not carry a fragment/)).toBeTruthy();
  expect(screen.queryByRole("link")).toBe(null);
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

test("a rejected add's summary leaves the rejected URL unlinked", () => {
  const add = toolRendererFor("urls_add");
  const rejected = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: "https://example.com/ci/42" }),
    error: "urls/add: rejected",
  });
  expect(add.summaryLink?.(rejected)).toBeUndefined();
});

test("the generic Find path names argument values, never field names", () => {
  const texts =
    toolRendererFor("urls_add").bodyTexts?.(
      item({
        toolName: "urls_add",
        argumentsJSON: JSON.stringify({ label: "orphan" }),
        output: "urls/add: url is required",
      }),
    ) ?? [];
  const joined = texts.join("\n");
  expect(joined).toContain("orphan");
  expect(joined).toContain("urls/add: url is required");
  expect(joined).not.toMatch(/label/);
});

test("a repeated add paints the registry's repetition diagnostic and leaves the routine confirmation out", () => {
  const Body = toolRendererFor("urls_add").body;
  if (Body === undefined) throw new Error("urls_add has no body");
  const diagnostic = "urls/add: this link is already in the session's list";
  const repeated = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: "https://example.com/ci/42" }),
    output: `URL added: Link: https://example.com/ci/42\n\n${diagnostic}`,
  });
  render(<Body item={repeated} live={false} />);

  expect(screen.getByText(diagnostic)).toBeTruthy();
  expect(screen.queryByText(/^URL added:/)).toBe(null);
});

test("Find lands on a repeated add's diagnostic", () => {
  const diagnostic = "urls/add: this link is already in the session's list";
  const texts =
    toolRendererFor("urls_add").bodyTexts?.(
      item({
        toolName: "urls_add",
        argumentsJSON: JSON.stringify({ url: "https://example.com/ci/42" }),
        output: `URL added: Link: https://example.com/ci/42\n\n${diagnostic}`,
      }),
    ) ?? [];
  expect(texts).toContain(diagnostic);
});

test("an unlabelled add whose stored URL dropped a fragment leaves the summary's longer URL unlinked", () => {
  const add = toolRendererFor("urls_add");
  const step = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: "https://example.com/guide#setup" }),
    raw: { id: "url_1", url: "https://example.com/guide" },
  });
  expect(add.summaryLink?.(step)).toBeUndefined();

  const Body = add.body;
  if (Body === undefined) throw new Error("urls_add has no body");
  render(<Body item={step} live={false} />);
  expect(screen.getByRole("link", { name: "https://example.com/guide" }).getAttribute("href")).toBe(
    "https://example.com/guide",
  );
});

test("an unlabelled add links the summary only when the stored URL is exactly the one it names", () => {
  const step = item({
    toolName: "urls_add",
    argumentsJSON: JSON.stringify({ url: "https://example.com/ci/42" }),
    raw: { id: "url_1", url: "https://example.com/ci/42" },
  });
  expect(toolRendererFor("urls_add").summaryLink?.(step)).toBe("https://example.com/ci/42");
});

test("a string intent is consumed by the Intent field while a wrong-typed one stays leftover evidence", () => {
  const textsFor = (args: Record<string, unknown>) =>
    toolRendererFor("urls_add").bodyTexts?.(item({ toolName: "urls_add", argumentsJSON: JSON.stringify(args) })) ?? [];

  const shown = textsFor({ url: "https://example.com/ci/42", intent: "Recording the CI run." });
  expect(shown).toContain("Recording the CI run.");
  expect(shown.filter((text) => text.includes('"intent"'))).toEqual([]);

  const wrongTyped = textsFor({ url: "https://example.com/ci/42", intent: 7 });
  expect(wrongTyped.some((text) => text.includes('"intent": 7'))).toBe(true);
});
