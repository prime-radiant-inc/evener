import { MAX_ATTACHMENTS } from "@evener/appwire-client";
import { useEffect, useEffectEvent, useSyncExternalStore } from "react";
import { isTextEntryTarget } from "../keybindings/dispatcher";
import { base64ToBytes } from "../stores/attachmentHydration";
import { navigate, refParam, urlToPane } from "./routing";
import { openSessionByRef } from "./sessionPlacement";

export const FLOATING_WEB_LAYER = ':is([data-focus-layer], [aria-modal="true"], [role="listbox"])';
export const MODAL_WEB_LAYER = '[aria-modal="true"]';
const NEEDS_YOU_PATH = "/?attention=needs-you";
/** The native side sends one file chunk per message. A share with more chunks
 * than this is malformed, and accepting it would let a bad sender pin an
 * unbounded array of strings in memory. */
const MAX_SHARE_CHUNKS = 64;

interface ShareFileAssembly {
  name: string;
  mediaType: string;
  chunkCount: number;
  chunks: (string | undefined)[];
}

interface ShareAssembly {
  id: string;
  text: string;
  files: ShareFileAssembly[];
}

function containsLayer(node: Node, selector: string): boolean {
  return node instanceof Element && (node.matches(selector) || node.querySelector(selector) !== null);
}

/** The active non-inert web layer matching `selector` currently covering the page, if any. */
export function activeWebLayerElement(selector: string, root: ParentNode = document): Element | null {
  return root.querySelector(`${selector}:not([inert], [inert] *)`);
}

/** Observe document.body for mount, removal, aria-modal, or inert transitions
 * that can change activeWebLayerElement(selector). Returns a disconnect callback. */
export function observeWebLayerChanges(
  selector: string,
  onChange: () => void,
  isDisconnected?: () => boolean,
): () => void {
  const observer = new MutationObserver((records) => {
    if (
      isDisconnected?.() ||
      records.some((record) =>
        record.type === "attributes"
          ? record.attributeName === "aria-modal" || containsLayer(record.target, selector)
          : [...record.addedNodes, ...record.removedNodes].some((node) => containsLayer(node, selector)),
      )
    ) {
      onChange();
    }
  });
  observer.observe(document.body, {
    childList: true,
    subtree: true,
    attributes: true,
    attributeFilter: ["aria-modal", "inert"],
  });
  return () => observer.disconnect();
}

export interface IPhoneHeader {
  id: string;
  sessionRef: string;
  title: string;
  leading: "back" | "sessions" | null;
  back?: boolean;
  needsYou: number;
  collapsed: boolean;
  height: number;
  split?: boolean;
}

export type IPhoneHeaderAction = NonNullable<IPhoneHeader["leading"]> | "find" | "overview";

type HostMessage =
  | { type: "ready"; capabilities: ("incomingShare" | "incomingShareFiles" | "needsYouNavigation")[] }
  | { type: "hubMenu" }
  | { type: "appearance"; dark: boolean }
  | { type: "sessionHeader"; header: IPhoneHeader | null }
  | { type: "sessionsToolbar"; id: string; mode: "list" | null }
  | { type: "sessionsToolbar"; id: string; mode: "launcher"; search?: boolean }
  | { type: "sessionsToolbar"; id: string; mode: "overview"; needsYou: number }
  | {
      type: "sessionsToolbar";
      id: string;
      mode: "navigation";
      back: boolean;
      destination: "open" | "board" | null;
      needsYou: number;
      search?: boolean;
    }
  | { type: "createButton"; id: string; frame: { x: number; y: number; width: number; height: number } | null }
  | { type: "route"; path: string }
  | { type: "shareTarget"; path: string }
  | { type: "shareTarget"; path: null; from: string }
  | { type: "sharePlaced"; path: string; id: string }
  | { type: "editing" | "readingDocument" | "covered"; active: boolean }
  | { type: "shareDocument"; ref: string; path: string; namePath: string }
  | { type: "haptic"; kind: "light" }
  | { type: "transcriptCacheReq"; docNonce: string; id: string; op: string; payload: unknown }
  | { type: "transcriptCacheReqChunk"; docNonce: string; id: string; index: number; total: number; data: string };

interface HostWindow extends Window {
  ReactNativeWebView?: { postMessage(json: string): void };
  evenerEdgeToolbar?: boolean;
}

export function iPhoneHost() {
  if (!navigator.userAgent.split(/\s+/).includes("EvenerNative/1")) return undefined;
  return (window as HostWindow).ReactNativeWebView;
}

export function hasIPhoneSessionHeader(): boolean {
  return !!iPhoneHost() && navigator.userAgent.split(/\s+/).includes("EvenerSessionHeader/1");
}

export function hasIPhoneWorkspaceControls(): boolean {
  return !!iPhoneHost() && navigator.userAgent.split(/\s+/).includes("EvenerWorkspaceControls/1");
}

export function hasIPhoneSessionsToolbar(): boolean {
  return !!iPhoneHost() && navigator.userAgent.split(/\s+/).includes("EvenerSessionsToolbar/1");
}

export function hasIPhonePaneNavigation(): boolean {
  return !!iPhoneHost() && navigator.userAgent.split(/\s+/).includes("EvenerPaneNavigation/1");
}

export function hasIPhoneSQLiteCache(): boolean {
  return !!iPhoneHost() && navigator.userAgent.split(/\s+/).includes("EvenerSQLiteCache/1");
}

function observeToolbar(update: () => void) {
  window.addEventListener("evener:edge-toolbar", update);
  return () => window.removeEventListener("evener:edge-toolbar", update);
}

export function useIPhoneEdgeToolbar() {
  return useSyncExternalStore(observeToolbar, () => (window as HostWindow).evenerEdgeToolbar === true);
}

export function tellIPhoneHost(message: HostMessage): void {
  try {
    iPhoneHost()?.postMessage(JSON.stringify(message));
  } catch {
    // A WebView being dismissed can drop its native channel while the page
    // still settles a submission. Feedback must not change that outcome.
  }
}

export function reportIPhoneRoute(path: string, openNeedsYou: () => void): void {
  if (!iPhoneHost()) return;
  if (path === NEEDS_YOU_PATH) {
    // A cold launch consumed the alert. Back and restore should land on the workspace.
    navigate("/", { replace: true });
    openNeedsYou();
  } else {
    tellIPhoneHost({ type: "route", path });
  }
}

export function iPhoneCommand(event: MessageEvent): {
  type?: unknown;
  path?: unknown;
  id?: unknown;
  text?: unknown;
  action?: unknown;
  glass?: unknown;
  edgeToolbar?: unknown;
  fileCount?: unknown;
  index?: unknown;
  chunkIndex?: unknown;
  chunkCount?: unknown;
  name?: unknown;
  mediaType?: unknown;
  data?: unknown;
} | null {
  // WebKit dispatches the native command directly on this window. Messages
  // posted by another document carry its origin and window.
  if (event.source !== null || event.origin !== "" || typeof event.data !== "string") return null;
  try {
    const command = JSON.parse(event.data);
    return command && typeof command === "object" ? command : null;
  } catch {
    return null;
  }
}

/** Decodes a share file's chunks: per chunk on native's 4-aligned split, else joined as one. */
function decodeChunkedBase64(chunks: readonly string[]): Uint8Array<ArrayBuffer>[] {
  const aligned = chunks.every(
    (chunk, index) => index === chunks.length - 1 || (chunk.length % 4 === 0 && !chunk.includes("=")),
  );
  if (aligned) return chunks.map((chunk) => base64ToBytes(chunk));
  return [base64ToBytes(chunks.join(""))];
}

/** Only the focused composer's document may accept a share addressed by the picker. */
export function useIPhoneShare(path: string | null, place: (id: string, text: string, files: File[]) => void): void {
  const onShare = useEffectEvent(place);
  useEffect(() => {
    if (!path || !iPhoneHost()) return;
    // One share's chunks at a time, so a redelivered or superseded id cannot
    // mix files from two sends. A later shareBegin replaces a stale buffer.
    let assembly: ShareAssembly | null = null;
    const clear = () => {
      assembly = null;
    };
    const addressee = (command: { path?: unknown; id?: unknown }) =>
      command.path === path && window.location.pathname === path && typeof command.id === "string" && command.id !== "";
    const receive = (event: MessageEvent) => {
      const command = iPhoneCommand(event);
      if (!command) return;
      if (command.type === "shareText") {
        if (!addressee(command) || typeof command.text !== "string" || !command.text.trim()) return;
        onShare(command.id as string, command.text, []);
        return;
      }
      if (!addressee(command)) return;
      if (command.type === "shareBegin") {
        const { fileCount } = command;
        if (
          typeof command.text !== "string" ||
          typeof fileCount !== "number" ||
          !Number.isInteger(fileCount) ||
          fileCount < 1 ||
          fileCount > MAX_ATTACHMENTS
        )
          return;
        assembly = {
          id: command.id as string,
          text: command.text,
          files: Array.from({ length: fileCount }, () => ({
            name: "",
            mediaType: "",
            chunkCount: 0,
            chunks: [],
          })),
        };
        return;
      }
      if (!assembly || assembly.id !== command.id) return;
      if (command.type === "shareAbort") {
        clear();
        return;
      }
      if (command.type === "shareFileChunk") {
        const { index, chunkIndex, chunkCount, name, mediaType, data } = command;
        if (
          typeof index !== "number" ||
          !Number.isInteger(index) ||
          index < 0 ||
          index >= assembly.files.length ||
          typeof chunkCount !== "number" ||
          !Number.isInteger(chunkCount) ||
          chunkCount < 1 ||
          chunkCount > MAX_SHARE_CHUNKS ||
          typeof chunkIndex !== "number" ||
          !Number.isInteger(chunkIndex) ||
          chunkIndex < 0 ||
          chunkIndex >= chunkCount ||
          typeof name !== "string" ||
          typeof mediaType !== "string" ||
          typeof data !== "string"
        )
          return;
        const file = assembly.files[index];
        if (!file) return;
        if (file.chunkCount !== 0 && file.chunkCount !== chunkCount) {
          // Sender disagreement about one file's shape makes the whole share
          // ambiguous; drop it rather than assemble mixed chunks.
          clear();
          return;
        }
        if (file.chunkCount === 0) {
          file.chunkCount = chunkCount;
          file.chunks = new Array<string | undefined>(chunkCount);
        }
        file.chunks[chunkIndex] = data;
        file.name = name;
        file.mediaType = mediaType;
        return;
      }
      if (command.type === "shareCommit") {
        const pending = assembly;
        clear();
        const files: File[] = [];
        try {
          for (const file of pending.files) {
            if (
              file.chunkCount < 1 ||
              file.chunks.length !== file.chunkCount ||
              file.chunks.some((chunk) => chunk === undefined)
            )
              return;
            const parts = decodeChunkedBase64(file.chunks as string[]);
            files.push(new File(parts, file.name || "file", { type: file.mediaType || "application/octet-stream" }));
          }
        } catch {
          // Malformed base64 discards the buffer; a partial share must never
          // reach the composer as silent truncation.
          return;
        }
        onShare(pending.id, pending.text, files);
      }
    };
    window.addEventListener("message", receive);
    tellIPhoneHost({ type: "shareTarget", path });
    return () => {
      window.removeEventListener("message", receive);
      clear();
      // The composer released this document; native must stop streaming into
      // a listener that no longer exists.
      tellIPhoneHost({ type: "shareTarget", path: null, from: path });
    };
  }, [path]);
}

function receiveHostCommand(event: MessageEvent, openNeedsYou: () => void): void {
  const command = iPhoneCommand(event);
  if (command?.type === "material" && typeof command.glass === "boolean") {
    document.body.dataset.iphoneGlass = command.glass ? "regular" : "opaque";
    const host = window as HostWindow;
    if (host.evenerEdgeToolbar !== (command.edgeToolbar === true)) {
      host.evenerEdgeToolbar = command.edgeToolbar === true;
      window.dispatchEvent(new Event("evener:edge-toolbar"));
    }
    return;
  }
  if (command?.type !== "navigate" || typeof command.path !== "string") return;
  if (command.path === NEEDS_YOU_PATH) {
    // The empty palette lists Needs you first, over the user's current pane.
    openNeedsYou();
    const { pathname, search, hash } = window.location;
    tellIPhoneHost({ type: "route", path: pathname + search + hash });
    return;
  }
  let route: ReturnType<typeof urlToPane>;
  try {
    if (!command.path.startsWith("/")) return;
    const url = new URL(command.path, window.location.origin);
    if (url.origin !== window.location.origin || url.searchParams.has("token")) return;
    route = urlToPane(url.pathname);
  } catch {
    return; // Malformed percent encoding is not a workspace destination.
  }
  if (route?.type === "session") {
    const ref = refParam(route.params);
    if (ref) openSessionByRef(ref);
  } else if (route?.type === "spawn" || route?.type === "settings" || route?.type === "welcome") {
    navigate(command.path);
  }
}

export function connectIPhoneHost(openNeedsYou: () => void): (() => void) | undefined {
  if (!iPhoneHost()) return;
  // Draw solid controls until the phone has read its accessibility settings.
  document.body.dataset.iphoneGlass = "opaque";
  let editing = false;
  const reportEditor = (target: EventTarget | null) => {
    let active = false;
    if (target instanceof HTMLElement && isTextEntryTarget(target)) {
      active =
        target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement
          ? !target.readOnly && target.value.trim() !== ""
          : (target.textContent ?? "").trim() !== "";
    }
    if (editing === active) return;
    editing = active;
    tellIPhoneHost({ type: "editing", active });
  };
  const onInput = () => reportEditor(document.activeElement);
  // A submitted ProseMirror draft clears in place without a DOM input event.
  const editorChanges = new MutationObserver(onInput);
  const trackEditor = (target: EventTarget | null) => {
    editorChanges.disconnect();
    if (
      target instanceof HTMLElement &&
      (target.isContentEditable || target.getAttribute("contenteditable") === "true")
    )
      editorChanges.observe(target, { childList: true, characterData: true, subtree: true });
    reportEditor(target);
  };
  const onFocus = (event: FocusEvent) => trackEditor(event.target);
  const onBlur = (event: FocusEvent) => trackEditor(event.relatedTarget);
  let modal: Element | null = null;
  const reportModal = () => {
    const next = activeWebLayerElement(MODAL_WEB_LAYER, document);
    if (Boolean(next) !== Boolean(modal)) tellIPhoneHost({ type: "covered", active: !!next });
    modal = next;
  };
  const stopModalObserver = observeWebLayerChanges(MODAL_WEB_LAYER, reportModal, () =>
    Boolean(modal && !modal.isConnected),
  );
  document.addEventListener("focusin", onFocus);
  document.addEventListener("focusout", onBlur);
  document.addEventListener("input", onInput);
  const onMessage = (event: MessageEvent) => receiveHostCommand(event, openNeedsYou);
  window.addEventListener("message", onMessage);
  tellIPhoneHost({ type: "ready", capabilities: ["incomingShare", "incomingShareFiles", "needsYouNavigation"] });
  trackEditor(document.activeElement);
  reportModal();
  return () => {
    document.removeEventListener("focusin", onFocus);
    document.removeEventListener("focusout", onBlur);
    document.removeEventListener("input", onInput);
    window.removeEventListener("message", onMessage);
    editorChanges.disconnect();
    stopModalObserver();
    if (modal) tellIPhoneHost({ type: "covered", active: false });
    delete document.body.dataset.iphoneGlass;
    delete (window as HostWindow).evenerEdgeToolbar;
    reportEditor(null);
  };
}
