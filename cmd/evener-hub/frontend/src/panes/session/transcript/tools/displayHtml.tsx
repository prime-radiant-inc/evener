import { htmlDisplayID } from "@evener/appwire-client";
import { useEffect, useState } from "react";
import { DisclosureHeading } from "../../../../widgets";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";

import styles from "./displayHtml.module.css";

function SnapshotSource({ url }: { url: string }) {
  const [source, setSource] = useState<string>();
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    async function load() {
      try {
        const res = await fetch(url, { credentials: "same-origin", redirect: "error", signal: controller.signal });
        if (!res.ok) throw new Error();
        const text = await res.text();
        if (!controller.signal.aborted) setSource(text);
      } catch {
        if (!controller.signal.aborted) setFailed(true);
      }
    }
    void load();
    return () => controller.abort();
  }, [url]);
  if (failed) return <p>Snapshot unavailable.</p>;
  return source === undefined ? <p>Loading source…</p> : <pre>{source}</pre>;
}

export function DisplayBody({ item, sessionRef }: ToolRenderProps) {
  const [open, setOpen] = useState(true);
  const id = htmlDisplayID(item);
  if (!sessionRef || !id || sessionRef === "." || sessionRef === "..") return null;
  const url = `/api/html-displays/${encodeURIComponent(sessionRef)}/${id}`;
  return (
    <div key={url}>
      <DisclosureHeading level={4} label="HTML source" open={open} onOpenChange={setOpen} />
      <div hidden={!open} className={styles.source}>
        <SnapshotSource url={url} />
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
