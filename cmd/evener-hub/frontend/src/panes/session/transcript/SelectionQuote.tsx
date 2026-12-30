// Adapted from Beautiful UI's Selection Actions (beautifului.dev, MIT © 2026 Shane Levine) — see LICENSES/beautiful-ui.txt.
//
// A small floating action bar that appears near a text selection made
// inside transcript MESSAGE content (never chrome, never the composer) and
// offers a short list of actions to run against the selected text. Conversation
// Body supplies Quote in reply plus the two clipboard actions (formatted HTML
// and Markdown), and `actions` is a list so a future action is just another
// entry, not a structural change here.
//
// Containment (jsdom has no real selection/layout - see this component's
// own test file header) is decided purely off DOM shape, not a live text
// search: selectionQuoteLogic.ts's messageContentElement walks up from the
// selection's own commonAncestorContainer looking for the nearest
// data-view-anchor-message="true" wrapper - the SAME attribute TurnBlock.tsx
// and Session.tsx already stamp on every message item (both view modes), so
// this file needs no new DOM marker convention and never touches
// transcript/messages/ itself. A selection anywhere else under
// `containerRef` - a turn separator, the seen divider, an action-group
// summary - reports "not message content" and the bar never shows.
//
// Listening: `pointerup` inside the container catches the common
// mouse/touch drag-to-select gesture immediately; `selectionchange`
// (debounced) is the fallback that also catches keyboard selection
// (Shift+Arrow) and selection CLEARING (a click elsewhere collapses the
// range, which this same handler reads as "hide the bar" - no separate
// outside-click listener is needed). `mousedown` on the bar itself is
// preventDefault()'d so pressing its own button never collapses the
// selection out from under the click that is about to read it. The bar is
// `position: fixed` and positioned once per selection (see the useLayoutEffect
// below) - it does NOT track scroll, so a capture-phase `scroll` listener on
// document dismisses it on any scroll (the transcript pane, a nested
// scroller, anywhere) rather than leaving it floating over content it no
// longer points at.
import { ACTIONS } from "@evener/appwire-client";
import { type ReactNode, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { keybindingsRegistry } from "../../../keybindings/appRegistry";
import { installKeybindings } from "../../../shell/installKeybindings";
import { Button } from "../../../widgets";
import { ownerDocumentOf } from "../../../widgets/internal/documentRealm";
import { requireClass } from "../../../widgets/internal/requireClass";
import { usePresence } from "../../../widgets/internal/usePresence";
import { type SelectionFormats, selectionFormatsForMessageRanges } from "./selectionClipboard";
import {
  clampToBounds,
  type MessageContentRange,
  messageContentElement,
  messageContentRanges,
} from "./selectionQuoteLogic";
import styles from "./selectionquote.module.css";

export interface SelectionAction {
  label: string;
  icon?: ReactNode;
  keyboardShortcut?: boolean;
  isAvailable?: (selection: SelectionFormats) => boolean;
  onInvoke: (selection: SelectionFormats) => void | Promise<void>;
}

export interface SelectionQuoteProps {
  containerRef: React.RefObject<HTMLElement | null>;
  ownerDocument?: Document;
  actions: SelectionAction[];
}

const CLASS = {
  bar: requireClass(styles.bar, "selectionquote.module.css", "bar"),
};

// Debounce window for the selectionchange fallback - long enough to coalesce
// a keyboard selection's own rapid-fire events, short enough that the bar
// still feels immediate once the gesture settles.
const SELECTIONCHANGE_DEBOUNCE_MS = 150;

// Used only until the bar's own element has been measured once (the
// useLayoutEffect below); close enough to the real rendered size (a few quiet
// buttons, --space-1 padding) that the first paint doesn't visibly jump once
// the real measurement lands.
const ESTIMATED_BAR_SIZE = { width: 260, height: 32 };

interface CapturedSelection extends SelectionFormats {
  rect: DOMRect;
  ownerDocument: Document;
}

function keyEventDocument(event: KeyboardEvent): Document | null {
  const target = event.target;
  if (target !== null && typeof target === "object" && "nodeType" in target) {
    const node = target as Node;
    if (node.nodeType === 9) return node as Document;
    return node.ownerDocument;
  }
  return event.view?.document ?? null;
}

export function SelectionQuote({ containerRef, ownerDocument, actions }: SelectionQuoteProps) {
  const [selection, setSelection] = useState<CapturedSelection | null>(null);
  const [position, setPosition] = useState<{ x: number; y: number } | null>(null);
  const barRef = useRef<HTMLDivElement>(null);
  // The bar floats out when the selection goes (the Float recipe) and keeps
  // showing the selection and place it had while it leaves.
  const { mounted, phase } = usePresence(selection !== null && position !== null, barRef);
  const shownRef = useRef<{ selection: CapturedSelection; position: { x: number; y: number } } | null>(null);
  if (selection && position) shownRef.current = { selection, position };
  // Read by the selection.quote action below without making `actions` an
  // effect dependency - every caller (ConversationBody included) passes a
  // fresh array literal each render, and re-registering the action on every
  // render for that reason alone would be wasteful (same idiom as
  // Composer.tsx's own textRef, kept live without being a dependency).
  const actionsRef = useRef(actions);
  actionsRef.current = actions;
  const hasActions = actions.length > 0;
  useEffect(() => {
    if (!hasActions) setSelection(null);
  }, [hasActions]);
  // Mirrors `selection` state, read (never written) by the selection.quote
  // action - see that registration's own comment for why it reads this ref
  // instead of the setSelection updater's own current-value argument.
  const selectionRef = useRef(selection);
  selectionRef.current = selection;

  // Mod+' invokes the action marked `keyboardShortcut` (Quote in reply) directly
  // against the currently captured selection - the same code path a click on
  // the bar's own button takes, just reachable without a pointer. A no-op when
  // nothing is captured or no action claims the shortcut. The chord is the
  // keybindings dispatcher's; its binding (keybindings/defaults.ts's
  // selection.quote) carries this listener's old policy: strict modifiers
  // (AltGr, reported as ctrlKey+altKey, does not misfire the chord - see
  // MDN's own note on AltGr), no editable-target or modal guard (the old
  // listener had neither), and still yields to a keydown another handler
  // already claimed (defaultPrevented - see OverlayPanel.tsx's own Escape
  // precedent).
  //
  // BLOCKER fix (preserved): onInvoke must NOT run inside a setSelection
  // updater. A setState updater must be a pure function - React calls it
  // twice under StrictMode (see shell/rail/Rail.tsx:323-325's own comment on
  // this exact rule) - so a real double-invoke there ran onInvoke (and so
  // requestQuoteInsert) twice per keypress, silently double-inserting the
  // quote. Reading the current selection from selectionRef (written every
  // render, never inside a state updater) and invoking OUTSIDE setSelection
  // keeps the updater the pure `() => null` it always should have been.
  useEffect(() => {
    installKeybindings();
    // One SelectionQuote mounts per session pane (Session.tsx), so several
    // instances register selection.quote at once. The registry invokes an
    // action's handlers in registration order until one ACCEPTS; returning
    // false when THIS instance holds no captured selection passes the chord
    // to the instance that does - exactly the old per-instance document
    // listeners' semantics (every instance saw the keydown; only the one
    // holding the selection acted). The disposer removes only this
    // instance's registration, so unmounting one pane never deadens ⌘' for
    // the rest.
    return keybindingsRegistry.getState().registerAction(ACTIONS.selectionQuote, (event) => {
      const current = selectionRef.current;
      const shortcut = current
        ? actionsRef.current.find((action) => action.keyboardShortcut && (action.isAvailable?.(current) ?? true))
        : undefined;
      if (!current || !shortcut) return false;
      if (keyEventDocument(event) !== current.ownerDocument) return false;
      shortcut.onInvoke(current);
      setSelection(null);
      return true;
    });
  }, []);

  const evaluate = useCallback(() => {
    const container = containerRef.current;
    if (!container || actionsRef.current.length === 0) {
      setSelection(null);
      return;
    }
    const doc = ownerDocument ?? ownerDocumentOf(container);
    const sel = doc.defaultView?.getSelection() ?? null;
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) {
      setSelection(null);
      return;
    }
    const text = sel.toString();
    if (text.trim() === "") {
      setSelection(null);
      return;
    }
    const selectionRanges: Range[] = [];
    for (let index = 0; index < sel.rangeCount; index += 1) selectionRanges.push(sel.getRangeAt(index));
    const fragments: MessageContentRange[] = [];
    let anchorRange: Range | null = null;
    let containedRoot: HTMLElement | null = null;
    let preserveSelectionText = true;
    for (const selectionRange of selectionRanges) {
      if (!container.contains(selectionRange.startContainer) || !container.contains(selectionRange.endContainer)) {
        preserveSelectionText = false;
        continue;
      }
      if (anchorRange === null) anchorRange = selectionRange;
      const root = messageContentElement(selectionRange.commonAncestorContainer, container);
      if (root === null) {
        preserveSelectionText = false;
      } else if (containedRoot === null) {
        containedRoot = root;
      } else if (containedRoot !== root) {
        preserveSelectionText = false;
      }
      fragments.push(...messageContentRanges(selectionRange, container));
    }
    if (!anchorRange || fragments.length === 0) {
      setSelection(null);
      return;
    }
    const [firstFragment, ...remainingFragments] = fragments;
    if (!firstFragment) {
      setSelection(null);
      return;
    }
    const browserText = preserveSelectionText && containedRoot !== null ? text : undefined;
    const formats = selectionFormatsForMessageRanges([firstFragment, ...remainingFragments], browserText);
    if (!actionsRef.current.some((action) => action.isAvailable?.(formats) ?? true)) {
      setSelection(null);
      return;
    }
    setSelection({
      ...formats,
      rect: anchorRange.getBoundingClientRect(),
      ownerDocument: doc,
    });
  }, [containerRef, ownerDocument]);

  useEffect(() => {
    const container = containerRef.current;
    if (!container) return undefined;
    const doc = ownerDocument ?? ownerDocumentOf(container);

    let debounceTimer: ReturnType<typeof setTimeout> | undefined;
    const debouncedEvaluate = () => {
      if (debounceTimer !== undefined) clearTimeout(debounceTimer);
      debounceTimer = setTimeout(evaluate, SELECTIONCHANGE_DEBOUNCE_MS);
    };
    const handleKeyDown = (event: KeyboardEvent) => {
      // Claim the key only when it actually dismisses a captured selection
      // (Menu/Popover/OverlayPanel's preventDefault precedent): a listener
      // that runs later - the activity sidebar's window-level one - reads
      // defaultPrevented and stands, so one Esc never dismisses two
      // surfaces. With nothing captured the key belongs to everyone else.
      if (event.key === "Escape" && selectionRef.current !== null) {
        event.preventDefault();
        setSelection(null);
      }
    };
    const handleScroll = () => setSelection(null);

    container.addEventListener("pointerup", evaluate);
    doc.addEventListener("selectionchange", debouncedEvaluate);
    doc.addEventListener("keydown", handleKeyDown);
    // Capture phase: a scroll inside any nested scroller (not just document)
    // still fires here on the way down, so the bar dismisses regardless of
    // which element actually scrolled.
    doc.addEventListener("scroll", handleScroll, true);
    return () => {
      if (debounceTimer !== undefined) clearTimeout(debounceTimer);
      container.removeEventListener("pointerup", evaluate);
      doc.removeEventListener("selectionchange", debouncedEvaluate);
      doc.removeEventListener("keydown", handleKeyDown);
      doc.removeEventListener("scroll", handleScroll, true);
    };
  }, [containerRef, evaluate, ownerDocument]);

  // Positions the bar above the selection, centered on it, clamped so it
  // never spills outside the pane's own container rect. Runs after the
  // bar's own DOM exists so its REAL measured size (not ESTIMATED_BAR_SIZE)
  // drives the clamp - a two-pass layout, same idiom a positioned tooltip
  // uses, since the bar's rendered width depends on its label text.
  useLayoutEffect(() => {
    const container = containerRef.current;
    if (!selection || !container) {
      // Kept while a bar is leaving, so the next selection measures from it
      // instead of from nothing; it is never shown without a selection.
      return;
    }
    const containerRect = container.getBoundingClientRect();
    const bar = barRef.current;
    const barSize = bar
      ? { width: bar.offsetWidth || ESTIMATED_BAR_SIZE.width, height: bar.offsetHeight || ESTIMATED_BAR_SIZE.height }
      : ESTIMATED_BAR_SIZE;
    const gapAboveSelection = 8;
    const raw = {
      x: selection.rect.left + selection.rect.width / 2 - barSize.width / 2 - containerRect.left,
      y: selection.rect.top - barSize.height - gapAboveSelection - containerRect.top,
    };
    const clamped = clampToBounds(raw, barSize, { width: containerRect.width, height: containerRect.height });
    setPosition({ x: clamped.x + containerRect.left, y: clamped.y + containerRect.top });
  }, [selection, containerRef]);

  const shown = shownRef.current;
  if (!mounted || shown === null || actions.length === 0) return null;
  const shownActions = actions.filter((action) => action.isAvailable?.(shown.selection) ?? true);
  if (shownActions.length === 0) return null;
  const closing = phase === "closing";

  return (
    <div
      ref={barRef}
      className={CLASS.bar}
      data-motion={phase}
      inert={closing}
      style={{ left: `${shown.position.x}px`, top: `${shown.position.y}px` }}
      role="toolbar"
      aria-label="Selection actions"
      // See this component's own header comment: without this, the native
      // mousedown-collapses-selection behavior fires before the button's
      // click handler ever reads `selection.text`.
      onMouseDown={(event) => event.preventDefault()}
    >
      {shownActions.map((action) => (
        <Button
          key={action.label}
          variant="quiet"
          size="xs"
          type="button"
          icon={action.icon}
          onClick={() => {
            if (closing) return;
            action.onInvoke(shown.selection);
            setSelection(null);
          }}
        >
          {action.label}
        </Button>
      ))}
    </div>
  );
}
