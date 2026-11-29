import { type ItemModel, makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { TranscriptBody } from "../../panes/session/transcript/TranscriptBody";
import "../../styles/global.css";
import { makeTranscriptPreviewModel } from "../../transcriptDisplay/previewFixture";
import { requireClass } from "../../widgets/internal/requireClass";
import TypeSpecimen from "../TypeSpecimen";
import specimenStyles from "../typespecimen.module.css";

const config = makeTranscriptDisplayConfig({ kind: "preset", level: "intent" });
const messageIds = ["opener", "reply", "continuation", "next-exchange"];

function fixtureItem(turnId: string, id: string, type: string, text: string, fields?: Partial<ItemModel>): ItemModel {
  return { id, turnId, type, text, status: "completed", ...fields };
}

function Fixture() {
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
  const mixed = makeTranscriptPreviewModel();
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
      ],
    },
  ];

  return (
    <>
      <div id="conversation">
        <TranscriptBody model={conversation} config={config} surface="preview" disclosureScope="spacing:conversation" />
      </div>
      <div id="mixed" style={{ maxWidth: 350, marginInline: "auto" }}>
        <TranscriptBody model={mixed} config={config} surface="preview" disclosureScope="spacing:mixed" />
      </div>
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
    return {
      width: window.innerWidth,
      coarse: matchMedia("(pointer: coarse)").matches,
      fine: matchMedia("(pointer: fine)").matches,
      fontsLoaded: Array.from(document.fonts).some(
        (face) => face.family === "Schibsted Grotesk Variable" && face.status === "loaded",
      ),
      conversation: measureConversation(),
      specimen,
      activity: matchMedia("(pointer: coarse)").matches ? measureActivity() : null,
    };
  } finally {
    root.unmount();
  }
}
