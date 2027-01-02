import {
  type FocusEvent,
  type KeyboardEvent,
  type ReactNode,
  useCallback,
  useId,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { LayerFocusScope } from "../focusscope";
import { requireClass } from "../internal/requireClass";
import { firstEnabledIndex, lastEnabledIndex, useRovingRadio } from "../internal/rovingRadio";
import { useDismissOnOutsidePress } from "../internal/useDismissOnOutsidePress";
import { useEscapeToClose } from "../internal/useEscapeToClose";
import { useOwnedDocument } from "../internal/useOwnedDocument";
import { usePresence } from "../internal/usePresence";
import styles from "./menu.module.css";
import { observeRow, revealRow } from "./popupReveal";
import { useMenuPlacement } from "./useMenuPlacement";
import { useMenuViewport } from "./useMenuViewport";

export interface MenuItem {
  icon?: ReactNode;
  danger?: boolean;
  id: string;
  label: string;
  onSelect: () => void;
  disabled?: boolean;
}

export interface MenuSeparator {
  kind: "separator";
  id: string;
}

export type MenuEntry = MenuItem | MenuSeparator;

export function isSeparator(entry: MenuEntry): entry is MenuSeparator {
  return "kind" in entry && entry.kind === "separator";
}

// Actionable = keyboard-reachable: separators and disabled items are both
// skipped by roving navigation, so every index helper below uses this one
// predicate instead of reading .disabled directly.
function isActionable(entry: MenuEntry): boolean {
  return !isSeparator(entry) && !entry.disabled;
}

export type MenuVariant = "default" | "quiet";

/** The trigger's content: visible content that also names it, or an
 * icon-only trigger whose accessible name is `label`. The icon-only form is
 * square at IconButton's sm size (28px) with the same phone tap floor, and
 * its glyph is hidden from assistive tech. */
export type MenuTriggerContent =
  | {
      /** Visible content of the trigger button Menu renders (its own aria and
       * open/close wiring - see this task's report for why the trigger isn't
       * the imported Button widget). */
      trigger: ReactNode;
      icon?: never;
      label?: never;
    }
  | { icon: ReactNode; label: string; trigger?: never };

export type MenuProps = MenuTriggerContent & {
  items: MenuEntry[];
  /** Forwarded to the trigger button's own tabIndex. Omitted (the default)
   * leaves the button's native tabIndex (0) untouched - every existing
   * consumer of this widget is unaffected. Pass -1 when Menu is nested
   * inside another widget that already owns its own single Tab stop via
   * roving tabindex (e.g. a tree row - see shell/rail/RailRow.tsx): without
   * this, the trigger becomes an ADDITIONAL always-focusable Tab stop on
   * every row simultaneously, which breaks the "exactly one Tab stop at a
   * time" contract that roving tabindex depends on. The trigger stays
   * reachable by click either way; -1 only removes it from sequential Tab
   * navigation, not from focus entirely (see handleTriggerKeyDown's own
   * stopPropagation for the other half of that same containment - a
   * consumed key must not also reach the ancestor that owns Tab order). */
  triggerTabIndex?: number;
  /** "quiet" drops the trigger's border for a "ghost" icon-only look: no
   * border at rest (the base trigger's rest background is already
   * transparent, for every variant), the same hover wash the default
   * trigger already has, plus a persistent highlight while its own popup is
   * open - the one affordance this variant keeps, having given up the
   * border (see menu.module.css's own .triggerQuiet). For a trigger nested
   * in a dense row alongside other quiet/borderless controls (a rail row's
   * actions, a session's status row - see shell/rail/RailRow.tsx and
   * SessionActionsMenu.tsx), the default's permanent bordered pill reads as
   * visually loud. Omitted (the default) keeps every existing consumer's
   * look unchanged. */
  variant?: MenuVariant;
};

const CLASS = {
  root: requireClass(styles.root, "menu.module.css", "root"),
  trigger: requireClass(styles.trigger, "menu.module.css", "trigger"),
  triggerQuiet: requireClass(styles.triggerQuiet, "menu.module.css", "triggerQuiet"),
  triggerIcon: requireClass(styles.triggerIcon, "menu.module.css", "triggerIcon"),
  triggerGlyph: requireClass(styles.triggerGlyph, "menu.module.css", "triggerGlyph"),
  popup: requireClass(styles.popup, "menu.module.css", "popup"),
  popupNarrow: requireClass(styles.popupNarrow, "menu.module.css", "popupNarrow"),
  item: requireClass(styles.item, "menu.module.css", "item"),
  itemDisabled: requireClass(styles.itemDisabled, "menu.module.css", "itemDisabled"),
  separator: requireClass(styles.separator, "menu.module.css", "separator"),
};

/** The id of the first entry roving focus can land on, if the list has one. */
function firstEnabledId(items: readonly MenuEntry[]): string | undefined {
  return items[firstEnabledIndex(items, isActionable)]?.id;
}

function itemAt(items: MenuEntry[], i: number): MenuEntry {
  const item = items[i];
  if (!item) throw new Error(`menu item index ${i} out of range for ${items.length} items`);
  return item;
}

/**
 * Trigger + popup menu: click or Enter/Space/ArrowDown/ArrowUp on the
 * trigger opens it; ArrowUp/Down/Home/End rove focus among items (skipping
 * disabled ones), Enter/Space activates the focused item, Escape or an
 * outside click closes it. Built on FocusScope with trap=true - while open,
 * Tab/Shift+Tab cycle within the menu rather than leaving it (this widget
 * has exactly one Tab stop at a time via roving tabindex, so in practice
 * Tab is a no-op that leaves focus on the same item; arrow keys are the
 * intended navigation, matching the task's "typeahead NOT required" YAGNI
 * call for the rest of this widget's scope). No typeahead.
 *
 * The popup itself renders through a portal to the body of the document the
 * menu lives in (the opener's; a Dockview popout's when mounted there), position:
 * fixed off the trigger's own getBoundingClientRect() (see
 * computeMenuPosition in useMenuPlacement.ts), instead of as a normal
 * absolutely-positioned child - a Menu nested anywhere with a clipping ancestor
 * (a rail row's own scrollable list, a status row hard against the viewport's
 * edge) otherwise gets cut off, at its container's edge or the viewport's, with
 * no way for a descendant to escape either via CSS alone. Reopening always
 * re-measures rather than trusting a stale position. A document scroll, or a
 * scroll INSIDE a container that holds the trigger, closes the menu (the
 * trigger's rect moves out from under the fixed popup). A viewport resize
 * re-anchors it to the trigger's new rect instead of closing: the resize that
 * matters most is the software keyboard leaving when this menu's own FocusScope
 * takes focus out of the editor that opened it, and closing there would
 * swallow the tap that opened the menu (see the resize handler in
 * useMenuViewport.ts). A scroll anywhere else - the session transcript
 * scrolling beside its own chrome's "..." menu, an unrelated pane - leaves the
 * trigger's rect exactly where it was, so the menu stays open (kata: the
 * session's "..." menu must survive transcript scrolling).
 *
 * The trigger carries `data-open="true"` while the popup is open and
 * `data-open="false"` otherwise. That attribute is the trigger's public
 * open-state hook for callers whose own CSS must follow it (see
 * shell/rail/RailRow.module.css, which keeps a row's actions revealed while
 * its menu is open), so a caller never mirrors this state in React or keys
 * its selectors on `aria-expanded`.
 */
export function Menu({ trigger, icon, label, items, triggerTabIndex, variant = "default" }: MenuProps) {
  const [isOpen, setIsOpen] = useState(false);
  // The active item is tracked by its STABLE ID, never by its index. The item
  // list is the caller's: SessionMenu drops "Find in session..." when the
  // viewport height crosses 480px (SessionChrome), and any caller may add,
  // remove or reorder entries while the popup is open. An index is a snapshot
  // of the list at the moment it was written; when an earlier entry
  // disappears, that index names a DIFFERENT item, and Enter/Space would
  // activate something the person never chose - "Pin this session..." focused,
  // a resize drops Find, and the stored index now names "Archive".
  const [activeId, setActiveId] = useState<string | undefined>(() => {
    return firstEnabledId(items);
  });
  const rootRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const popupRef = useRef<HTMLUListElement>(null);
  // The popup stays mounted while it leaves; everything that answers the user
  // (dismissal, focus, aria-expanded) keys off isOpen.
  const { mounted, phase } = usePresence(isOpen, popupRef);
  // Follows Dockview moving this menu's DOM between windows without a render,
  // so the portal, listeners and placement rebind to the window it is in now.
  const ownerDocument = useOwnedDocument(rootRef, mounted);
  const itemRefs = useRef<(HTMLLIElement | null)[]>([]);
  const triggerId = useId();
  // The menu's key map is the shared roving one in its vertical-only mode:
  // ArrowUp/Down, Home, and End, skipping separators and disabled rows.
  // Activation (Enter/Space) and dismissals (Escape, Tab) stay local.
  const moveFocus = useRovingRadio({
    items,
    onMove: (index) => focusIndex(index, true),
    mode: "menu",
    isEnabled: isActionable,
  });

  const {
    position,
    origin,
    rowObservationRef,
    initialRevealPendingRef,
    anchoredTriggerRef,
    triggerVisibleAtLastPlacementRef,
    scrollerRecordsRef,
    viewportMovedSincePlacement,
    revealFocusedRowIfClipped,
    placeMenu,
    placeAfterLayout,
    openPlacement,
    cancelPlacement,
  } = useMenuPlacement({
    isOpen,
    ownerDocument,
    triggerRef,
    popupRef,
    itemRefs,
    popupNarrowClass: CLASS.popupNarrow,
  });

  // Resolve the tracked id against the list as it is NOW. The id may name an
  // entry this render no longer has (the caller removed it) or one that has
  // become disabled; either way it is not actionable, and the caller's next
  // enabled entry is where roving focus belongs.
  const indexOfActive = useCallback(() => {
    const index = items.findIndex((entry) => !isSeparator(entry) && entry.id === activeId);
    if (index !== -1 && isActionable(itemAt(items, index))) return index;
    return firstEnabledIndex(items, isActionable);
  }, [items, activeId]);

  const restoreWithoutScrollRef = useRef(false);

  function openMenu() {
    // Each open starts in the ordinary restore mode. Only a close that decides
    // otherwise changes it, so an unmount after a reopen cannot inherit the
    // previous close's layout mode.
    restoreWithoutScrollRef.current = false;
    setActiveId(firstEnabledId(items));
    openPlacement(triggerRef.current?.getBoundingClientRect());
    setIsOpen(true);
  }

  // useCallback (not a plain function like openMenu) so the outside-click
  // and scroll/resize effects can depend on it honestly without re-attaching
  // their listeners on every render: closeMenu closes over nothing but the
  // stable cancelPlacement helper and setIsOpen setter.
  //
  // `restoreWithoutScroll` says which kind of close this is, and it is the
  // whole difference between the two: a LAYOUT close (a chip took height out
  // of the rail and hid the trigger) must not move the page to put focus
  // back, while Escape, an outside press, a chosen item and the reader's own
  // scroll are navigations the reader asked for and keep the ordinary
  // restore. It is passed to the scope rather than left implicit because the
  // scope restores to whatever it RECORDED - a pointer click opens a menu
  // without focusing its trigger, so that is often some other control, and
  // it is the one a layout change can leave offscreen.
  const closeMenu = useCallback(
    (restoreWithoutScroll = false) => {
      restoreWithoutScrollRef.current = restoreWithoutScroll;
      cancelPlacement();
      setIsOpen(false);
    },
    [cancelPlacement],
  );

  // Escape closes the menu and stops there, so an enclosing overlay does not
  // also close.
  const handleEscape = useEscapeToClose(closeMenu);

  // Lay the trigger out of sight and the menu must still give focus back to
  // it - the reader was on it a moment ago - but the scope's restore is a
  // plain focus(), and focusing an element the reader cannot see scrolls its
  // containers to reveal it. A live insertion that pushed the trigger behind
  // the rail's header would then also drag the rail away from the rows the
  // reader was reading, for a dismissal they never asked for.
  //
  // Focusing the trigger HERE, with preventScroll, fixes it at the source:
  // focusing an element that already has focus does nothing, so the scope's
  // own restore becomes a no-op and the rail is never moved. Escape keeps the
  // plain close, and with it the ordinary restore that may scroll - the
  // trigger is on screen there, and a reader who pressed Escape expects it
  // focused and in view.
  const closeMenuRestoringFocusWithoutScroll = useCallback(() => {
    triggerRef.current?.focus({ preventScroll: true });
    // The trigger focus above only makes the scope's restore a no-op when the
    // trigger is what the scope recorded. When it is not, the scope is the
    // path that would scroll, so it is told not to.
    closeMenu(true);
  }, [closeMenu]);

  // The entry the person is on can leave the list while the popup is open
  // (SessionMenu drops "Find in session..." when the viewport crosses 480px).
  // React reuses the surviving nodes by their `key`, so focus stays on the
  // same entry when the list merely shifts. What does NOT survive is focus on
  // the entry that was removed: the browser drops it to <body>, and the next
  // Enter would reach nothing at all. Put it on the surviving entry the id
  // resolution names. Keyed on the id signature, not on `items` itself: a
  // caller that rebuilds its array every render must not re-run this.
  const itemIds = items.map((entry) => entry.id).join("\u0000");
  const resolvedActiveIndex = indexOfActive();
  // The id of the row that last held DOM focus inside the popup, or null when
  // no row has. An initial open has none, which is what makes it not a
  // recovery: FocusScope owns that move and focuses with preventScroll, so
  // taking the open over here would focus a row while the popup still sits at
  // its provisional below-trigger position - and on a pinch-zoomed page a plain
  // focus() pans the reader's view toward the coordinate the placement pass is
  // about to leave. Only a row that was here and is now gone may move focus,
  // and that is the one thing that may move the popup's own scroll.
  const lastFocusedIdRef = useRef<string | null>(null);
  // biome-ignore lint/correctness/useExhaustiveDependencies: itemIds is the deliberate trigger-only dep - the id signature, not the array's identity, is what says the caller's list changed, and callers rebuild that array every render; indexOfActive is called at effect time, so the closure that runs is the current one
  useLayoutEffect(() => {
    // `isOpen` false means the popup is leaving: FocusScope has already handed
    // focus back to whatever opened the menu, and re-focusing an item here
    // would take it away again (the Escape-returns-focus test is the oracle).
    // This effect answers only a focus DROP while the menu is live.
    if (!isOpen) {
      lastFocusedIdRef.current = null;
      return;
    }
    const popup = popupRef.current;
    const focused = ownerDocument.activeElement;
    // Focus in the popup: the entry the person was on survived the list change
    // (React reuses it by key), so it is what they are looking at - but entries
    // arriving ABOVE it may have pushed it out of the scrollport, which is the
    // one thing a list change can do to a row whose identity survived. Enter
    // would then invoke an action the reader cannot see.
    if (popup !== null && focused !== null && popup.contains(focused)) {
      // The same question the placement pass asks, asked from the other door:
      // whether this list change moved the row holding focus out of sight. It
      // is what catches a label that wraps (no id changes, no popup box
      // changes) as surely as it catches a row arriving above.
      revealFocusedRowIfClipped(popup);
      return;
    }
    // A row was focused and that row is still in the list: nothing was lost, so
    // this is not a dropped focus and the popup's scroll is not ours to move.
    const lost = lastFocusedIdRef.current;
    if (lost === null || items.some((entry) => entry.id === lost)) return;
    lastFocusedIdRef.current = null;
    // Focus anywhere else that is not the popup's own scope means focus was
    // dropped to <body> by the entry's removal, which is the case this
    // recovers. A focus that has moved to a real control (the person tabbed
    // away, a Dialog took it) is theirs, not ours to reclaim.
    if (focused !== null && focused !== ownerDocument.body) return;
    // The menu itself, NOT the row that slid into the removed one's place.
    //
    // Choosing a replacement is the whole hazard this avoids. The entry that
    // left was where the person was looking, and the row now occupying its
    // index is an arbitrary neighbour: in the composer's session menu during
    // an active turn, the first enabled row can be Stop, and an Enter aimed at
    // Find would interrupt the turn. Focus therefore lands on the popup, which
    // is inside the menu and is nobody's action, and it stays there until the
    // person moves it. See handleMenuKeyDown: an Enter with no row focused
    // activates nothing, so a stray keypress costs a second press rather than
    // a turn. Arrows, Home, End and Tab all still start from the list and put
    // real focus on a row - that IS the explicit choice, and from then on
    // Enter works exactly as it always did.
    //
    // preventScroll for the same reason every other focus this widget makes
    // carries it: the popup is already placed where the reader is looking, and
    // a plain focus() of it would scroll the page to the portal's own
    // coordinates.
    // No popup is no recovery: there is nothing to keep focus inside, and
    // leaving focus where it fell is what this did before it had a target.
    popup?.focus({ preventScroll: true });
  }, [isOpen, ownerDocument, itemIds]);

  // Record which row holds focus, so a list change can tell a row that LEFT
  // from one that merely moved. Nothing writes this in the recovery effect:
  // the id has to survive the change that removes the row, and by then the
  // browser has already dropped focus to <body>.
  function handlePopupFocus(event: FocusEvent<HTMLUListElement>) {
    const target: EventTarget = event.target;
    const index = itemRefs.current.findIndex((node) => node !== null && node === target);
    if (index === -1) return;
    lastFocusedIdRef.current = itemAt(items, index).id;
    // The observation starts when the row is focused: the spot it sits in then
    // is what every later pass is compared against, so "layout moved it" means
    // moved since the reader arrived rather than since the last time this
    // widget happened to look.
    const popup = popupRef.current;
    if (popup !== null) rowObservationRef.current = observeRow(popup, target as HTMLElement);
    // The open's reveal belongs here when it is still pending: the first
    // placement pass runs before FocusScope has moved focus onto a row, so this
    // is the first moment there is a row to bring into view. It is still the
    // open's reveal - once per open, and only ever the popup's own scroll.
    if (initialRevealPendingRef.current && popup !== null) {
      initialRevealPendingRef.current = false;
      revealRow(popup, target as HTMLElement);
    }
  }

  // `reveal` is for a row this widget focuses on the reader's behalf: a
  // navigation target, or a replacement for one that left. Either way the focus
  // carries preventScroll and the popup's own scroll does the revealing,
  // because the browser's native focus scroll answers a different question. It
  // moves the least that shows SOME of the row, so an action taller than the
  // scrollport can come to focus with its label above the popup - and a
  // pinch-zoomed page can pan toward the row's old coordinates as it does.
  // revealRow keeps an oversized row's start on screen and moves a row that
  // fits by the least that shows it whole.
  function focusIndex(index: number, reveal = false) {
    if (index === -1) return;
    const entry = itemAt(items, index);
    if (isSeparator(entry)) return;
    setActiveId(entry.id);
    const node = itemRefs.current[index] ?? null;
    if (node === null) return;
    node.focus(reveal ? { preventScroll: true } : undefined);
    // The same question, asked for a row this widget just focused: it is the
    // reader's replacement, not a row they scrolled to, so clipping is the
    // whole test.
    const popup = popupRef.current;
    if (reveal && popup !== null) revealFocusedRowIfClipped(popup, "focus");
  }

  // The index of the item that actually holds DOM focus, or -1 when focus is
  // not on one of this popup's items. This is the only truthful answer to
  // "which item is this keypress about": activeId can name an entry that has
  // left the list, and an item can become disabled in place while focus stays
  // on it, and neither of those is visible from the id alone.
  function focusedIndex(): number {
    const focused = ownerDocument.activeElement;
    if (focused === null) return -1;
    return itemRefs.current.findIndex((node) => node !== null && node === focused);
  }

  function selectItem(item: MenuEntry) {
    if (isSeparator(item)) return;
    if (item.disabled) return;
    item.onSelect();
    closeMenu();
  }

  function handleTriggerClick() {
    if (isOpen) closeMenu();
    else openMenu();
  }

  // Consume-then-stop, mirroring handleMenuKeyDown's own Escape precedent
  // below: every key this handler gives a MEANING to must stop there,
  // never also reach an ancestor that might independently react to the
  // same keypress (e.g. a Tree row's own onKeyDown - see
  // shell/rail/RailRow.tsx). ArrowDown/ArrowUp open the menu, so they're
  // stopped whether or not this particular press is what actually opened
  // it (openMenu() is idempotent-guarded by `!isOpen`, but the KEY's
  // meaning - "this is this trigger's open shortcut" - holds regardless).
  // Enter/Space get stopPropagation only, never preventDefault: the
  // browser's own native <button> activation (a click, via onClick) is
  // what actually opens the menu for those two, and preventDefault would
  // suppress that default action entirely, breaking it.
  function handleTriggerKeyDown(event: KeyboardEvent<HTMLButtonElement>) {
    switch (event.key) {
      case "ArrowDown":
      case "ArrowUp":
        event.preventDefault();
        event.stopPropagation();
        if (!isOpen) openMenu();
        break;
      case "Enter":
      case " ":
        event.stopPropagation();
        break;
      default:
        break;
    }
  }

  function handleMenuKeyDown(event: KeyboardEvent<HTMLUListElement>) {
    // Escape is the shared close gesture, consumed before the switch below.
    if (handleEscape(event)) return;
    // Roving and activation both start from the item that is actually
    // focused, resolved against the list as it is NOW - not from a stored
    // index. See activeId's own comment: an index written before the caller
    // changed `items` names a different entry after the change.
    const focused = focusedIndex();
    const current = focused === -1 ? indexOfActive() : focused;
    // A key this popup handles stays here. The popup is PORTALLED, but React
    // still runs the event up the component tree, so an enclosing widget that
    // also answers the same key sees it - a rail row's menu sits inside a Tree
    // row, whose own ArrowDown moves focus to the next row. The menu would
    // then be open with focus outside it and Escape would no longer reach the
    // popup. preventDefault alone does not stop that: the enclosing handler is
    // looking at the key, not at the default action.
    const handled = ["ArrowDown", "ArrowUp", "Home", "End", "Enter", " "];
    if (handled.includes(event.key)) event.stopPropagation();
    switch (event.key) {
      case "ArrowDown":
      case "ArrowUp":
      case "Home":
      case "End":
        event.preventDefault();
        // From the popup ITSELF there is no row to step away from: that is the
        // state a removed focused row leaves behind (see the recovery effect).
        // The shared hook's forward keys land on the first enabled row and its
        // backward keys on the last, which is the APG's own answer for a menu
        // holding focus.
        moveFocus(event, focused);
        break;
      case "Enter":
      case " ": {
        // The item under focus, which is what the person is looking at. A
        // stale index here is how a stray Enter archives a session.
        //
        // FOCUS is the requirement, not the roving id. Those differ in exactly
        // one state, and it is the state this widget puts itself in on purpose:
        // the row that had focus was removed, so focus moved to the popup
        // itself rather than to whichever row slid into its index (see the
        // recovery effect). Adopting `firstEnabledIndex` there is how an Enter
        // aimed at Find interrupts an active turn, because the replacement can
        // be Stop. With no row focused there is nothing the person is looking
        // at, so this key activates nothing - an arrow, Home, End or Tab puts
        // real focus on a row first, and from then on this is the ordinary
        // case.
        //
        // Space stays the menu's key even with no row focused: left to the
        // browser, it would scroll the focused popup itself.
        if (event.key === " ") event.preventDefault();
        if (focused === -1) break;
        const item = items[current];
        if (item !== undefined) {
          event.preventDefault();
          selectItem(item);
        }
        break;
      }
      case "Tab":
        // Tab is FocusScope's job while focus sits on a TABBABLE menu item, and
        // its trap wraps at the ends of that list. Two states are not one of
        // those ends, and from both the browser would continue in DOM order and
        // walk straight out of the open menu - after which Escape no longer
        // reaches the popup's handler:
        //
        // - a row disabled in place is focused but not tabbable, so the trap
        //   does not see it as an edge;
        // - the popup ITSELF holds focus when the focused row was removed (see
        //   the recovery effect), and it is tabIndex -1, so it is not tabbable
        //   either.
        //
        // Both are routed to a real item, which keeps the trap intact: forward
        // is the item the roving id resolves to when there is one, else the
        // first enabled row; backward is the last enabled row. `reveal` because
        // these rows were not chosen by the reader's own scroll and one of them
        // can be outside the popup's view. An empty or all-disabled list has
        // nowhere to go, and the key is still consumed so the trap cannot be
        // escaped with focus left on the popup. Enter and Space stay inert from
        // the popup (see the case above) until the reader picks a row.
        if (focused === -1) {
          event.preventDefault();
          focusIndex(
            event.shiftKey ? lastEnabledIndex(items, isActionable) : firstEnabledIndex(items, isActionable),
            true,
          );
        } else if (!isActionable(itemAt(items, focused))) {
          event.preventDefault();
          focusIndex(indexOfActive(), true);
        }
        break;
      default:
        break;
    }
  }

  // Outside press closes the menu. A press on the trigger itself is inside
  // rootRef too, so this never fights handleTriggerClick's own toggle; a press
  // inside the popup is inside popupRef, which rootRef alone can't see now that
  // the popup renders through a portal elsewhere in the DOM.
  useDismissOnOutsidePress({
    ownerDocument,
    enabled: isOpen,
    isInside: (target) =>
      rootRef.current?.contains(target as Node) === true || popupRef.current?.contains(target as Node) === true,
    onDismiss: closeMenu,
  });

  useMenuViewport({
    isOpen,
    ownerDocument,
    refs: {
      rootRef,
      triggerRef,
      popupRef,
      anchoredTriggerRef,
      triggerVisibleAtLastPlacementRef,
      scrollerRecordsRef,
    },
    actions: {
      placeMenu,
      placeAfterLayout,
      viewportMovedSincePlacement,
      revealFocusedRowIfClipped,
      closeMenu,
      closeMenuRestoringFocusWithoutScroll,
    },
  });

  const iconOnly = label !== undefined;
  const triggerClassName = [
    CLASS.trigger,
    variant === "quiet" ? CLASS.triggerQuiet : "",
    iconOnly ? CLASS.triggerIcon : "",
  ]
    .filter(Boolean)
    .join(" ");

  return (
    <div ref={rootRef} className={CLASS.root}>
      <button
        ref={triggerRef}
        id={triggerId}
        type="button"
        tabIndex={triggerTabIndex}
        className={triggerClassName}
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={isOpen}
        data-open={isOpen ? "true" : "false"}
        onClick={handleTriggerClick}
        onKeyDown={handleTriggerKeyDown}
      >
        {iconOnly ? (
          <span className={CLASS.triggerGlyph} aria-hidden="true">
            {icon}
          </span>
        ) : (
          trigger
        )}
      </button>
      {mounted &&
        position &&
        createPortal(
          <LayerFocusScope trap released={phase === "closing"} restoreWithoutScroll={restoreWithoutScrollRef}>
            {/* <ul role="menu">/<li role="menuitem"> is the WAI-ARIA APG menu
                pattern's own example markup (w3.org/WAI/ARIA/apg/patterns/menu),
                not an interactive role on an arbitrary static element. */}
            <ul
              ref={popupRef}
              // biome-ignore lint/a11y/noNoninteractiveElementToInteractiveRole: ul/li is the ARIA APG's own menu markup, see above
              role="menu"
              aria-labelledby={triggerId}
              className={CLASS.popup}
              data-motion={phase}
              inert={phase === "closing"}
              // Focusable so focus can stay INSIDE the menu when the row holding
              // it is removed - see the recovery effect. -1 keeps it out of the
              // tab order, so the roving row remains the only Tab stop and
              // FocusScope's trap is unchanged.
              tabIndex={-1}
              style={{ top: position.top, left: position.left, transformOrigin: origin }}
              onKeyDown={handleMenuKeyDown}
              onFocus={handlePopupFocus}
            >
              {items.map((item, index) =>
                isSeparator(item) ? (
                  // A menu separator is deliberately NOT focusable (roving
                  // navigation skips it, exactly like a disabled item), so
                  // the focusable-separator ARIA attributes (aria-valuenow
                  // et al.) don't apply; <li role="separator"> inside the
                  // same <ul role="menu"> is the APG's own menu markup, not
                  // an <hr> (which isn't valid as a ul child).
                  // biome-ignore lint/a11y/useFocusableInteractive lint/a11y/useSemanticElements lint/a11y/useAriaPropsForRole lint/a11y/noNoninteractiveElementToInteractiveRole: unfocusable APG menu separator, see above
                  <li key={item.id} role="separator" className={CLASS.separator} />
                ) : (
                  // Roving tabindex + delegated keydown: exactly one item has
                  // tabIndex 0 at a time (real focus lives here, not via
                  // aria-activedescendant), and handleMenuKeyDown on the ul
                  // above already selects the active item on Enter/Space -
                  // that handler sees every key bubbled up from whichever <li>
                  // is actually focused, so it doesn't need its own onKeyDown.
                  // biome-ignore lint/a11y/useKeyWithClickEvents: keydown is delegated to the ul's handleMenuKeyDown via bubbling, see above
                  <li
                    key={item.id}
                    // biome-ignore lint/a11y/noNoninteractiveElementToInteractiveRole: ARIA APG menu markup, see the ul above
                    role="menuitem"
                    data-danger={item.danger || undefined}
                    tabIndex={!item.disabled && index === resolvedActiveIndex ? 0 : -1}
                    aria-disabled={item.disabled === true ? true : undefined}
                    className={`${CLASS.item} ${item.disabled ? CLASS.itemDisabled : ""}`}
                    ref={(node) => {
                      itemRefs.current[index] = node;
                    }}
                    onClick={() => selectItem(item)}
                  >
                    {item.icon && (
                      <span aria-hidden="true" className={styles.itemIcon}>
                        {item.icon}
                      </span>
                    )}
                    {item.label}
                  </li>
                ),
              )}
            </ul>
          </LayerFocusScope>,
          // The owning document's body: a popout is a separate document.
          ownerDocument.body,
        )}
    </div>
  );
}
