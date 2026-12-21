// Focus recovery for surfaces whose content changes under the keyboard: a
// listing that no longer carries the focused row, a refresh that swaps the rows
// for a skeleton, an error banner that replaces them. React unmounts the focused
// control, the browser moves focus to <body> (measured in Chrome), and FocusScope
// (./index.tsx) focuses on mount only - so nothing puts it back, and the user's
// next Tab starts from the top of the document.
//
// The two pieces are deliberately separate. useFocusRehome decides WHEN - it is
// the only thing that knows a control it was watching disappeared - and
// rehomeFocus does it, handing focus to the root's first tabbable control.
// Deciding on `document.activeElement === document.body` alone would be wrong:
// <body> is where focus starts on a fresh mount and where it rests after a click
// on non-focusable content, so that test alone moves the keyboard into a dialog
// or pane nobody was using.
import { type RefObject, useEffect, useRef } from "react";
import { ownerDocumentOf, ownerWindowOf } from "../internal/documentRealm";
import { isRendered, tabbable } from "./tabbable";

const PORTAL_ROOT_ATTR = "data-overlay-portal-root";
const portalHosts = new WeakMap<HTMLElement, HTMLElement>();

/** Associates a portaled overlay root with its in-tree host anchor so an
 * ancestor's useFocusRehome continues to recognize focus inside portaled
 * Dialog and Sheet subtrees. */
export function registerPortalHost(portalRoot: HTMLElement | null, host: HTMLElement | null): void {
  if (portalRoot === null) return;
  if (host === null) portalHosts.delete(portalRoot);
  else portalHosts.set(portalRoot, host);
}

/** Whether `target` is inside `root`, walking across any portaled overlay roots
 * back to their in-tree host anchors. */
function isWithinLogicalRoot(root: HTMLElement, target: HTMLElement): boolean {
  if (root.contains(target)) return true;
  const seen = new Set<HTMLElement>();
  let current: HTMLElement | null = target;
  while (current !== null) {
    const portalRoot: HTMLElement | null = current.closest<HTMLElement>(`[${PORTAL_ROOT_ATTR}]`);
    if (portalRoot === null || seen.has(portalRoot)) return false;
    seen.add(portalRoot);
    const host: HTMLElement | null = portalHosts.get(portalRoot) ?? null;
    if (host === null) return false;
    if (root.contains(host)) return true;
    current = host.parentElement;
  }
  return false;
}

/** Cheap per-commit check: connected, enabled, and outside every inert
 * subtree. Skips the computed-style walk that canHoldFocus adds. */
function canHoldFocusCheap(element: Element): boolean {
  return element.isConnected && element.closest("[inert]") === null && !element.matches(":disabled");
}

/** Whether `element` can hold focus: in the document, rendered and enabled,
 * outside every inert subtree. */
export function canHoldFocus(element: Element): boolean {
  return element.isConnected && !element.matches(":disabled") && isRendered(element);
}

function isElementInRealm(value: unknown, anchor: Node): value is HTMLElement {
  const ctor = (ownerWindowOf(anchor) as Window & typeof globalThis).HTMLElement;
  return typeof ctor === "function" && value instanceof ctor;
}

/** Whether focus in `doc` has nowhere usable to rest: nothing is focused,
 * focus is on `<body>`, it sits on `lost` or inside `closingScope`, or the
 * active element can no longer hold focus (detached, inert, disabled, or
 * hidden). Focus on any live control elsewhere is left untouched. */
export function focusIsLost(
  doc: Document,
  { lost = null, closingScope = null }: { lost?: Element | null; closingScope?: Element | null } = {},
): boolean {
  const active = doc.activeElement;
  if (active === null || active === doc.body || active === lost) return true;
  if (closingScope?.contains(active)) return true;
  return !canHoldFocus(active);
}

/** The control to hand focus to inside `root`: its first tabbable descendant,
 * or `root` itself when it is a programmatic tab stop. */
export function focusTargetIn(root: HTMLElement): HTMLElement | null {
  return tabbable(root)[0] ?? (root.hasAttribute("tabindex") ? root : null);
}

/**
 * Hands focus to the root's first tabbable control. Called once the caller has
 * established that the control holding focus INSIDE the root lost the ability to
 * hold it (useFocusRehome owns that judgement), passed here as `lost`.
 *
 * Focus is handed on when the browser left it nowhere (`<body>` is where an
 * unmounted control's focus goes), when it is still sitting on `lost` - which
 * is how a natively disabled control reads in engines that do not drop focus
 * themselves (jsdom), while Chrome has already moved it to `<body>` - or when
 * it sits inside an inert layer that is leaving with motion, where it is as
 * stranded as on a removed control. Focus that is anywhere else by now is the
 * user's or another component's and is left where it is.
 *
 * A root with no tabbable control left - a row a one-way expansion emptied, a
 * block a retry swapped for loading - falls back to the root itself when the
 * root can hold focus (an author-set tabindex, the same convention
 * FocusScope's wrapper div set), so recovery never depends on a control
 * surviving. A root that cannot hold focus stays a no-op: focusing it would
 * silently do nothing anyway.
 */
export function rehomeFocus(root: HTMLElement | null, lost: HTMLElement | null = null): void {
  if (root === null || !canHoldFocus(root)) return;
  const doc = ownerDocumentOf(root);
  if (!focusIsLost(doc, { lost })) return;
  const next = focusTargetIn(root);
  next?.focus();
}

/**
 * useFocusRehome keeps the keyboard inside `root` when a commit removes the
 * control that held it.
 *
 * It remembers whatever focus lands inside the root, however it got there - a
 * click between two commits counts as much as one this component caused - and
 * after every commit checks whether that control is still in the document. Only
 * a remembered control that is GONE re-homes focus: a fresh mount, a page whose
 * focus is still on <body>, or a control that survived the commit are all left
 * alone.
 */
export function useFocusRehome(root: RefObject<HTMLElement | null>, targetDocument?: Document | null): void {
  const lastFocused = useRef<{ target: HTMLElement; container: HTMLElement } | null>(null);

  // Capture phase: focusin does not bubble, but a capture-phase listener on the
  // document sees every focus that lands anywhere, including on controls that
  // stop propagation. root.current is resolved at EVENT time, not captured when
  // the listener is bound: a surface can replace the node the ref points at - the
  // connect dialog's body is unmounted when an editor opens and remounted when it
  // closes - and a listener holding the old node would stop remembering anything
  // for the rest of the session.
  useEffect(() => {
    if (targetDocument === null) {
      lastFocused.current = null;
      return;
    }
    const doc = targetDocument ?? ownerDocumentOf(root.current);
    const remember = (target: EventTarget | null): void => {
      const node = root.current;
      if (node === null || !isElementInRealm(target, node) || !isWithinLogicalRoot(node, target)) return;
      const dialog = target.closest<HTMLElement>('[role="dialog"], [aria-modal="true"]');
      lastFocused.current = {
        target,
        // The innermost dialog this surface OWNS - a dialog nested inside the
        // root (a confirm opened over this surface), where recovery has to
        // land to keep the keyboard in the modal it was in. An ANCESTOR dialog
        // (the mobile selection sheet wrapping a whole panel) never owns a
        // nested surface's recovery: the surface's own catch root keeps the
        // keyboard where the user was, so the next Escape dismisses the
        // details instead of the sheet over the draft.
        container: dialog !== null && isWithinLogicalRoot(node, dialog) ? dialog : node,
      };
    };
    const onFocusIn = (event: FocusEvent): void => remember(event.target);
    // Focus that landed before this listener existed counts too: a sheet's
    // FocusScope autofocuses its first control in a child effect, which runs
    // before this one, so that focusin is never seen.
    remember(doc.activeElement);
    doc.addEventListener("focusin", onFocusIn, true);
    return () => doc.removeEventListener("focusin", onFocusIn, true);
  }, [root, targetDocument]);

  // No dependency array on purpose: the condition is "the control this hook
  // remembered can no longer hold focus", and any commit can be the one that made
  // it so - a listing change, a read starting, a read failing.
  useEffect(() => {
    const remembered = lastFocused.current;
    if (remembered === null) return;
    // Gone, or natively disabled: the browser drops focus to <body> the moment a
    // focused control is disabled (the instance sheet's pending "Test
    // credentials" is one), which is the same lost focus this hook exists for.
    // aria-disabled is deliberately NOT this case - a control refused that way
    // keeps the keyboard where it is, which is why it is not the native
    // attribute.
    //
    // Inside an inert subtree counts as gone: a layer leaving with motion stays
    // in the document, inert, until its exit has played, and an inert control
    // can hold focus no more than a removed one.
    if (canHoldFocusCheap(remembered.target)) return;
    lastFocused.current = null;
    // An overlay that closed with the control goes with it: the surface's own
    // container is then what is left to hand focus to.
    const container = canHoldFocus(remembered.container) ? remembered.container : root.current;
    rehomeFocus(container, remembered.target);
  });
}
