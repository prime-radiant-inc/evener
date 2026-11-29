import { type RefObject, useEffectEvent, useLayoutEffect, useState } from "react";
import {
  activeWebLayerElement,
  FLOATING_WEB_LAYER,
  type IPhoneHeader,
  type IPhoneHeaderAction,
  iPhoneCommand,
  MODAL_WEB_LAYER,
  observeWebLayerChanges,
  tellIPhoneHost,
} from "../iPhoneHost";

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
    // The Duo side toolbar sits outside the WebView so non-modal menus never
    // collide with it; the in-content top header floats over the WebView and
    // must still yield to floating menus and listboxes.
    const suppressingSelector = edgeToolbar ? MODAL_WEB_LAYER : FLOATING_WEB_LAYER;
    const measure = () => {
      setHeight(activeWebLayerElement(suppressingSelector, document) ? 0 : element.offsetHeight);
    };
    measure();
    const resize = new ResizeObserver(measure);
    resize.observe(element);
    const stopLayerObserver = observeWebLayerChanges(suppressingSelector, measure);
    return () => {
      resize.disconnect();
      stopLayerObserver();
    };
  }, [bar, edgeToolbar]);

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
