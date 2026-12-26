// What a person can see now, read off the rendered page: the DOM for controls and lists, and the props React
// rendered the transcript with for the rows the virtual list keeps off screen. Nothing is recomputed here.

import { digestOf, promised, sha, shownAs } from "../lib/pictures.mjs";
import { editorText, enabled, find, findAll, labelOf, propsAbove, propsBelow, stateAbove } from "./page.mjs";
import { pagesShown, panelOf } from "./screen.mjs";

export const toastsOf = (doc) => findAll(doc, "section[aria-label=Notifications] > [data-kind]", (el) => el.getAttribute("data-motion") !== "closing");

// The rows of the page beside the conversation, by what the page itself tells them apart with.
function listed(doc, pages) {
  const activity = pages.find((name) => name.startsWith("overview "));
  if (activity === undefined) return {};
  const folded = findAll(panelOf(doc), "[role=tabpanel] details").some((el) => !el.open && el.closest("[data-activity-anchor]") === null);
  return { ...(folded ? { folded } : {}), listed: { [activity]: findAll(doc, "[data-activity-anchor]").map((el) => el.getAttribute("data-activity-anchor")) } };
}

export function view(realm, only) {
  const doc = realm.window.document;
  if (only === "listed") return listed(doc, pagesShown(realm.window));
  const root = doc.getElementById("root");
  const banner = propsBelow(root, (p) => typeof p.onClientReplaced === "function" && typeof p.state === "string");
  const phase = banner?.state ?? "loading";
  const out = { connected: phase === "ready", phase, path: realm.window.location.pathname, sessions: sessions(doc) };
  Object.assign(out, organized(doc));
  const pages = pagesShown(realm.window);
  if (pages.length > 0) out.pages = pages;
  Object.assign(out, listed(doc, pages));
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
      // Without a turn end from the hub, unread is what this browser alone knows.
      ...(title.hasAttribute("data-unread") && session?.turn_ended_at !== undefined ? { unread: true } : {}),
    });
  }
  return out;
}

// How the list is ordered by a person: the sections of pinned sessions, and the projects that are favorites.
function organized(doc) {
  const pins = new Map();
  const projects = [];
  for (const title of findAll(doc, "[data-testid=rail-row-title]")) {
    const session = propsAbove(title, (p) => p.session?.ref !== undefined)?.session;
    const id = session?.pin_section_id;
    if (id === undefined) continue;
    const section = propsAbove(title, (p) => p.section?.id === id)?.section;
    if (section === undefined) continue;
    if (!pins.has(id)) pins.set(id, { section: section.name, sessions: [] });
    pins.get(id).sessions.push(session.ref);
  }
  for (const row of findAll(doc, "[data-project-key]")) {
    const project = propsAbove(row, (p) => p.node?.project !== undefined)?.node.project;
    if (project !== undefined) projects.push({ key: project.key, name: project.name, ...(project.favorite ? { favorite: true } : {}), ...(row.closest("[role=treeitem]")?.getAttribute("aria-expanded") === "false" ? { folded: true } : {}) });
  }
  return { ...(pins.size === 0 ? {} : { pins: [...pins.values()] }), ...(projects.length === 0 ? {} : { projects }) };
}

function openPanes(doc) {
  const out = [];
  for (const scaffold of findAll(doc, "[data-pane-scaffold-root]")) {
    const id = scaffold.getAttribute("data-pane-scaffold-root");
    if (id.startsWith("session:")) out.push(pane(scaffold, id.slice(8)));
  }
  return out;
}

const bodyOf = (list) => (list === null ? null : propsAbove(list, (p) => p.surface === "live" && p.model !== undefined && p.disclosureScope !== undefined));
// The session as the page was drawn from it, by the transcript or, while there is none, by the line under the composer.
function threadOf(root, body) {
  if (body !== null) return body.model;
  const line = find(root, "[data-testid=status-row]");
  return line === null ? undefined : propsAbove(line, (p) => p.model?.capabilities !== undefined)?.model;
}
export const settings = ({ model, modelProfile, modelProvider, reasoningEffort, goal }) => ({
  model: [modelProfile || (modelProvider !== model ? modelProvider : ""), model || modelProvider].filter(Boolean).join("/"),
  effort: reasoningEffort ?? "",
  ...(goal?.objective ? { goal: { objective: goal.objective, status: goal.status } } : {}),
});

// What the agent, or the harness it runs in, waits for permission to do, with the controls that answer.
export function requests(root, thread = threadOf(root, bodyOf(find(root, "[data-testid=transcript-virtual-list]")))) {
  const out = findAll(root, "[data-sandbox-escalation-card]").map((card) => {
    const { escalationId, tool, deniedPath, requestedPath, mode } = propsAbove(card, (p) => p.escalation !== undefined).escalation;
    const error = find(card, "[data-testid=sandbox-escalation-error]")?.textContent;
    const choices = findAll(card, "button").map((el, i) => ({ el, verdict: i === 0 ? "allow" : "reject" }));
    return { id: escalationId, kind: "sandbox", tool, path: deniedPath, ...(requestedPath ? { asked: requestedPath } : {}), mode, ...(error ? { error } : {}), choices };
  });
  if (thread?.pendingAcpPermissions?.length > 0) {
    const cardOf = (el) => propsAbove(el, (p) => p.card?.requestId !== undefined)?.card;
    const buttons = findAll(root, "button", (el) => cardOf(el) !== undefined);
    if (buttons.length > 0) {
      const { requestId, title, options } = cardOf(buttons[0]);
      out.push({ id: requestId, kind: "harness", title, choices: buttons.map((el, i) => ({ el, verdict: options[i].kind.split("_")[0] })) });
    }
  }
  return out;
}

function pane(root, ref) {
  const list = find(root, "[data-testid=transcript-virtual-list]");
  const body = bodyOf(list);
  const composer = find(root, "[data-testid=composer-form]");
  const model = body?.model;
  const editor = composer === null ? null : composer.querySelector("[role=textbox]");
  const submit = find(root, "[data-testid=composer-submit]");
  const steer = find(root, "[data-testid=composer-steer]");
  const stop = find(root, "[data-testid=composer-stop]");
  const error = find(root, "[role=alert]")?.textContent.trim();
  const older = body?.loadOlderRow?.props;
  const thread = threadOf(root, body);
  const skeleton = find(root, "[data-testid=session-loading-skeleton]") !== null;
  return {
    ref,
    title: find(root, "h2")?.textContent.trim() ?? "",
    status: model?.status?.type ?? "",
    // An empty session has no transcript list, but it has a composer.
    loading: skeleton || (body === null && composer === null && find(root, "[data-ask-batch]") === null),
    ...(error ? { error } : {}),
    rows: list === null ? [] : rows(list, body),
    ...(thread === undefined ? {} : settings(thread)),
    pending: pendingRows(root, list, ref),
    requests: requests(root, thread).map(({ choices, ...request }) => ({ ...request, choices: choices.filter((c) => enabled(c.el)).map((c) => labelOf(c.el)) })),
    questions: questions(root),
    ...(model?.askPending === true && find(root, "[data-ask-batch]") === null ? { askOffScreen: true } : {}),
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
  const { _realm: realm } = list;
  const out = [];
  for (const row of body?.preparedView?.rows ?? []) {
    const onScreen = shown.has(row.id);
    const items = itemsOf(row);
    if (items.length === 0) {
      out.push({ key: row.id, kind: row.kind === "turnFooter" ? "turn" : row.kind, text: "", status: row.turn?.status ?? "", ...(row.turn?.error ? { error: text(row.turn.error) } : {}) });
      continue;
    }
    for (const item of items) out.push(itemRow(item, items.length > 1 || row.kind !== "item" ? row.id : undefined, onScreen, row, realm));
  }
  return out;
}

function itemsOf(row) {
  if (row.item !== undefined) return [row.item];
  if (row.run !== undefined) return row.run.entries.map((e) => e.item);
  if (row.items !== undefined) return row.items;
  return (row.entries ?? []).flatMap((e) => (e.item !== undefined ? [e.item] : (e.items ?? [])));
}

function itemRow(item, group, onScreen, row, realm) {
  const out = {
    key: item.transcriptKey ?? item.id,
    kind: item.error !== undefined && item.type === "error" ? "error" : (KINDS[item.type] ?? item.type),
    // A streaming item renders its pending chunks instead of its text.
    text: item.pendingText === undefined ? unwrapped(item) : Array.from(item.pendingText).join(""),
    images: picturesOf(item, realm, onScreen),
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

// The page asks for a picture when its row is on screen.
const picturesOf = (item, realm, onScreen = true) => (item?.images ?? []).map(({ src }) => (onScreen ? shownAs(realm, src) : promised(src)));

// What the page says of a steered message that no running turn will take. The row carries no other sign of it.
const WAITS = /\bnext turn\b/i;
const PENDING_STATES = { queued: "queued", waiting: "waiting", blocked: "uncertain", canceled: "canceled", refused: "failed", "refused-stop": "failed", "control-failure": "failed", orphaned: "orphaned" };

// The waiting messages that the page keeps for the last row of its list, which is drawn only while the end is in sight.
// The one that is being edited is in the composer instead.
const isWaiting = (m) => typeof m === "object" && m !== null && Array.isArray(m.queueEntryIds) && typeof m.displayText === "string" && typeof m.state === "string";
const typeOf = (v) => Object.prototype.toString.call(v).slice(8, -1);
function waiting(list, ref) {
  const all = list === null ? null : stateAbove(list, (v) => Array.isArray(v) && v.length > 0 && v.every(isWaiting));
  if (all === null) return [];
  const memo = stateAbove(list, (v) => Array.isArray(v) && typeOf(v[0]) === "Set" && Array.isArray(v[1]) && v[1].length === 2 && typeOf(v[1][0]) === "Map" && v[1][1] === ref);
  const edited = memo?.[0] ?? new Set();
  return all.filter((m) => !(m.recovery ? edited.has(m.recovery.clientMutationId) : m.recoveryKind !== undefined && edited.has(m.id)));
}
// A message without an entry of its own is called by its place, counted from 0. The daemon numbers its entries from 1, so
// the place says nothing of one that has a name.
const idsOf = (m) => [m.id, m.displayId, m.outbox?.clientMutationId, m.optimistic?.clientMutationId, m.recovery?.clientMutationId, m.queueEntryId, ...m.queueEntryIds, m.queueIndex === undefined || m.queueEntryId !== undefined || m.queueEntryIds.length > 0 ? undefined : `queue_${m.queueIndex}`].filter((id) => id !== undefined);
// The row in the list of the waiting message with this key, if it is drawn.
export function pendingRow(root, key) {
  const stack = find(root, "[data-testid=pending-row-stack]");
  if (stack === null) return null;
  const ids = waiting(find(root, "[data-testid=transcript-virtual-list]"), root.getAttribute("data-pane-scaffold-root").slice(8)).map(idsOf).find((x) => x.includes(key)) ?? [key];
  return [...stack.children].find((li) => ids.includes(propsAbove(li, (p) => p.item !== undefined && p.provisional !== undefined)?.item.id)) ?? null;
}
const KEPT_STATES = { waiting: "waiting", sending: "sending", queued: "queued", held: "held", delivering: "sending", uncertain: "uncertain", canceled: "canceled", refused: "failed", orphaned: "orphaned" };

function pendingRows(root, list, ref) {
  const stack = find(root, "[data-testid=pending-row-stack]");
  const drawn = stack === null ? [] : drawnRows(root, stack);
  const kept = waiting(list, ref).filter((m) => !idsOf(m).some((id) => drawn.some((row) => row.key === id)));
  const working = bodyOf(list)?.model?.status?.type === "active";
  return [
    ...drawn,
    ...kept.map((m) => ({
      key: m.id,
      text: m.displayText,
      images: picturesOf(m, root._realm, false),
      state: KEPT_STATES[m.state] ?? (working ? "sending" : "held"),
      controls: [],
      offScreen: true,
    })),
  ];
}
function drawnRows(root, stack) {
  return [...stack.children].map((li) => {
    const kind = li.getAttribute("data-kind");
    const props = propsAbove(li, (p) => p.item !== undefined && p.provisional !== undefined);
    const item = props?.item;
    const caption = props?.provisional ?? "";
    return {
      key: item?.id ?? "",
      text: item?.text ?? li.querySelector("[data-message-body]")?.textContent ?? "",
      images: picturesOf(item, root._realm),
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
