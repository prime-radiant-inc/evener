import { createContext, type ReactNode, useCallback, useContext, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { getDockviewApi, presentedPanes, workspaceStore } from "../../../../shell/workspace";
import { requireClass } from "../../../../widgets/internal/requireClass";
import type { SnapshotParams } from "../../../doc/openDoc";
import styles from "./displayHtml.module.css";

interface SnapshotSeat {
  key: string;
  source?: ReactNode;
  slot?: HTMLElement;
  tab?: HTMLElement;
  visible?: boolean;
  owner?: string;
  pending?: boolean;
}

type ParkingNode = { current: HTMLDivElement | null };

type WorkspaceProps = { children: ReactNode };
type Register = (seat: SnapshotSeat) => () => void;
const Workspace = createContext<{ register: Register; claim: (owner: string) => () => void } | null>(null);
export const useSnapshotWorkspace = () => useContext(Workspace);

const Session = createContext<string | undefined>(undefined);
export const useSnapshotSession = () => useContext(Session);

const floating = requireClass(styles.floating, "displayHtml.module.css", "floating");

// Without atomic moves, reparenting an iframe reloads its document. A manual
// popover can escape the scrolling row's transform while staying attached to it.
function expandInPlace(container: HTMLElement, target: HTMLElement) {
  const view = target.ownerDocument.defaultView;
  const place = () => {
    const { left, top, width, height } = target.getBoundingClientRect();
    Object.assign(container.style, {
      left: `${left}px`,
      top: `${top}px`,
      width: `${width}px`,
      height: `${height}px`,
    });
  };
  container.classList.add(floating);
  container.popover = "manual";
  place();
  container.showPopover();
  const observer = new ResizeObserver(place);
  observer.observe(target);
  view?.addEventListener("resize", place);
  view?.addEventListener("scroll", place, true);
  return () => {
    observer.disconnect();
    view?.removeEventListener("resize", place);
    view?.removeEventListener("scroll", place, true);
    container.removeAttribute("popover");
    container.classList.remove(floating);
    container.removeAttribute("style");
  };
}

function Surface({ seat, target, parking }: { seat: SnapshotSeat; target: HTMLElement; parking: ParkingNode }) {
  const [container] = useState(() => target.ownerDocument.createElement("div"));
  useLayoutEffect(() => {
    const api = getDockviewApi();
    const park = parking.current;
    if (!api || !park || typeof park.moveBefore !== "function") return;
    // moveBefore rejects a node from another document, so park and restore only
    // while the frame shares the destination's document.
    const parkFrame = api.onWillMutateLayout(() => {
      if (container.isConnected && container.ownerDocument === park.ownerDocument) park.moveBefore(container, null);
    });
    const restoreFrame = api.onDidMutateLayout(() => {
      if (target.isConnected && container.ownerDocument === target.ownerDocument) target.moveBefore(container, null);
    });
    return () => [parkFrame, restoreFrame].forEach((event) => void event.dispose());
  }, [container, target, parking]);
  useLayoutEffect(() => {
    container.style.visibility = seat.tab === target && seat.visible === false ? "hidden" : "";
  }, [container, target, seat.tab, seat.visible]);
  // A returning frame releases the held row and focuses its opener; a mount
  // against the slot has no earlier target to return from.
  const previousTarget = useRef(target);
  useLayoutEffect(() => {
    const returning = previousTarget.current !== target && seat.slot === target;
    previousTarget.current = target;
    if (!returning || seat.pending) return;
    target.style.removeProperty("min-block-size");
    target.parentElement?.querySelector<HTMLElement>("[data-open-shell] button")?.focus({ preventScroll: true });
  }, [seat.slot, seat.pending, target]);
  useLayoutEffect(() => {
    if (!target.isConnected || target === container.parentElement) return;
    // Measure the inline row before the move so it keeps its reader's place.
    if (seat.slot && target !== seat.slot && container.parentElement === seat.slot)
      seat.slot.style.minBlockSize = `${container.getBoundingClientRect().height}px`;
    // A frame moves atomically only inside its own document. A target in
    // another document adopts it instead, which reloads the app there.
    const sameDocument = container.ownerDocument === target.ownerDocument;
    if (sameDocument && container.isConnected && typeof target.moveBefore === "function") {
      target.moveBefore(container, null);
    } else if (
      sameDocument &&
      container.isConnected &&
      !container.parentElement?.hasAttribute("hidden") &&
      // A retained origin is inert, and an inert ancestor would swallow every tap
      // on the floating copy, so that case falls through to the reloading append.
      !seat.slot?.closest("[inert]") &&
      typeof container.showPopover === "function"
    ) {
      // Without atomic moves a reparent reloads the app, so the live frame
      // floats over the tab's slot instead.
      return expandInPlace(container, target);
    } else {
      target.appendChild(container);
    }
  }, [container, target, seat]);
  useLayoutEffect(() => () => container.remove(), [container]);
  return createPortal(seat.source, container);
}

export function SnapshotWorkspace({ children }: WorkspaceProps) {
  const [seats, setSeats] = useState<Map<string, SnapshotSeat>>(() => new Map());
  const parking = useRef<HTMLDivElement>(null);
  const live = useRef(new Set<string>());
  // A pending seat belongs to a live conversation; its unmount releases the frame.
  const claim = useCallback((owner: string) => {
    live.current.add(owner);
    return () => {
      live.current.delete(owner);
      setSeats((old) => new Map([...old].filter(([, seat]) => seat.slot || seat.tab || seat.owner !== owner)));
    };
  }, []);
  const register = useCallback((seat: SnapshotSeat) => {
    setSeats((old) => new Map(old).set(seat.key, { ...old.get(seat.key), ...seat }));
    return () => {
      const node = seat.slot ?? seat.tab;
      const field = seat.slot ? "slot" : "tab";
      // Park the departing target's frame so its browsing context survives.
      // Only a frame in the parking node's document can move here; a frame
      // Dockview adopted into a popout window returns through the append.
      const park = parking.current;
      const container = node?.firstElementChild;
      if (container?.isConnected && park && container.ownerDocument === park.ownerDocument) {
        if (typeof park.moveBefore === "function") park.moveBefore(container, null);
        else park.appendChild(container);
      }
      setSeats((old) => {
        const entry = old.get(seat.key);
        if (!entry || entry[field] !== node) return old;
        // A tab closed with no row to return to stays pending while its own
        // conversation is still mounted, so a later remount can reclaim it.
        const pending = field === "tab" && entry.slot === undefined;
        const next: SnapshotSeat = { ...entry, [field]: undefined, pending };
        const ownerMounted = pending && next.owner !== undefined && live.current.has(next.owner);
        const keep = next.slot !== undefined || next.tab !== undefined || ownerMounted;
        const seats = new Map(old);
        if (keep) seats.set(seat.key, next);
        else seats.delete(seat.key);
        return seats;
      });
    };
  }, []);
  return (
    <Workspace.Provider value={{ register, claim }}>
      <div hidden ref={parking} />
      {children}
      {Array.from(seats.values(), (seat) => {
        const target = seat.tab ?? seat.slot ?? parking.current;
        return seat.source !== undefined && target !== null ? (
          <Surface key={seat.key} seat={seat} target={target} parking={parking} />
        ) : null;
      })}
    </Workspace.Provider>
  );
}

type SessionProps = { children: ReactNode; sessionRef?: string; serving?: string; retire?: boolean };

export function SnapshotSession({ children, sessionRef, serving, retire = false }: SessionProps) {
  // Clear replaces the session that serves the pins but keeps the stable ref.
  const host = sessionRef?.slice(0, sessionRef.indexOf(":") + 1) ?? "";
  const resolved = serving ? host + serving.replace(/^[^:]*:/, "") : sessionRef;
  const claim = useSnapshotWorkspace()?.claim;
  useLayoutEffect(() => (retire || resolved === undefined ? undefined : claim?.(resolved)), [claim, resolved, retire]);
  const previous = useRef(resolved);
  useLayoutEffect(() => {
    const stale = previous.current;
    previous.current = resolved;
    // Loading has no owner yet; a resolved change closes the old owner's documents.
    if (stale === undefined || (stale === resolved && !retire)) return;
    const state = workspaceStore.getState();
    for (const pane of presentedPanes(state.panes)) {
      const params = pane.params as Partial<SnapshotParams>;
      if (pane.type !== "doc" || params.kind !== "snapshot" || params.session !== sessionRef) continue;
      if (retire || params.owner === stale) state.closePane(pane.id);
    }
  }, [resolved, sessionRef, retire]);
  return <Session.Provider value={resolved}>{children}</Session.Provider>;
}
