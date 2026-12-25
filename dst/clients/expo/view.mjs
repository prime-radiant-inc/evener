// What a person can see now, read off the elements the app rendered. Nothing is recomputed here.

import { promised, shownAs } from "../lib/pictures.mjs";
import { conversationScreen, enabled, find, findAll, keyAbove, labelOf, Phone, propsAbove, sourcesOf, testId, textOf } from "./screen.mjs";
import { pageShown } from "./survey.mjs";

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
  const page = pageShown(phone);
  if (page !== null) out.pages = [page];
  const activity = phone.route?.name === "Activity" ? find(phone.screen, (el) => el.type === "FlatList") : null;
  if (activity !== null) out.listed = { [page]: activity.props.data.map(activity.props.keyExtractor) };
  const toasts = findAll(container, (el) => typeof el.props.testID === "string" && el.props.testID.startsWith("toast:")).map((el) => textOf(find(el, (e) => e.type === "Text") ?? el));
  if (toasts.length > 0) out.toasts = toasts;
  const alerts = findAll(container, (el) => el.props.accessibilityRole === "alert").map(textOf);
  const preferences = phone.screen === null ? null : propsAbove(phone.screen, (p) => p.value?.offlineStorageUnavailable !== undefined)?.value;
  const shortcuts = preferences?.snapshot?.keybindings; // its page says so, whichever page is in front
  if (shortcuts?.draftError || shortcuts?.storageUnavailable || preferences?.offlineStorageUnavailable) alerts.push(shortcuts?.draftError ?? "shortcuts: storage unavailable");
  if (alerts.length > 0) out.alerts = alerts;
  if (device.dialogs.length > 0) out.dialog = { title: device.dialogs.at(-1).title, buttons: device.dialogs.at(-1).buttons.map((b) => b.label) };
  const screen = conversationScreen(container);
  if (screen !== null) out.open = pane(screen, realm);
  if (phone.route?.name === "Sessions") Object.assign(out, { sessions: sessions(phone.screen) }, organized(phone.screen));
  const prompt = find(container, testId("session-prompt"));
  if (prompt !== null) {
    const start = find(phone.screen, (el) => el.type === "Pressable" && /^Start/.test(labelOf(el)));
    const problem = find(phone.screen, (el) => typeof el.props.testID === "string" && /^start-(block|error)/.test(el.props.testID));
    out.starting = {
      draft: { text: prompt.props.value ?? "", images: stagedImages(phone.screen) },
      canStart: start !== null && enabled(start),
      ...(problem === null ? {} : { error: textOf(problem) }),
    };
  } else {
    const aside = laidAside(device.disk);
    if (aside !== "") out.aside = aside;
  }
  return out;
}

// The words that the app has saved of a new-session form, and that it shows when the form is opened again.
function laidAside(disk) {
  for (const { db } of disk.databases.values())
    if (db.prepare("SELECT 1 FROM sqlite_master WHERE name = 'creation_drafts'").get() !== undefined)
      return db.prepare("SELECT draft FROM creation_drafts").all().map((row) => JSON.parse(row.draft).prompt ?? "").join("\n");
  return "";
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
      // Without a turn end from the hub, unread is what this phone alone knows.
      ...(item.unseen && row.turn_ended_at !== undefined ? { unread: true } : {}),
    });
  }
  return out;
}

export const projectOf = (el) => propsAbove(el, (p) => p.item?.kind === "project")?.item.project ?? null;
// The pinned categories with the sessions the Board shows in them, and the projects it shows.
function organized(screen) {
  const pins = [];
  for (const el of findAll(screen, testId("pin-section"))) {
    const { name } = propsAbove(el, (p) => p.section?.name !== undefined).section;
    const refs = findAll(el, isRow).map((row) => rowOf(row).row.ref);
    if (refs.length > 0) pins.push({ section: name, sessions: [...new Set(refs)] });
  }
  const projects = findAll(screen, testId("project-row")).map((el) => {
    const { key, name, favorite } = projectOf(el);
    return { key, name, ...(favorite ? { favorite: true } : {}) };
  });
  return { ...(pins.length === 0 ? {} : { pins }), ...(projects.length === 0 ? {} : { projects }) };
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

export function pane(screen, realm) {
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
    rows: transcriptRows(data, (image) => shownAs(realm, image.src)),
    ...(conversation === null ? {} : settings(conversation)),
    pending: waiting(screen).map(({ ghost, drawn }) => pending(ghost, screen, drawn)),
    ...(more === undefined ? {} : { moreQueued: more.count }),
    requests: requests(screen, conversation).map(({ choices, ...request }) => ({ ...request, choices: choices.filter((c) => enabled(c.el)).map((c) => labelOf(c.el)) })),
    questions: questions(screen),
    draft: { text: field?.props.value ?? "", images: card === null ? [] : stagedImages(card) },
    canSend: slot !== null && !stopping && enabled(slot),
    canSteer: data.some((row) => row.kind === "ghost" && row.ghost.buttons.includes("steerNow")),
    canStop: slot !== null && stopping && enabled(slot),
    hasOlder: conversation !== null && hasOlder(state),
  };
}

// Saved history pages from its own oldest row until a page comes back empty, and keeps the live cursor meanwhile.
const hasOlder = ({ savedView, pagesBefore, olderCursor, trimmedAbove }) =>
  (savedView ? !savedView.exhausted && (pagesBefore !== false || savedView.cursor !== null) : olderCursor !== null || trimmedAbove);

// The phone gives no state to what only shows once it is recorded.
const base = (row, kind, text, extra) => ({ key: row.transcriptKey ?? row.id, kind, text, images: [], status: "completed", pending: false, turn: row.turnId ?? "", ...extra });

// The phone draws a message's images as a row of their own right after it.
function transcriptRows(data, picture) {
  const rows = [];
  for (const row of data) {
    const owner = row.kind === "attachments" ? rows.findLast((r) => r.key === row.sourceTranscriptKey) : undefined;
    if (owner === undefined) rows.push(...rowsOf(row, picture));
    else owner.images = owner.images.concat(row.items.map(picture));
  }
  return rows;
}

function rowsOf(row, picture) {
  switch (row.kind) {
    case "user":
      return [base(row, row.origin === "steered" ? "steering" : "user", row.text)];
    case "assistant":
      return [base(row, "assistant", row.markdown, { status: row.streaming ? "inProgress" : "completed" })];
    case "activity":
      return [step(row, picture)];
    case "run":
      return row.steps.map((s) => step(s, picture, row.id));
    case "failure":
      return [base(row, "error", row.title, { status: "failed", error: row.detail })];
    case "notice":
      return [base(row, row.origin === "steering" ? "steering" : "system", row.text, row.eventKind ? { event: row.eventKind } : {})];
    case "note":
      return [base(row, "note", row.text)];
    case "details":
      return row.entries.map((e) => ({ ...rowsOf(e, picture)[0], group: row.id }));
    case "attachments":
      return [base(row, "attachments", "", { images: row.items.map(picture) })];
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
function step(row, picture, group) {
  const { detail } = row;
  const thought = row.family === "reasoning";
  const summary = detail.description ?? detail.summary;
  return base(row, thought ? "reasoning" : "tool", thought ? (detail.output ?? "") : "", {
    status: row.state,
    images: (row.images ?? []).map(picture),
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

// Every waiting message in the app's own order, and whether the list draws it. The list counts the queued ones past the
// first few in a row of its own; the app made it from all of them, and keeps them as the text it compares them by.
export function waiting(screen) {
  const list = transcript(screen);
  const data = list?.props.data ?? [];
  const drawn = data.filter((row) => row.kind === "ghost").map((row) => row.ghost);
  const folded = data.find((row) => row.kind === "moreQueued")?.count ?? 0;
  if (folded === 0) return drawn.map((ghost) => ({ ghost, drawn: true }));
  const keys = new Set(drawn.map((ghost) => ghost.key));
  for (const source of sourcesOf(list, data)) {
    const all = typeof source === "string" && source.startsWith("[") ? JSON.parse(source) : [];
    if (all.length === drawn.length + folded) return all.map((ghost) => ({ ghost, drawn: keys.has(ghost.key) }));
  }
  throw new Error(`${folded} waiting messages cannot be read`);
}

// Whether only this phone knows of a waiting message: it never left, was refused, or nobody can say where it is.
export const isOwn = ({ state, origin }) => origin.kind !== "queue" && state !== "steering" && state !== "queued";

// The control that opens the messages the list only counts.
export const moreQueued = (screen) => find(transcript(screen), (el) => el.type === "Pressable" && keyAbove(el, (k) => k === "ghost:moreQueued") !== null);

function pending(ghost, screen, onScreen) {
  const offered = [...new Set([...ghost.buttons, ...ghost.menu])];
  const drawn = ghost.showDraftAttachments || ghost.origin.kind === "draft" ? find(screen, (el) => el.props.testID === `ghost:${ghost.state}`) : null;
  return {
    key: ghost.key,
    text: ghost.text,
    images: drawn === null ? [] : stagedImages(drawn),
    state: ghost.localQueued && ghost.state !== "held" ? "waiting" : ghost.state === "steering" && WAITS.test(ghost.caption) ? "held" : STATES[ghost.state],
    kind: ghost.state,
    caption: ghost.caption,
    ...(ghost.origin.clientMutationId ? { mutation: ghost.origin.clientMutationId } : {}),
    controls: offered.map((action) => (action === "cancel" && ghost.localQueued ? "Remove" : LABELS[action])),
    ...(onScreen ? {} : { offScreen: true }),
  };
}

const settings = ({ model, modelProfile, modelProvider, reasoningEffort, goal }) => ({
  model: [modelProfile || (modelProvider !== model ? modelProvider : ""), model || modelProvider].filter(Boolean).join("/"),
  effort: reasoningEffort ?? "",
  ...(goal?.objective ? { goal: { objective: goal.objective, status: goal.status } } : {}),
});

// What the agent, or the harness it runs in, waits for permission to do, with the controls that answer. The phone shows
// one request at a time and counts the others.
export function requests(screen, conversation = storeOf(screen)?.getState().conversation) {
  const out = [];
  const card = find(screen, testId("approval-dock"));
  const front = card === null ? undefined : propsAbove(card, (p) => p.request?.escalationId !== undefined)?.request.escalationId;
  for (const { escalationId, tool, deniedPath, requestedPath, mode } of conversation?.pendingEscalations ?? []) {
    const choices = escalationId !== front ? [] : findAll(card, (el) => /^approval-(allow:|deny$)/.test(el.props.testID ?? "")).map((el) => ({ el, verdict: el.props.testID === "approval-deny" ? "reject" : "allow" }));
    out.push({ id: escalationId, kind: "sandbox", tool, path: deniedPath, ...(requestedPath ? { asked: requestedPath } : {}), mode, ...(escalationId === front ? {} : { offScreen: true }), choices });
  }
  for (const { requestId, title, options } of conversation?.pendingAcpPermissions ?? []) {
    const buttons = findAll(screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.card?.requestId === requestId) !== null);
    out.push({ id: requestId, kind: "harness", title, ...(buttons.length > 0 ? {} : { offScreen: true }), choices: buttons.map((el, i) => ({ el, verdict: options[i].kind.split("_")[0] })) });
  }
  return out;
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
  return findAll(root, (el) => el.type === "Image" && /^Image /.test(el.props.accessibilityLabel ?? "") && typeof el.props.source?.uri === "string").map((el) => promised(el.props.source.uri));
}
