import { createContext, type ReactNode, useCallback, useContext, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useIsMobile } from "../../../../shell/useIsMobile";
import { Button, Dialog } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import styles from "./displayHtml.module.css";

interface SnapshotSeat {
  key: string;
  name: string;
  source: ReactNode;
  slot: HTMLElement;
  trigger: HTMLButtonElement;
}

type WorkspaceProps = { children: ReactNode; sessionRef?: string; serving?: string };
const Workspace = createContext<{
  expandedKey?: string;
  register: (seat: SnapshotSeat) => () => void;
  expand: (key: string) => void;
  resolved?: string;
} | null>(null);
export const useSnapshotWorkspace = () => useContext(Workspace);

const reserved = requireClass(styles.reserved, "displayHtml.module.css", "reserved");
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
  target.classList.add(reserved);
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
    target.classList.remove(reserved);
  };
}

function Surface({ seat, target, inDialog }: { seat: SnapshotSeat; target: HTMLElement | null; inDialog: boolean }) {
  const [container] = useState(() => seat.slot.ownerDocument.createElement("div"));
  const inline = seat.slot;
  const mounted = inline.isConnected;
  useLayoutEffect(() => {
    if (!target?.isConnected || target === container.parentElement) return;
    if (container.isConnected && typeof target.moveBefore === "function") {
      target.moveBefore(container, null);
    } else if (inDialog) {
      // The phone dialog owns the viewport: a popover anchored in the
      // transcript row would leave the app outside the active dialog, so the
      // frame moves in and may reload (the no-atomic-move fallback).
      target.appendChild(container);
    } else if (mounted && container.parentElement === inline && typeof container.showPopover === "function") {
      return expandInPlace(container, target);
    } else {
      target.appendChild(container);
    }
  }, [container, target, inline, mounted, inDialog]);
  useLayoutEffect(() => () => container.remove(), [container]);
  return createPortal(seat.source, container);
}

export function SnapshotWorkspace({ children, sessionRef, serving }: WorkspaceProps) {
  const [seats, setSeats] = useState<Map<string, SnapshotSeat>>(() => new Map());
  const [selected, select] = useState<SnapshotSeat>();
  const [target, setTarget] = useState<HTMLDivElement | null>(null);
  const parking = useRef<HTMLDivElement>(null);
  const targetRef = useRef<HTMLDivElement | null>(null);
  const attachTarget = useCallback((node: HTMLDivElement | null) => {
    // Park the live document before React disconnects a pane or phone dialog.
    const old = targetRef.current?.firstElementChild;
    if (old?.isConnected && parking.current?.moveBefore) parking.current.moveBefore(old, null);
    targetRef.current = node;
    setTarget(node);
  }, []);
  const focusClose = useCallback((node: HTMLButtonElement | null) => {
    node?.focus({ preventScroll: true });
  }, []);
  const [returning, setReturning] = useState<SnapshotSeat>();
  const restore = useRef<{ key: string; port?: HTMLElement; top?: number }>(undefined);
  const pendingFocus = useRef<string>(undefined);
  const mobile = useIsMobile();
  // Clear replaces the session that owns the pins but keeps the workspace and host.
  const host = sessionRef?.slice(0, sessionRef.indexOf(":") + 1) ?? "";
  const resolved = serving ? host + serving.replace(/^[^:]*:/, "") : sessionRef;
  const owner = useRef(resolved);
  useLayoutEffect(() => {
    if (owner.current === resolved) return;
    owner.current = resolved;
    // Clear swaps the resolved owner; the predecessor's seat keys embed its
    // session URL and can never re-register, so release its previews and focus.
    select(undefined);
    setReturning(undefined);
    restore.current = undefined;
    pendingFocus.current = undefined;
  }, [resolved]);
  const register = useCallback((seat: SnapshotSeat) => {
    setSeats((old) => new Map(old).set(seat.key, seat));
    return () =>
      setSeats((old) => {
        const next = new Map(old);
        next.delete(seat.key);
        return next;
      });
  }, []);
  const expand = (key: string) => {
    const seat = seats.get(key);
    if (!seat) return;
    let port: HTMLElement | null = seat.trigger.parentElement;
    while (port && !/^(auto|scroll)$/.test(getComputedStyle(port).overflowY)) port = port.parentElement;
    restore.current = { key, port: port ?? undefined, top: port?.scrollTop };
    select(seat);
  };
  useLayoutEffect(() => {
    if (selected) return;
    if (restore.current) {
      const { key, port, top } = restore.current;
      if (port && top !== undefined) port.scrollTop = top;
      pendingFocus.current = key;
      restore.current = undefined;
    }
    const trigger = pendingFocus.current && seats.get(pendingFocus.current)?.trigger;
    if (trigger) {
      trigger.focus({ preventScroll: true });
      pendingFocus.current = undefined;
      setReturning(undefined);
    }
  }, [selected, seats]);
  const active = new Map(seats);
  if (selected && !active.has(selected.key)) active.set(selected.key, selected);
  if (!selected && returning && !active.has(returning.key)) active.set(returning.key, returning);
  const close = () => {
    setReturning(selected);
    select(undefined);
  };
  const controls = selected && (
    <>
      <Button key={selected.key} ref={focusClose} onClick={close}>
        Return to conversation
      </Button>
      <div className={styles.expandedSource} ref={attachTarget} />
    </>
  );
  return (
    <Workspace.Provider value={{ register, expand, expandedKey: selected?.key, resolved }}>
      <div hidden ref={parking} />
      <div className={selected && !mobile ? styles.split : styles.transparent}>
        <div className={selected && !mobile ? styles.conversation : styles.transparent}>{children}</div>
        {selected &&
          (mobile ? (
            <Dialog open onClose={close} title={selected.name} motion="none" panelClassName={styles.phone}>
              {controls}
            </Dialog>
          ) : (
            <aside
              aria-label={selected.name}
              className={styles.pane}
              onKeyDown={(event) => {
                if (event.key === "Escape") {
                  event.stopPropagation();
                  close();
                }
              }}
            >
              {controls}
            </aside>
          ))}
      </div>
      {Array.from(active.values(), (seat) => (
        <Surface
          key={seat.key}
          seat={seat}
          inDialog={mobile && selected?.key === seat.key}
          target={selected?.key === seat.key ? target : seat.slot}
        />
      ))}
    </Workspace.Provider>
  );
}
