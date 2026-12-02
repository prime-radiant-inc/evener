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

function fontSizes(host: Element | null): HostMeasurement {
  const size = (selector: string) => {
    const element = host?.querySelector<HTMLElement>(selector);
    return element === null || element === undefined
      ? Number.NaN
      : Number.parseFloat(getComputedStyle(element).fontSize);
  };
  return { h1: size("h1"), h2: size("h2"), h3: size("h3"), copy: size("p") };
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
