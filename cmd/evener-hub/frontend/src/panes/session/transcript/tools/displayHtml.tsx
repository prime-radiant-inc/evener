import type { ItemModel } from "@evener/appwire-client";
import { useEffect, useState } from "react";
import { registerToolRenderer, type ToolRenderProps } from "../toolRenderers";

function displayID(item: ItemModel): string | undefined {
  const state = item.raw;
  if (
    item.status !== "completed" ||
    item.error ||
    !state ||
    typeof state !== "object" ||
    !("version" in state) ||
    state.version !== 1 ||
    !("display_id" in state) ||
    typeof state.display_id !== "string" ||
    !/^[\da-f]{64}$/.test(state.display_id)
  )
    return undefined;
  return state.display_id;
}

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

function DisplayBody({ item, sessionRef }: ToolRenderProps) {
  const id = displayID(item);
  if (!sessionRef || !id || sessionRef === "." || sessionRef === "..") return null;
  const url = `/api/html-displays/${encodeURIComponent(sessionRef)}/${id}`;
  return <SnapshotSource key={url} url={url} />;
}

registerToolRenderer({
  match: "display_html",
  body: DisplayBody,
  hasBody: (item) => Boolean(displayID(item)),
  fold: "never",
});
