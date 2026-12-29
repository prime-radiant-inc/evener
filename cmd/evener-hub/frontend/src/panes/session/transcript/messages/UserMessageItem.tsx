// The userMessage item renderer: the slack-lean speaker treatment
// (docs/web-ui/specs/2026-07-29-transcript-slack-lean-messages.md, decisions
// 1, 2, 5). Speaker identity is a one-line header - avatar tile, then "You"
// at body size, then the message's relative time at caption - replacing the old
// stacked caption eyebrow, which was too faint to scan exchange boundaries
// by. The whole message is one flex row (avatar + content column), so the
// header and the text share the column the TurnBlock gutter aligns
// agent-side items to; there is deliberately no breakpoint here - the avatar
// stays inline at every width and TurnBlock owns the gutter media query.
// Never streams (a user message always arrives settled - see
// internal/appprojector's EventUserInput, which emits straight to
// item/completed with no item/started leg), so unlike agentMessage/reasoning
// there is no live/settled branch here at all.

import type { ItemModel } from "@evener/appwire-client";
import { sessionActionError } from "@evener/appwire-client";
import Split from "lucide-react/icons/split";
import { memo, type ReactNode, useState } from "react";
import { SessionRefLink } from "../../../../shell/SessionRefLink";
import { workspaceStore } from "../../../../shell/workspace";
import { threadsStore } from "../../../../stores/threads";
import { IconButton, SpeakerAvatar, type SpeakerAvatarSpeaker, Tooltip, useToasts } from "../../../../widgets";
import { ICON_STROKE } from "../../../../widgets/internal/iconStroke";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { readDraft, writeDraft } from "../../composer/draft";
import { useBodyHydration } from "../bodyHydration";
import { FileAttachmentList } from "../flow/FileAttachmentList";
import { ImageGallery } from "../flow/ImageGallery";
import { type ItemRenderProps, ignoringTurn, registerItemRenderer } from "../types";
import { AgentMarkdown } from "./AgentMarkdown";
import { MessageTimestamp } from "./MessageTimestamp";
import { SpeakerHeader } from "./SpeakerHeader";
import styles from "./usermessageitem.module.css";

const CLASS = {
  answers: requireClass(styles.answers, "usermessageitem.module.css", "answers"),
  message: requireClass(styles.message, "usermessageitem.module.css", "message"),
  avatar: requireClass(styles.avatar, "usermessageitem.module.css", "avatar"),
  content: requireClass(styles.content, "usermessageitem.module.css", "content"),
  actions: requireClass(styles.actions, "usermessageitem.module.css", "actions"),
  body: requireClass(styles.body, "usermessageitem.module.css", "body"),
  text: requireClass(styles.text, "usermessageitem.module.css", "text"),
  provisional: requireClass(styles.provisional, "usermessageitem.module.css", "provisional"),
  railmark: requireClass(styles.railmark, "usermessageitem.module.css", "railmark"),
  footer: requireClass(styles.footer, "usermessageitem.module.css", "footer"),
};

// A line-and-node "fork" glyph, from the icon family: there is no
// broadly-supported code point that reads unambiguously as "branch/fork",
// and currentColor inherits IconButton's own variant color exactly like a
// text glyph would.
function ForkGlyph() {
  return <Split size={14} strokeWidth={ICON_STROKE} nonScalingStroke aria-hidden="true" focusable="false" />;
}

export interface ForkFromHereButtonProps {
  sessionRef: string;
  // The transcriptKey of the message being forked from (transcriptindex.
  // ItemKey), which the hub resolves back to this entry - see
  // UserMessageItem's own comment for why a turn id cannot substitute.
  transcriptKey: string;
  /** The outlined prompt this message stands for, when its body was stripped. */
  item?: ItemModel;
}

function ForkFromHereButton({ sessionRef, transcriptKey, item }: ForkFromHereButtonProps) {
  const hydrator = useBodyHydration();
  const toasts = useToasts();
  const [busy, setBusy] = useState(false);

  async function handleFork() {
    setBusy(true);
    try {
      // Forking reads the transcript key, not the prompt text, so an omitted
      // body never corrupts the fork. Ask for the body anyway so the prompt
      // is resident for the new pane and any later read.
      if (item?.bodyOmitted === true) hydrator?.requestItems([item], "disclosure", true);
      const resp = await threadsStore
        .getState()
        .forkFromTurn(sessionRef, { sourceItemKey: transcriptKey, deferInput: true });
      // Asked again, the hub answers with a fork that may already be in use.
      if (readDraft(resp.thread.evener.ref) === "") writeDraft(resp.thread.evener.ref, resp.originalInput ?? "");
      workspaceStore.getState().openPane("session", { ref: resp.thread.evener.ref });
    } catch (err) {
      toasts.push("error", sessionActionError("Couldn't fork from here", err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Tooltip label="Fork from here">
      <IconButton
        label="Fork from here"
        icon={<ForkGlyph />}
        variant="quiet"
        size="sm"
        disabled={busy}
        onClick={() => void handleFork()}
      />
    </Tooltip>
  );
}

// Show submitted choices and notes as a receipt. Keep the original item
// intact for quoting, copying, and forking. Unrecognized lines, including
// any free prose added beside the generated reply, go through Markdown.
function answerReceipt(text: string): ReactNode {
  if (!text.startsWith("[answers]\n")) return null;
  const lines = text.slice("[answers]\n".length).split("\n");
  const entries: ReactNode[] = [];
  for (const line of lines) {
    const match = /^(\d+)\. \[([^\]\n]+)\] → (.+)$/.exec(line);
    if (!match || Number(match[1]) !== entries.length + 1) return null;
    const [, number, header, rest] = match;
    if (!rest || !header) return null;
    const parts = /^(.*?)(?: — note: ("(?:[^"\\]|\\.)*"))?$/.exec(rest);
    if (!parts?.[1]) return null;
    const answer = parts[1];
    entries.push(
      <div key={number}>
        <dt>{unquote(header)}</dt>
        <dd>{unquote(answer)}</dd>
        {parts[2] && <dd>Note · {unquote(parts[2])}</dd>}
      </div>,
    );
  }
  return (
    <dl className={CLASS.answers} data-answer-receipt="">
      {entries}
    </dl>
  );
}

function unquote(text: string): string {
  if (!text.startsWith('"')) return text;
  try {
    const value: unknown = JSON.parse(text);
    if (typeof value === "string" && value.trim()) return value;
  } catch {
    // Multiple quoted choices or a Go-specific escape retain their spelling.
  }
  return text;
}

export function UserMessageView({
  item,
  actions,
  opensExchange = true,
  speaker = item.actor?.kind === "agent" ? "agent" : "user",
  name = item.actor?.kind === "agent" ? `Agent · ${item.actor.agentRef ?? ""}` : "You",
  timeIso,
  markdown = true,
  provisional,
  footer,
  sessionRef,
}: {
  item: ItemModel;
  actions?: ReactNode;
  opensExchange?: boolean;
  // speaker/name/timeIso generalize the view beyond the human user's own
  // messages (delegate_send renders the agent's outgoing message and the
  // delegate's reply through this same slack-lean structure). Defaults
  // preserve the exact rendering a real userMessage gets.
  speaker?: SpeakerAvatarSpeaker;
  name?: string;
  timeIso?: string;
  /** Render through AgentMarkdown (default). Tool-output callers pass false to keep literal text. */
  markdown?: boolean;
  /** Held-steer ghost caption (steering-ghost spec §2): presence applies the provisional register and renders in the meta slot; absence renders exactly the delivered form. */
  provisional?: string;
  /** Pending-row actions, rendered under the bubble in the same content column. */
  footer?: ReactNode;
  /** The session the item belongs to; file controls need it to open uploads. */
  sessionRef?: string;
}) {
  // Missing or invalid server timestamps stay absent rather than showing a guess.
  const time = Date.parse(timeIso ?? item.startedAt ?? "");
  // The meta slot is exactly one of the provisional caption or the item time -
  // never both, and never a placeholder.
  const timestamp = Number.isFinite(time) ? <MessageTimestamp value={time} /> : undefined;
  const meta = provisional !== undefined ? provisional : timestamp;
  let sender: ReactNode = name;
  if (item.actor?.kind === "manager") {
    const ref = item.actor.managerRef?.trim();
    sender = ref ? <SessionRefLink sessionRef={ref} label={`Manager · ${ref}`} /> : "Manager";
  }
  let body: ReactNode = null;
  if (!markdown) body = <div className={CLASS.text}>{item.text}</div>;
  else if (item.text) {
    const receipt = speaker === "user" ? answerReceipt(item.text) : null;
    body = receipt ?? <AgentMarkdown source={item.text} breaks />;
  }
  return (
    <div
      className={provisional === undefined ? CLASS.message : `${CLASS.message} ${CLASS.provisional}`}
      data-testid="user-message-item"
      data-speaker={speaker}
      data-actor={item.actor?.kind}
      data-opens-exchange={opensExchange ? "true" : undefined}
      data-provisional={provisional !== undefined ? "true" : undefined}
    >
      <span className={CLASS.avatar}>
        <SpeakerAvatar speaker={speaker} size={20} />
      </span>
      <div className={CLASS.content}>
        <SpeakerHeader
          name={sender}
          meta={meta}
          actions={actions !== undefined ? <div className={CLASS.actions}>{actions}</div> : undefined}
        />
        <div className={CLASS.body} data-testid="user-bubble" data-message-body="">
          {body}
          {provisional !== undefined && <span className={CLASS.railmark} aria-hidden="true" />}
          <ImageGallery images={item.images} />
          <FileAttachmentList
            files={item.files}
            sessionRef={sessionRef}
            inherited={item.authorship?.inherited === true}
          />
        </div>
        {footer !== undefined && <div className={CLASS.footer}>{footer}</div>}
      </div>
    </div>
  );
}

// The fork affordance is driven by the item's own transcriptKey, never by the
// enclosing turn's id. thread/fork reads sourceItemKey as an item key
// (cmd/evener-hub/app_threadlifecycle.go parseSourceItemKey ->
// agent.ForkSessionAtUserTurn) and resolves it to the entry that opened the
// item; a live turn id names a different entry than the message it belongs to
// past the first turn or two, because it is numbered off its minter's own
// counter - internal/appprojector's per-turn counter, or the daemon's
// per-mutation counter (turn_m<seq>) - not the transcript's entry ordinal.
//
// An item with no transcriptKey has no persisted transcript position, so it
// names no divergence point and the action is simply not offered - the same
// refusal this component already makes for a read-only pane with no
// sessionRef. Guessing an entry is the one outcome
// that must never happen.
export const UserMessageItem = memo(function UserMessageItem({ item, sessionRef }: ItemRenderProps) {
  const transcriptKey = item.transcriptKey;
  const actions =
    sessionRef && transcriptKey ? (
      <ForkFromHereButton sessionRef={sessionRef} transcriptKey={transcriptKey} item={item} />
    ) : undefined;
  return <UserMessageView item={item} actions={actions} sessionRef={sessionRef} />;
}, ignoringTurn);

registerItemRenderer("userMessage", UserMessageItem);
