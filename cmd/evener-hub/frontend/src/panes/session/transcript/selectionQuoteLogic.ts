// Pure logic behind SelectionQuote.tsx, kept free of the DOM-event/selection
// glue (jsdom's own selection APIs are too thin to drive honestly - see that
// file's header comment) so message-content containment and floating-bar
// clamping are each testable directly. Quote formatting (formatQuoteBlock)
// lives in @evener/appwire-client, shared with the phone's Quote action.
import { ownerDocumentOf } from "../../../widgets/internal/documentRealm";

function isElement(node: Node | null): node is Element {
  return node !== null && node.nodeType === 1;
}

/**
 * Walks from `node` up toward (but never including) `container`, returning
 * the nearest ancestor element marked `data-view-anchor-message="true"` -
 * the same attribute TurnBlock.tsx and Session.tsx already stamp on every
 * message item's wrapper (both view modes) so this file never needs its own
 * marker convention or a change to transcript/messages/'s renderers. Returns
 * null when the walk reaches `container` (or leaves the tree entirely)
 * without finding one - selections in transcript chrome (dividers, the
 * load-older row, action-group summaries) or in a message wrapper stamped
 * "false" (a non-message item, e.g. a tool call) correctly report "not
 * message content".
 */
export function messageContentElement(node: Node | null, container: HTMLElement): HTMLElement | null {
  if (!node || node === container || !container.contains(node)) return null;
  let current: Node | null = node;
  while (current && current !== container) {
    if (isElement(current) && current.getAttribute("data-view-anchor-message") === "true") {
      return current as HTMLElement;
    }
    current = current.parentNode;
  }
  return null;
}

export interface MessageContentRange {
  range: Range;
  messageRoot: Element;
}

export function messageContentRanges(range: Range, container: HTMLElement): MessageContentRange[] {
  if (!container.contains(range.startContainer) || !container.contains(range.endContainer)) return [];
  const containedMessage = messageContentElement(range.commonAncestorContainer, container);
  if (containedMessage) return [{ range, messageRoot: containedMessage }];
  const doc = ownerDocumentOf(container);
  const allMessageWrappers = Array.from(container.querySelectorAll<HTMLElement>('[data-view-anchor-message="true"]'));
  const messageWrappers = allMessageWrappers.filter((wrapper) => {
    let ancestor = wrapper.parentElement;
    while (ancestor && ancestor !== container) {
      if (ancestor.getAttribute("data-view-anchor-message") === "true") return false;
      ancestor = ancestor.parentElement;
    }
    return true;
  });
  const ranges: MessageContentRange[] = [];
  for (const wrapper of messageWrappers) {
    const wrapperRange = doc.createRange();
    wrapperRange.selectNodeContents(wrapper);
    const endsAfterWrapperStart = range.compareBoundaryPoints(Range.START_TO_END, wrapperRange) > 0;
    const startsBeforeWrapperEnd = range.compareBoundaryPoints(Range.END_TO_START, wrapperRange) < 0;
    if (!endsAfterWrapperStart || !startsBeforeWrapperEnd) continue;
    const clipped = doc.createRange();
    if (range.compareBoundaryPoints(Range.START_TO_START, wrapperRange) < 0) {
      clipped.setStart(wrapperRange.startContainer, wrapperRange.startOffset);
    } else {
      clipped.setStart(range.startContainer, range.startOffset);
    }
    if (range.compareBoundaryPoints(Range.END_TO_END, wrapperRange) > 0) {
      clipped.setEnd(wrapperRange.endContainer, wrapperRange.endOffset);
    } else {
      clipped.setEnd(range.endContainer, range.endOffset);
    }
    if (!clipped.collapsed) ranges.push({ range: clipped, messageRoot: wrapper });
  }
  return ranges;
}

export interface ClampSize {
  width: number;
  height: number;
}

/**
 * Clamps a proposed top-left position so an element of `size` stays fully
 * within a `bounds`-sized box anchored at (0, 0) - the caller translates
 * both `pos` and `bounds` into the same coordinate space first (SelectionQuote.tsx
 * uses the pane's own viewport rect). `padding` keeps the element off the
 * exact edge; when `size` alone exceeds `bounds` (a narrow pane, a wide
 * bar), the floor wins over a negative max, same as a real CSS clamp would
 * read once one side of the range no longer fits.
 */
export function clampToBounds(
  pos: { x: number; y: number },
  size: ClampSize,
  bounds: ClampSize,
  padding = 8,
): { x: number; y: number } {
  const maxX = Math.max(padding, bounds.width - size.width - padding);
  const maxY = Math.max(padding, bounds.height - size.height - padding);
  return {
    x: Math.min(Math.max(pos.x, padding), maxX),
    y: Math.min(Math.max(pos.y, padding), maxY),
  };
}
