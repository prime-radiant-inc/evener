import { type RefObject, useEffectEvent, useLayoutEffect, useState } from "react";
import { type IPhoneHeader, type IPhoneHeaderAction, iPhoneCommand, tellIPhoneHost } from "../iPhoneHost";

const MODAL_SELECTOR = '[aria-modal="true"]';
const ACTIVE_MODAL_SELECTOR = `${MODAL_SELECTOR}:not([inert], [inert] *)`;

function containsModal(node: Node): boolean {
  return node instanceof Element && (node.matches(MODAL_SELECTOR) || node.querySelector(MODAL_SELECTOR) !== null);
}

type Props = Pick<IPhoneHeader, "id" | "sessionRef" | "title" | "leading" | "collapsed" | "needsYou"> & {
  bar: RefObject<HTMLDivElement | null>;
  edgeToolbar: boolean;
  split: boolean;
  onAction(action: IPhoneHeaderAction): void;
};

/** The web bar stays in layout so both renderers use the same height and
 * the reading scroller keeps its usual collapse compensation. */
export function IPhoneSessionHeader({
  bar,
  id,
  sessionRef,
  title,
  leading,
  needsYou,
  collapsed,
  edgeToolbar,
  split,
  onAction,
}: Props) {
  const [height, setHeight] = useState(0);
  useLayoutEffect(() => {
    const element = bar.current;
    if (!element) return;
    const measure = () => {
      setHeight(document.querySelector(ACTIVE_MODAL_SELECTOR) ? 0 : element.offsetHeight);
    };
    measure();
    const resize = new ResizeObserver(measure);
    resize.observe(element);
    const layers = new MutationObserver((records) => {
      if (
        records.some((record) =>
          record.type === "attributes"
            ? record.attributeName === "aria-modal" || containsModal(record.target)
            : [...record.addedNodes, ...record.removedNodes].some(containsModal),
        )
      )
        measure();
    });
    layers.observe(document.body, {
      childList: true,
      subtree: true,
      attributes: true,
      attributeFilter: ["aria-modal", "inert"],
    });
    return () => {
      resize.disconnect();
      layers.disconnect();
    };
  }, [bar]);

  const receive = useEffectEvent((event: MessageEvent) => {
    const command = iPhoneCommand(event);
    if (command?.type !== "headerAction" || command.id !== id) return;
    const action = command.action;
    if (leading && action === leading) onAction(leading);
    else if (action === "find" || action === "overview") onAction(action);
  });
  const shown = height > 0;
  useLayoutEffect(() => {
    const element = bar.current;
    if (!element || !shown || split || edgeToolbar) return;
    element.setAttribute("inert", "");
    return () => element.removeAttribute("inert");
  }, [bar, shown, edgeToolbar, split]);
  useLayoutEffect(() => {
    if (!shown) return;
    window.addEventListener("message", receive);
    return () => {
      window.removeEventListener("message", receive);
      tellIPhoneHost({ type: "sessionHeader", header: null });
    };
  }, [shown]);
  useLayoutEffect(() => {
    if (height)
      tellIPhoneHost({
        type: "sessionHeader",
        header: { id, sessionRef, title, leading, needsYou, collapsed, height, split },
      });
  }, [id, sessionRef, title, leading, needsYou, collapsed, height, split]);
  return null;
}
