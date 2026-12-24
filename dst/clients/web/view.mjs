// What a person can see now, read off the rendered page: the DOM for controls and lists, and the props React
// rendered the transcript with for the rows the virtual list keeps off screen. Nothing is recomputed here.

import { createHash } from "node:crypto";
import { editorText, enabled, find, findAll, propsAbove, propsBelow } from "./page.mjs";

const digestOf = (bytes) => createHash("sha256").update(bytes).digest("hex").slice(0, 16);
const digests = new Map();
function sha(base64) {
  let digest = digests.get(base64);
  if (digest === undefined) {
    if (digests.size > 2000) digests.clear();
    digest = digestOf(Buffer.from(base64, "base64"));
    digests.set(base64, digest);
  }
  return digest;
}

export const toastsOf = (doc) => findAll(doc, "section[aria-label=Notifications] > [data-kind]", (el) => el.getAttribute("data-motion") !== "closing");

export function view(realm) {
  const doc = realm.window.document;
  const root = doc.getElementById("root");
  const banner = propsBelow(root, (p) => typeof p.onClientReplaced === "function" && typeof p.state === "string");
  const phase = banner?.state ?? "loading";
  const out = { connected: phase === "ready", phase, path: realm.window.location.pathname, sessions: sessions(doc) };
  const toasts = toastsOf(doc).map((el) => el.textContent);
  if (toasts.length > 0) out.toasts = toasts;
  const panes = openPanes(doc);
  const route = /^\/(?:s|thread)\/([^/]+)$/.exec(out.path);
  if (panes.length > 0) out.open = panes.find((p) => route !== null && p.ref === decodeURIComponent(route[1])) ?? panes[0];
  else if (route !== null) out.open = { ref: decodeURIComponent(route[1]), title: "", status: "", loading: true, rows: [], pending: [], questions: [], draft: { text: "", images: [] }, canSend: false, canSteer: false, canStop: false, hasOlder: false };
  if (panes.length > 1) out.panes = panes;
  // An empty session renders no transcript to read a status from; the list still shows one.
  for (const pane of panes) if (pane.status === "") pane.status = out.sessions.find((s) => s.ref === pane.ref)?.status ?? "";
  const card = find(doc, "[data-testid=spawn-prompt-card]");
  if (card !== null) {
    const submit = find(card, "[data-testid=spawn-submit]");
    const reason = find(doc, "[data-testid=spawn-start-reason]")?.textContent.trim();
    out.starting = {
      draft: { text: editorText(find(card, "[role=textbox]")), images: stagedImages(find(doc, "[data-testid=spawn-attachments]")) },
      canStart: submit !== null && enabled(submit),
      ...(reason ? { error: reason } : {}),
    };
  }
  return out;
}

function sessions(doc) {
  const out = [];
  const seen = new Set();
  for (const row of findAll(doc, "[data-session-ref]")) {
    const title = row.querySelector("[data-testid=rail-row-title]");
    if (title === null) continue;
    const ref = row.getAttribute("data-session-ref");
    if (seen.has(ref)) continue;
    seen.add(ref);
    const session = propsAbove(title, (p) => p.session?.ref === ref)?.session;
    out.push({
      ref,
      title: session?.title ?? title.firstChild?.textContent ?? "",
      status: session?.state ?? "",
      needsYou: session?.ask_pending === true || session?.approval_pending === true || session?.awaiting_answer === true || session?.needs_you === true,
      ...(title.hasAttribute("data-unread") ? { unread: true } : {}),
    });
  }
  return out;
}

function openPanes(doc) {
  const out = [];
  for (const scaffold of findAll(doc, "[data-pane-scaffold-root]")) {
    const id = scaffold.getAttribute("data-pane-scaffold-root");
    if (id.startsWith("session:")) out.push(pane(scaffold, id.slice(8)));
  }
  return out;
}

function pane(root, ref) {
  const list = find(root, "[data-testid=transcript-virtual-list]");
  const body = list === null ? null : propsAbove(list, (p) => p.surface === "live" && p.model !== undefined && p.disclosureScope !== undefined);
  const composer = find(root, "[data-testid=composer-form]");
  const model = body?.model;
  const editor = composer === null ? null : composer.querySelector("[role=textbox]");
  const submit = find(root, "[data-testid=composer-submit]");
  const steer = find(root, "[data-testid=composer-steer]");
  const stop = find(root, "[data-testid=composer-stop]");
  const error = find(root, "[role=alert]")?.textContent.trim();
  const older = body?.loadOlderRow?.props;
  const skeleton = find(root, "[data-testid=session-loading-skeleton]") !== null;
  return {
    ref,
    title: find(root, "h2")?.textContent.trim() ?? "",
    status: model?.status?.type ?? "",
    // An empty session has no transcript list, but it has a composer.
    loading: skeleton || (body === null && composer === null && find(root, "[data-ask-batch]") === null),
    ...(error ? { error } : {}),
    rows: list === null ? [] : rows(list, body),
    pending: pendingRows(root),
    questions: questions(root),
    draft: { text: editor === null ? "" : editorText(editor), images: stagedImages(find(root, "[data-testid=pane-footer]")) },
    canSend: submit !== null && enabled(submit),
    canSteer: steer !== null && enabled(steer),
    canStop: stop !== null && enabled(stop),
    hasOlder: older !== undefined && older.pageKey !== null && older.pageKey !== undefined,
    ...(older?.error ? { olderError: String(older.error) } : {}),
  };
}

const KINDS = {
  userMessage: "user",
  agentMessage: "assistant",
  reasoning: "reasoning",
  commandExecution: "tool",
  systemMessage: "system",
  steering: "steering",
  warning: "system",
  error: "error",
};

function rows(list, body) {
  const shown = new Set(Array.from(list.querySelectorAll("[data-row-id]"), (el) => el.getAttribute("data-row-id")));
  const out = [];
  for (const row of body?.preparedView?.rows ?? []) {
    const onScreen = shown.has(row.id);
    const items = itemsOf(row);
    if (items.length === 0) {
      out.push({ key: row.id, kind: row.kind === "turnFooter" ? "turn" : row.kind, text: "", status: row.turn?.status ?? "", ...(row.turn?.error ? { error: text(row.turn.error) } : {}) });
      continue;
    }
    for (const item of items) out.push(itemRow(item, items.length > 1 || row.kind !== "item" ? row.id : undefined, onScreen, row));
  }
  return out;
}

function itemsOf(row) {
  if (row.item !== undefined) return [row.item];
  if (row.run !== undefined) return row.run.entries.map((e) => e.item);
  if (row.items !== undefined) return row.items;
  return (row.entries ?? []).flatMap((e) => (e.item !== undefined ? [e.item] : (e.items ?? [])));
}

function itemRow(item, group, onScreen, row) {
  const out = {
    key: item.transcriptKey ?? item.id,
    kind: item.error !== undefined && item.type === "error" ? "error" : (KINDS[item.type] ?? item.type),
    // A streaming item renders its pending chunks instead of its text.
    text: item.pendingText === undefined ? unwrapped(item) : Array.from(item.pendingText).join(""),
    images: (item.images ?? []).map(imageId),
    status: item.status ?? "",
    pending: false,
    turn: item.turnId || row.turn?.id || "",
  };
  if (item.clientMutationId) out.mutation = item.clientMutationId;
  if (item.toolName) out.tool = item.toolName;
  if (item.callId) out.call = item.callId;
  if (item.output) out.output = item.output;
  // An outline row leaves its body out until a reader opens it.
  if (item.bodyOmitted) out.partial = true;
  if (item.error) out.error = text(item.error);
  if (item.eventKind) out.event = item.eventKind;
  if (item.source) out.source = item.source;
  if (group !== undefined) out.group = group;
  if (!onScreen) out.offScreen = true;
  return out;
}

// Neither client draws the wrapper the daemon puts around its own messages.
const unwrapped = (item) => (KINDS[item.type] === "steering" ? item.text.replace(/^\s*<SYSTEM-REMINDER>\s*/i, "").replace(/\s*<\/SYSTEM-REMINDER>\s*$/i, "") : item.text);

const text = (v) => (typeof v === "string" ? v : (v?.message ?? JSON.stringify(v)));

function imageId(image) {
  if (typeof image === "string") return imageId({ url: image });
  if (image.sha) return image.sha.slice(0, 16);
  const url = image.url ?? image.src ?? image.previewUrl ?? "";
  const inline = /^data:[^,]*;base64,(.*)$/s.exec(url)?.[1] ?? image.data ?? image.bytes;
  if (typeof inline === "string") return sha(inline);
  return /([0-9a-f]{16})[0-9a-f]{48}$/.exec(url)?.[1] ?? url;
}

// What the page says of a steered message that no running turn will take. The row carries no other sign of it.
const WAITS = /\bnext turn\b/i;
const PENDING_STATES = { queued: "queued", waiting: "waiting", blocked: "uncertain", canceled: "canceled", refused: "failed", "refused-stop": "failed", "control-failure": "failed", orphaned: "orphaned" };

function pendingRows(root) {
  const stack = find(root, "[data-testid=pending-row-stack]");
  if (stack === null) return [];
  return [...stack.children].map((li) => {
    const kind = li.getAttribute("data-kind");
    const props = propsAbove(li, (p) => p.item !== undefined && p.provisional !== undefined);
    const item = props?.item;
    const caption = props?.provisional ?? "";
    return {
      key: item?.id ?? "",
      text: item?.text ?? li.querySelector("[data-message-body]")?.textContent ?? "",
      images: (item?.images ?? []).map(imageId),
      state: PENDING_STATES[kind] ?? (WAITS.test(caption) ? "held" : "sending"),
      ...(kind === null ? {} : { kind }),
      caption,
      ...(li.getAttribute("data-busy") === "true" ? { busy: true } : {}),
      controls: findAll(li, "button").filter(enabled).map((b) => b.getAttribute("aria-label") ?? b.textContent.trim()),
    };
  });
}

function questions(root) {
  const out = [];
  for (const el of findAll(root, "[data-ask-batch]")) {
    const batch = propsAbove(el, (p) => p.batch?.questions !== undefined)?.batch;
    if (batch === undefined) continue;
    out.push({
      batch: batch.id,
      ...(batch.sending ? { sending: true } : {}),
      questions: batch.questions.map((q) => ({ key: q.key, header: q.header, question: q.question, options: (q.options ?? []).map((o) => (typeof o === "string" ? o : o.label)) })),
    });
  }
  return out;
}

function stagedImages(root) {
  if (root === null) return [];
  const out = [];
  for (const el of findAll(root, "[data-testid=attachment-tile]")) {
    const item = propsAbove(el, (p) => p.item !== undefined && p.onRemove !== undefined)?.item;
    if (item === undefined) continue;
    out.push(item.data !== undefined ? sha(item.data) : item.blob !== undefined ? digestOf(item.blob._bytes) : `pending:${item.name}`);
  }
  return out;
}
