import { htmlDisplayID } from "@evener/appwire-client";
import { type ReactNode, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { usePaneDocument } from "../../../../shell/paneDocument";
import { usePaneVisible } from "../../../../shell/paneVisibility";
import { useThreadsStore } from "../../../../stores/threads";
import { useOptionalTranscriptRenderContext } from "../../../../transcriptDisplay/renderContext";
import { DisclosureHeading, EmptyState, PaneScaffold } from "../../../../widgets";
import { filenameOf } from "../../../doc/docFile";
import { openSnapshotBeside, type SnapshotParams } from "../../../doc/openDoc";
import { DocumentOpenButton } from "../DocumentOpenButton";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import styles from "./displayHtml.module.css";
import { useSnapshotSession, useSnapshotWorkspace } from "./SnapshotWorkspace";

type SnapshotOwner = { url: string; threadRef: string };

function usableSnapshotKey(value: unknown): value is string {
  return typeof value === "string" && value !== "" && value !== "." && value !== "..";
}

export function SnapshotPane({
  params,
  paneId,
  focused,
  actions,
}: {
  params: SnapshotParams;
  paneId?: string;
  focused?: boolean;
  actions?: ReactNode;
}) {
  const { session, owner, displayID } = params;
  const valid =
    usableSnapshotKey(session) &&
    usableSnapshotKey(owner) &&
    typeof displayID === "string" &&
    /^[\da-f]{64}$/.test(displayID);
  return (
    <PaneScaffold
      title={typeof params.path === "string" ? filenameOf(params.path) : undefined}
      scaffoldMarker="file-viewer"
      paneId={paneId}
      focused={focused}
      actions={actions}
    >
      {valid ? (
        <SnapshotSlot field="tab" params={params} />
      ) : (
        <EmptyState title="Snapshot unavailable" reason="unavailable" />
      )}
    </PaneScaffold>
  );
}

type Slot = { field: "slot" | "tab"; params: SnapshotParams; reopen?: number; hidden?: boolean };
function SnapshotSlot({ field, params: { owner, displayID, session: threadRef }, reopen = 0, hidden }: Slot) {
  const register = useSnapshotWorkspace()?.register;
  const paneDocument = usePaneDocument();
  const visible = usePaneVisible();
  const slot = useRef<HTMLDivElement>(null);
  const url = `/api/html-displays/${encodeURIComponent(owner)}/${displayID}`;
  const source = useMemo(
    () => <SnapshotSource url={url} threadRef={threadRef} reopen={reopen} />,
    [url, threadRef, reopen],
  );
  useLayoutEffect(() => {
    const node = slot.current;
    if (!register || !node) return;
    return register({ key: url, owner, [field]: node });
  }, [register, url, owner, field]);
  // Refresh placement on retries and Dockview document moves without releasing
  // the slot. After the conversation closes, the tab alone keeps the frame alive.
  // biome-ignore lint/correctness/useExhaustiveDependencies: paneDocument signals that Dockview moved the slot
  useLayoutEffect(() => {
    if (register) register({ key: url, source });
  }, [register, url, source, paneDocument]);
  // Merge visibility without re-registering, so a tab switch never parks the frame.
  useLayoutEffect(() => {
    if (field === "tab") register?.({ key: url, visible });
  }, [register, url, field, visible]);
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
  const params: SnapshotParams = {
    kind: "snapshot",
    session: ref ?? sessionRef,
    owner: sessionRef,
    displayID: id,
    path: name,
  };
  return <Snapshot key={id} params={params} />;
}

function Snapshot({ params }: { params: SnapshotParams }) {
  const [open, setOpen] = useState(true);
  const [reopen, setReopen] = useState(0);
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (next) setReopen((n) => n + 1);
  };
  const workspace = useSnapshotWorkspace();
  const sourcePaneId = useOptionalTranscriptRenderContext()?.sourcePaneId;
  return (
    <div>
      <div className={styles.heading}>
        <DisclosureHeading
          level={4}
          label={params.path}
          open={open}
          onOpenChange={changeOpen}
          action={
            workspace !== null &&
            sourcePaneId !== undefined && (
              <DocumentOpenButton
                path={params.path}
                onClick={(event) => {
                  openSnapshotBeside(params, sourcePaneId);
                  event.currentTarget.focus({ preventScroll: true });
                }}
              />
            )
          }
        />
      </div>
      <SnapshotSlot field="slot" params={params} reopen={reopen} hidden={!open} />
    </div>
  );
}

registerToolRenderer({
  match: "display_html",
  body: DisplayBody,
  hasBody: (item) => Boolean(htmlDisplayID(item)),
  fold: "never",
});
