// What a person can see now, read off the elements the app rendered. Nothing is recomputed here.

import { createHash } from "node:crypto";
import { conversationScreen, enabled, find, findAll, labelOf, Phone, propsAbove, testId, textOf } from "./screen.mjs";

const digests = new Map();
function sha(base64) {
  let digest = digests.get(base64);
  if (digest === undefined) {
    if (digests.size > 2000) digests.clear();
    digest = createHash("sha256").update(Buffer.from(base64, "base64")).digest("hex").slice(0, 16);
    digests.set(base64, digest);
  }
  return digest;
}
const imageId = (url) => {
  const inline = /^data:[^,]*;base64,(.*)$/s.exec(url)?.[1];
  return inline !== undefined ? sha(inline) : (/([0-9a-f]{16})[0-9a-f]{48}(?:[/?#]|$)/.exec(url)?.[1] ?? url);
};

// What the app's ConnectionProvider gives everything under it.
export function connection(container) {
  const any = container === null ? null : find(container, (el) => el.type === "Screen" || el.type === "ActivityIndicator");
  return any === null ? null : (propsAbove(any, (p) => p.value !== null && typeof p.value === "object" && "activeProfile" in p.value && "client" in p.value)?.value ?? null);
}

export function view(realm) {
  const phone = new Phone(realm);
  const { container, device } = phone;
  const link = connection(container);
  const phase = link?.state ?? "loading";
  const out = { connected: phase === "ready", phase, path: phone.route?.name ?? "", sessions: [] };
  const toasts = findAll(container, (el) => typeof el.props.testID === "string" && el.props.testID.startsWith("toast:")).map((el) => textOf(find(el, (e) => e.type === "Text") ?? el));
  if (toasts.length > 0) out.toasts = toasts;
  if (device.dialogs.length > 0) out.dialog = { title: device.dialogs.at(-1).title, buttons: device.dialogs.at(-1).buttons.map((b) => b.label) };
  const screen = conversationScreen(container);
  if (screen !== null) out.open = pane(screen);
  if (phone.route?.name === "Sessions") out.sessions = sessions(phone.screen);
  const prompt = find(container, testId("session-prompt"));
  if (prompt !== null) {
    const start = find(phone.screen, (el) => el.type === "Pressable" && /^Start/.test(labelOf(el)));
    const problem = find(phone.screen, (el) => typeof el.props.testID === "string" && /^start-(block|error)/.test(el.props.testID));
    out.starting = {
      draft: { text: prompt.props.value ?? "", images: stagedImages(phone.screen) },
      canStart: start !== null && enabled(start),
      ...(problem === null ? {} : { error: textOf(problem) }),
    };
  }
  return out;
}

export const isRow = (el) => typeof el.props.testID === "string" && el.props.testID.startsWith("board-row:");
export const rowOf = (el) => propsAbove(el, (p) => p.item?.row?.ref !== undefined)?.item ?? null;

function sessions(screen) {
  const seen = new Set();
  const out = [];
  for (const el of findAll(screen, isRow)) {
    const item = rowOf(el);
    if (item === null || seen.has(item.row.ref)) continue;
    seen.add(item.row.ref);
    const { row } = item;
    out.push({
      ref: row.ref,
      title: row.title,
      status: row.state,
      needsYou: row.ask_pending === true || row.approval_pending === true || row.awaiting_answer === true || row.needs_you === true,
      ...(item.unseen ? { unread: true } : {}),
    });
  }
  return out;
}

// The open session's store: what the screen subscribes to.
const storeOf = (screen) => {
  const any = find(screen, (el) => el !== screen && el.type === "View");
  return any === null ? null : (propsAbove(find(screen, testId("session-bottom-bar-room")) ?? any, (p) => p.attachment?.entry?.store !== undefined)?.attachment.entry.store ?? null);
};

// The composer: its field, its card, and the button at the end of it, which is Send, a command's own verb, or Stop.
export function composerOf(screen) {
  const field = find(screen, testId("composer-message"));
  const card = find(screen, testId("composer-card"));
  const props = field === null ? null : propsAbove(field, (p) => typeof p.onSend === "function" && p.sendLabel !== undefined);
  if (card === null || props === null) return { field, card, slot: null, stopping: false };
  const stopping = props.stop !== undefined;
  const slot = findAll(card, (el) => el.type === "Pressable" && labelOf(el) === (stopping ? "Stop" : props.sendLabel)).at(-1) ?? null;
  return { field, card, slot, stopping };
}

export const transcript = (screen) => find(screen, (el) => el.type === "FlatList" && el.props.CellRendererComponent !== undefined);

function pane(screen) {
  const { ref, title } = screen.props.route.params;
  const state = storeOf(screen)?.getState() ?? null;
  const conversation = state?.conversation ?? null;
  const list = transcript(screen);
  const composer = composerOf(screen);
  const { field, card, slot, stopping } = composer;
  const data = list?.props.data ?? [];
  const more = data.find((row) => row.kind === "moreQueued");
  const error = state?.error;
  return {
    ref,
    title: conversation?.name || title || "",
    status: conversation?.status.type ?? "",
    loading: conversation === null,
    ...(error ? { error: String(error.message ?? error) } : {}),
    rows: transcriptRows(data),
    pending: data.filter((row) => row.kind === "ghost").map((row) => ghost(row.ghost, screen)),
    ...(more === undefined ? {} : { moreQueued: more.count }),
    questions: questions(screen),
    draft: { text: field?.props.value ?? "", images: card === null ? [] : stagedImages(card) },
    canSend: slot !== null && !stopping && enabled(slot),
    canSteer: data.some((row) => row.kind === "ghost" && row.ghost.buttons.includes("steerNow")),
    canStop: slot !== null && stopping && enabled(slot),
    hasOlder: conversation !== null && (state.olderCursor !== null || state.trimmedAbove),
  };
}

// The phone gives no state to what only shows once it is recorded.
const base = (row, kind, text, extra) => ({ key: row.transcriptKey ?? row.id, kind, text, images: [], status: "completed", pending: false, turn: row.turnId ?? "", ...extra });

// The phone draws a message's images as a row of their own right after it.
function transcriptRows(data) {
  const rows = [];
  for (const row of data) {
    const owner = row.kind === "attachments" ? rows.findLast((r) => r.key === row.sourceTranscriptKey) : undefined;
    if (owner === undefined) rows.push(...rowsOf(row));
    else owner.images = owner.images.concat(row.items.map((a) => imageId(a.src)));
  }
  return rows;
}

function rowsOf(row) {
  switch (row.kind) {
    case "user":
      return [base(row, row.origin === "steered" ? "steering" : "user", row.text)];
    case "assistant":
      return [base(row, "assistant", row.markdown, { status: row.streaming ? "inProgress" : "completed" })];
    case "activity":
      return [step(row)];
    case "run":
      return row.steps.map((s) => step(s, row.id));
    case "failure":
      return [base(row, "error", row.title, { status: "failed", error: row.detail })];
    case "notice":
      return [base(row, row.origin === "steering" ? "steering" : "system", row.text, row.eventKind ? { event: row.eventKind } : {})];
    case "note":
      return [base(row, "note", row.text)];
    case "details":
      return row.entries.map((e) => ({ ...rowsOf(e)[0], group: row.id }));
    case "attachments":
      return [base(row, "attachments", "", { images: row.items.map((a) => imageId(a.src)) })];
    case "question":
      return [base(row, "question", row.questions.map((q) => q.question).join("\n"))];
    // What the list adds around the conversation is not of it.
    case "time":
    case "usage":
    case "ghost":
    case "moreQueued":
      return [];
    default:
      return [base(row, row.kind, "")];
  }
}
function step(row, group) {
  const { detail } = row;
  const thought = row.family === "reasoning";
  const summary = detail.description ?? detail.summary;
  return base(row, thought ? "reasoning" : "tool", thought ? (detail.output ?? "") : "", {
    status: row.state,
    images: (row.images ?? []).map((a) => imageId(a.src)),
    ...(thought ? {} : { tool: row.label }),
    ...(detail.callId ? { call: detail.callId } : {}),
    ...(detail.output && !thought ? { output: detail.output } : {}),
    ...(row.summaryOnly ? { partial: true } : {}),
    ...(detail.error ? { error: String(detail.error) } : {}),
    ...(summary ? { summary } : {}),
    ...(group === undefined ? {} : { group }),
  });
}

const STATES = { steering: "sending", queued: "queued", held: "held", sending: "sending", unconfirmed: "uncertain", parked: "orphaned", refused: "failed" };
// What the phone says of a steered message that no running turn will take.
const WAITS = /\bnext turn\b/i;
const LABELS = { steerNow: "Steer now", sendNow: "Send now", edit: "Edit", cancel: "Cancel", check: "Check", discard: "Discard" };

function ghost(ghost, screen) {
  const offered = [...new Set([...ghost.buttons, ...ghost.menu])];
  const drawn = ghost.showDraftAttachments || ghost.origin.kind === "draft" ? find(screen, (el) => el.props.testID === `ghost:${ghost.state}`) : null;
  return {
    key: ghost.key,
    text: ghost.text,
    images: drawn === null ? [] : stagedImages(drawn),
    state: ghost.localQueued ? "waiting" : ghost.state === "steering" && WAITS.test(ghost.caption) ? "held" : STATES[ghost.state],
    kind: ghost.state,
    caption: ghost.caption,
    ...(ghost.origin.clientMutationId ? { mutation: ghost.origin.clientMutationId } : {}),
    controls: offered.map((action) => (action === "cancel" && ghost.localQueued ? "Remove" : LABELS[action])),
  };
}

export const dock = (screen) => find(screen, testId("question-dock"));
export const batchOf = (el) => propsAbove(el, (p) => Array.isArray(p.questions) && typeof p.onSend === "function" && p.draft !== undefined);

function questions(screen) {
  // Folded, the dock is one bar; its component holds the same questions.
  const el = dock(screen) ?? find(screen, (e) => e.type === "Pressable" && e.props.accessibilityState?.expanded === false && batchOf(e) !== null);
  const props = el === null ? null : batchOf(el);
  if (props === null) return [];
  return [
    {
      batch: props.questions[0]?.callId ?? props.questions[0]?.key ?? "",
      ...(props.sending ? { sending: true } : {}),
      questions: props.questions.map((q) => ({ key: q.key, header: q.header, question: q.question, options: (q.options ?? []).map((o) => o.label) })),
    },
  ];
}

function stagedImages(root) {
  return findAll(root, (el) => el.type === "Image" && /^Image /.test(el.props.accessibilityLabel ?? "") && typeof el.props.source?.uri === "string").map((el) => imageId(el.props.source.uri));
}
