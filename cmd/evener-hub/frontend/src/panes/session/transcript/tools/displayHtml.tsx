import { htmlDisplayID } from "@evener/appwire-client";
import { type ReactNode, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { usePaneVisible } from "../../../../shell/paneVisibility";
import { useThreadsStore } from "../../../../stores/threads";
import { useOptionalTranscriptRenderContext } from "../../../../transcriptDisplay/renderContext";
import { DisclosureHeading, EmptyState, OpenButton, PaneScaffold } from "../../../../widgets";
import { filenameOf } from "../../../doc/docFile";
import { openSnapshotBeside, type SnapshotParams } from "../../../doc/openDoc";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import styles from "./displayHtml.module.css";
import { useSnapshotSession, useSnapshotWorkspace } from "./SnapshotWorkspace";

type SnapshotOwner = { url: string; threadRef: string };

export const snapshotDisplayURL = (owner: string, displayID: string): string =>
  `/api/html-displays/${encodeURIComponent(owner)}/${displayID}`;

function usableSnapshotKey(value: unknown): value is string {
  return typeof value === "string" && value !== "" && value !== "." && value !== "..";
}

export function SnapshotPane({ params }: { params: SnapshotParams }) {
  const { session, owner, displayID } = params;
  const valid =
    usableSnapshotKey(session) &&
    usableSnapshotKey(owner) &&
    typeof displayID === "string" &&
    /^[\da-f]{64}$/.test(displayID);
  const url = snapshotDisplayURL(owner, displayID);
  const source = useMemo(() => <SnapshotSource url={url} threadRef={session} reopen={0} />, [url, session]);
  return (
    <PaneScaffold title={typeof params.path === "string" ? filenameOf(params.path) : undefined}>
      {valid ? (
        <SnapshotSlot field="tab" url={url} source={source} />
      ) : (
        <EmptyState title="Snapshot unavailable" reason="unavailable" />
      )}
    </PaneScaffold>
  );
}

type Slot = { field: "slot" | "tab"; url: string; source: ReactNode; hidden?: boolean };
function SnapshotSlot({ field, url, source, hidden }: Slot) {
  const register = useSnapshotWorkspace();
  const visible = usePaneVisible();
  const slot = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const node = slot.current;
    if (!register || !node) return;
    return register(field === "slot" ? { key: url, source, slot: node } : { key: url, source, tab: node });
  }, [register, url, source, field]);
  // Merge visibility without re-registering, so a tab switch never parks the frame.
  useLayoutEffect(() => void (field === "tab" && register?.({ key: url, visible })), [register, url, field, visible]);
  return (
    <div className={field === "slot" ? styles.source : styles.expandedSource} ref={slot} hidden={hidden}>
      {register ? null : source}
    </div>
  );
}

function SnapshotSource({ url, threadRef, reopen }: SnapshotOwner & { reopen: number }) {
  const hydration = useThreadsStore((state) => state.hydrations.get(threadRef));
  const [read, setRead] = useState({ url, hydration, reopen });
  const [source, setSource] = useState<string>();
  const [interactive, setInteractive] = useState(false);
  const [failed, setFailed] = useState(false);
  // A read can fail after the owner returns. Only retry a failed attempt,
  // never interrupt a pending read or reload a live frame.
  if (failed && (read.hydration !== hydration || read.reopen !== reopen)) {
    setFailed(false);
    setRead({ url, hydration, reopen });
  }
  useEffect(() => {
    const controller = new AbortController();
    async function load() {
      try {
        const res = await fetch(read.url, {
          credentials: "same-origin",
          redirect: "error",
          signal: controller.signal,
        });
        if (!res.ok) throw new Error();
        if (res.headers.get("X-Evener-HTML-Interactive") === "1") {
          await res.body?.cancel();
          if (!controller.signal.aborted) setInteractive(true);
          return;
        }
        const text = await res.text();
        if (!controller.signal.aborted) setSource(text);
      } catch {
        if (!controller.signal.aborted) setFailed(true);
      }
    }
    void load();
    return () => controller.abort();
  }, [read]);
  if (interactive)
    return (
      <iframe className={styles.preview} title="HTML preview" referrerPolicy="no-referrer" src={`${url}?viewer=1`} />
    );
  if (failed) return <p>Snapshot unavailable.</p>;
  return source === undefined ? <p>Loading source…</p> : <pre>{source}</pre>;
}

export function DisplayBody({ item, sessionRef: ref }: ToolRenderProps) {
  const sessionRef = useSnapshotSession() ?? ref;
  const id = htmlDisplayID(item);
  if (!sessionRef || !id || sessionRef === "." || sessionRef === "..") return null;
  const name =
    item.raw && typeof item.raw === "object" && "path" in item.raw && typeof item.raw.path === "string"
      ? item.raw.path
      : id.slice(0, 12);
  return (
    <Snapshot
      key={id}
      params={{ kind: "snapshot", session: ref ?? sessionRef, owner: sessionRef, displayID: id, path: name }}
    />
  );
}

function Snapshot({ params }: { params: SnapshotParams }) {
  const [open, setOpen] = useState(true);
  const [reopen, setReopen] = useState(0);
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (next) setReopen((n) => n + 1);
  };
  const url = snapshotDisplayURL(params.owner, params.displayID);
  const source = useMemo(
    () => <SnapshotSource url={url} threadRef={params.session} reopen={reopen} />,
    [url, params.session, reopen],
  );
  const workspace = useSnapshotWorkspace();
  const sourcePaneId = useOptionalTranscriptRenderContext()?.sourcePaneId;
  return (
    <div>
      <DisclosureHeading
        level={4}
        label={params.path}
        open={open}
        onOpenChange={changeOpen}
        action={
          workspace !== null &&
          sourcePaneId !== undefined && (
            <OpenButton
              label={`Open beside: ${params.path}`}
              onClick={(event) => {
                openSnapshotBeside(params, sourcePaneId);
                event.currentTarget.focus({ preventScroll: true });
              }}
            />
          )
        }
      />
      <SnapshotSlot field="slot" url={url} source={source} hidden={!open} />
    </div>
  );
}

registerToolRenderer({
  match: "display_html",
  body: DisplayBody,
  hasBody: (item) => Boolean(htmlDisplayID(item)),
  fold: "never",
});
