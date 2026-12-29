// Sandbox escalation cards (M7): "the tool-exec goroutine blocks until
// answered via evener/sandbox/escalation/resolve" (docs/appwire-protocol.md).
// Fully interactive - approve/deny actually call the wire method - and
// mounted at the SESSION level (Session.tsx renders SandboxEscalationRail),
// deliberately not inside the transcript tree. Ground truth for why a
// transcript mount is structurally impossible (see the wave-4 task-3
// report for the full trail, condensed here):
//
//   - evener/sandbox/escalation/requested and EvenerThread.pendingEscalations
//     are thread-level (a raw notification + a snapshot list on the
//     hydrate response), never a ThreadItem. R3 projects both into
//     ThreadModel.pendingEscalations (protocol/reducer.ts's hydrateThread
//     seeds it from the snapshot; applyNotification's own case keeps it
//     live-updated) - this file reads that model instead of tracking its
//     own local copy.
//   - Neither ItemRenderProps nor ToolRenderProps carries a ref or the
//     owning ThreadModel (ToolCallItem.tsx receives `turn` but drops it
//     before calling a descriptor's body), so there is no
//     registerToolRenderer/registerItemRenderer integration point for a
//     thread-level card at all - every other T3 surface hangs off a tool
//     call item; this one structurally can't.
//   - The legacy renderer mounts this as a direct sibling of turns in the
//     conversation container (appendSandboxEscalation), not nested in any
//     tool row - confirming it was never meant to be item-scoped even in
//     the original design.
//
// Given that, this file owns the card + data hook and Session.tsx owns the
// mount (a Session.tsx-level slot is outside transcript/tools/**'s
// ownership).  Reading off the shared
// threads store (rather than a private subscription) also means a second
// browser tab/the CLI resolving the SAME escalation converges once this
// client's own next snapshot or live notification touches that model -
// still no "escalation resolved" broadcast on the wire (only this client's
// own successful resolve() removes its local copy - see stores/threads.ts's
// resolveEscalation), but no worse than before, and the common cold-open
// case now works without any resolve happening at all.

import type { SandboxEscalationRequested } from "@evener/appwire-client";
import { sessionActionError } from "@evener/appwire-client";
import {
  createContext,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
} from "react";
import { useCardPrimaryAction } from "../../../../keybindings/cardPrimaryAction";
import { threadsStore, useThreadsStore } from "../../../../stores/threads";
import { Button, Card, InlineNotice } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { SkipDecision } from "../../SkipDecision";
import styles from "./sandboxescalation.module.css";

const CLASS = {
  content: requireClass(styles.content, "sandboxescalation.module.css", "content"),
  rail: requireClass(styles.rail, "sandboxescalation.module.css", "rail"),
  label: requireClass(styles.label, "sandboxescalation.module.css", "label"),
  body: requireClass(styles.body, "sandboxescalation.module.css", "body"),
  actions: requireClass(styles.actions, "sandboxescalation.module.css", "actions"),
};

export interface SandboxEscalationCardProps {
  escalation: SandboxEscalationRequested;
  onApprove(): void;
  onDeny(): void;
  resolved: boolean;
  error?: string;
}

// SandboxEscalationCard is deliberately styled and labeled as a HARNESS
// prompt, never a model message - mirrors the legacy card's own stated
// intent (renderer.js's appendSandboxEscalation comment): the model can
// neither emit nor influence this card, so a human reading it should
// never mistake it for something the agent said.
//
// Amber envelope, not a neutral Card (reviewed UX fix): this is a BLOCKING
// approval - the tool-exec goroutine is parked waiting on it - the app's
// SECOND "a human is needed right now" moment after askDock's ask batch, so
// it gets the same Card tone="attention" container.
//
// Mod+Enter approves (handleKeyDown below) from anywhere in the card except
// a focused button, whose keys belong to that button: the chord from Deny
// must never grant. Escape deliberately does NOT deny - denial must never be
// one accidental keypress away, so Deny stays mouse/tab-reachable only.
export function SandboxEscalationCard({ escalation, onApprove, onDeny, resolved, error }: SandboxEscalationCardProps) {
  const handlePrimaryChord = useCardPrimaryAction({ onPrimary: onApprove, enabled: !resolved });
  const handleKeyDown = (event: ReactKeyboardEvent) => {
    if ((event.target as HTMLElement | null)?.closest?.("button") != null) return;
    handlePrimaryChord(event);
  };

  return (
    // role="group" + Mod+Enter's onKeyDown makes this an interactive
    // grouping, not a hand-rolled generic <div> - the WAI-ARIA "group"
    // role is the right one for a set of controls with a shared
    // keybinding, and there is no native element for it. tabIndex={-1}
    // makes the card itself the arrival focus target (see the rail's
    // autofocus effect) without adding a Tab stop.
    <Card
      tone="attention"
      role="group"
      aria-label="Sandbox approval"
      tabIndex={-1}
      onKeyDown={handleKeyDown}
      data-sandbox-escalation-card
    >
      <div className={CLASS.content}>
        <div className={CLASS.label}>Sandbox approval — requested by evener, not the agent</div>
        {/* deniedPath is where an approval lands, every symlink in its parent
          resolved; requestedPath is the agent's own spelling, present only
          when a symlink made the two differ. */}
        <div className={CLASS.body}>
          The sandbox blocked {escalation.tool} from accessing {escalation.deniedPath}
          {escalation.requestedPath ? ` (requested as ${escalation.requestedPath})` : ""} [--sandbox {escalation.mode}].
          Allow this one action?
        </div>
        {/* A failed resolve is a real error, so it takes the shared danger
          notice; the card is already a labelled group, so the notice stays
          silent rather than opening a second live region. */}
        {error !== undefined && (
          <InlineNotice tone="danger" live="off" title="Failed" data-testid="sandbox-escalation-error">
            {error}
          </InlineNotice>
        )}
        <div className={CLASS.actions}>
          <Button variant="primary" size="sm" onClick={onApprove} disabled={resolved}>
            Allow
          </Button>
          <Button variant="danger" size="sm" onClick={onDeny} disabled={resolved}>
            Deny
          </Button>
          <SkipDecision disabled={resolved} />
        </div>
      </div>
    </Card>
  );
}

export interface UseSandboxEscalationsResult {
  pending: SandboxEscalationRequested[];
  resolve(escalationId: string, approve: boolean): Promise<void>;
}

const NO_PENDING_ESCALATIONS: SandboxEscalationRequested[] = [];

// True when `element` is a text-entry surface a reader could be mid-keystroke
// in - a plain <input>/<textarea> or anything marked contenteditable (the
// composer's own editable surface). Used by the autofocus effect below to
// never yank focus off whatever the reader is actively typing into.
function isEditableElement(element: Element | null): boolean {
  if (element === null) return false;
  const tag = element.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA") return true;
  return (element as HTMLElement).isContentEditable === true;
}

// useSandboxEscalations reads `ref`'s tracked ThreadModel.pendingEscalations
// (snapshot-seeded at hydrate, live-updated by evener/sandbox/escalation/
// requested - both protocol/reducer.ts's job) and delegates resolve() to
// the threads store's own resolveEscalation action. `ref` must already be
// ensureThread'd by something else (a real session pane) - this hook only
// reads the shared model, it does not hydrate one of its own.
export function useSandboxEscalations(ref: string): UseSandboxEscalationsResult {
  const pending = useThreadsStore((s) => s.threads.get(ref)?.pendingEscalations ?? NO_PENDING_ESCALATIONS);

  const resolve = useCallback(
    (escalationId: string, approve: boolean) => threadsStore.getState().resolveEscalation(ref, escalationId, approve),
    [ref],
  );

  return { pending, resolve };
}

function useEscalationInteractionState() {
  const [resolving, setResolving] = useState<Set<string>>(new Set());
  const [errors, setErrors] = useState<Map<string, string>>(new Map());
  const inFlight = useRef(new Set<string>());
  return { resolving, setResolving, errors, setErrors, inFlight };
}

const EscalationInteractionContext = createContext<{
  sessionRef: string;
  state: ReturnType<typeof useEscalationInteractionState>;
} | null>(null);

/** The conversation owns pending decisions across presentation-only rail remounts. */
export function SandboxEscalationOwner({ sessionRef, children }: { sessionRef: string; children: ReactNode }) {
  const state = useEscalationInteractionState();
  return (
    <EscalationInteractionContext.Provider value={{ sessionRef, state }}>
      {children}
    </EscalationInteractionContext.Provider>
  );
}

// SandboxEscalationRail is the ready-to-mount combination of the hook and
// the card, one per pending escalation - whoever owns the actual mount
// point (see this file's own header) needs only render
// <SandboxEscalationRail sessionRef={sessionRef} />. The prop is
// `sessionRef`, not `ref` - the latter is reserved (React would try to
// interpret a plain string value as an actual ref attempt).
export function SandboxEscalationRail({ sessionRef }: { sessionRef: string }) {
  const owner = useContext(EscalationInteractionContext);
  if (owner?.sessionRef === sessionRef) return <SandboxEscalationContent sessionRef={sessionRef} state={owner.state} />;
  return (
    <SandboxEscalationOwner key={sessionRef} sessionRef={sessionRef}>
      <SandboxEscalationRail sessionRef={sessionRef} />
    </SandboxEscalationOwner>
  );
}

function SandboxEscalationContent({
  sessionRef,
  state,
}: {
  sessionRef: string;
  state: ReturnType<typeof useEscalationInteractionState>;
}) {
  const { pending, resolve } = useSandboxEscalations(sessionRef);
  // Tracks escalations with a resolve() request currently in flight, so a
  // card disables the instant it's clicked rather than only once the
  // response arrives. The conversation owner retains this state when a
  // presentation change remounts the rail. resolve() removes a settled
  // escalation from `pending` entirely.
  const { resolving, setResolving, errors, setErrors, inFlight } = state;
  // Tracks the last resolve() failure per escalation, so a rejection - the
  // sandbox unreachable, the wire request itself failing - surfaces on the
  // card instead of becoming an unhandled rejection (onApprove/onDeny below
  // call handleResolve fire-and-forget). Cleared at the start of every new
  // attempt so a retry never shows a stale message while it's in flight, and
  // a SUCCESSFUL resolve never has to clear it explicitly: resolve() itself
  // drops the escalation from `pending`, which unmounts the card.

  // Focuses the first pending card itself the moment an escalation arrives
  // (empty -> non-empty), edge-triggered on pending.length exactly like
  // AskDock.tsx's own dock-activation effect - so a LATER escalation that
  // only grows an already-open rail never steals focus from a card already
  // on screen. The card arrives at a moment the agent chooses, so focus
  // lands on the non-actionable card, never on Allow: a Space or Enter the
  // reader aimed elsewhere grants nothing, Tab reaches Allow in one step,
  // and Mod+Enter from the card approves. A plain [data-sandbox-escalation-card]
  // query on the rail's own root finds the first card without threading a
  // ref down into SandboxEscalationCard for a one-time action.
  //
  // Skipped entirely while the reader is mid-keystroke in an editable surface
  // (the composer's textarea, most likely): this same edge fires on mount as
  // well as empty->non-empty, and moving focus out of text entry would drop
  // the reader's next keystrokes.
  const railRef = useRef<HTMLDivElement>(null);
  const wasEmptyRef = useRef(true);
  useEffect(() => {
    const isEmpty = pending.length === 0;
    const wasEmpty = wasEmptyRef.current;
    wasEmptyRef.current = isEmpty;
    if (!wasEmpty || isEmpty) return;
    if (isEditableElement(document.activeElement)) return;
    railRef.current?.querySelector<HTMLElement>("[data-sandbox-escalation-card]")?.focus();
  }, [pending.length]);

  async function handleResolve(escalationId: string, approve: boolean) {
    if (inFlight.current.has(escalationId)) return;
    inFlight.current.add(escalationId);
    setResolving((prev) => new Set(prev).add(escalationId));
    setErrors((prev) => {
      if (!prev.has(escalationId)) return prev;
      const next = new Map(prev);
      next.delete(escalationId);
      return next;
    });
    try {
      await resolve(escalationId, approve);
    } catch (err) {
      setErrors((prev) => new Map(prev).set(escalationId, sessionActionError("Couldn't resolve", err)));
    } finally {
      inFlight.current.delete(escalationId);
      setResolving((prev) => {
        const next = new Set(prev);
        next.delete(escalationId);
        return next;
      });
    }
  }

  // Nothing pending renders nothing at all - not even the sticky rail
  // wrapper, which would otherwise sit in the scroll body as an empty,
  // zero-height sticky element.
  if (pending.length === 0) return null;

  return (
    <div className={CLASS.rail} ref={railRef}>
      {pending.map((escalation) => (
        <SandboxEscalationCard
          key={escalation.escalationId}
          escalation={escalation}
          onApprove={() => void handleResolve(escalation.escalationId, true)}
          onDeny={() => void handleResolve(escalation.escalationId, false)}
          resolved={resolving.has(escalation.escalationId)}
          error={errors.get(escalation.escalationId)}
        />
      ))}
    </div>
  );
}
