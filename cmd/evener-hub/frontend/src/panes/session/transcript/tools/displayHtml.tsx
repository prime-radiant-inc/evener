import { htmlDisplayID } from "@evener/appwire-client";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Button, DisclosureHeading } from "../../../../widgets";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";
import styles from "./displayHtml.module.css";
import { useSnapshotWorkspace } from "./SnapshotWorkspace";

function SnapshotSource({ url }: { url: string }) {
  const [source, setSource] = useState<string>();
  const [interactive, setInteractive] = useState(false);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    async function load() {
      try {
        const res = await fetch(url, { credentials: "same-origin", redirect: "error", signal: controller.signal });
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
  }, [url]);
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
  const url = `/api/html-displays/${encodeURIComponent(sessionRef)}/${id}`;
  const name =
    item.raw && typeof item.raw === "object" && "path" in item.raw && typeof item.raw.path === "string"
      ? item.raw.path
      : id.slice(0, 12);
  return <Snapshot key={url} seatKey={`${item.id}:${url}`} url={url} name={name} />;
}

function Snapshot({ seatKey, url, name }: { seatKey: string; url: string; name: string }) {
  const [open, setOpen] = useState(true);
  const workspace = useSnapshotWorkspace();
  const register = workspace?.register;
  const slot = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    if (register && slot.current && trigger.current)
      return register({
        key: seatKey,
        name,
        source: <SnapshotSource url={url} />,
        slot: slot.current,
        trigger: trigger.current,
      });
  }, [register, seatKey, name, url]);
  return (
    <div>
      <DisclosureHeading level={4} label="HTML snapshot" open={open} onOpenChange={setOpen} />
      {workspace && (
        <Button ref={trigger} onClick={() => workspace.expand(seatKey)}>
          Expand {name}
        </Button>
      )}
      <div hidden={!open && workspace?.expandedKey !== seatKey} className={styles.source} ref={slot}>
        {!workspace && <SnapshotSource url={url} />}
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
