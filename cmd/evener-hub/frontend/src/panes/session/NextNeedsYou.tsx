// The main session owns the queue, even when an inspector takes focus.
// It owns only "the list is open" and "a pointer hold is in progress"; every
// session list, ordering, validity and navigation decision belongs to the
// shared needs-you controller.

import {
  ACTIONS,
  attentionState,
  displayBindingFor,
  formatSequence,
  type NavigationSessionSummary,
} from "@evener/appwire-client";
import { ArrowRight, ChevronDown } from "lucide-react";
import type { ReactElement, KeyboardEvent as ReactKeyboardEvent, MouseEvent as ReactMouseEvent } from "react";
import { useCallback, useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";
import { useStore } from "zustand";
import { keybindingsRegistry } from "../../keybindings/appRegistry";
import { ApprovalPreview } from "../../shell/ApprovalPreview";
import { useOptionalNeedsYou, useOptionalNeedsYouController } from "../../shell/NeedsYouProvider";
import type { NeedsYouChoice, NeedsYouSnapshot } from "../../shell/needsYouActions";
import { Button, IconButton, ListRow, Popover } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { useLongPress } from "../../widgets/internal/useLongPress";
import styles from "./nextNeedsYou.module.css";

export interface NextNeedsYouProps {
  sessionRef: string;
  viewId: string;
  hidden: boolean;
}

// Whether the control has anything to offer right now: the one predicate both
// the control's own render gate and ConversationBody's slot-mounting decision
// read, so a control with nothing to show never pads the stack it floats in.
// "Needs you" is a claim that a session is waiting on the reader, so only a
// session to offer earns it: a resolved next session, or a row other than the
// one being read, or a page reporting more of the queue behind the rows already
// loaded. Waiting on a read, a read that failed, and a manifest count with no
// row behind it are all states where nothing is known to need the reader, and
// the manifest's count on its own is not evidence - it refreshes on its own
// schedule and can lag a queue that drained.
export function nextNeedsYouVisible(snapshot: NeedsYouSnapshot, sessionRef: string, hidden: boolean): boolean {
  if (hidden || snapshot.blocked) return false;
  if (snapshot.nextRef !== null) return true;
  // No resolved successor, but another page still to read: the last loaded row
  // has no known successor until that page arrives (see resolveNextRef), so the
  // control is how the reader asks for it. The page's own remaining count is
  // evidence of that queue on its own, and it survives a page the hub trimmed
  // to fit. A queue whose only loaded row is the reader's own and which reports
  // nothing behind it has no session to offer, so it mounts nothing.
  return (
    snapshot.canLoadMore &&
    (snapshot.remaining > 0 || snapshot.choices.some((choice) => choice.summary.ref !== sessionRef))
  );
}

// The same decision as one subscribed boolean, for consumers far larger than
// the control itself (ConversationBody). The controller comes from the stable
// controller-only context: the full needs-you value changes on every queue
// snapshot - loading toggles, refreshState cycles, palette and modal
// blocked-flips - and reading it would re-render the whole pane on every one
// of those, so here Object.is on one boolean decides the re-render instead.
// `hidden` is the caller's own gate (IME composition, a pending question or
// approval) and changes re-render the caller itself, so the closure below
// always reads the current value; the controller is stable across snapshot
// changes, so the subscription itself does not churn.
export function useNextNeedsYouMount(sessionRef: string, hidden: boolean): boolean {
  const controller = useOptionalNeedsYouController();
  const subscribe = useCallback((listener: () => void) => controller?.subscribe(listener) ?? (() => {}), [controller]);
  const getMount = useCallback(
    () => (controller ? nextNeedsYouVisible(controller.getSnapshot(), sessionRef, hidden) : false),
    [controller, sessionRef, hidden],
  );
  return useSyncExternalStore(subscribe, getMount, getMount);
}

const CLASS = {
  root: requireClass(styles.root, "nextNeedsYou.module.css", "root"),
  nextSlot: requireClass(styles.nextSlot, "nextNeedsYou.module.css", "nextSlot"),
  nextStack: requireClass(styles.nextStack, "nextNeedsYou.module.css", "nextStack"),
  nextLead: requireClass(styles.nextLead, "nextNeedsYou.module.css", "nextLead"),
  nextLabel: requireClass(styles.nextLabel, "nextNeedsYou.module.css", "nextLabel"),
  list: requireClass(styles.list, "nextNeedsYou.module.css", "list"),
};

function attentionReason(summary: NavigationSessionSummary): string | undefined {
  const cls = attentionState(summary.state, {
    askPending: summary.ask_pending === true,
    approvalPending: summary.approval_pending === true,
    awaitingAnswer: summary.awaiting_answer === true,
  });
  if (cls === "failed") return "failure";
  if (cls === "approval") return "approval";
  if (cls === "question") return "question";
  if (cls === "awaitingAnswer") return "awaitingAnswer";
  if (summary.approval_pending) return "approval";
  if (summary.ask_pending) return "question";
  if (summary.awaiting_answer) return "awaitingAnswer";
  if (summary.failure) return "failure";
  return undefined;
}

function attentionReasonLabel(reason: string | undefined): string | undefined {
  if (reason === "approval") return "Approval pending";
  if (reason === "question") return "Question pending";
  if (reason === "awaitingAnswer") return "Waiting for you";
  if (reason === "failure") return "Failed";
  return undefined;
}

function rowMeta(choice: NeedsYouChoice, reason: string | undefined) {
  if (choice.selectable) {
    if (reason === "approval") return <ApprovalPreview session={choice.summary} />;
    const question = reason === "question" ? choice.summary.question?.text.trim() : undefined;
    return question || attentionReasonLabel(reason);
  }
  if (choice.refreshState === "removed") return "No longer waiting";
  if (choice.refreshState === "failed") return "Couldn't refresh";
  if (choice.refreshState === "refreshing") return "Refreshing";
  return undefined;
}

// A menu is a set of stationary targets. Keep the original rows where
// the reader found them, refresh their data, and append new arrivals. The
// next opening starts again in the current sidebar order.
function useMenuChoices(snapshot: NeedsYouSnapshot, sessionRef: string, open: boolean) {
  const [slots, setSlots] = useState<NeedsYouChoice[]>([]);
  const live = snapshot.choices.filter((choice) => choice.summary.ref !== sessionRef);
  useLayoutEffect(() => {
    if (!open) {
      setSlots((prior) => (prior.length ? [] : prior));
      return;
    }
    setSlots((prior) => {
      const byRef = new Map(prior.map((choice) => [choice.summary.ref, choice]));
      for (const choice of snapshot.choices) {
        if (choice.summary.ref !== sessionRef) byRef.set(choice.summary.ref, choice);
      }
      return [...byRef.values()];
    });
  }, [open, sessionRef, snapshot.choices]);
  if (!open || !slots.length) return live;
  const current = new Map(live.map((choice) => [choice.summary.ref, choice]));
  return slots.map(
    (choice): NeedsYouChoice =>
      current.get(choice.summary.ref) ?? { ...choice, selectable: false, refreshState: "removed" },
  );
}

export function NextNeedsYou(props: NextNeedsYouProps): ReactElement | null {
  const needsYou = useOptionalNeedsYou();
  if (needsYou === null) return null;
  return <OwnedNextNeedsYou {...props} needsYou={needsYou} />;
}

function OwnedNextNeedsYou({
  sessionRef,
  viewId,
  hidden,
  needsYou,
}: NextNeedsYouProps & { needsYou: NonNullable<ReturnType<typeof useOptionalNeedsYou>> }): ReactElement | null {
  const { controller, snapshot } = needsYou;
  const shortcut = useStore(keybindingsRegistry, (s) => displayBindingFor(s.bindings, ACTIONS.nextNeedsYou)?.chord);
  const [listOpen, setListOpen] = useState(false);
  const listOpenRef = useRef(listOpen);
  listOpenRef.current = listOpen;
  const restoreFocusRef = useRef(false);

  const closeList = useCallback((restoreFocus: boolean) => {
    restoreFocusRef.current = restoreFocus;
    setListOpen(false);
  }, []);

  const openList = useCallback(() => {
    restoreFocusRef.current = false;
    setListOpen(true);
  }, []);

  // Count live destinations rather than the manifest or any rows held in
  // place during interaction. Keep the menu open as its queue shrinks.
  const hasAlternatives =
    snapshot.canLoadMore || snapshot.choices.filter((choice) => choice.summary.ref !== sessionRef).length > 1;
  const showMenu = hasAlternatives || listOpen;
  const longPress = useLongPress({
    onLongPress: openList,
    enabled: hasAlternatives && !listOpen,
    cancelOnVisibilityHidden: true,
  });
  const cancelLongPress = longPress.cancel;
  const consumeLongPressClick = longPress.consumeClick;

  const visible = nextNeedsYouVisible(snapshot, sessionRef, hidden);
  const [over, setOver] = useState(false);
  const [focused, setFocused] = useState(false);
  const [heldRef, setHeldRef] = useState<string | null>(null);
  const pressedRef = useRef<string | undefined>(undefined);
  const holding = visible && (over || focused || listOpen);
  const held = holding && snapshot.choices.find((choice) => choice.summary.ref === heldRef);
  const nextChoice = held || snapshot.choices.find((choice) => choice.summary.ref === snapshot.nextRef);
  const target = nextChoice?.summary.ref;
  useLayoutEffect(() => {
    setHeldRef(holding && target ? target : null);
    if (holding && target) return controller.holdNext(target);
  }, [controller, holding, target]);
  useLayoutEffect(() => {
    if (visible) return;
    setFocused(false);
    setOver(false);
    pressedRef.current = undefined;
  }, [visible]);
  const nextTitle = nextChoice?.summary.title?.trim() ?? "";
  const otherChoices = useMenuChoices(snapshot, sessionRef, listOpen);

  const nextRef = useRef<HTMLButtonElement>(null);
  const moreRef = useRef<HTMLButtonElement>(null);
  const listRef = useRef<HTMLElement>(null);
  const moreFocused = useRef(false);

  // This menu grows upward. Give new arrivals scroll room inside its
  // original footprint so an insertion cannot move a row under a finger.
  const anchorList = useCallback((list: HTMLElement | null) => {
    listRef.current = list;
    if (!list?.offsetHeight) return;
    list.style.width = `${list.offsetWidth}px`;
    list.style.height = `${list.offsetHeight}px`;
  }, []);

  // A live update may retire the focused dropdown before it was opened.
  useLayoutEffect(() => {
    if (showMenu || !moreFocused.current) return;
    moreFocused.current = false;
    const next = nextRef.current;
    if (next && next.ownerDocument.activeElement === next.ownerDocument.body) next.focus();
  }, [showMenu]);

  function handleNextClick(event: ReactMouseEvent<HTMLButtonElement>) {
    // The one click a completed hold still emits belongs to the hold.
    const requested = pressedRef.current ?? target;
    pressedRef.current = undefined;
    if (consumeLongPressClick(event)) return;
    if (listOpenRef.current) closeList(false);
    void controller.next(requested);
  }

  function handleListKeyDown(event: ReactKeyboardEvent<HTMLElement>) {
    if (event.key !== "Escape") return;
    event.preventDefault();
    event.stopPropagation();
    closeList(true);
  }

  // A visible-to-hidden transition cancels the pending UI intent. A later
  // keyboard action is still governed by the shell's editable-target policy;
  // this component installs no global shortcut handler.
  const wasVisibleRef = useRef(visible);
  useLayoutEffect(() => {
    const wasVisible = wasVisibleRef.current;
    wasVisibleRef.current = visible;
    if (!wasVisible || visible) return;
    // The control's own pending intent (a hold, an open list) ends here. The
    // shared controller additionally drops any deferred navigation it owns so
    // a late reply cannot act for a control the reader can no longer see.
    controller.cancel();
    cancelLongPress();
    restoreFocusRef.current = false;
    if (listOpenRef.current) setListOpen(false);
  }, [visible, controller, cancelLongPress]);

  // Focus moves into the independent list when it opens.
  useEffect(() => {
    if (!listOpen) return;
    const list = listRef.current;
    if (!list) return;
    const first = list.querySelector<HTMLElement>('button:not([disabled]):not([aria-disabled="true"])');
    (first ?? list).focus();
  }, [listOpen]);

  // The queue can change under keyboard focus. Keep a surviving choice,
  // otherwise advance to its nearest enabled neighbour, including Load more.
  // Never pull focus back from another control the reader deliberately used.
  const focusedItem = useRef<{ node: HTMLElement; index: number } | null>(null);
  useLayoutEffect(() => {
    const list = listRef.current;
    const previous = focusedItem.current;
    if (!listOpen || !list) {
      focusedItem.current = null;
      return;
    }
    if (!previous) return;
    const doc = list.ownerDocument;
    const active = doc.activeElement;
    const lost = active === doc.body && (!previous.node.isConnected || previous.node.matches(":disabled"));
    if (!lost && active !== previous.node) return;
    const rows = Array.from(list.querySelectorAll("button"));
    const enabled = (row: HTMLButtonElement) => !row.disabled && row.getAttribute("aria-disabled") !== "true";
    if (previous.node !== list && !lost && previous.node.matches('button:not(:disabled):not([aria-disabled="true"])'))
      return;
    const candidate = rows.slice(previous.index).find(enabled) ?? rows.slice(0, previous.index).reverse().find(enabled);
    (candidate ?? list).focus();
  });

  // Escape restores the trigger once the panel has unmounted. Outside and
  // scroll dismissal leave focus wherever the click or scroll put it.
  useEffect(() => {
    if (listOpen) return;
    if (!restoreFocusRef.current) return;
    restoreFocusRef.current = false;
    (moreRef.current ?? nextRef.current)?.focus();
  }, [listOpen]);

  // closeOnScroll=false preserves the list's own scrolling, so outer scroll
  // and resize dismissal is this component's. The anchor disappearing ends
  // the panel with the component.
  useEffect(() => {
    if (!listOpen) return;
    // The trigger's own window: a conversation in a Dockview popout scrolls and
    // resizes there, and the list lives there too.
    const view = moreRef.current?.ownerDocument?.defaultView ?? window;
    // Composer blur resizes the transcript and scrolls it to the live edge.
    // Only a scroll ancestor of this trigger can detach the menu.
    const onScroll = (event: Event) => {
      const target = event.target;
      if (target instanceof view.Node && !target.contains(moreRef.current)) return;
      closeList(false);
    };
    const onResize = () => closeList(false);
    view.addEventListener("scroll", onScroll, true);
    view.addEventListener("resize", onResize);
    return () => {
      view.removeEventListener("scroll", onScroll, true);
      view.removeEventListener("resize", onResize);
    };
  }, [listOpen, closeList]);

  if (!visible) return null;

  const nextAccessibleName = nextTitle ? `Next in Needs you: ${nextTitle}` : "Next in Needs you";

  return (
    <div className={CLASS.root} data-testid="next-needs-you" data-view-id={viewId} data-session-ref={sessionRef}>
      <div className={CLASS.nextSlot} onPointerEnter={() => setOver(true)} onPointerLeave={() => setOver(false)}>
        <Button
          variant="secondary"
          size="md"
          wrap
          ref={nextRef}
          data-testid="next-needs-you-next"
          aria-label={nextAccessibleName}
          title={shortcut ? `${nextAccessibleName} (${formatSequence(shortcut)})` : nextAccessibleName}
          {...longPress.handlers}
          onFocus={() => setFocused(true)}
          onBlur={() => setFocused(false)}
          onPointerDownCapture={() => {
            setOver(true);
            pressedRef.current = target;
          }}
          onPointerCancelCapture={() => {
            pressedRef.current = undefined;
            setOver(false);
          }}
          onKeyDown={(event) => {
            if ((event.key === "Enter" || event.key === " ") && !event.repeat) pressedRef.current = target;
          }}
          onClick={handleNextClick}
        >
          <span className={CLASS.nextStack}>
            <span className={CLASS.nextLead}>Next in Needs you</span>
            <ArrowRight size={15} aria-hidden="true" />
            {nextTitle && <span className={CLASS.nextLabel}>{nextTitle}</span>}
          </span>
        </Button>
      </div>
      {showMenu && (
        <Popover
          open={listOpen}
          onClose={() => closeList(false)}
          preferAbove
          autoFocus={false}
          closeOnScroll={false}
          data-testid="next-needs-you-list"
          trigger={
            <IconButton
              ref={moreRef}
              onFocus={() => {
                moreFocused.current = true;
              }}
              onBlur={() => {
                moreFocused.current = false;
              }}
              data-testid="next-needs-you-more"
              label="More sessions needing you"
              aria-haspopup="true"
              aria-expanded={listOpen}
              icon={<ChevronDown size={16} />}
              variant="secondary"
              size="md"
              onClick={() => {
                if (listOpenRef.current) closeList(false);
                else openList();
              }}
            />
          }
        >
          <section
            ref={anchorList}
            className={CLASS.list}
            aria-label="Needs you sessions"
            tabIndex={-1}
            onFocus={(event) => {
              const list = event.currentTarget;
              const node = event.target;
              const index = Array.from(list.querySelectorAll<HTMLElement>("button")).indexOf(node);
              focusedItem.current = { node, index: Math.max(0, index) };
            }}
            onKeyDown={handleListKeyDown}
          >
            {otherChoices.map((choice) => {
              const reason = attentionReason(choice.summary);
              return (
                <ListRow
                  key={choice.summary.ref}
                  data-testid="next-needs-you-row"
                  data-ref={choice.summary.ref}
                  data-reason={reason}
                  variant="plain"
                  label={choice.summary.title || choice.summary.ref}
                  meta={rowMeta(choice, reason)}
                  data-refresh-state={choice.refreshState ?? undefined}
                  aria-disabled={choice.selectable ? undefined : "true"}
                  onSelect={() => {
                    closeList(false);
                    controller.select(choice.summary.ref);
                  }}
                />
              );
            })}
            {snapshot.canLoadMore && (
              <Button
                variant="quiet"
                size="sm"
                data-testid="next-needs-you-load-more"
                disabled={snapshot.loading}
                onClick={() => void controller.loadMore()}
              >
                Load more
              </Button>
            )}
          </section>
        </Popover>
      )}
    </div>
  );
}
