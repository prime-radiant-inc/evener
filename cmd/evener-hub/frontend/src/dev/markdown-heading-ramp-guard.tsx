import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import tasksPanel from "../panes/session/chrome/taskspanel.module.css";
import askCard from "../panes/session/composer/askDock/askquestioncard.module.css";
import agentMessage from "../panes/session/transcript/messages/agentmessageitem.module.css";
import askUser from "../panes/session/transcript/tools/askuser.module.css";
import { Markdown, MarkdownBubble } from "../widgets/markdown";
import { harnessRoot } from "./mountHarness";

const HEADINGS = [
  "# Heading one",
  "",
  "## Heading two",
  "",
  "### Heading three",
  "",
  "Body copy sits at the host's own size.",
].join("\n");

type HostMeasurement = {
  h1: number;
  h2: number;
  h3: number;
  copy: number;
};

/** The caption-sized production hosts that render the Markdown widget, each
 * carrying its real host class so the measurement sees the real cascade. */
const CAPTION_HOSTS = [
  ["ask-why", askCard.why],
  ["ask-note", askUser.note],
  ["task-prompt", tasksPanel.promptBody],
] as const;

/** The collapsed task-prompt preview renders only the prompt's first line, so
 * a # or ## heading there needs its own one-line fixture: the preview's own
 * class must compose it too, not only the expanded body's. */
const PREVIEW_HOSTS = [
  ["task-preview-h1", "# Preview heading"],
  ["task-preview-h2", "## Preview heading"],
] as const;

function fontSizes(host: Element | null): HostMeasurement {
  const size = (element: Element | null | undefined) =>
    element === null || element === undefined ? Number.NaN : Number.parseFloat(getComputedStyle(element).fontSize);
  const query = (selector: string) => size(host?.querySelector<HTMLElement>(selector));
  return {
    h1: query("h1"),
    h2: query("h2"),
    h3: query("h3"),
    // A one-line preview carries no paragraph; its own host size is its copy.
    copy: size(host?.querySelector<HTMLElement>("p") ?? host),
  };
}

/** A font-size token's used value, read off a probe rather than parsed out of
 * getPropertyValue: a computed custom property keeps its calc() text. */
function tokenSize(name: string): number {
  const probe = document.createElement("span");
  probe.style.fontSize = `var(${name})`;
  document.body.append(probe);
  const size = Number.parseFloat(getComputedStyle(probe).fontSize);
  probe.remove();
  return size;
}

/** Real-component geometry fixture for the Markdown heading ramp: the same
 * headings render inside each caption-sized host the widget serves and inside
 * the agent message's reading surface. h1/h2 in a caption host must compose
 * with that host (its own heading step), while an unset host keeps the fixed
 * document ramp. Imported only by the markdown-heading-ramp browser case
 * (jsdom computes no cascade). */
export async function measureMarkdownHeadingRamp() {
  const host = harnessRoot("markdown-heading-ramp");
  flushSync(() =>
    createRoot(host).render(
      <>
        {CAPTION_HOSTS.map(([name, className]) => (
          <div key={name} className={className} data-host={name}>
            <Markdown source={HEADINGS} />
          </div>
        ))}
        {PREVIEW_HOSTS.map(([name, source]) => (
          <span key={name} className={tasksPanel.promptSummary} data-host={name}>
            <span className={tasksPanel.promptLabel}>Prompt</span>
            <span className={tasksPanel.promptPreview}>
              <Markdown source={source} />
            </span>
          </span>
        ))}
        <MarkdownBubble source={HEADINGS} density="compact" dataTestId="compact-bubble" />
        <div className={agentMessage.bubble} data-host="reading">
          <Markdown source={HEADINGS} />
        </div>
      </>,
    ),
  );
  await document.fonts.ready;

  const byHost = (name: string) => fontSizes(host.querySelector(`[data-host="${name}"]`));
  return {
    captionHosts: {
      askWhy: byHost("ask-why"),
      askNote: byHost("ask-note"),
      taskPrompt: byHost("task-prompt"),
      taskPreviewH1: byHost("task-preview-h1"),
      taskPreviewH2: byHost("task-preview-h2"),
      compactBubble: fontSizes(host.querySelector('[data-testid="compact-bubble"]')),
    },
    reading: byHost("reading"),
    steps: {
      pageTitle: tokenSize("--font-size-page-title"),
      paneTitle: tokenSize("--font-size-pane-title"),
      prose: tokenSize("--font-size-prose"),
      body: tokenSize("--font-size-body"),
      caption: tokenSize("--font-size-caption"),
    },
  };
}
