// Find against the real transcript renderers: a tool call's words can sit
// behind a folded run, its own body disclosure, or a body that clips or folds
// its output away. These tests mount the actual rows and prove every counted
// match lands with its words on screen - the invariant #6336 keeps.
import {
  type ItemModel,
  makeTranscriptDisplayConfig,
  projectThread,
  type ThreadModel,
  type TranscriptDisplayConfigV1,
  type TurnModel,
} from "@evener/appwire-client";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { useMemo, useRef } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import type { VirtualListHandle } from "../../../widgets";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { TranscriptBody, transcriptRowsForProjection } from "../transcript/TranscriptBody";
import { FindBar } from "./FindBar";
import { requestFindInSession, resetFindRequestsForTests } from "./findRequest";
import { resetFindRevealForTests } from "./findReveal";
import { useFindInSession } from "./useFindInSession";

const REF = "ref_a";
const SCOPE = "find-tool-calls";
const TOOLS = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });

class FakeHighlight {
  readonly ranges: Range[];
  constructor(...ranges: Range[]) {
    this.ranges = ranges;
  }
}

let registry: Map<string, FakeHighlight>;
const rangeRect = Object.getOwnPropertyDescriptor(Range.prototype, "getBoundingClientRect");
const painted = (name: string) => (registry.get(name)?.ranges ?? []).map((range) => range.toString());

// Whether the current hit's first range starts inside the element a test id
// names: where Find actually lands, as opposed to what it paints.
function landingIn(testId: string): boolean {
  const start = registry.get("evener-find-current")?.ranges[0]?.startContainer;
  const element = start?.nodeType === Node.ELEMENT_NODE ? (start as Element) : start?.parentElement;
  return element?.closest(`[data-testid="${testId}"]`) != null;
}

function turn(items: TurnModel["items"], status: TurnModel["status"] = "completed"): TurnModel {
  return { id: "t1", status, items };
}

function modelOf(turns: TurnModel[]): ThreadModel {
  return { ...makeTranscriptPreviewModel(), ref: REF, turns };
}

function call(id: string, fields: Partial<ItemModel>): TurnModel["items"][number] {
  return {
    id,
    turnId: "t1",
    type: "commandExecution",
    text: "",
    status: "completed",
    toolName: "shell",
    ...fields,
  } as TurnModel["items"][number];
}

// The three settled, uneventful calls TurnBlock folds into one run row.
function foldedRun(outputOf: string): TurnModel["items"] {
  return [
    call("c1", { argumentsJSON: '{"command":"echo one"}', output: "one" }),
    call("c2", { argumentsJSON: '{"command":"echo two"}', output: outputOf }),
    call("c3", { argumentsJSON: '{"command":"echo three"}', output: "three" }),
  ];
}

function Harness({ model, config }: { model: ThreadModel; config: TranscriptDisplayConfigV1 }) {
  const port = useRef<HTMLDivElement>(null);
  const list = useRef<VirtualListHandle>({
    scrollToIndex: () => {},
    getScrollElement: () => port.current,
    isLayoutCurrent: () => true,
    getVisibleRange: () => null,
  });
  const rows = useMemo(() => transcriptRowsForProjection(projectThread(model, config)), [model, config]);
  const find = useFindInSession({
    ref: REF,
    paneId: "pane_a",
    rows,
    listRef: list,
    ownerDocument: document,
    jumpToRow: () => {},
    holdPosition: () => {},
    releaseHold: () => {},
    markGesture: () => {},
    olderPageKey: null,
    olderLoading: false,
    olderError: null,
    olderPermanent: false,
    findOlder: () => {},
    cancelFindOlder: () => {},
    ownsKeyboard: () => true,
    itemLoaded: () => true,
    transcriptMounted: true,
    config,
    cwd: model.cwd,
    disclosureScope: SCOPE,
  });
  return (
    <>
      {find.view && <FindBar view={find.view} />}
      <div ref={port}>
        <TranscriptBody model={model} config={config} surface="preview" disclosureScope={SCOPE} sessionRef={REF} />
      </div>
    </>
  );
}

const bar = () => screen.getByTestId("find-bar");
const count = () => Number(bar().getAttribute("data-find-count"));
const callRow = (id: string) =>
  [...document.querySelectorAll<HTMLElement>("[data-item-id]")].find(
    (row) => row.getAttribute("data-item-id") === id,
  ) ?? null;

beforeEach(() => {
  registry = new Map();
  vi.stubGlobal("Highlight", FakeHighlight);
  vi.stubGlobal("CSS", { highlights: registry });
  Object.defineProperty(Range.prototype, "getBoundingClientRect", {
    configurable: true,
    value: function (this: Range) {
      return this.startContainer.parentElement?.getBoundingClientRect() ?? new DOMRect();
    },
  });
  resetDisclosureStoreForTests();
  resetFindRequestsForTests();
  resetFindRevealForTests();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  resetDisclosureStoreForTests();
  resetFindRevealForTests();
  if (rangeRect) Object.defineProperty(Range.prototype, "getBoundingClientRect", rangeRect);
  else Reflect.deleteProperty(Range.prototype, "getBoundingClientRect");
});

// A settled turn folds a run of quiet calls into one closed row. Words in one
// of those calls are behind two disclosures: the run and the call itself.
test("a match inside a folded tool run opens the run and the call and lands on its words", async () => {
  const model = modelOf([turn(foldedRun("the needle line"))]);
  render(<Harness model={model} config={TOOLS} />);

  const run = () => screen.getByTestId("tool-run") as HTMLDetailsElement;
  expect(run().open).toBe(false);

  act(() => requestFindInSession(REF, { query: "needle" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(run().open).toBe(true);
    const body = callRow("c2")?.querySelector('[data-testid="tool-call-body"]');
    expect(body?.textContent).toContain("needle");
    expect(painted("evener-find-current")).toContain("needle");
  });
});

// Coloured terminal output: the escape sequence falls inside the phrase, so a
// reader sees "FAIL here" and Find must read the same words.
test("coloured shell output is searched and landed on with its control codes interpreted", async () => {
  const model = modelOf([
    turn([call("c1", { argumentsJSON: '{"command":"make"}', output: "build \u001b[31mFAIL\u001b[0m here" })]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "FAIL here" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain("FAIL here");
    expect(painted("evener-find-current")).toContain("FAIL here");
  });
});

// A long read shows only its tail (the shared body's tail fold, then the code
// block's line fold). The match sits in the head, so the row shows an excerpt
// of the stretch that holds it rather than counting a match nobody can see.
test("a match a tool body folds away is revealed in the mounted row", async () => {
  const output = [
    "the needle line",
    ...Array.from({ length: 600 }, (_, index) => `line ${index} ${"x".repeat(24)}`),
  ].join("\n");
  const model = modelOf([
    turn([call("c1", { toolName: "read_file", argumentsJSON: '{"file_path":"a.log"}', output })]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needle line" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    const excerpt = callRow("c1")?.querySelector("[data-find-excerpt]");
    expect(excerpt?.textContent).toContain("needle line");
    expect(painted("evener-find-current")).toContain("needle line");
  });
});

// A tool with no descriptor of its own renders its arguments as JSON. Their
// string values are words on the page; the JSON's keys and punctuation are not.
test("a call's argument values are searched, its JSON syntax is not", async () => {
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "github: create_issue",
        argumentsJSON: JSON.stringify({ title: "Add needle support", labels: ["bug"] }),
        output: "created #1",
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needle support" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain("needle support");
    expect(painted("evener-find-current")).toContain("needle support");
  });

  // The field name and the braces are plumbing no row paints as words.
  act(() => requestFindInSession(REF, { query: "labels" }));
  await waitFor(() => expect(bar().getAttribute("data-find-status")).toBe("none"));
  expect(count()).toBe(0);
});

// A descriptor with its own body paints text the generic-arguments pass no
// longer sees: the whiteboard note lives in the result's producer state, and
// the body renders it instead of the argument JSON.
test("a whiteboard note's words are searched through the descriptor's body text", async () => {
  const note = "Fixing the importer.\nNow: the needle exporter.";
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "notes_agent_set",
        argumentsJSON: JSON.stringify({ note }),
        output: "Agent note recorded.\n\nYou have now made this same call 2 times in a row.",
        raw: { agentNote: note },
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  // The query spans the note's own line break: the opened body paints the
  // whole note, so Find lands on the note itself rather than on a duplicate
  // excerpt above it.
  act(() => requestFindInSession(REF, { query: "importer. Now: the needle" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain("needle exporter");
    expect(painted("evener-find-current").some((text) => text.includes("Now: the needle"))).toBe(true);
  });
  expect(callRow("c1")?.querySelector("[data-find-excerpt]")).toBeNull();
  expect(landingIn("whiteboard-note")).toBe(true);

  // The routine confirmation is hidden, but the repetition nudge the registry
  // appended after it is painted and searchable.
  act(() => requestFindInSession(REF, { query: "Agent note recorded." }));
  await waitFor(() => expect(bar().getAttribute("data-find-status")).toBe("none"));
  expect(count()).toBe(0);

  act(() => requestFindInSession(REF, { query: "2 times in a row" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() =>
    expect(painted("evener-find-current").some((text) => text.includes("2 times in a row"))).toBe(true),
  );
});

// A body without declared `bodyTexts` can clip what it mounts (a CSS line
// clamp), so the excerpt stays its fallback even when the mounted text holds
// the match.
test("a body without bodyTexts keeps the excerpt for its own words", async () => {
  const model = modelOf([turn([call("c1", { argumentsJSON: '{"command":"make"}', output: "the needle line" })])]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needle line" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain("needle line");
    expect(callRow("c1")?.querySelector("[data-find-excerpt]")?.textContent).toContain("needle line");
    expect(painted("evener-find-current")).toContain("needle line");
  });
});

test("a call's error text is searched and landed on once its body opens", async () => {
  const model = modelOf([
    turn([
      call("c1", {
        argumentsJSON: '{"command":"rm notes.txt"}',
        error: "needle not permitted",
        status: "failed",
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "not permitted" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain("not permitted");
    expect(painted("evener-find-current")).toContain("not permitted");
  });
});

// A descriptor that suppresses its row renders nothing at all, so its text is
// not text Find could ever land on.
test("a suppressed tool call is not counted, because it renders nothing", async () => {
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "task_list",
        argumentsJSON: '{"action":"view"}',
        output: "needle in the task list",
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needle" }));
  await waitFor(() => expect(bar().getAttribute("data-find-status")).toBe("none"));
  expect(count()).toBe(0);
  expect(callRow("c1")).toBeNull();
});

// A match on the call's own summary line needs only that line's disclosure:
// nothing is hidden in the body, so its excerpt must not appear.
test("a summary-line match opens only the summary and shows no excerpt", async () => {
  const model = modelOf([turn([call("c1", { argumentsJSON: '{"command":"grep needler"}', output: "clean" })])]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needler" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => expect(painted("evener-find-current")).toContain("needler"));
  expect(callRow("c1")?.querySelector("[data-find-excerpt]")).toBeNull();
});

// A delegate row deliberately paints no summary line (subagentModule owns its
// presentation), so the descriptor's "Used delegate" words are on no screen and
// Find must not count them. The brief on the row's intent line is on screen,
// and a shell call's own summary still counts and paints.
test("a delegate row's unpainted summary is not counted, its brief is", async () => {
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "delegate",
        argumentsJSON: JSON.stringify({ prompt: "look into the needlebrief" }),
        output: "the needlebody",
      }),
      call("c2", { argumentsJSON: '{"command":"make needlesum"}' }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "used delegate" }));
  await waitFor(() => expect(bar().getAttribute("data-find-status")).toBe("none"));
  expect(count()).toBe(0);

  act(() => requestFindInSession(REF, { query: "needlebrief" }));
  await waitFor(() => expect(count()).toBe(1));

  act(() => requestFindInSession(REF, { query: "needlesum" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => expect(painted("evener-find-current")).toContain("needlesum"));
});

// write_file's settled body paints the submitted source above its recorded
// receipt. Both are words on the page, so Find counts and lands on them.
test("a settled write_file's visible source and its recorded receipt are searched and landed on", async () => {
  const source = "const needleWrittenSource = 1;\n";
  const receipt = "wrote 31 bytes to notes.ts";
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "notes.ts", content: source }),
        output: `[WARNING: Writing to file that has not been read in this session. Consider reading first.]\n${receipt}`,
        status: "completed",
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needleWrittenSource" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain(
      "needleWrittenSource",
    );
    expect(painted("evener-find-current")).toContain("needleWrittenSource");
    expect(landingIn("tool-call-body")).toBe(true);
  });
  expect(callRow("c1")?.querySelector("[data-find-excerpt]")).toBeNull();

  act(() => requestFindInSession(REF, { query: receipt }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() =>
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain(receipt),
  );
});

// A write still running or already failed paints only its receipt, never the
// submitted source, so that input is not text Find could land on.
test("a write's unrendered source is not counted while running or after failure", async () => {
  const source = "const needleUnrenderedWrite = 1;\n";
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "a.ts", content: source }),
        status: "inProgress",
      }),
      call("c2", {
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "b.ts", content: source }),
        status: "failed",
        error: "permission denied",
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "needleUnrenderedWrite" }));
  await waitFor(() => expect(bar().getAttribute("data-find-status")).toBe("none"));
  expect(count()).toBe(0);
});

// The source preview stops at the shared body budget; words past it are not
// on screen, so Find must not count them.
test("a write source word past the clipped preview is not counted", async () => {
  const content = `${"x".repeat(8_000)}tailNeedleHidden`;
  const model = modelOf([
    turn([
      call("c1", {
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "long.ts", content }),
        output: "wrote 8016 bytes to long.ts",
        status: "completed",
      }),
    ]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: "tailNeedleHidden" }));
  await waitFor(() => expect(bar().getAttribute("data-find-status")).toBe("none"));
  expect(count()).toBe(0);
});

// run_code keeps its whole retained source searchable even though the card
// mounts only the head-clipped preview, so a hit past the clip keeps an
// excerpt; a hit inside the preview needs none.
test("a run_code source word past the preview is counted and excerpted", async () => {
  const sourceTail = "runCodeTailNeedle";
  const code = `const first = 1;\n${"// filler line\n".repeat(900)}const tail = "${sourceTail}";`;
  const model = modelOf([
    turn([call("c1", { toolName: "run_code", argumentsJSON: JSON.stringify({ code }), output: "" })]),
  ]);
  render(<Harness model={model} config={TOOLS} />);

  act(() => requestFindInSession(REF, { query: sourceTail }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector("[data-find-excerpt]")?.textContent).toContain(sourceTail);
    expect(painted("evener-find-current")).toContain(sourceTail);
  });

  act(() => requestFindInSession(REF, { query: "const first" }));
  await waitFor(() => expect(count()).toBe(1));
  await waitFor(() => {
    expect(callRow("c1")?.querySelector('[data-testid="tool-call-body"]')?.textContent).toContain("const first");
    expect(callRow("c1")?.querySelector("[data-find-excerpt]")).toBeNull();
  });
});
