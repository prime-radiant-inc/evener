// The warning item renderer (R2-B's type:"warning" items, see protocol/
// reducer.ts's own "warning" case): a quiet inline banner - legacy parity
// §WARNING's WARNING event -> appendBanner("warning", ...), modernized per
// the design system. The attention hue comes entirely from Chip's own tone
// prop (chip is pre-allowlisted in token-contract.test.ts); this file's own
// CSS module stays tokens-only with no bare --attention reference of its
// own, mirroring sandboxEscalation.tsx's identical Chip-carries-the-hue
// pattern.
//
// Its words come from the package's warningWords, as the phone's do:
// warning.title leads (inside the tone chip, falling back to a generic
// "Warning" label when absent), the message is the body (item.text, or the
// hint, then the title, when it has none), warning.hint sits quiet below -
// each piece shown once, and the whole row renders nothing at all when there
// is truly nothing to show.

import { type ItemModel, isInformationalWarning, scopedDisclosureId, warningWords } from "@evener/appwire-client";
import { memo } from "react";
import { disclosureScopeForSession, useTranscriptRenderContext } from "../../../../transcriptDisplay/renderContext";
import { Chip, Disclosure, VisuallyHidden } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { stableItemKey } from "../stableEntryKey";
import { type ItemRenderProps, ignoringTurn, registerItemRenderer } from "../types";
import { SUMMARY_RATE_LIMITED } from "./systemGrouping";
import styles from "./warningitem.module.css";

const CLASS = {
  row: requireClass(styles.row, "warningitem.module.css", "row"),
  message: requireClass(styles.message, "warningitem.module.css", "message"),
  hint: requireClass(styles.hint, "warningitem.module.css", "hint"),
  quiet: requireClass(styles.quiet, "warningitem.module.css", "quiet"),
};

// Memoized ignoring `turn` identity (types.ts's ignoringTurn): this
// component never reads `turn` at all (only `item`, destructured below), so
// a fresh turn object on every streaming delta targeting a DIFFERENT item
// must not re-render an already-settled warning row.
export const WarningItem = memo(function WarningItem({ item, sessionRef }: ItemRenderProps) {
  // warningWords reads each field with the package's own "is this actually
  // content" check (a non-blank string) — the same one the reducer's
  // raw-frame fallback decides against, so a blank-but-present
  // title/hint/message never shows an empty chip or row here while item.text
  // falls back to the raw frame. It also rejects a non-string runtime value
  // outright, so a malformed wire frame's title/hint can never reach React as
  // a child.
  const words = warningWords(item.text, item.warning?.title, item.warning?.hint);
  if (words === null) return null; // nothing to show
  const { title, message, hint } = words;

  // An informational warning (a coded "no action needed" notice - budget
  // arithmetic, not a failure; the projector only lets it through at Full)
  // renders as ONE quiet line instead of the attention-chip block:
  // the message is the line, the hint stays reachable on the hover title, and
  // nothing about the row reads as a failure. The same quiet one-liner grammar
  // SystemNoticeItem's .line uses (caption size, --ink-low, no chip).
  if (isInformationalWarning(item)) {
    return (
      <div className={CLASS.quiet} data-testid="warning-quiet-line" data-message-body="" title={hint}>
        {message}
        {/* title on a non-focusable div is hover-only, so the hint also
         * exists as content a screen reader announces. warningWords already
         * left it out when it IS the visible line, so it never reads twice. */}
        {hint !== undefined && <VisuallyHidden>{hint}</VisuallyHidden>}
      </div>
    );
  }

  return <WarningBlock item={item} sessionRef={sessionRef} title={title} message={message} hint={hint} />;
}, ignoringTurn);

/**
 * A warning a human should see: the attention chip with its title (or
 * "Warning"), the message, and the hint beneath. A type:"warning" item and a
 * daemon's warning notice (SystemNoticeItem, #3387) render through it, so the
 * two kinds of warning look the same. data-fallback marks the generic chip.
 */
export function WarningBlock({
  item,
  sessionRef,
  title,
  message,
  hint,
}: {
  item: ItemModel;
  sessionRef?: string;
  title?: string;
  message: string;
  hint?: string;
}) {
  const scope = disclosureScopeForSession(useTranscriptRenderContext(), sessionRef);
  const details = (
    <>
      <div className={CLASS.message} data-testid="warning-message">
        {message}
      </div>
      {hint !== undefined && (
        <div className={CLASS.hint} data-testid="warning-hint">
          {hint}
        </div>
      )}
    </>
  );
  return (
    <div
      className={CLASS.row}
      data-testid="warning-item"
      data-message-body=""
      data-fallback={title ? undefined : "true"}
    >
      {title === SUMMARY_RATE_LIMITED ? (
        <Disclosure variant="quiet" id={scopedDisclosureId(scope, stableItemKey(item))} summary={title}>
          {details}
        </Disclosure>
      ) : (
        <>
          <Chip tone="attention">{title || "Warning"}</Chip>
          {details}
        </>
      )}
    </div>
  );
}

registerItemRenderer("warning", WarningItem);
