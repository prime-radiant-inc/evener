import { htmlDisplayID } from "@evener/appwire-client";
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useThreadsStore } from "../../../../stores/threads";
import { Button, DisclosureHeading, EmptyState, PaneScaffold } from "../../../../widgets";
import { filenameOf } from "../../../doc/docFile";
import type { SnapshotParams } from "../../../doc/openDoc";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import styles from "./displayHtml.module.css";
import { useSnapshotWorkspace } from "./SnapshotWorkspace";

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
  return (
    <PaneScaffold title={typeof params.path === "string" ? filenameOf(params.path) : undefined}>
      {valid ? (
        <div className={styles.expandedSource}>
          <SnapshotSource url={snapshotDisplayURL(owner, displayID)} threadRef={session} reopen={0} />
        </div>
      ) : (
        <EmptyState title="Snapshot unavailable" reason="unavailable" />
      )}
    </PaneScaffold>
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
  const sessionRef = useSnapshotWorkspace()?.resolved ?? ref;
  const id = htmlDisplayID(item);
  if (!sessionRef || !id || sessionRef === "." || sessionRef === "..") return null;
  const url = snapshotDisplayURL(sessionRef, id);
  const name =
    item.raw && typeof item.raw === "object" && "path" in item.raw && typeof item.raw.path === "string"
      ? item.raw.path
      : id.slice(0, 12);
  return <Snapshot key={url} seatKey={`${item.id}:${url}`} url={url} name={name} threadRef={ref ?? sessionRef} />;
}

function Snapshot({ seatKey, url, name, threadRef }: SnapshotOwner & { seatKey: string; name: string }) {
  const [open, setOpen] = useState(true);
  const [reopen, setReopen] = useState(0);
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (next) setReopen((n) => n + 1);
  };
  const source = useMemo(
    () => <SnapshotSource url={url} threadRef={threadRef} reopen={reopen} />,
    [url, threadRef, reopen],
  );
  const workspace = useSnapshotWorkspace();
  const register = workspace?.register;
  const slot = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    if (register && slot.current && trigger.current)
      return register({
        key: seatKey,
        name,
        source,
        slot: slot.current,
        trigger: trigger.current,
      });
  }, [register, seatKey, name, source]);
  return (
    <div>
      <DisclosureHeading level={4} label="HTML snapshot" open={open} onOpenChange={changeOpen} />
      {workspace && (
        <Button ref={trigger} onClick={() => workspace.expand(seatKey)}>
          Expand {name}
        </Button>
      )}
      <div hidden={!open && workspace?.expandedKey !== seatKey} className={styles.source} ref={slot}>
        {!workspace && source}
      </div>
    </div>
  );
}

registerToolRenderer({
  match: "display_html",
  body: DisplayBody,
  hasBody: (item) => Boolean(htmlDisplayID(item)),
  fold: "never",
});
