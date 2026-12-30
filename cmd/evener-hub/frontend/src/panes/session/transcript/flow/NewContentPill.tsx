// The scroll control names a destination within this transcript. The
// counted Needs you control navigates between sessions. Failures take
// precedence over a pending decision, which takes precedence over counts.
import { ArrowDown, ArrowUp } from "lucide-react";
import { IconButton } from "../../../../widgets";

export interface NewContentPillProps {
  /** Items rendered since the reader scrolled away from the bottom. */
  count: number;
  /** True whenever the reader is away from the bottom (the pill's primary
   * existence condition) - with count 0 and no upgrades, the pill renders
   * its plain "latest" jump form. Defaults to false so existing
   * count-driven callers are unaffected. */
  visible?: boolean;
  /** Upgrades the pill to the needs-you tone/label (see useTranscriptScroll.ts). */
  needsYou: boolean;
  destination?: "question" | "approval";
  /** Upgrades the pill to the danger tone/label - a failed turn the reader
   * hasn't seen yet (see useTranscriptScroll.ts's error anchor). Outranks
   * needsYou when both are true. Defaults to false so an existing caller
   * that only knows about count/needsYou is unaffected. */
  error?: boolean;
  /** Direction for the chevron arrow. Defaults to "down" to point toward new
   * content below the viewport. Set to "up" when the anchor (failed turn)
   * being jumped to is above the current scroll position. */
  pillArrowDirection?: "up" | "down";
  /** Scrolls to bottom and clears the pill's count/error state; the pill itself stays
   * visible until the landing confirms arrival (a manual return to bottom clears it independently). */
  onClick: () => void;
}

// Whether the pill would render anything for these inputs: the pill's one
// render gate, shared with ConversationBody's slot-mounting decision so the
// two cannot drift. count alone is not the gate: a turn's failed settle stamp
// on the real wire carries no items (turn/completed's EventError path -
// itemsView:"", no items array), so a genuinely unseen failure can arrive
// with count still 0 - the failure is itself the news, not the (absent) item
// count. And scrolled-back-with-nothing-new is the pill's primary case (the
// `visible` prop), not an edge: the reader needs the jump-to-latest offer
// even when no items ever arrived while away.
export function newContentPillVisible({
  visible,
  count,
  error,
}: {
  visible?: boolean;
  count: number;
  error?: boolean;
}): boolean {
  return visible === true || count > 0 || error === true;
}

export function NewContentPill({
  count,
  visible = false,
  needsYou,
  destination,
  error = false,
  pillArrowDirection = "down",
  onClick,
}: NewContentPillProps) {
  if (!newContentPillVisible({ visible, count, error })) return null;
  const kind = error ? "failed-turn" : needsYou ? "needs-you" : count > 0 ? "count" : "latest";

  const Arrow = pillArrowDirection === "up" ? ArrowUp : ArrowDown;
  const label = {
    "needs-you": `Jump to ${destination ?? "latest"}`,
    "failed-turn": "Jump to failed turn",
    count: `Jump to latest, ${count} new ${count === 1 ? "item" : "items"}`,
    latest: "Jump to latest message",
  }[kind];
  return (
    <IconButton
      variant={error ? "dangerQuiet" : "secondary"}
      label={label}
      title={label}
      icon={<Arrow size={18} aria-hidden />}
      badge={kind === "count" ? { count, tone: "neutral" } : undefined}
      data-testid="new-content-pill"
      data-kind={kind}
      onClick={onClick}
    />
  );
}
