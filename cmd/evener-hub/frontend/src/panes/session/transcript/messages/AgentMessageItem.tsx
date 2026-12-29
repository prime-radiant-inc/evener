// The agentMessage item renderer. Live and settled BOTH parse markdown
// through the same Markdown widget (Jesse, 2026-08-03: streaming messages
// are markdown-rendered too) - the live branch passes the widget's `live`
// flag so constructs truncated at the stream tail are closed for the
// preview (widgets/markdown/streaming.ts), and wraps it in .stream, whose
// only job is the blinking caret (the design system's one reserved
// streaming cue for agent prose - see agentmessageitem.module.css). This
// replaces the wave-4 binding constraint (live streams as plain
// StreamingText, markdown parses once at settle) with a re-parse per delta;
// live and settled being the SAME component also makes their typography
// parity automatic rather than a two-stylesheet agreement. DOMAIN FINDING
// from T1's live run still stands: this harness routes final answers
// through a one-shot communicate tool, so a streaming window can be
// sub-second - the live path must look right even then (see
// AgentMessageItem.test.tsx's "rapid-settle" cases).
//
// Speaker treatment (slack-lean spec, 2026-07-29-transcript-slack-lean-
// messages.md, decisions 1-2): at exchange boundaries ONLY (opensExchange -
// the same trigger the old caption eyebrow fired on, never mid-exchange) the
// message takes the speaker header - avatar tile + "Agent" + meta (model
// label and relative time, each only when defined). The opener is a flex
// row [avatar][column(header, prose)]; mid-exchange fragments show their
// timestamp without a speaker avatar or header and align under the run via
// TurnBlock's content-column
// indent, so no indent is added here. The header renders in BOTH the live
// and settled branches, exactly where the eyebrow appeared, so a stream
// that starts and settles within a frame keeps the same DOM shape.

import { pendingTextJoined } from "@evener/appwire-client";
import { memo, type ReactNode } from "react";
import { SpeakerAvatar } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { type ItemRenderProps, ignoringTurn, registerItemRenderer } from "../types";
import { AgentMarkdown } from "./AgentMarkdown";
import styles from "./agentmessageitem.module.css";
import { MessageTimestamp } from "./MessageTimestamp";
import { SpeakerHeader } from "./SpeakerHeader";

const CLASS = {
  message: requireClass(styles.message, "agentmessageitem.module.css", "message"),
  bubble: requireClass(styles.bubble, "agentmessageitem.module.css", "bubble"),
  continuation: requireClass(styles.continuation, "agentmessageitem.module.css", "continuation"),
  terminal: requireClass(styles.terminal, "agentmessageitem.module.css", "terminal"),
  opener: requireClass(styles.opener, "agentmessageitem.module.css", "opener"),
  column: requireClass(styles.column, "agentmessageitem.module.css", "column"),
  speakerSpacing: requireClass(styles.speakerSpacing, "agentmessageitem.module.css", "speakerSpacing"),
  stamp: requireClass(styles.stamp, "agentmessageitem.module.css", "stamp"),
  stream: requireClass(styles.stream, "agentmessageitem.module.css", "stream"),
};

// Memoized ignoring `turn` identity (types.ts's ignoringTurn): this
// component never reads `turn` at all (only `item`/`live`, destructured
// below), so a fresh turn object on every streaming delta targeting a
// DIFFERENT item must not re-render an already-settled agent message.
export const AgentMessageItem = memo(function AgentMessageItem({
  item,
  live,
  opensExchange,
  closesExchange,
  agentLabel,
}: ItemRenderProps) {
  const time = Date.parse(item.startedAt ?? "");
  const hasTime = Number.isFinite(time);
  const timestamp = hasTime ? <MessageTimestamp value={time} /> : null;
  const meta =
    agentLabel || hasTime ? (
      <>
        {agentLabel && (
          <span data-slot="label" title={`Model · ${agentLabel}`}>
            {agentLabel}
          </span>
        )}
        {agentLabel && hasTime ? " · " : null}
        {timestamp}
      </>
    ) : undefined;
  const speaker = opensExchange ? (
    <SpeakerHeader name="Agent" meta={meta} className={CLASS.speakerSpacing} testId="agent-speaker-header" />
  ) : null;

  // Openers and continuations share the same text column while streaming and at rest.
  function wrap(prose: ReactNode, liveFlag: "true" | "false") {
    const terminal = !live && closesExchange === true;
    const bubbleClass = opensExchange ? CLASS.bubble : `${CLASS.bubble} ${CLASS.continuation}`;
    const bubble = (
      <div
        className={terminal ? `${bubbleClass} ${CLASS.terminal}` : bubbleClass}
        data-testid="agent-bubble"
        data-message-body=""
      >
        {prose}
      </div>
    );
    const root = (children: ReactNode, className: string) => (
      <div
        className={className}
        data-testid="agent-message-item"
        data-live={liveFlag}
        data-opens-exchange={opensExchange ? "true" : undefined}
      >
        {children}
      </div>
    );
    if (!opensExchange)
      return root(
        // Continuations retain an accessible timestamp without adding a second byline.
        <>
          {bubble}
          {timestamp && <span className={CLASS.stamp}>{timestamp}</span>}
        </>,
        CLASS.message,
      );
    return root(
      <>
        <SpeakerAvatar speaker="agent" size={20} />
        <div className={CLASS.column}>
          {speaker}
          {bubble}
        </div>
      </>,
      `${CLASS.message} ${CLASS.opener}`,
    );
  }

  if (live) {
    const chunks = item.pendingText;
    // Nothing streamed yet (item just started, zero deltas so far) - an
    // empty shell would only flash in and out; wait for real content,
    // mirroring RawItemView's own "no chunks yet" fallback rule.
    if (!chunks || chunks.length === 0) return null;
    // The .stream wrapper carries the blinking caret (see the stylesheet);
    // the Markdown widget's `live` flag auto-closes whatever construct the
    // stream's tail truncates, so formatting renders while streaming.
    return wrap(
      <div className={CLASS.stream} data-testid="agent-message-stream">
        <AgentMarkdown source={pendingTextJoined(chunks)} live />
      </div>,
      "true",
    );
  }

  // Settled with nothing to show (an empty finalize, or reset with no
  // retry yet) removes the block entirely rather than leaving a hollow
  // one - mirrors legacy's own "empty finalize" rule (parity-m4-
  // transcript.md #6, renderer.js:2810-2816).
  if (!item.text) return null;
  return wrap(<AgentMarkdown source={item.text} />, "false");
}, ignoringTurn);

registerItemRenderer("agentMessage", AgentMessageItem);
