import { type ReactNode, useCallback, useEffect, useRef } from "react";
import { requireClass } from "../internal/requireClass";
import { useLongPress } from "../internal/useLongPress";
import type { SideAnchor } from "./computePosition";
import { describeChild, FloatingBubblePortal, useFloatingBubble } from "./floatingBubble";
import styles from "./hovercard.module.css";
import { isHoverless, POINTER_CLICK_WINDOW_MS } from "./useFloatingLabel";

export { LONG_PRESS_MS } from "../internal/useLongPress";
export { POINTER_CLICK_WINDOW_MS };

export interface HoverCardProps {
  label: ReactNode;
  children: ReactNode | ((association: HoverCardAssociation) => ReactNode);
  focusTarget?: () => HTMLElement | null;
  longPressEnabled?: boolean;
  /** Lay the wrapper out as a full-width block instead of shrink-wrapping the
   * trigger, so a flex or grid caller can own the width and clip the trigger
   * without wrapping the card in a span of its own. */
  block?: boolean;
  /** Optional side placement, measured by the caller, default placement is unchanged. */
  sideAnchor?: () => SideAnchor | null;
}

export interface HoverCardAssociation {
  describedBy?: string;
}

const CLASS = {
  wrapper: requireClass(styles.wrapper, "hovercard.module.css", "wrapper"),
  block: requireClass(styles.block, "hovercard.module.css", "block"),
  bubble: requireClass(styles.bubble, "hovercard.module.css", "bubble"),
};

/** Rich, non-interactive description composed on the shared floating-label
 * lifecycle. Hover, or the focus a keyboard or assistive technology takes,
 * shows it on any device. With `longPressEnabled`, a finger hold inspects the
 * card even when a mouse is attached. A tap activates the wrapped control;
 * the one click a lifted long press still sends is swallowed. */
export function HoverCard({ label, children, focusTarget, longPressEnabled, block, sideAnchor }: HoverCardProps) {
  const pointer = useRef("");
  // Compatibility mouse and focus events belong to the pointer that preceded them.
  const touchInput = useCallback(() => {
    if (longPressEnabled && (pointer.current === "mouse" || pointer.current === "touch")) {
      return pointer.current === "touch";
    }
    return isHoverless();
  }, [longPressEnabled]);
  const {
    visible,
    mounted,
    phase,
    wrapperRef,
    triggerProps,
    setBubbleRef,
    bubbleStyle,
    bubbleContainer,
    bubbleID,
    describedBy,
    showImmediately,
    dismiss,
  } = useFloatingBubble(focusTarget, sideAnchor, touchInput);
  const ownerDocument = bubbleContainer.ownerDocument;
  const longPress = useLongPress({
    onLongPress: showImmediately,
    enabled: Boolean(longPressEnabled),
    cancelOnPointerLeave: true,
    cancelOnViewportChange: true,
    capturePointer: false,
    ownerDocument,
  });
  const { cancel: cancelLongPress, clearClickSuppression } = longPress;

  useEffect(() => {
    if (!visible) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      // On hoverless devices CSS hides cards without long-press support, so a
      // hidden card must leave the key to the surface behind it.
      if (isHoverless() && !longPressEnabled) return;
      event.preventDefault();
      dismiss();
    };
    ownerDocument.addEventListener("keydown", onKey, true);
    return () => ownerDocument.removeEventListener("keydown", onKey, true);
  }, [dismiss, longPressEnabled, ownerDocument, visible]);

  // Turning long-press mode off mid-gesture clears the press and its listeners.
  useEffect(() => {
    if (!longPressEnabled) cancelLongPress();
  }, [cancelLongPress, longPressEnabled]);

  // The card's own outside press dismisses it and gives up the armed click too.
  useEffect(() => {
    if (!longPressEnabled || !visible) return;
    const handleOutsidePointer = (event: PointerEvent) => {
      if (!touchInput() && event.pointerType !== "touch") return;
      if (wrapperRef.current?.contains(event.target as Node | null)) return;
      clearClickSuppression();
      dismiss();
    };
    ownerDocument.addEventListener("pointerdown", handleOutsidePointer, true);
    return () => ownerDocument.removeEventListener("pointerdown", handleOutsidePointer, true);
  }, [clearClickSuppression, dismiss, longPressEnabled, ownerDocument, touchInput, visible, wrapperRef]);

  useEffect(() => {
    if (!visible) clearClickSuppression();
  }, [clearClickSuppression, visible]);

  // A card's label is arbitrary content, so unlike the tooltip it also accepts a
  // function child: a caller rendering the trigger itself places the
  // association where it belongs instead of being cloned.
  const describedChild =
    typeof children === "function" ? children({ describedBy }) : describeChild(children, describedBy);

  return (
    // biome-ignore lint/a11y/noStaticElementInteractions: interaction semantics belong to the child trigger
    <span
      ref={wrapperRef}
      className={block ? `${CLASS.wrapper} ${CLASS.block}` : CLASS.wrapper}
      {...triggerProps}
      {...longPress.handlers}
      onPointerEnter={(event) => {
        pointer.current = event.pointerType;
      }}
      onPointerDown={(event) => {
        pointer.current = event.pointerType;
        if (!longPressEnabled || !touchInput()) return clearClickSuppression();
        longPress.handlers.onPointerDown(event);
      }}
      onKeyDownCapture={(event) => {
        pointer.current = "";
        if (event.key === "Enter" || event.key === " ") clearClickSuppression();
      }}
      onClickCapture={(event) => {
        if (!longPressEnabled) return;
        // The lifted long press swallows exactly one click in the capture phase;
        // any other tap is the trigger's own and takes the card down with it.
        if (longPress.consumeClick(event)) return;
        if (visible && touchInput()) dismiss();
      }}
      onContextMenu={(event) => {
        // The finger hold belongs to the card. A mouse keeps its own menu.
        if (!longPressEnabled || !touchInput()) return;
        event.preventDefault();
      }}
    >
      {describedChild}
      <FloatingBubblePortal
        as="div"
        show={mounted}
        phase={phase}
        id={bubbleID}
        className={CLASS.bubble}
        style={bubbleStyle}
        setRef={setBubbleRef}
        container={bubbleContainer}
        longPressEnabled={longPressEnabled}
      >
        {label}
      </FloatingBubblePortal>
    </span>
  );
}
