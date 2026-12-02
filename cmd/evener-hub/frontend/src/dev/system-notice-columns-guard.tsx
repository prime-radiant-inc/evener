import { type ItemModel, makeTranscriptDisplayConfig, type ThreadModel } from "@evener/appwire-client";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { TranscriptBody } from "../panes/session/transcript/TranscriptBody";
import "../styles/global.css";
import { makeTranscriptPreviewModel } from "../transcriptDisplay/previewFixture";

const SESSION_REF = "dev-system-notice-columns";

function notice(id: string, turnId: string, text: string): ItemModel {
  return { id, turnId, type: "systemMessage", text, status: "completed" };
}

/** Real-component geometry fixture for the system-notice reading column: one
 * turn's lone notice renders as an item row, and the next turn's run of three
 * coalesces behind the group disclosure. The two notice lines must sit on the
 * same left edge. Imported only by the system-notice-reading-column browser
 * case (jsdom computes no cascade, so only a real browser can see this). */
export async function measureSystemNoticeColumns() {
  const host = document.getElementById("root");
  if (host === null) throw new Error("Missing #root");
  const model = makeTranscriptPreviewModel();
  model.turns = [
    { id: "t1", status: "completed", items: [notice("column-alone", "t1", "Editing the build settings.")] },
    {
      id: "t2",
      status: "completed",
      items: [
        notice("column-group-1", "t2", "Model switched to the preview model."),
        notice("column-group-2", "t2", "Skill activated: transcript review."),
        notice("column-group-3", "t2", "Plugin loaded: preview tools."),
      ],
    },
  ] as ThreadModel["turns"];
  flushSync(() =>
    createRoot(host).render(
      <TranscriptBody
        model={model}
        config={makeTranscriptDisplayConfig({ kind: "preset", level: "full" })}
        surface="preview"
        disclosureScope={SESSION_REF}
        sessionRef={SESSION_REF}
      />,
    ),
  );
  await document.fonts.ready;

  const group = host.querySelector<HTMLDetailsElement>('[data-testid="system-notice-group"]');
  // The group's members only exist while it is open; Full opens it by default,
  // and a closed one is opened here so the measurement always sees the body.
  if (group?.open === false) group.querySelector("summary")?.click();
  await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));

  const round = (value: number) => Math.round(value * 100) / 100;
  const left = (element: Element | null | undefined) =>
    element === null || element === undefined ? undefined : round(element.getBoundingClientRect().left);
  const groupBody = group?.querySelector<HTMLElement>("[data-message-body]");
  const standaloneLine = host.querySelector<HTMLElement>('[data-testid="system-notice-line"]');
  const groupedLines = Array.from(groupBody?.querySelectorAll<HTMLElement>('[data-testid="system-notice-line"]') ?? []);
  const groupSummary = group?.querySelector<HTMLElement>("summary");
  return {
    standaloneLeft: left(standaloneLine),
    // The group's own head is the row: the body below it carries the group's
    // hanging rail, so the head is what shares a standalone notice's column.
    groupedLeft: left(groupSummary),
    groupedMembers: groupedLines.length,
    groupOpen: group?.open === true,
  };
}
