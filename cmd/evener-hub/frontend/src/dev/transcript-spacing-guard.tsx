import { hydrateThread, type ItemModel, makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { toolWireStep, toolWireThread } from "@evener/appwire-client/testing/toolWireFixtures";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { TranscriptBody } from "../panes/session/transcript/TranscriptBody";
import { workspaceStore } from "../shell/workspace";
import "../styles/global.css";
import { makeTranscriptPreviewModel } from "../transcriptDisplay/previewFixture";
import { requireClass } from "../widgets/internal/requireClass";
import TypeSpecimen from "./TypeSpecimen";
import specimenStyles from "./typespecimen.module.css";

const config = makeTranscriptDisplayConfig({ kind: "preset", level: "intent" });
const messageIds = ["opener", "reply", "continuation", "next-exchange"];
const staticWatchSeconds = [30, 60];

function fixtureItem(turnId: string, id: string, type: string, text: string, fields?: Partial<ItemModel>): ItemModel {
  return { id, turnId, type, text, status: "completed", ...fields };
}

function Fixture({ activityOnly = false }: { activityOnly?: boolean }) {
  const mixed = makeTranscriptPreviewModel();
  mixed.cwd = "/repo";
  mixed.turns = [
    {
      id: "mixed",
      status: "completed",
      items: [
        fixtureItem("mixed", "first-call", "commandExecution", "", {
          toolName: "shell",
          callId: "call-first",
          description: "Finding the precise insertion points in the headers",
          argumentsJSON: '{"command":"rg needle src"}',
          exitCode: 1,
        }),
        fixtureItem("mixed", "settled-thought", "reasoning", "Check the declarations.", {
          reasoningSummaries: [["Check the declarations."]],
        }),
        fixtureItem("mixed", "next-call", "commandExecution", "", {
          toolName: "shell",
          callId: "call-next",
          description: "Finding the exact declaration sites for the one-shot flag",
          argumentsJSON: '{"command":"rg one-shot src"}',
          exitCode: 0,
        }),
        fixtureItem("mixed", "after-next", "reasoning", "Check the results.", {
          reasoningSummaries: [["Check the results."]],
        }),
      ],
    },
    {
      id: "adjacent",
      status: "completed",
      items: [
        fixtureItem("adjacent", "short-call", "commandExecution", "", {
          toolName: "shell",
          callId: "short",
          description: "Inspect the headers",
          argumentsJSON: '{"command":"ls"}',
          output: "src",
        }),
        fixtureItem("adjacent", "failed-call", "commandExecution", "", {
          toolName: "read_file",
          callId: "failed",
          description: "Reading the declarations before reporting a failure",
          argumentsJSON: JSON.stringify({
            file_path: "/repo/src/headers/declarations/with-a-very-long-filename-for-the-wrapped-open-control.hpp",
          }),
          error: "EACCES: cannot read fixture file",
          status: "failed",
        }),
        fixtureItem("adjacent", "following-thought", "reasoning", "Inspect the permissions.", {
          reasoningSummaries: [["Inspect the permissions."]],
        }),
        ...staticWatchSeconds.map((seconds) =>
          fixtureItem("adjacent", `static-watch-${seconds}`, "commandExecution", "", {
            toolName: "job_watch",
            callId: `watch-call-${seconds}`,
            argumentsJSON: JSON.stringify({ operation: "create", source: "self", after_seconds: seconds }),
            raw: { watch_id: `watch_${seconds}`, source: "self", watching: true, after_seconds: seconds },
          }),
        ),
      ],
    },
  ];

  if (activityOnly) {
    const thread = toolWireThread();
    const turn = thread.turns?.[0];
    if (!turn?.items) throw new Error("Expected the recorded tool turn");
    turn.status = "inProgress";
    turn.items = turn.items.filter(
      (item) =>
        item.type === "commandExecution" &&
        item.status === "inProgress" &&
        (item.callId === "call_edit_file" || item.callId === "call_write_file"),
    );
    // Leave transcript below the pair so the boundary can scroll to center.
    mixed.turns.splice(1, 0, ...hydrateThread({ thread }, mixed.ref, 0).turns);
  }

  const activity = (
    <div id="mixed" style={{ maxWidth: 350, marginInline: "auto" }}>
      <TranscriptBody
        model={mixed}
        config={config}
        surface="preview"
        sessionRef={mixed.ref}
        sourcePaneId="spacing"
        disclosureScope="spacing:mixed"
      />
    </div>
  );
  if (activityOnly) return activity;

  const conversation = makeTranscriptPreviewModel();
  conversation.turns = [
    {
      id: "first",
      status: "completed",
      items: [
        fixtureItem("first", "opener", "userMessage", "Please inspect the headers."),
        fixtureItem("first", "reply", "agentMessage", "The header declarations are consistent."),
        fixtureItem("first", "continuation", "agentMessage", "The narrow layout is ready to review."),
      ],
    },
    {
      id: "next",
      status: "completed",
      items: [fixtureItem("next", "next-exchange", "userMessage", "Check the other theme too.")],
    },
  ];

  return (
    <>
      <div id="conversation">
        <TranscriptBody model={conversation} config={config} surface="preview" disclosureScope="spacing:conversation" />
      </div>
      {activity}
      <div id="specimen">
        <TypeSpecimen />
      </div>
    </>
  );
}

function element<T extends Element = HTMLElement>(selector: string, parent: ParentNode = document): T {
  const match = parent.querySelector<T>(selector);
  if (!match) throw new Error(`Missing fixture element: ${selector}`);
  return match;
}

function measureConversation() {
  let previousBottom: number | undefined;
  return messageIds.map((id) => {
    const anchor = element(`[data-view-anchor-id="${id}"]`);
    const row = element('[data-testid="user-message-item"], [data-testid="agent-message-item"]', anchor);
    const bubble = element("[data-message-body]", row);
    const rect = row.getBoundingClientRect();
    const style = getComputedStyle(bubble);
    const prose = getComputedStyle(element("p", bubble));
    const gap = previousBottom === undefined ? null : rect.top - previousBottom;
    previousBottom = rect.bottom;
    return {
      id,
      height: rect.height,
      gap,
      margin: Number.parseFloat(getComputedStyle(id === "continuation" ? bubble : row).marginTop),
      padding: [style.paddingTop, style.paddingRight, style.paddingBottom, style.paddingLeft].map(Number.parseFloat),
      fill: style.backgroundColor,
      lineHeight: Number.parseFloat(prose.lineHeight),
      fontSize: Number.parseFloat(prose.fontSize),
    };
  });
}

function measureStaticCalls() {
  const calls = staticWatchSeconds.map((seconds) =>
    element(`[data-item-id="static-watch-${seconds}"]`, element("#mixed")),
  );
  const anchors = calls.map((call) => call.closest("[data-view-anchor-id]"));
  const groups = calls.map((call) => call.closest('details[data-testid="intent-group"]'));
  const rows = calls.map((call) => {
    const line = element('[data-testid="tool-row"]', call).getBoundingClientRect();
    const range = document.createRange();
    range.selectNodeContents(element('[data-testid="tool-row-summary"]', call));
    const text = range.getBoundingClientRect();
    return {
      line: [line.top, line.bottom],
      text: [text.top, text.bottom],
      height: call.getBoundingClientRect().height,
      padding: getComputedStyle(call).paddingBlock,
      interactive: Boolean(call.querySelector('button, a[href], summary, [tabindex], [role="button"]')),
    };
  });
  return {
    adjacent: anchors[0]?.nextElementSibling === anchors[1],
    grouped: groups[0] !== null && groups[0] === groups[1],
    rows,
  };
}

function measureActivity() {
  const call = (id: string) => element(`[data-item-id="${id}"]`, element("#mixed"));
  const [firstCall, nextCall] = [call("first-call"), call("next-call")];
  const calls = [firstCall, nextCall];
  function groupOf(row: HTMLElement) {
    const group = row.closest<HTMLDetailsElement>('details[data-testid="intent-group"]');
    if (!group) throw new Error("Expected the projected action divider, not a ToolRunGroup heading");
    return group;
  }
  const [firstGroup, nextGroup] = [groupOf(firstCall), groupOf(nextCall)];
  const summary = (group: HTMLElement) => element(":scope > summary", group).getBoundingClientRect();
  const [firstSummary, nextSummary] = [summary(firstGroup), summary(nextGroup)];
  const thought = element<HTMLDetailsElement>(
    '[data-view-anchor-id="settled-thought"] [data-testid="think-block"] details',
  );
  const thoughtSummary = element("summary", thought).getBoundingClientRect();
  return {
    columnWidths: [firstSummary.width, nextSummary.width],
    centers: [firstSummary, nextSummary].map(({ top, height }) => top + height / 2),
    dividerHeights: [firstSummary.height, nextSummary.height],
    groupSizes: [firstGroup, nextGroup].map((group) => group.querySelectorAll('[data-testid="tool-call-item"]').length),
    groupsOpen: firstGroup.open && nextGroup.open,
    thoughtOpen: thought.open,
    thoughtHeight: thoughtSummary.height,
    thoughtBetween: firstSummary.bottom <= thoughtSummary.top && thoughtSummary.bottom <= nextSummary.top,
    exitMark: Boolean(firstCall.querySelector('[data-testid="tool-row-exit"]')),
    lines: calls.map((row) => {
      const range = document.createRange();
      range.selectNodeContents(element('[data-testid="tool-row-intent"]', row));
      return new Set(Array.from(range.getClientRects(), ({ top }) => top)).size;
    }),
    callHeights: calls.map((row) => row.getBoundingClientRect().height),
    firstInset: firstCall.getBoundingClientRect().top - firstSummary.bottom,
  };
}

export async function mountActivity() {
  const root = createRoot(element("#root"));
  flushSync(() => root.render(<Fixture activityOnly />));
  await document.fonts.ready;
  return {
    openedFile() {
      const state = workspaceStore.getState();
      const doc = state.panes.find((pane) => pane.type === "doc");
      if (!doc) return null;
      state.closePane(doc.id);
      return doc.params;
    },
    unmount: () => root.unmount(),
  };
}

export async function measureToolRow(
  level: "tools" | "intent",
  tool: "read_file" | "edit_file" | "write_file" | "shell" = "read_file",
  expand = false,
) {
  const model = makeTranscriptPreviewModel();
  // Receipt tutorial calls, plus the recorded toolwire write with stated intent.
  const inputs = {
    read_file: { file_path: "README.md", intent: "Reading receipt fixture" },
    edit_file: {
      file_path: "receipt.py",
      intent: "Fixing quantity multiplication",
      old_string: "return sum(price_cents for price_cents, quantity in items)",
      new_string: "return sum(price_cents * quantity for price_cents, quantity in items)",
    },
    write_file: { ...JSON.parse(toolWireStep("call_write_file").argumentsJSON ?? "{}"), intent: "Writing tree order" },
    shell: { command: "python3 check.py", intent: "Reproducing receipt failure", mode: "foreground" },
  };
  const item =
    level === "tools"
      ? fixtureItem("spacing-row", tool, "commandExecution", "", {
          toolName: tool,
          description: inputs[tool].intent,
          argumentsJSON: JSON.stringify(inputs[tool]),
        })
      : toolWireStep("call_read_file_range");
  model.turns = [{ id: item.turnId, status: "completed", items: [item] }];
  const root = createRoot(element("#root"));
  try {
    flushSync(() =>
      root.render(
        <TranscriptBody
          model={model}
          config={makeTranscriptDisplayConfig({ kind: "preset", level })}
          surface="preview"
          sessionRef={model.ref}
          sourcePaneId="spacing"
          disclosureScope={`spacing:row:${level}:${tool}:${expand}`}
        />,
      ),
    );
    await document.fonts.ready;
    const call = element(`[data-tool-name="${tool}"]`);
    const row = element('[data-testid="tool-row"]', call);
    if (expand) flushSync(() => element('[data-testid="tool-row-body-trigger"]', row).click());
    const summary = element('[data-testid="tool-row-summary"]', row);
    const icon = element('[data-testid="tool-row-icon-slot"] svg', row).getBoundingClientRect();
    const open = summary.querySelector("[data-open-shell] button");
    const target = open?.getBoundingClientRect();
    const box = call.getBoundingClientRect();
    const walker = document.createTreeWalker(summary, NodeFilter.SHOW_TEXT);
    const range = document.createRange();
    const text: DOMRect[] = [];
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      if (!node.textContent?.trim()) continue;
      range.selectNodeContents(node);
      text.push(...Array.from(range.getClientRects()));
    }
    const center = (rect: DOMRect) => rect.top + rect.height / 2;
    const first = text.sort((a, b) => a.top - b.top)[0];
    if (!first) throw new Error("Expected visible summary text in the tool row");
    return {
      level,
      width: innerWidth,
      fine: matchMedia("(pointer: fine)").matches,
      coarse: matchMedia("(pointer: coarse)").matches,
      intent: row.dataset.intent === "true",
      bodyClosed: !call.querySelector('[data-testid="tool-call-body"]'),
      anchored: Boolean(open?.closest('[data-testid="tool-row-trailing"]')),
      callHeight: box.height,
      callPadding: getComputedStyle(call).paddingBlock,
      summaryPadding: getComputedStyle(summary).paddingBlock,
      firstTextCenter: center(first) - box.top,
      iconCenter: center(icon) - box.top,
      firstTextLeft: first.left - box.left,
      iconLeft: icon.left - box.left,
      textLines: new Set(text.map(({ top }) => top)).size,
      openSize: target ? [target.width, target.height] : [],
      openInsets: target ? [target.top - box.top, box.bottom - target.bottom] : [],
      openHits:
        open && target
          ? [target.top + 1, target.bottom - 1].map((y) =>
              open.contains(document.elementFromPoint(target.left + target.width / 2, y)),
            )
          : [],
    };
  } finally {
    root.unmount();
  }
}

export async function measureTranscriptSpacing() {
  const host = element("#root");
  const root = createRoot(host);
  try {
    flushSync(() => root.render(<Fixture />));
    await document.fonts.ready;
    const rhythmRow = requireClass(specimenStyles.rhythmRow, "typespecimen.module.css", "rhythmRow");
    const rhythmBar = requireClass(specimenStyles.rhythmBar, "typespecimen.module.css", "rhythmBar");
    const specimen = Array.from(document.querySelectorAll<HTMLElement>("#specimen [data-theme]"), (theme) => {
      const rows = Array.from(theme.getElementsByClassName(rhythmRow));
      return {
        theme: theme.dataset.theme,
        heights: rows.map((row) => element(`.${rhythmBar}`, row).getBoundingClientRect().height),
        printed: rows.map((row) => Number(element("p", row).textContent?.match(/\d+\s*$/)?.[0] ?? Number.NaN)),
      };
    });
    const coarse = matchMedia("(pointer: coarse)").matches;
    return {
      width: window.innerWidth,
      coarse,
      fine: matchMedia("(pointer: fine)").matches,
      fontsLoaded: Array.from(document.fonts).some(
        (face) => face.family === "Schibsted Grotesk Variable" && face.status === "loaded",
      ),
      conversation: measureConversation(),
      specimen,
      staticCalls: measureStaticCalls(),
      activity: coarse ? measureActivity() : null,
    };
  } finally {
    root.unmount();
  }
}
