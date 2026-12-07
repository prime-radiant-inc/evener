import { type RefObject, useEffectEvent, useId, useLayoutEffect } from "react";
import { FLOATING_WEB_LAYER, iPhoneCommand, tellIPhoneHost } from "../iPhoneHost";
import { useOpenRailDestination } from "../rail/RailNavigationActions";
import { navigate } from "../routing";

export function IPhoneSessionsToolbar({
  mode,
  panelAnchor,
  onToggle,
  onBack,
  onOpenSessions,
  onSearch,
  destination,
  needsYou = 0,
}: {
  mode: "list" | "launcher" | "navigation" | "overview";
  panelAnchor?: RefObject<HTMLSpanElement | null>;
  destination?: "open" | "board" | null;
  needsYou?: number;
  onBack?: () => void;
  onOpenSessions?: () => void;
  onSearch?: () => void;
  onToggle(): void;
}) {
  const id = useId();
  const toggle = useEffectEvent(onToggle);
  const back = useEffectEvent(() => onBack?.());
  const openSessions = useEffectEvent(() => onOpenSessions?.());
  const search = useEffectEvent(() => onSearch?.());
  const canGoBack = !!onBack;
  const canSearch = !!onSearch;
  const openRailDestination = useEffectEvent(useOpenRailDestination());
  useLayoutEffect(() => {
    // Only the foreground sheet or Overview can act. Nested row menus and confirmations
    // release the side buttons until their own focus layer closes.
    const anchored = mode === "list" || mode === "overview";
    const ownsActions = () => {
      const layers = document.querySelectorAll(`${FLOATING_WEB_LAYER}:not([inert], [inert] *)`);
      const front = layers.item(layers.length - 1);
      return anchored ? !!front && panelAnchor?.current?.closest(FLOATING_WEB_LAYER) === front : !front;
    };
    // On entry the title announces the list. Otherwise its first web control,
    // Filter, would receive automatic focus and summon the iPhone keyboard.
    const panel = panelAnchor?.current?.closest<HTMLElement>('[role="dialog"]');
    if (mode === "list" && panel && ownsActions() && !panel.contains(document.activeElement)) {
      panel.focus({ preventScroll: true });
    }
    let visible: boolean | undefined;
    const publish = () => {
      const active = ownsActions();
      if (active === visible) return;
      visible = active;
      const searchCapability = canSearch ? { search: true } : {};
      if (!active) tellIPhoneHost({ type: "sessionsToolbar", id, mode: null });
      else if (mode === "navigation")
        tellIPhoneHost({
          type: "sessionsToolbar",
          id,
          mode,
          back: canGoBack,
          destination: destination ?? null,
          needsYou,
          ...searchCapability,
        });
      else if (mode === "overview") tellIPhoneHost({ type: "sessionsToolbar", id, mode, needsYou });
      else if (mode === "launcher") tellIPhoneHost({ type: "sessionsToolbar", id, mode, ...searchCapability });
      else tellIPhoneHost({ type: "sessionsToolbar", id, mode });
    };
    const layers = new MutationObserver((records) => {
      if (
        records.some(
          (record) =>
            record.type === "attributes" ||
            [...record.addedNodes, ...record.removedNodes].some(
              (node) =>
                node instanceof Element && (node.matches(FLOATING_WEB_LAYER) || node.querySelector(FLOATING_WEB_LAYER)),
            ),
        )
      )
        publish();
    });
    layers.observe(document.body, {
      subtree: true,
      childList: true,
      attributes: true,
      attributeFilter: ["inert", "aria-modal"],
    });
    const receive = (event: MessageEvent) => {
      const command = iPhoneCommand(event);
      if (command?.type !== "sessionsAction" || command.id !== id || !ownsActions()) return;
      if (mode === "navigation") {
        if (command.action === "back" && canGoBack) back();
        else if (command.action === "search" && canSearch) search();
        else if (destination && command.action === destination) toggle();
      } else if (mode === "overview") {
        if (command.action === "close") toggle();
        else if (command.action === "sessions") openSessions();
      } else if (command.action === (mode === "list" ? "close" : "open")) toggle();
      else if (mode === "launcher" && command.action === "search" && canSearch) search();
      else if (mode === "list" && command.action === "newSession") {
        toggle();
        navigate("/new", { ordinary: true });
      } else if (mode === "list" && (command.action === "hubs" || command.action === "settings")) {
        openRailDestination(command.action);
      }
    };
    window.addEventListener("message", receive);
    publish();
    return () => {
      layers.disconnect();
      window.removeEventListener("message", receive);
    };
  }, [id, mode, panelAnchor, canGoBack, canSearch, destination, needsYou]);
  // A new badge or Board state updates the same native toolbar in place.
  useLayoutEffect(() => () => tellIPhoneHost({ type: "sessionsToolbar", id, mode: null }), [id]);
  return null;
}
