// Browser-verification harness for the session transcript's jump-to-latest
// pill (NewContentPill + useTranscriptScroll's jumpToBottom, PR #851).
//
// The bug this harness exists to catch: jumpToBottom used to trust the
// virtualizer's estimate-derived landing. With dynamic rows whose measured
// heights far exceed the 96px estimate (TranscriptBody's
// ESTIMATED_TURN_HEIGHT), scrollToIndex(count-1, {align:"end"}) can settle
// short of the true DOM bottom - and whether a correction arrives afterward
// is timing-dependent (the reconcile loop settles after one stable frame,
// ResizeObserver delivery is async). The fix pins el.scrollTop to
// scrollHeight - clientHeight from LIVE geometry right after engaging the
// virtualizer. jsdom cannot see any of this (no layout, no ResizeObserver,
// no native scroll events - kata tzqz), so the only honest reproduction is a
// real browser running the real Session pane.
//
// Renders the REAL Session (transcript VirtualList, NewContentPill,
// useTranscriptScroll, the lot) against a FakeClient with a scripted thread
// whose turn heights are deliberately divergent, then exposes the geometry
// probes scripts/transcriptscrollguard/run.mjs drives over CDP. The scenario
// mirrors production: scroll away (a REAL scrollTop assignment - the browser
// dispatches the native scroll event that reveals the pill), new large turns
// arrive while away (never rendered, so the virtualizer holds only estimates
// for them), then the pill is clicked and the landing must settle at the
// true bottom, with the pill cleared by the landing's own native scroll
// event.

import type {
  AnyNotification,
  Thread,
  ThreadCapabilities,
  ThreadItem,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  Turn,
} from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { Suspense } from "react";
import { createRoot } from "react-dom/client";
import "../panes/session";
import "../panes/settings";
import "../panes/transcript";
import "../panes/welcome";
import Session from "../panes/session/Session";
import { seenWatermarkKey, writeSeenWatermark } from "../panes/session/transcript/flow/seenWatermark";
import { captureTranscriptViews } from "../panes/session/transcript/flow/transcriptViewRegistry";
import { readingEntryPoint } from "../panes/session/transcript/flow/viewAnchor";
import { openTranscript } from "../panes/session/transcript/openTranscript";
import { pagingByRef } from "../panes/session/transcript/transcriptPaging";
import Transcript from "../panes/transcript/Transcript";
import { AppShell } from "../shell/AppShell";
import { ClientProvider } from "../shell/clientContext";
import { DockHost } from "../shell/DockHost";
import { DockRegion } from "../shell/DockRegion";
import { existingConversationPaneLifetime } from "../shell/paneLifetime";
import { paneFor } from "../shell/paneRegistry";
import { PaneVisibilityContext } from "../shell/paneVisibility";
import { paneToURL } from "../shell/routing";
import { sourcePaneSessionRef, useWorkspaceStore, workspaceStore } from "../shell/workspace";
import { connectionStore } from "../stores/connection";
import { type FontSizePref, prefsStore } from "../stores/prefs";
import { threadsStore } from "../stores/threads";
import { transcriptDisplayStore } from "../stores/transcriptDisplay";
import { Toast } from "../widgets";
import { harnessRoot } from "./mountHarness";
import { mulberry32 } from "./mulberry32";
import {
  createPagedOpenSettleTracker,
  createTranscriptSettleTracker,
  describeTranscriptSettleBlocker,
  SETTLE_OVERFLOW_FACTOR,
  type TranscriptGeometry,
} from "./transcriptSettle";

const consoleError = console.error;
const consoleErrors: string[] = [];
console.error = (...args: unknown[]) => {
  consoleErrors.push(args.map((arg) => (arg instanceof Error ? arg.stack : String(arg))).join(" "));
  consoleError.apply(console, args);
};

window.addEventListener("error", (event) => {
  const target = window as typeof window & { __tsgErrors?: string[] };
  target.__tsgErrors = [...(target.__tsgErrors ?? []), event.error?.stack ?? event.message];
});
window.addEventListener("unhandledrejection", (event) => {
  const target = window as typeof window & { __tsgErrors?: string[] };
  target.__tsgErrors = [...(target.__tsgErrors ?? []), event.reason?.stack ?? String(event.reason)];
});

function pageErrors(): string[] {
  return [...((window as typeof window & { __tsgErrors?: string[] }).__tsgErrors ?? []), ...consoleErrors];
}

function throwOnPageErrors(context: string): void {
  const errors = pageErrors();
  if (errors.length > 0) throw new Error(`transcriptscrollguard page errors during ${context}: ${errors.join("\n")}`);
}

const SEARCH = new URLSearchParams(window.location.search);
const ENDED = SEARCH.get("ended") === "1";
// ?stall=chat|intent: the compact-history paging pass (#7682). One positioned
// turn whose older pages carry hidden rows only, so each successful page
// advances the cursor without adding height. The pass needs the real Session
// dock at a fixed compact port, so the flag implies ?dock=1.
const STALL_MODE = SEARCH.get("stall");
const STALL = STALL_MODE === "chat" || STALL_MODE === "intent";
const STALL_INTENT = STALL_MODE === "intent";
// ?fill=1 (with ?stall=): the same 40-item turn with every item visible, so the
// open genuinely overflows. The control: the paging row mounts and makes no
// request on open.
const STALL_FILL = STALL && SEARCH.get("fill") === "1";
const PREPEND_PASS = SEARCH.get("prepend");
const HELD_PREPEND = PREPEND_PASS === "follower" || PREPEND_PASS === "replacement";
// ?growth=mermaid|gallery: one message body whose content grows after the
// reader has taken a place in it. Mermaid grows a diagram ABOVE the visible
// paragraph (the reading line must not move); the gallery grows below the
// visible text (nothing above it grew, so the reader must not be moved).
const GROWTH = SEARCH.get("growth");
const GROWTH_MODE = GROWTH === "mermaid" || GROWTH === "gallery" ? GROWTH : null;
// ?splitprepend=1: a paginated turn whose older page is the SAME turn's
// earlier items. The prepend inserts new rows above the reader's place; the
// row they are reading must stay exactly where it is.
const SPLIT_PREPEND = SEARCH.get("splitprepend") === "1";
const REPLACEMENT_REF = "local:transcriptscrollguard-replacement-target";
// Turns the replacement read installs. The pass parks this pane mid-history and
// expects no page demand of its own: it must sit outside the three-viewport
// lookahead band above the top, which a short transcript cannot do. The panel
// is ~337px per turn, so 24 turns put the midpoint ~3.6k px down, well past the
// band's 2154px floor for this 718px port.
const REPLACEMENT_TURNS = 24;
const DOCK = SEARCH.get("dock") === "1" || STALL || PREPEND_PASS === "replacement";
// Mounts the reader through the shell's own focused-pane slot (the registry
// every host renders panes from, keyed by the workspace's focused pane id)
// instead of the bare component, so a focus change unmounts the reader the
// same way the Settings swap does.
const PANE_FOCUS_HOST = SEARCH.get("paneHost") === "shell";
// Mounts the REAL AppShell over this fixture's client, so a pass can take the
// route a phone takes: the Settings URL replaces the primary pane (and with it
// the session's pane lifetime) and the session URL opens the session again.
const APP_SHELL = SEARCH.get("appShell") === "1";
const READER_PANE_ID = "transcriptscrollguard";
const SETTINGS_PANE_ID = "transcriptscrollguard-settings";
function fixtureIdentity() {
  if (ENDED) return { refSuffix: "-ended", idSuffix: "_ended", sessionSuffix: "_ended" };
  if (STALL) return { refSuffix: "-stall", idSuffix: "_stall", sessionSuffix: "" };
  if (GROWTH_MODE !== null)
    return { refSuffix: `-growth-${GROWTH_MODE}`, idSuffix: `_growth_${GROWTH_MODE}`, sessionSuffix: "" };
  if (SPLIT_PREPEND) return { refSuffix: "-split", idSuffix: "_split", sessionSuffix: "" };
  if (PREPEND_PASS === "follower" || PREPEND_PASS === "replacement")
    return { refSuffix: `-${PREPEND_PASS}`, idSuffix: `_${PREPEND_PASS}`, sessionSuffix: `_${PREPEND_PASS}` };
  if (DOCK) return { refSuffix: "-dock", idSuffix: "", sessionSuffix: "" };
  return { refSuffix: "", idSuffix: "", sessionSuffix: "" };
}
const FIXTURE = fixtureIdentity();
const REF = `local:transcriptscrollguard${FIXTURE.refSuffix}`;
const THREAD_ID = `thr_transcriptscrollguard${FIXTURE.idSuffix}`;

// The transcript's row heights must be variable AND identical on every run -
// a guard whose geometry depends on Math.random() cannot be bisected or
// reproduced.
const rand = mulberry32(0x5eed);

const WORDS = [
  "transcript",
  "scroll",
  "landing",
  "estimate",
  "measure",
  "viewport",
  "virtualizer",
  "correction",
  "anchor",
  "reader",
  "bottom",
  "pill",
  "native",
  "event",
  "geometry",
  "settle",
];

function sentence(wordCount: number, tag: string): string {
  const words: string[] = [];
  for (let i = 0; i < wordCount; i++) words.push(WORDS[Math.floor(rand() * WORDS.length)] ?? "jump");
  return `${tag}: ${words.join(" ")}.`;
}

function paragraphs(count: number, tag: string): string {
  const blocks: string[] = [];
  for (let i = 0; i < count; i++) blocks.push(sentence(9 + Math.floor(rand() * 14), `${tag} p${i}`));
  return blocks.join("\n\n");
}

function wireTurn(id: string, userText: string, agentText: string): Turn {
  return {
    id,
    itemsView: "full",
    status: "completed",
    items: [
      { type: "userMessage", id: `${id}_user`, turnId: id, text: userText, status: "completed" },
      { type: "agentMessage", id: `${id}_agent`, turnId: id, text: agentText, status: "completed" },
    ],
  };
}

// 42 turns, heights deliberately divergent: most turns are short (1-3
// paragraphs, ~100-250px rendered), every sixth turn carries 14-28
// paragraphs (~700-1500px) - against the virtualizer's flat 96px estimate,
// every row measures differently from its estimate in both directions of
// error, which is what makes an estimate-derived landing land short.
const INITIAL_TURN_COUNT = ENDED ? 240 : 42;
const initialTurns: Turn[] = Array.from({ length: INITIAL_TURN_COUNT }, (_, i) => {
  const id = `turn_${i + 1}`;
  const agentParagraphs = i % 6 === 5 ? 14 + Math.floor(rand() * 15) : 1 + Math.floor(rand() * 3);
  return wireTurn(
    id,
    sentence(4 + Math.floor(rand() * 8), `turn ${i + 1} ask`),
    paragraphs(agentParagraphs, `turn ${i + 1}`),
  );
});

// --- ?growth=mermaid|gallery fixture -------------------------------------
// One message body holding a leaf block the reader can sit on plus content on
// one side of it that grows after the reader is there. Every row must render a
// real measured height, so the pass reads the same layout production does.
const GROWTH_TURN_COUNT = 20;
const GROWTH_MERMAID_TURN_ID = "turn_growth_mermaid";
const GROWTH_GALLERY_TURN_ID = "turn_growth_gallery";
const GROWTH_TAIL_TURN_ID = "turn_growth_tail";
// The reading paragraph sits directly under the diagram, so the diagram's
// growth is growth above the paragraph the reader is on.
function growthReadingParagraph(tag: string): string {
  return `${sentence(14, tag)} ${sentence(14, `${tag} continued`)}`;
}
function growthMermaidText(): string {
  return [
    paragraphs(2, "growth lead"),
    "```mermaid\nflowchart TD\n  Start[Start] --> Finish[Finish]\n```",
    growthReadingParagraph("growth reading"),
    paragraphs(18, "growth trailing"),
  ].join("\n\n");
}
// The gallery hangs below the message's text inside the same row, so its
// growth is growth BELOW the paragraph the reader is on.
function growthGalleryTurn(): Turn {
  return {
    id: GROWTH_GALLERY_TURN_ID,
    itemsView: "full",
    status: "completed",
    items: [
      {
        type: "userMessage",
        id: `${GROWTH_GALLERY_TURN_ID}_user`,
        turnId: GROWTH_GALLERY_TURN_ID,
        text: growthReadingParagraph("gallery reading"),
        images: [
          {
            type: "image",
            mediaType: "image/png",
            name: "pixel.png",
            data: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==",
          },
        ],
      },
    ],
  };
}
function growthTurns(): Turn[] {
  const turns = Array.from({ length: GROWTH_TURN_COUNT - 3 }, (_, i) => {
    const id = `turn_growth_${i + 1}`;
    return wireTurn(id, sentence(4, `growth ask ${i + 1}`), paragraphs(1 + (i % 3), `growth ${i + 1}`));
  });
  if (GROWTH_MODE === "mermaid") {
    const lead = Array.from({ length: 2 }, (_, i) => {
      const id = `turn_growth_lead_${i + 1}`;
      return wireTurn(id, sentence(4, `growth lead ask ${i + 1}`), paragraphs(2, `growth lead ${i + 1}`));
    });
    return [
      ...turns,
      ...lead,
      wireTurn(GROWTH_MERMAID_TURN_ID, sentence(4, "growth mermaid ask"), growthMermaidText()),
    ];
  }
  return [
    ...turns,
    growthGalleryTurn(),
    wireTurn(GROWTH_TAIL_TURN_ID, sentence(4, "growth tail ask"), paragraphs(20, "growth tail")),
  ];
}

// --- ?splitprepend=1 fixture ---------------------------------------------
// One paginated turn. Its later fragment is what the browser opens with; its
// older page is the same turn's earlier items, so merging it inserts rows above
// the reader's place inside the row they are reading.
const SPLIT_CURSOR = "cursor_split";
const SPLIT_TURN_ID = "turn_split";
const SPLIT_LATER_ENTRY = 10;
const SPLIT_EARLIER_ENTRY = 9;
const SPLIT_LATER_ITEMS = 20;
const SPLIT_EARLIER_ITEMS = 12;
function splitItem(entry: number, index: number, tag: string): ThreadItem {
  const id = `split_${tag}_${index}`;
  const base = { id, turnId: SPLIT_TURN_ID, position: { entry, item: index } };
  return index % 2 === 0
    ? { ...base, type: "userMessage", text: sentence(6, `${tag} ask ${index}`) }
    : { ...base, type: "agentMessage", text: paragraphs(1 + (index % 2), `${tag} reply ${index}`) };
}
const splitEarlierItems: ThreadItem[] = Array.from({ length: SPLIT_EARLIER_ITEMS }, (_, i) =>
  splitItem(SPLIT_EARLIER_ENTRY, i, "earlier"),
);
const splitLaterItems: ThreadItem[] = Array.from({ length: SPLIT_LATER_ITEMS }, (_, i) =>
  splitItem(SPLIT_LATER_ENTRY, i, "later"),
);
const SPLIT_TURN: Turn = {
  id: SPLIT_TURN_ID,
  itemsView: "fragment",
  hasEarlierItems: true,
  status: "completed",
  items: splitLaterItems,
};

const fixtureTurns: Turn[] = GROWTH_MODE !== null ? growthTurns() : SPLIT_PREPEND ? [SPLIT_TURN] : initialTurns;

// ?paged=1: the read answers with a page plus an olderCursor, so the paging row
// mounts - the open-with-history shape the other passes lack.
// ?readonly=1: render the transcript pane for a session ref instead of the
// live Session. The read-only surface is gone from the product, so it
// recovers as the live conversation - the same ConversationBody and
// useTranscriptScroll coordinator (#2963) - and its paging and landing must
// behave identically, with the conversation's pane footer rendered.
const PAGED = new URLSearchParams(window.location.search).get("paged") === "1";
const READONLY = new URLSearchParams(window.location.search).get("readonly") === "1";
// Hold hydration explicitly so the browser guard exercises pre-mount frames.
const DEFER_READ = new URLSearchParams(window.location.search).get("deferRead") === "1";
let releaseRead: (() => void) | undefined;
const readAdmission = DEFER_READ
  ? new Promise<void>((resolve) => {
      releaseRead = resolve;
    })
  : undefined;
const OLDER_CURSOR = "cursor_page_1";
const NEXT_OLDER_CURSOR = "cursor_page_2";
const REPLACEMENT_CURSOR = "cursor_replacement";
const OLDER_PAGE_TURNS = ENDED ? 20 : 12;
let releaseOlder: (() => void) | undefined;
const olderAdmission =
  ENDED || HELD_PREPEND || SPLIT_PREPEND
    ? new Promise<void>((resolve) => {
        releaseOlder = resolve;
      })
    : undefined;
let olderPageCalls = 0;
let olderReplies = 0;
const olderPageTurns: Turn[] = Array.from({ length: OLDER_PAGE_TURNS }, (_, i) => {
  const id = `${ENDED ? "ended_" : ""}older_${i + 1}`;
  // Empty and tool-only turns need not produce display rows. The anchor must
  // survive production projection, not assume a row per model turn.
  if (ENDED && i < 2) return { id, itemsView: "full", status: "completed", items: [] };
  if (ENDED && i < 4)
    return {
      id,
      itemsView: "full",
      status: "completed",
      items: [
        {
          id: `${id}_tool`,
          turnId: id,
          type: "commandExecution",
          text: "",
          toolName: "read_file",
          output: "older output",
          status: "completed",
        },
      ],
    };
  return wireTurn(id, sentence(4, `older ${i + 1} ask`), paragraphs(ENDED ? 1 + (i % 7) : 4, `older ${i + 1}`));
});

// Turns appended WHILE the reader is scrolled away: never rendered, so at
// click time the virtualizer holds only the 96px estimate for them while
// their real rendered height is ~1-2 viewport heights each. This is the
// exact production shape the fix targets (new content arrives, pill shows
// "N new", the jump must land on the true bottom).
const APPEND_TURN_COUNT = 3;
const APPEND_PARAGRAPHS = 26;

const CAPABILITIES: ThreadCapabilities = {
  send: true,
  steer: true,
  interrupt: true,
  compact: true,
  clear: true,
  forkFromTurn: true,
  shutdown: true,
  changeModel: true,
  changeVisionModel: true,
  queue: true,
  goal: true,
  sharedNotes: true,
  rename: true,
};

const THREAD: Thread = {
  id: THREAD_ID,
  sessionId: `sess_transcriptscrollguard${FIXTURE.sessionSuffix}`,
  preview: "transcript scroll guard",
  ephemeral: false,
  modelProvider: "anthropic/claude-sonnet-4-5",
  createdAt: 1000,
  updatedAt: 1000,
  status: { type: ENDED ? "ended" : "idle" },
  cwd: "/tmp/project",
  cliVersion: "1.0.0",
  source: "evener",
  evener: { ref: REF, capabilities: CAPABILITIES, queue: { revision: 0 } },
  turns: fixtureTurns,
};

// --- #7682 compact-history fixture ---------------------------------------
// The shape the issue measured: a transcript too short to scroll, one
// positioned turn, and older history whose next page adds hidden rows only.
// The Chat preset hides reasoning rows and the Intent preset hides routine
// system rows, so at either detail level a merged page can advance the cursor
// while the rendered content keeps its exact height. The third and oldest page
// carries the visible older reply and ends the history, which is what makes the
// stall observable: after two height-free advances the reader still has older
// dialogue to reach, with a cursor already in hand.
const STALL_CURSOR_A = "cursor_stall_a";
const STALL_CURSOR_B = "cursor_stall_b";
const STALL_CURSOR_C = "cursor_stall_c";
const STALL_TURN_ID = "turn_stall";
const STALL_OLD_AGENT_ID = "stall_old_agent";
const STALL_TURN_ENTRY = 10;
const STALL_PAGE_ENTRIES = [9, 8, 7] as const;
// The dock's fixed outer height. The issue's port was ~209px under the pane
// chrome; this leaves a compact port of the same order: the two visible rows
// fit (so the open does not auto-load) while later pages have nowhere to show.
const STALL_DOCK_HEIGHT = 420;

function stallHiddenItem(entry: number, index: number): ThreadItem {
  const id = `stall_hidden_${entry}_${index}`;
  if (STALL_INTENT) {
    return {
      type: "systemMessage",
      id,
      turnId: STALL_TURN_ID,
      eventKind: "environment",
      text: `stall environment ${index}`,
      position: { entry, item: index },
    };
  }
  return {
    type: "reasoning",
    id,
    turnId: STALL_TURN_ID,
    text: `stall reasoning ${index}`,
    position: { entry, item: index },
  };
}

function stallInitialItems(): ThreadItem[] {
  const tail = Array.from({ length: 38 }, (_, offset): ThreadItem => {
    const index = offset + 2;
    if (!STALL_FILL) return stallHiddenItem(STALL_TURN_ENTRY, index);
    // The overflowing control: the same item count, all visible.
    return {
      type: "agentMessage",
      id: `stall_item_${index}`,
      turnId: STALL_TURN_ID,
      text: "stall visible item",
      position: { entry: STALL_TURN_ENTRY, item: index },
    };
  });
  return [
    {
      type: "userMessage",
      id: "stall_user",
      turnId: STALL_TURN_ID,
      text: "stall ask",
      position: { entry: STALL_TURN_ENTRY, item: 0 },
    },
    {
      type: "agentMessage",
      id: "stall_agent",
      turnId: STALL_TURN_ID,
      text: "stall reply",
      position: { entry: STALL_TURN_ENTRY, item: 1 },
    },
    ...tail,
  ];
}

const STALL_INITIAL_TURNS: Turn[] = [
  {
    id: STALL_TURN_ID,
    itemsView: "fragment",
    hasEarlierItems: true,
    status: "completed",
    items: stallInitialItems(),
  },
];

interface StallCallRecord {
  cursor: string | null;
  itemLimit: number | null;
  itemsBefore: number;
  /** Geometry read before the page is handed back to the store. */
  geometryBefore: TranscriptGeometry | null;
}
const stallCalls: StallCallRecord[] = [];

function stallTurnItemCount(): number {
  const model = threadsStore.getState().threads.get(REF);
  const turn = model?.turns.find((candidate) => candidate.id === STALL_TURN_ID);
  return turn?.items.length ?? 0;
}

function stallOlderPage(cursor: string | null): ThreadTurnsListResponse {
  if (cursor === STALL_CURSOR_A) {
    return {
      data: [
        {
          id: STALL_TURN_ID,
          itemsView: "fragment",
          hasEarlierItems: true,
          hasLaterItems: true,
          status: "completed",
          items: Array.from({ length: 40 }, (_, index) => stallHiddenItem(STALL_PAGE_ENTRIES[0], index)),
        },
      ],
      nextCursor: STALL_CURSOR_B,
    };
  }
  if (cursor === STALL_CURSOR_B) {
    return {
      data: [
        {
          id: STALL_TURN_ID,
          itemsView: "fragment",
          hasEarlierItems: true,
          hasLaterItems: true,
          status: "completed",
          items: Array.from({ length: 40 }, (_, index) => stallHiddenItem(STALL_PAGE_ENTRIES[1], index)),
        },
      ],
      nextCursor: STALL_CURSOR_C,
    };
  }
  if (cursor === STALL_CURSOR_C) {
    // The oldest page: the visible older reply, then the end of history. The
    // transcript stays too short to scroll, so the reply appears in place
    // rather than arriving below the reader's view.
    return {
      data: [
        {
          id: STALL_TURN_ID,
          itemsView: "fragment",
          hasEarlierItems: false,
          hasLaterItems: true,
          status: "completed",
          items: [
            {
              type: "agentMessage",
              id: STALL_OLD_AGENT_ID,
              turnId: STALL_TURN_ID,
              text: "stall older reply",
              position: { entry: STALL_PAGE_ENTRIES[2], item: 0 },
            },
            ...Array.from({ length: 4 }, (_, offset) => stallHiddenItem(STALL_PAGE_ENTRIES[2], offset + 1)),
          ],
        },
      ],
    };
  }
  // Anything else is demand the pass must never make: one request per key.
  throw new Error(`stall fixture received an unexpected older cursor: ${String(cursor)}`);
}

const fake = new FakeClient("ready");
// The read's identity must match the history/updated notifications
// appendLargeTurns emits below (same bootGeneration/epoch/incarnation): a
// mismatch reads as a newer generation and invalidates the thread, so the
// appended turns would never merge (kata read this the hard way once).
const BOOT_GENERATION = "1";
const EPOCH = 1;
const INCARNATION = "inc-1";
// The hub stamps requestGeneration on every read response, and the echo is
// load-bearing once the session cache is in play: a pane that opens on a
// cached shell issues its reconciling read with a bumped generation, and a
// generation-less response is discarded as superseded (readDisposition) —
// stranding the pane on the cursor-less shell. The suites' echoingReadHandler
// exists for the same contract.
fake.on("thread/read", async (params) => {
  await readAdmission;
  if (!params.ref) throw new Error("transcript fixture requires a session ref");
  if (STALL && params.ref === REF) {
    return {
      thread: { ...THREAD, turns: STALL_INITIAL_TURNS },
      bootGeneration: BOOT_GENERATION,
      epoch: EPOCH,
      snapshot: { incarnation: INCARNATION, length: 1 },
      requestGeneration: params.requestGeneration,
      olderCursor: STALL_CURSOR_A,
    } satisfies ThreadReadResponse;
  }
  return {
    thread:
      params.ref === REF
        ? THREAD
        : {
            ...THREAD,
            name: params.ref,
            id: `thr_${params.ref}`,
            sessionId: `sess_${params.ref}`,
            evener: { ...THREAD.evener, ref: params.ref },
            turns: initialTurns.slice(0, REPLACEMENT_TURNS),
          },
    bootGeneration: BOOT_GENERATION,
    epoch: EPOCH,
    snapshot: { incarnation: INCARNATION, length: INITIAL_TURN_COUNT },
    requestGeneration: params.requestGeneration,
    ...(SPLIT_PREPEND
      ? { olderCursor: SPLIT_CURSOR }
      : PAGED
        ? { olderCursor: params.ref === REPLACEMENT_REF ? REPLACEMENT_CURSOR : OLDER_CURSOR }
        : {}),
  } satisfies ThreadReadResponse;
});
// SessionChrome/Composer idle-time reads; scripted so nothing rejects into an
// unhandledrejection and pollutes the page-error probe.
fake.on("evener/tasks/list", () => ({ data: [] }));
fake.on("model/list", () => ({ data: [{ provider: "anthropic", model: "claude-sonnet-4-5" }] }));
if (PAGED) {
  fake.on("thread/turns/list", async (params) => {
    olderPageCalls += 1;
    if (
      ENDED &&
      (params.cursor !== OLDER_CURSOR ||
        params.itemLimit !== 40 ||
        olderPageTurns.reduce((count, turn) => count + (turn.items?.length ?? 0), 0) > params.itemLimit)
    ) {
      throw new Error("ended fixture requires the production 40-item older page request");
    }
    if (HELD_PREPEND && (params.ref !== REF || params.cursor !== OLDER_CURSOR || params.itemLimit !== 40)) {
      throw new Error(`unexpected held prepend request: ${JSON.stringify(params)}`);
    }
    await olderAdmission;
    olderReplies += 1;
    return { data: olderPageTurns, nextCursor: HELD_PREPEND ? NEXT_OLDER_CURSOR : undefined };
  });
}
if (SPLIT_PREPEND) {
  fake.on("thread/turns/list", async (params) => {
    if (params.ref !== REF || params.cursor !== SPLIT_CURSOR || params.itemLimit !== 40)
      throw new Error(`unexpected split prepend request: ${JSON.stringify(params)}`);
    olderPageCalls += 1;
    await olderAdmission;
    olderReplies += 1;
    return {
      data: [
        {
          id: SPLIT_TURN_ID,
          itemsView: "fragment",
          hasEarlierItems: false,
          hasLaterItems: true,
          status: "completed",
          items: splitEarlierItems,
        },
      ],
      nextCursor: undefined,
    };
  });
}
if (STALL) {
  fake.on("thread/turns/list", (params: { cursor?: string; itemLimit?: number }) => {
    const el = findScrollElement();
    // Recorded at the request, because that is the only moment a sample
    // describes this page: the cursor asked for, the production item limit, the
    // item count the model holds going in, and the port's geometry then. A
    // later sample would describe whatever commit happened to run next.
    stallCalls.push({
      cursor: params.cursor ?? null,
      itemLimit: params.itemLimit ?? null,
      itemsBefore: stallTurnItemCount(),
      geometryBefore: el === null ? null : geometryOf(el),
    });
    return stallOlderPage(params.cursor ?? null);
  });
}
connectionStore.getState().connect(fake);

// The model's turn count, tracked store-side so appendLargeTurns() can prove
// the append actually landed in the model (not just that a notification was
// emitted) before the guard clicks the pill.
let modelTurnCount = 0;
threadsStore.subscribe((state) => {
  const model = state.threads.get(REF);
  if (model) modelTurnCount = model.turns.length;
});

// ?seen=<turn id>: this browser last left the session with that turn as its
// latest finished one, so every later turn is a reply it has not shown and the
// session opens at the first of them. Every other pass clears the watermark:
// an earlier pass's unmount writes one, and the open those passes measure is
// the plain one that lands at the end.
const SEEN = new URLSearchParams(window.location.search).get("seen");
// The unseen-reply landing is opt-in on the web (#4845 slice 2), so this
// harness opts in for its own unseen pass. `openAtUnread=off` runs the same
// watermark under the web default, which is the control proving a session
// with an unseen reply still opens at the live end unless the reader asks.
const OPEN_AT_UNREAD = SEEN !== null && new URLSearchParams(window.location.search).get("openAtUnread") !== "off";
prefsStore.getState().setOpenAtUnreadReplies(OPEN_AT_UNREAD);
if (SEEN === null) localStorage.removeItem(seenWatermarkKey(REF));
else writeSeenWatermark(REF, SEEN);

const rootEl = harnessRoot("transcriptscrollguard");

document.documentElement.style.height = "100%";
document.body.style.height = "100%";
document.body.style.margin = "0";
document.body.style.background = "var(--surface-0)";
rootEl.style.height = "100%";

// This isolated browser origin belongs to this harness. Do not restore a
// previous dock pass's layout into the ended fixture, or vice versa.
if (DOCK) localStorage.removeItem("evener.workspace.layout.v2");
// Under the real shell the workspace owns the pane: open it the way AppShell's
// session route does, and let the real hosts render it.
if (APP_SHELL) {
  // The shell renders from the route as well as from the panes, so stand on
  // the session's own address; the fixture's navigation store has no location
  // resource, which leaves the route's own placement deferred.
  window.history.replaceState({}, "", paneToURL("session", { ref: REF }) ?? "/");
  workspaceStore.getState().replacePrimary("session", { ref: REF });
} else if (PREPEND_PASS === "replacement") workspaceStore.getState().replacePrimary("session", { ref: REF });
else if (DOCK) workspaceStore.getState().openPane("session", { ref: REF });
else
  workspaceStore.setState({
    panes: [
      { id: READER_PANE_ID, type: READONLY ? "transcript" : "session", params: { ref: REF }, slot: "main" },
      ...(PANE_FOCUS_HOST
        ? [
            {
              id: SETTINGS_PANE_ID,
              type: "settings" as const,
              params: { section: "appearance" },
              slot: "main" as const,
            },
          ]
        : []),
    ],
    focusedPaneId: READER_PANE_ID,
  });

// The pass's own display detail, not the harness's: Chat hides reasoning rows
// and Intent hides routine system rows, which is what makes an older page
// height-free. Set on the store directly (not through setLocal) so the preset
// cannot persist in this origin and change another pass's geometry.
if (STALL) {
  transcriptDisplayStore.setState({
    local: {
      ...transcriptDisplayStore.getState().local,
      desktop: {
        version: 1,
        content: { kind: "preset", level: STALL_INTENT ? "intent" : "chat" },
        advanced: {
          roundTimings: false,
          tokenCounts: false,
          estimatedCost: false,
          systemEvents: false,
          promptEvents: false,
          hookExits: "none",
        },
      },
    },
  });
}

const root = createRoot(rootEl);
root.render(
  <ClientProvider client={fake}>
    {APP_SHELL ? (
      <AppShell client={fake} />
    ) : (
      <div id="transcriptscrollguard-pane" style={{ height: STALL ? `${STALL_DOCK_HEIGHT}px` : "100%" }}>
        {DOCK ? (
          <>
            <div style={{ position: "fixed", bottom: 0, right: 0, zIndex: 10000 }}>
              <button type="button" onClick={() => openTranscript("local:observer", REF)}>
                Open observer
              </button>
              <button type="button" onClick={() => openTranscript("local:grandchild", "local:observer")}>
                Open grandchild
              </button>
              <button
                type="button"
                onClick={() => {
                  const pane = workspaceStore.getState().mainPane();
                  if (pane) workspaceStore.getState().focusPane(pane.id);
                }}
              >
                Focus root
              </button>
              <button type="button" onClick={() => openTranscript("local:observer", REF)}>
                Focus observer
              </button>
            </div>
            {ENDED ? (
              <div data-testid="ended-dock-region" style={{ height: "100%" }}>
                <DockRegion />
              </div>
            ) : (
              <DockHost />
            )}
          </>
        ) : READONLY ? (
          <Transcript params={{ ref: REF }} paneId={READER_PANE_ID} focused={false} />
        ) : PANE_FOCUS_HOST ? (
          <FocusedPaneSlot />
        ) : (
          <Session params={{ ref: REF }} paneId={READER_PANE_ID} focused />
        )}
      </div>
    )}
    <Toast />
  </ClientProvider>,
);

// The shell's focused-pane slot, as the phone host renders it: one pane view
// from the registry, keyed by the workspace's focused pane id, so a focus
// change detaches the outgoing pane's whole tree. A pass that drives the focus
// seam itself (focusPane) is the only thing that gets this mount.
function FocusedPaneSlot() {
  const panes = useWorkspaceStore((state) => state.panes);
  const focusedPaneId = useWorkspaceStore((state) => state.focusedPaneId);
  const pane = panes.find((candidate) => candidate.id === focusedPaneId);
  if (pane === undefined) return null;
  const Component = paneFor(pane.type).component;
  return (
    <div key={pane.id} data-focused-pane-slot={pane.id} style={{ height: "100%" }}>
      <PaneVisibilityContext.Provider value>
        <Suspense fallback={null}>
          <Component params={pane.params} paneId={pane.id} focused />
        </Suspense>
      </PaneVisibilityContext.Provider>
    </div>
  );
}

// --- probes the runner drives over CDP -----------------------------------

// The transcript's scroll container: TranscriptBody's
// [data-testid="transcript-virtual-list"] section directly wraps the
// VirtualList root (the one overflow-y:auto node the whole flow hangs off).
// Null before it mounts, which the settle tracker reads as a state to keep
// waiting through rather than an error.
function findScrollElement(): HTMLElement | null {
  const section = document.querySelector('[data-testid="transcript-virtual-list"]');
  const el = section?.querySelector(":scope > div");
  return el instanceof HTMLElement ? el : null;
}

// The machine-checkable identity of the state a post-settle wait reports when
// the pane under it unmounts mid-pass: unlike the message, these fields are not
// wording, so the browser guard can assert the state without pinning prose
// (docs/developing-evener/testing.md, "Copy Is Not a Test Oracle").
const UNMOUNTED_CODE = "transcript-scroll-unmounted";

// A post-settle wait reads the scroll element through this pair. When the pane
// under it unmounts mid-pass, the wait names itself ("unmounted during the
// scroll-away wait") instead of throwing the internal "not mounted" that the
// reads used to - over CDP that internal error reads as a harness crash rather
// than the state this guard exists to report.
function unmountedError(wait: string): Error {
  const error = new Error(
    `transcript harness: ${describeTranscriptSettleBlocker({ kind: "unmounted", during: wait })}`,
  ) as Error & { code: string; wait: string };
  error.code = UNMOUNTED_CODE;
  error.wait = wait;
  return error;
}

function requireScrollElement(wait: string): HTMLElement {
  const el = findScrollElement();
  if (el === null) throw unmountedError(wait);
  return el;
}

function geometryOf(el: HTMLElement): TranscriptGeometry {
  return { scrollTop: el.scrollTop, scrollHeight: el.scrollHeight, clientHeight: el.clientHeight };
}

function hasMeasuredRowGeometry(el: HTMLElement): boolean {
  const sizer = el.firstElementChild;
  if (!(sizer instanceof HTMLElement)) return false;
  const rows = [...sizer.querySelectorAll<HTMLElement>(":scope > [data-index]")];
  if (rows.length === 0) return false;
  const bounds = sizer.getBoundingClientRect();
  let previous: DOMRect | undefined;
  for (const row of rows) {
    if (!row.hasAttribute("data-measured")) return false;
    const rect = row.getBoundingClientRect();
    if (rect.top < bounds.top - 1.5 || rect.bottom > bounds.bottom + 1.5) return false;
    // Dynamic measurement rounds natural heights up. Adjacent virtual rows
    // must use those heights, not stationary estimates that overlap or leave gaps.
    if (previous && !(Math.abs(rect.top - previous.top - Math.ceil(previous.height)) <= 1.5)) return false;
    previous = rect;
  }
  return true;
}

function pillElement(): HTMLElement | null {
  return document.querySelector<HTMLElement>('[data-testid="new-content-pill"]');
}

interface TranscriptScrollMetrics extends TranscriptGeometry {
  /** Bottom gap: scrollHeight - clientHeight - scrollTop. 0 at the true bottom. */
  bottomGap: number;
  /**
   * The scrollHeight this transcript has to beat to count as rendered. Carried
   * on the measurement so the runner can re-assert the overflow on what it was
   * handed without keeping its own copy of SETTLE_OVERFLOW_FACTOR.
   */
  overflowRequired: number;
  pill: boolean;
  pillText: string | null;
  turns: number;
  renderedRows: number;
  /** Older pages fetched through thread/turns/list (?paged=1 only). */
  listCalls: number;
  /**
   * Whether the paging row is actually mounted. Read from the DOM rather than
   * the ?paged=1 flag: the flag only says how the runner navigated, while this
   * says the open-with-history shape the pass exists for really rendered (the
   * row mounts only once the model carries an olderCursor).
   */
  pagingRow: boolean;
  /**
   * Whether the live conversation's pane-footer (its SessionChrome slot) is
   * mounted. The read-only surface is gone, so both entries - the live
   * Session and the session-ref transcript pane recovered as the conversation -
   * render it: a pass that lands on a footer-less view is exercising the
   * wrong surface.
   */
  paneFooter: boolean;
  measuredLayout: boolean;
  errors: string[];
}

function metricsFrom(el: HTMLElement): TranscriptScrollMetrics {
  const geometry = geometryOf(el);
  const pill = pillElement();
  return {
    ...geometry,
    bottomGap: geometry.scrollHeight - geometry.clientHeight - geometry.scrollTop,
    overflowRequired: geometry.clientHeight * SETTLE_OVERFLOW_FACTOR,
    pill: pill !== null,
    pillText: pill?.textContent ?? null,
    turns: modelTurnCount,
    renderedRows: document.querySelectorAll('[data-testid="transcript-row"]').length,
    listCalls: olderPageCalls,
    pagingRow: document.querySelector('[data-testid="load-older-row"]') !== null,
    paneFooter: document.querySelector('[data-testid="pane-footer"]') !== null,
    measuredLayout: hasMeasuredRowGeometry(el),
    errors: pageErrors(),
  };
}

// The exported probe (window.transcriptScrollMetrics) and the two readiness
// waits read through this. The readiness waits have already seen the mount in
// the same frame, so an absent element there means the mount never happened; a
// caller of the raw probe has no wait to name, so it keeps this message.
function metrics(): TranscriptScrollMetrics {
  const el = findScrollElement();
  if (el === null) throw new Error("transcript VirtualList scroll element is not mounted");
  return metricsFrom(el);
}

// A post-settle wait's frame read: an absent element names the wait that lost
// the list instead of throwing the internal error above.
function metricsFor(wait: string): TranscriptScrollMetrics {
  return metricsFrom(requireScrollElement(wait));
}

function nextFrame(): Promise<void> {
  return new Promise((resolve) => requestAnimationFrame(() => resolve()));
}

// SETTLE_TRIPWIRE_MS bounds the readiness spin below. TRIPWIRE: it is never
// the synchronisation mechanism - transcriptSettle.ts's conditions are, and
// the blocker they report is what the message names. What it bounds is a
// settle that keeps PRODUCING frames and never becomes ready. A frame loop
// that stalls is not covered here at all: the deadline is only re-read after
// `await nextFrame()`, so if requestAnimationFrame stops firing this spin
// never reaches the check, the enclosing CDP call times out first, and the
// blocker is lost with it (issue #919).
//
// The value is derived, not picked. What it covers is whatever of the mount,
// the INITIAL_TURN_COUNT-turn hydration and the virtualizer's reconcile loop
// is still outstanding when the spin starts, plus the quiescence run itself.
// Measured on one host: the mount reached stable end-anchored geometry within
// ~1.1s of navigation, and the quiescence run then cost 21 frames - 350ms
// unthrottled, 432ms under 10x and 730ms under 20x Chrome CPU throttling. So
// the worst measured readiness run is ~2s, and this is a wide multiple of it.
//
// It is bounded ABOVE as well, by the runner's own Runtime.evaluate ceiling
// (browserGuardCdp.mjs, 30s): this whole spin runs inside one such call, so a
// tripwire past that ceiling never fires - the transport times out first and
// the guard reports `timeout calling Runtime.evaluate after 30000ms` with the
// blocker lost (verified against a 90s value). At 15s the spin reports its
// own blocker with that ceiling still 15s away. Every second added here buys
// a broken fixture another second of silence and spends margin against the
// stall this cannot see (issue #919), so widening it needs a measurement that
// says the run got slower, not a hunch that it might.
const SETTLE_TRIPWIRE_MS = 15_000;

// ?paged=1 readiness: the model AND the geometry both holding still. The bug
// this pass exists for is the paging row's prepend landing DURING the
// mount's own settle and stranding the reader, so this wait cannot assume
// "the mount landed, that's the end of it" - it has to let any auto-loaded
// page land and the virtualizer's reconcile finish before it reads the
// result. Notably ABSENT is the paging row: the regression this pass guards
// against clears olderCursor and unmounts the row, so waiting on it would spin
// to the tripwire and report a settle timeout instead of the runner's own
// "auto-loaded N older page(s)" failure (see createPagedOpenSettleTracker).
async function waitForPagedOpenSettled(
  expectedTurns = INITIAL_TURN_COUNT,
  observeMeasured?: (sample: TranscriptGeometry, el: HTMLElement) => void,
  ref = REF,
  onFrame?: () => void,
): Promise<TranscriptScrollMetrics> {
  const tracker = createPagedOpenSettleTracker(expectedTurns);
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors("paged open");
    onFrame?.();
    const el = findScrollElement();
    const sample = {
      turns: ref === REF ? modelTurnCount : (threadsStore.getState().threads.get(ref)?.turns.length ?? 0),
      geometry: el === null ? null : geometryOf(el),
      measuredLayout: el !== null && hasMeasuredRowGeometry(el),
    };
    if (el !== null && sample.measuredLayout && sample.geometry && sample.turns >= expectedTurns)
      observeMeasured?.(sample.geometry, el);
    if (tracker.observe({ turns: sample.turns, geometry: sample.measuredLayout ? sample.geometry : null }))
      return metrics();
    if (performance.now() > deadline) {
      throw new Error(`transcript harness: the paged open never settled; ${JSON.stringify(sample)}`);
    }
  }
}

// Frames the unseen-reply landing has to hold still for before it is read:
// longer than the virtualizer's reconcile loop and the measurement
// corrections of the rows the landing brought into the window.
const UNSEEN_OPEN_STILL_FRAMES = 30;

// ?seen=<turn id> readiness: the seen divider rendered and the geometry, the
// divider's place in it included, holding still. `dividerTop` and `turnTop`
// are the divider's and its turn's offsets from the top of the scroll port's
// viewport.
async function waitForUnseenOpenSettled() {
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  let still = 0;
  let previous: string | undefined;
  for (;;) {
    await nextFrame();
    throwOnPageErrors("unseen open");
    const el = findScrollElement();
    const divider = el?.querySelector("[data-seen-divider]") ?? null;
    // The divider is its own virtual row and carries data-turn-id, so the turn's
    // first row is the first row after it whose data-turn-id names the same turn.
    const turnId = divider?.getAttribute("data-turn-id") ?? null;
    const turn = turnId === null ? null : (el?.querySelector(`[data-turn-id="${turnId}"]`) ?? null);
    const portTop = el?.getBoundingClientRect().top ?? 0;
    const dividerTop = divider === null ? undefined : divider.getBoundingClientRect().top - portTop;
    const sample =
      el === null || dividerTop === undefined || !hasMeasuredRowGeometry(el)
        ? undefined
        : JSON.stringify({ ...geometryOf(el), dividerTop });
    still = sample !== undefined && sample === previous ? still + 1 : 0;
    previous = sample;
    if (el !== null && dividerTop !== undefined && still >= UNSEEN_OPEN_STILL_FRAMES) {
      return {
        ...metricsFrom(el),
        dividerTop,
        dividerTurnId: turnId,
        turnTop: (turn?.getBoundingClientRect().top ?? Number.NaN) - portTop,
      };
    }
    if (performance.now() > deadline) {
      throw new Error(`transcript harness: the unseen open never settled; ${sample ?? "no seen divider rendered"}`);
    }
  }
}

function endedPageState() {
  const model = threadsStore.getState().threads.get(REF);
  const ids = model?.turns.map((turn) => turn.id) ?? [];
  return {
    status: model?.status.type,
    turns: ids.length,
    olderMerged: olderPageTurns.every((turn) => ids.filter((id) => id === turn.id).length === 1),
    cursorCleared: model !== undefined && model.olderCursor === undefined,
    listCalls: olderPageCalls,
    boundaryFallback:
      document.querySelector('[data-testid="ended-dock-region"] > [data-testid="empty-state"]') !== null,
    errors: pageErrors(),
  };
}

async function waitForEndedPage(merged: boolean) {
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors("ended older page");
    const state = endedPageState();
    if (merged ? state.olderMerged && state.cursorCleared : state.listCalls > 0) return state;
    if (performance.now() > deadline)
      throw new Error(`ended older page never ${merged ? "merged" : "requested"}: ${JSON.stringify(state)}`);
  }
}

async function parkOlderPrepend() {
  const opened = await waitForPagedOpenSettled();
  await scrollAwayAndWaitForPill();
  await waitForEndedPage(false);
  await waitForPagedOpenSettled();
  const owner = pagingByRef.get(REF)?.paging;
  if (olderPageCalls !== 1 || !owner?.getSnapshot().loading || !owner.getSnapshot().pending) {
    throw new Error("older page was not parked behind one real reader demand");
  }
  return { opened, owner };
}

function sessionView(paneId: string | undefined, ref: string, capture = true) {
  const pane = paneId === undefined ? undefined : workspaceStore.getState().panes.find((p) => p.id === paneId);
  const viewId =
    (pane ? existingConversationPaneLifetime(pane)?.readViews.get(JSON.stringify([ref, "session"]))?.id : undefined) ??
    null;
  if (!capture) return { viewId, viewCount: 0, followingBottom: null };
  const views = captureTranscriptViews();
  return {
    viewId,
    viewCount: views.size,
    followingBottom: viewId ? (views.get(viewId)?.followingBottom ?? null) : null,
  };
}

async function runFollowingPrepend() {
  const { opened, owner } = await parkOlderPrepend();
  const parkedView = sessionView("transcriptscrollguard", REF);
  if (parkedView.viewCount !== 1 || parkedView.followingBottom !== false)
    throw new Error(`parked scroll-away view unexpectedly followed bottom: ${JSON.stringify(parkedView)}`);
  const port = requireScrollElement("following prepend");
  // A native scroll arrival retains the reader's demand. Jump to live would cancel it.
  port.scrollTop = port.scrollHeight;
  const before = await waitForPagedOpenSettled();
  const cursor = threadsStore.getState().threads.get(REF)?.olderCursor;
  const { loading, pending } = owner.getSnapshot();
  const held = {
    ...before,
    demand: loading && pending && cursor === OLDER_CURSOR,
    ...sessionView("transcriptscrollguard", REF),
  };
  if (!held.demand || held.viewCount !== 1 || !held.followingBottom || held.pill || Math.abs(held.bottomGap) > 1)
    throw new Error(`older response still held, but follow was not admitted: ${JSON.stringify(held)}`);
  const lastInitialTurnId = initialTurns[INITIAL_TURN_COUNT - 1]?.id;
  // A turn flattens to item rows, so the last initial turn's first item row
  // carries its own id. Capture the virtual index it occupies now: a prepend
  // shifts every later index, so this exact index+row match disappearing is
  // the proof that React committed the prepended turns to the DOM.
  const preCommitRow = port.querySelector<HTMLElement>(`[data-row-id="${lastInitialTurnId}_user"]`);
  const preCommitIndex = preCommitRow?.closest<HTMLElement>("[data-index]")?.dataset.index;
  if (!preCommitRow || preCommitIndex === undefined)
    throw new Error(`missing ${lastInitialTurnId}_user before release`);
  const preCommit = `[data-index="${preCommitIndex}"] [data-row-id="${lastInitialTurnId}_user"]`;
  let [measuredFrames, worstGap, minHeight] = [0, 0, Number.POSITIVE_INFINITY];
  releaseOlder?.();
  const settled = await waitForPagedOpenSettled(INITIAL_TURN_COUNT + OLDER_PAGE_TURNS, (sample, el) => {
    // Skip only frames before React commits the prepended turns to the DOM.
    if (el.querySelector(preCommit) !== null) return;
    measuredFrames++;
    minHeight = Math.min(minHeight, sample.scrollHeight);
    worstGap = Math.max(worstGap, Math.abs(sample.scrollHeight - sample.clientHeight - sample.scrollTop));
  });
  const afterView = sessionView("transcriptscrollguard", REF);
  const model = threadsStore.getState().threads.get(REF);
  const ids = model?.turns.map((turn) => turn.id) ?? [];
  const page = { cursor, nextCursor: model?.olderCursor, ids: ids.slice(0, OLDER_PAGE_TURNS) };
  const accepted =
    page.nextCursor === NEXT_OLDER_CURSOR &&
    !owner.getSnapshot().loading &&
    olderPageTurns.every((turn, i) => ids[i] === turn.id && ids.lastIndexOf(turn.id) === i);
  const grew =
    settled.scrollHeight > before.scrollHeight && Number.isFinite(minHeight) && minHeight > before.scrollHeight;
  const commitFrames = { measured: measuredFrames, minHeight, grew, worstGap };
  return {
    opened,
    parkedView,
    held,
    settled,
    afterView,
    page,
    accepted,
    commitFrames,
    samePort: port === findScrollElement(),
  };
}

function replacementState(el: HTMLElement | null = findScrollElement()) {
  const { mainPane, focusedPaneId } = workspaceStore.getState();
  const pane = mainPane();
  const model = threadsStore.getState().threads.get(REPLACEMENT_REF);
  return {
    paneId: pane?.id ?? null,
    focusedPaneId,
    viewId: sessionView(pane?.id, REPLACEMENT_REF, false).viewId,
    ref: (pane && sourcePaneSessionRef(pane)) ?? null,
    threadId: model?.threadId ?? null,
    turns: model?.turns.length ?? 0,
    cursor: model?.olderCursor ?? null,
    demand: pagingByRef.get(REPLACEMENT_REF)?.paging.getSnapshot() ?? null,
    calls: olderPageCalls,
    geometry: el === null ? null : geometryOf(el),
  };
}

async function runObsoletePrepend() {
  const { opened, owner } = await parkOlderPrepend();
  const oldPort = requireScrollElement("outgoing reader");
  const workspace = workspaceStore.getState();
  const oldPaneId = workspace.mainPane()?.id;
  const newPaneId = workspace.replacePrimary("session", { ref: REPLACEMENT_REF });
  await waitForPagedOpenSettled(REPLACEMENT_TURNS, undefined, REPLACEMENT_REF);
  const port = requireScrollElement("replacement reader");
  port.scrollTop = (port.scrollHeight - port.clientHeight) / 2;
  await waitForPagedOpenSettled(REPLACEMENT_TURNS, undefined, REPLACEMENT_REF);
  const before = replacementState(port);
  const oldReadHeld = owner.getSnapshot().loading && olderReplies === 0;
  const ready =
    before.paneId === newPaneId &&
    before.focusedPaneId === newPaneId &&
    before.ref === REPLACEMENT_REF &&
    before.demand?.loading === false &&
    !before.demand.pending &&
    before.demand.error === null &&
    before.cursor === REPLACEMENT_CURSOR &&
    before.threadId === `thr_${REPLACEMENT_REF}` &&
    before.turns === REPLACEMENT_TURNS &&
    port.scrollTop > 200 &&
    port.scrollTop < port.scrollHeight - port.clientHeight;
  if (!ready || before.calls !== 1 || !oldReadHeld || oldPort.isConnected || oldPaneId === newPaneId)
    throw new Error(`replacement not parked with obsolete read held: ${JSON.stringify({ before, oldReadHeld })}`);
  // Hold the real old paging owner, not a timer or merely the fake response gate.
  let oldSettled = false;
  const settled = new Promise<void>((resolve) => {
    const stop = owner.subscribe(() => {
      if (owner.getSnapshot().loading) return;
      oldSettled = true;
      stop();
      resolve();
    });
  });
  const replacementOwner = pagingByRef.get(REPLACEMENT_REF)?.paging;
  let demandRearmed = false;
  const stop = replacementOwner?.subscribe(() => {
    const state = replacementOwner.getSnapshot();
    demandRearmed ||= state.loading || state.pending || state.error !== null;
  });
  const expectedSnapshot = JSON.stringify(before);
  let [observedFrames, violationCount] = [0, 0];
  const frameViolations: unknown[] = [];
  const checkFrame = (phase: string, countFrame: boolean) => {
    if (countFrame) observedFrames += 1;
    throwOnPageErrors("obsolete prepend");
    const currentPort = findScrollElement();
    const current = replacementState(currentPort);
    const sameElement = port.isConnected && currentPort === port;
    const sameOwner = pagingByRef.get(REPLACEMENT_REF)?.paging === replacementOwner;
    if (!sameElement || !sameOwner || demandRearmed || JSON.stringify(current) !== expectedSnapshot) {
      violationCount += 1;
      if (frameViolations.length < 5)
        frameViolations.push({ frame: observedFrames, phase, sameElement, sameOwner, demandRearmed, current });
    }
  };
  releaseOlder?.();
  while (!oldSettled) {
    await nextFrame();
    checkFrame("settling", true);
  }
  await settled;
  checkFrame("settled", false);
  await waitForPagedOpenSettled(8, undefined, REPLACEMENT_REF, () => checkFrame("post-settle", true));
  stop?.();
  const completion = { oldReadHeld, olderReplies, oldReadSettled: owner.getSnapshot() };
  const samePort = port.isConnected && port === findScrollElement();
  const frameWatch = { observed: observedFrames, violations: violationCount, samples: frameViolations };
  return { opened, before, after: replacementState(), completion, demandRearmed, samePort, frameWatch };
}

// --- #7682 compact-history probe -----------------------------------------
// The pass's whole evidence in one read: the causal older-page series (each
// call's cursor, item limit, item count going in, and the port geometry it was
// made from), the live model's cursor, and whether the older reply the third
// page carries is actually inside the viewport. No input of any kind drives it:
// the automatic trigger under test is the only thing that may request a page.
// The port's geometry, the paging row, the measured-layout verdict and the
// captured errors are the harness's shared metrics fields, read exactly as
// every other pass reads them.
interface StallPageState
  extends Pick<
    TranscriptScrollMetrics,
    "scrollTop" | "scrollHeight" | "clientHeight" | "pagingRow" | "measuredLayout" | "errors"
  > {
  ref: string;
  mode: string | null;
  fill: boolean;
  calls: StallCallRecord[];
  itemCount: number;
  cursor: string | null;
  oldDialogue: { anchorId: string | null; top: number | null; bottom: number | null; visible: boolean };
}

function stallPageState(): StallPageState {
  const model = threadsStore.getState().threads.get(REF);
  const el = findScrollElement();
  // The fields this probe shares with every other pass come from the harness's
  // one read of them: the port's geometry, the paging row's presence, the
  // measured-layout verdict and the captured errors. The zeros and the direct
  // row read stand in only while the port is unmounted, which is what this
  // probe reported before the shared read existed.
  const metrics = el === null ? null : metricsFrom(el);
  const anchor = el?.querySelector<HTMLElement>(`[data-view-anchor-id="${STALL_OLD_AGENT_ID}"]`) ?? null;
  const port = el?.getBoundingClientRect();
  const rect = anchor?.getBoundingClientRect();
  return {
    ref: REF,
    mode: STALL_MODE,
    fill: STALL_FILL,
    calls: stallCalls.map((call) => ({ ...call })),
    scrollTop: metrics?.scrollTop ?? 0,
    scrollHeight: metrics?.scrollHeight ?? 0,
    clientHeight: metrics?.clientHeight ?? 0,
    itemCount: stallTurnItemCount(),
    cursor: model?.olderCursor ?? null,
    pagingRow: metrics?.pagingRow ?? document.querySelector('[data-testid="load-older-row"]') !== null,
    measuredLayout: metrics?.measuredLayout ?? false,
    oldDialogue: {
      anchorId: anchor?.getAttribute("data-view-anchor-id") ?? null,
      top: rect && port ? rect.top - port.top : null,
      bottom: rect && port ? rect.bottom - port.top : null,
      visible: rect !== undefined && port !== undefined && rect.bottom > port.top && rect.top < port.bottom,
    },
    errors: metrics?.errors ?? pageErrors(),
  };
}

// Readiness is quiescence, not success: the merged item count and the measured
// geometry must hold for the shared paged-open tracker's consecutive still
// frames. A pass that stalls after its first page therefore returns the stalled
// state instead of timing out, and the runner reports the missing pages as the
// finding they are. The tripwire is shorter than the readiness bound because
// this wait returns its state to be asserted rather than driving the pass from
// it.
const STALL_TRIPWIRE_MS = 10_000;

async function waitForStallPagedSettled(): Promise<StallPageState & { settledStill: boolean }> {
  // The ?paged=1 tracker, with the compact fixture's merged item count as its
  // progress dimension: a page landing restarts the still run, and geometry
  // counts only once it is measured.
  const tracker = createPagedOpenSettleTracker(stallInitialItems().length);
  const deadline = performance.now() + STALL_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors("compact paging");
    const state = stallPageState();
    const settled = tracker.observe({
      turns: state.itemCount,
      geometry: state.measuredLayout
        ? { scrollTop: state.scrollTop, scrollHeight: state.scrollHeight, clientHeight: state.clientHeight }
        : null,
    });
    if (settled) return { ...state, settledStill: true };
    if (performance.now() > deadline) return { ...state, settledStill: false };
  }
}

// Callable, not a module-load one-shot: the runner awaits webfonts FIRST
// (waitForFonts over CDP) and only then calls this, because a late-arriving
// font changes row geometry after load - settling must measure the
// post-font geometry, or a font-driven shift could move the pill under the
// scroll-away phase and make the runner's pill assertions pass for the wrong
// reason.
async function waitForTranscriptSettled(): Promise<TranscriptScrollMetrics> {
  const tracker = createTranscriptSettleTracker(fixtureTurns.length);
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors("initial render");
    const el = findScrollElement();
    const blocker = tracker.observe({ turns: modelTurnCount, geometry: el === null ? null : geometryOf(el) });
    if (blocker === null) return metrics();
    if (performance.now() > deadline) {
      throw new Error(
        `transcript harness: the transcript never became ready to drive within ${SETTLE_TRIPWIRE_MS}ms - ` +
          `${describeTranscriptSettleBlocker(blocker)} ` +
          `(body children: ${[...document.body.children].map((child) => child.tagName).join(",")})`,
      );
    }
  }
}

// Scrolls away from the bottom by a REAL scroll - assigning scrollTop lets
// the browser dispatch the native scroll event itself, which is the event
// useTranscriptScroll's listener must answer by revealing the pill. A
// synthetic dispatchEvent would prove nothing about that wiring.
//
// The assignment is RE-ASSERTED every frame until it holds: if the mount's
// scrollToIndex reconcile loop is somehow still active (or a late correction
// re-engages it), it claims the offset change and yanks back toward its
// target - re-asserting wins as soon as the loop settles, and requiring
// SCROLL_AWAY_HELD_FRAMES consecutive frames with the pill visible AND the
// offset held away proves downstream phases (appends, the pill click) run
// with no yank still in flight.
const SCROLL_AWAY_HELD_FRAMES = 6;
async function scrollAwayAndWaitForPill(): Promise<TranscriptScrollMetrics> {
  const wait = "the scroll-away wait";
  const deadline = performance.now() + 10_000;
  let heldFrames = 0;
  for (;;) {
    const el = requireScrollElement(wait);
    el.scrollTop = 0;
    await nextFrame();
    // The element's own liveness is checked before the page-error check: when the
    // pane unmounts during that frame, the wait's own state is the finding, not
    // whatever error the unmount raised. Reading it off the element already in
    // hand costs no second DOM query.
    if (!el.isConnected) throw unmountedError(wait);
    throwOnPageErrors("scroll away");
    const away = el.scrollTop < el.scrollHeight - el.clientHeight - 4;
    if (pillElement() !== null && away) heldFrames++;
    else heldFrames = 0;
    if (heldFrames >= SCROLL_AWAY_HELD_FRAMES) return metricsFor(wait);
    if (performance.now() > deadline) {
      throw new Error(
        `transcript harness: pill never appeared and held after a real scroll to the top (10s); ` +
          `${JSON.stringify(metricsFor(wait))}`,
      );
    }
  }
}

// Appends APPEND_TURN_COUNT large turns through the REAL notification path
// (history/updated, the same frame the live wire sends now) while the reader
// is scrolled away. Resolves once the model and the DOM both carry the
// appends.
async function appendLargeTurns(): Promise<TranscriptScrollMetrics> {
  const wait = "the append wait";
  const before = modelTurnCount;
  const beforeScrollHeight = requireScrollElement(wait).scrollHeight;
  for (let k = 0; k < APPEND_TURN_COUNT; k++) {
    const id = `turn_append_${k + 1}`;
    const turn = wireTurn(
      id,
      sentence(6, `appended turn ${k + 1} ask`),
      paragraphs(APPEND_PARAGRAPHS, `appended turn ${k + 1}`),
    );
    fake.emitNotification({
      method: "history/updated",
      params: {
        threadId: THREAD_ID,
        ref: REF,
        bootGeneration: BOOT_GENERATION,
        epoch: EPOCH,
        snapshot: { incarnation: INCARNATION, length: INITIAL_TURN_COUNT + k + 1 },
        turns: [{ id, itemsView: "full", status: "completed" }],
        items: turn.items?.map((item) => ({ ...item, turnId: id })) ?? [],
      },
    } as AnyNotification);
  }
  const deadline = performance.now() + 8_000;
  for (;;) {
    await nextFrame();
    const el = requireScrollElement(wait);
    throwOnPageErrors("appending turns");
    if (modelTurnCount === before + APPEND_TURN_COUNT && el.scrollHeight > beforeScrollHeight) {
      return metricsFor(wait);
    }
    if (performance.now() > deadline) {
      throw new Error(`transcript harness: appended turns never landed (8s); ${JSON.stringify(metricsFor(wait))}`);
    }
  }
}

// Clicks the pill (a real .click() on the rendered button, invoking
// Session's own onClick -> useTranscriptScroll's jumpToBottom) and waits out
// the settle: native scroll events plus the virtualizer's post-jump
// measurement corrections. "Settled" requires the pill GONE and the scroll
// offset pinned at the true bottom (bottomGap within 1px) to hold for
// SETTLED_FRAMES consecutive frames - a landing that a late correction
// leaves short flips the condition back off and is reported, not timed out
// silently.
const SETTLED_FRAMES = 30;
async function clickPillAndSettle(): Promise<
  { settled: boolean; tail: TranscriptScrollMetrics[] } & TranscriptScrollMetrics
> {
  const wait = "the pill-click wait";
  const pill = pillElement();
  if (!pill) throw new Error("transcript harness: no pill to click");
  pill.click();
  const deadline = performance.now() + 10_000;
  let stableFrames = 0;
  const tail: TranscriptScrollMetrics[] = [];
  for (;;) {
    await nextFrame();
    const m = metricsFor(wait);
    throwOnPageErrors("jump to bottom");
    tail.push(m);
    if (tail.length > SETTLED_FRAMES) tail.shift();
    if (!m.pill && Math.abs(m.bottomGap) <= 1) stableFrames++;
    else stableFrames = 0;
    if (stableFrames >= SETTLED_FRAMES) return { settled: true, tail, ...m };
    if (performance.now() > deadline) return { settled: false, tail, ...m };
  }
}

// #917: content growing AFTER the transcript has settled at the bottom, with
// no item append and no scrollTop assignment (so no native scroll event) - the
// late-webfont-swap shape, where the offset stays pinned while scrollHeight
// grows and the reader is left a few pixels short with wasAtBottomRef still
// true. Growing the scroll content's own box (not a row) keeps the growth out
// of the virtualizer's follow-on-append AND its row re-measure machinery, so
// nothing but useTranscriptScroll's own re-anchor can reach the new bottom -
// the exact #917 geometry. The guard requires the transcript to re-anchor to
// the TRUE bottom (bottomGap within 1px) and stay there, with no pill.
//
// min-height (rather than height) because React owns the sizer's inline
// height: a re-render writes the virtualizer's totalSize back, and min-height
// still wins over a smaller height, so the growth holds for the whole settle.
const GROWTH_PX = 240;
const GROWTH_SETTLE_FRAMES = 30;
const GROWTH_TRIPWIRE_MS = 8_000;
async function growContentAndSettle(): Promise<
  {
    settled: boolean;
    tail: TranscriptScrollMetrics[];
    beforeScrollTop: number;
    beforeScrollHeight: number;
  } & TranscriptScrollMetrics
> {
  const wait = "the content-growth wait";
  const el = requireScrollElement(wait);
  const before = geometryOf(el);
  const sizer = el.firstElementChild;
  if (!(sizer instanceof HTMLElement)) throw new Error("transcript harness: the scroll content is not mounted");
  const grown = sizer.offsetHeight + GROWTH_PX;
  sizer.setAttribute("data-growth-probe", "sizer");
  const style = document.createElement("style");
  style.textContent = `[data-growth-probe="sizer"] { min-height: ${grown}px !important; }`;
  document.head.appendChild(style);

  const deadline = performance.now() + GROWTH_TRIPWIRE_MS;
  let stableFrames = 0;
  const tail: TranscriptScrollMetrics[] = [];
  for (;;) {
    await nextFrame();
    const m = metricsFor(wait);
    throwOnPageErrors("post-mount content growth");
    tail.push(m);
    if (tail.length > GROWTH_SETTLE_FRAMES) tail.shift();
    if (!m.pill && Math.abs(m.bottomGap) <= 1) stableFrames++;
    else stableFrames = 0;
    const measured = {
      settled: true,
      tail,
      beforeScrollTop: before.scrollTop,
      beforeScrollHeight: before.scrollHeight,
    };
    if (stableFrames >= GROWTH_SETTLE_FRAMES) return { ...measured, ...m };
    if (performance.now() > deadline) return { ...measured, settled: false, ...m };
  }
}

// The scroll PORT shrinking under a reader at the bottom: the pane header's
// cadence trace appears (a 10px svg beside the 6px dot) the first time the
// session clock ticks with a frame in its window, growing the header 4px and
// shrinking the transcript's port 671 -> 667 with scrollTop held - no scroll
// event, no content resize. Left alone the reader sits 4px short, which
// isAtBottom's rounding tolerance still calls "at the bottom", so no pill.
// Grow the real header directly: its action row can be taller than the cadence
// trace, so growing only the cadence slot need not shrink the transcript port.
const PORT_SHRINK_PX = 4;
const SHRINK_SETTLE_FRAMES = 30;
const SHRINK_TRIPWIRE_MS = 8_000;
async function shrinkPortAndSettle(): Promise<
  { settled: boolean; tail: TranscriptScrollMetrics[]; beforeClientHeight: number } & TranscriptScrollMetrics
> {
  const wait = "the scroll-port-shrink wait";
  const el = requireScrollElement(wait);
  const before = geometryOf(el);
  const header = document.querySelector<HTMLElement>('[data-testid="pane-cadence-slot"]')?.parentElement;
  if (!header) throw new Error("transcript harness: the pane header is not mounted");
  const grown = header.getBoundingClientRect().height + PORT_SHRINK_PX;
  header.style.minHeight = `${grown}px`;

  const deadline = performance.now() + SHRINK_TRIPWIRE_MS;
  let stableFrames = 0;
  const tail: TranscriptScrollMetrics[] = [];
  for (;;) {
    await nextFrame();
    const m = metricsFor(wait);
    throwOnPageErrors("scroll port shrink");
    tail.push(m);
    if (tail.length > SHRINK_SETTLE_FRAMES) tail.shift();
    const shrunk = m.clientHeight < before.clientHeight;
    if (shrunk && !m.pill && Math.abs(m.bottomGap) <= 1) stableFrames++;
    else stableFrames = 0;
    const measured = { tail, beforeClientHeight: before.clientHeight };
    if (stableFrames >= SHRINK_SETTLE_FRAMES) return { ...measured, settled: true, ...m };
    if (performance.now() > deadline) return { ...measured, settled: false, ...m };
  }
}

// --- #? growth and split-turn prepend probes -------------------------------
// The three backward-scroll shapes the item-level list must hold: a row that
// grows above the visible paragraph inside it (compensate by exactly that
// growth), a row that grows below it (compensate by nothing), and a page that
// prepends rows above the reader's place (keep the row they are reading still).
const READING_SETTLE_FRAMES = 20;
const READING_GROWTH_PX = 120;

interface ReadingSample {
  scrollTop: number;
  top: number;
  height: number;
}

function portRelativeTop(el: HTMLElement): number {
  const port = findScrollElement();
  return el.getBoundingClientRect().top - (port?.getBoundingClientRect().top ?? 0);
}

function readingLeafSample(leaf: HTMLElement): ReadingSample {
  return {
    scrollTop: findScrollElement()?.scrollTop ?? 0,
    top: portRelativeTop(leaf),
    height: leaf.getBoundingClientRect().height,
  };
}

async function waitForStableSample<T>(sample: () => T, label: string): Promise<T> {
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  let previous: string | undefined;
  let still = 0;
  for (;;) {
    await nextFrame();
    throwOnPageErrors(label);
    const current = sample();
    const serialized = JSON.stringify(current);
    still = serialized === previous ? still + 1 : 0;
    previous = serialized;
    if (still >= READING_SETTLE_FRAMES) return current;
    if (performance.now() > deadline)
      throw new Error(`transcript harness: ${label} never settled; ${serialized ?? "nothing sampled"}`);
  }
}

// Puts `leaf` `offset` px below the port's top by moving the native scroll to
// it, which is what arms the hook's reading-point recording and, when the move
// is upward, its backward-scroll compensation.
async function placeReadingLeaf(leaf: HTMLElement, label: string, offset = 12): Promise<ReadingSample> {
  const port = requireScrollElement(label);
  port.scrollTop += portRelativeTop(leaf) - offset;
  return waitForStableSample(() => readingLeafSample(leaf), label);
}

async function waitForHarnessElement(find: () => HTMLElement | null, label: string): Promise<HTMLElement> {
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors(label);
    const el = find();
    if (el !== null) return el;
    if (performance.now() > deadline) throw new Error(`transcript harness: ${label} never appeared`);
  }
}

async function runMermaidGrowthAbove() {
  const label = "the Mermaid growth pass";
  await waitForTranscriptSettled();
  const port = requireScrollElement(label);
  const diagram = await waitForHarnessElement(() => {
    const candidate = port.querySelector<HTMLElement>("[data-mermaid-diagram]");
    return candidate !== null && candidate.querySelector("svg") !== null ? candidate : null;
  }, `${label} diagram`);
  const row = diagram.closest<HTMLElement>("[data-index]");
  if (row === null) throw new Error(`transcript harness: ${label} rendered the diagram outside a row`);
  const diagramBottom = diagram.getBoundingClientRect().bottom;
  const paragraph = Array.from(row.querySelectorAll<HTMLElement>("p")).find(
    (candidate) => candidate.getBoundingClientRect().top >= diagramBottom - 1,
  );
  if (paragraph === undefined) throw new Error(`transcript harness: ${label} rendered no paragraph under the diagram`);
  const before = await placeReadingLeaf(paragraph, `${label} reading place`);
  const diagramHeight = diagram.getBoundingClientRect().height;
  // Growth ABOVE the reading line: the reader's paragraph must not move, and
  // the port must move up by exactly the growth to keep it there.
  diagram.style.minHeight = `${diagramHeight + READING_GROWTH_PX}px`;
  const after = await waitForStableSample(() => readingLeafSample(paragraph), `${label} growth`);
  return {
    grew: Math.round(diagram.getBoundingClientRect().height - diagramHeight),
    paragraphDrift: after.top - before.top,
    scrollTopDelta: after.scrollTop - before.scrollTop,
    before,
    after,
    errors: pageErrors(),
  };
}

async function runGalleryGrowthBelow() {
  const label = "the ImageGallery growth pass";
  await waitForTranscriptSettled();
  const port = requireScrollElement(label);
  const thumb = await waitForHarnessElement(
    () => port.querySelector<HTMLElement>('[data-testid="image-gallery-thumb"]'),
    `${label} gallery`,
  );
  const strip = thumb.parentElement;
  if (strip === null) throw new Error(`transcript harness: ${label} gallery has no container`);
  const row = thumb.closest<HTMLElement>("[data-index]");
  if (row === null) throw new Error(`transcript harness: ${label} rendered the gallery outside a row`);
  const paragraph = Array.from(row.querySelectorAll<HTMLElement>("p")).at(-1);
  if (paragraph === undefined) throw new Error(`transcript harness: ${label} rendered no reading paragraph`);
  const before = await placeReadingLeaf(paragraph, `${label} reading place`);
  const stripHeight = strip.getBoundingClientRect().height;
  // Growth BELOW the reading line: the paragraph must not move, and the port
  // must not move either - any scroll here is over-compensation.
  strip.style.minHeight = `${stripHeight + READING_GROWTH_PX}px`;
  const after = await waitForStableSample(() => readingLeafSample(paragraph), `${label} growth`);
  return {
    grew: Math.round(strip.getBoundingClientRect().height - stripHeight),
    paragraphDrift: after.top - before.top,
    scrollTopDelta: after.scrollTop - before.scrollTop,
    before,
    after,
    errors: pageErrors(),
  };
}

function splitTurnItemCount(): number {
  const turn = threadsStore
    .getState()
    .threads.get(REF)
    ?.turns.find((candidate) => candidate.id === SPLIT_TURN_ID);
  return turn?.items.length ?? 0;
}

function topVisibleRow(port: HTMLElement): { id: string; top: number } | null {
  const portTop = port.getBoundingClientRect().top;
  for (const row of port.querySelectorAll<HTMLElement>("[data-index]")) {
    const rect = row.getBoundingClientRect();
    if (rect.bottom <= portTop) continue;
    const item = row.querySelector<HTMLElement>("[data-row-id]");
    const id = item?.getAttribute("data-row-id");
    // The row wrapper and the item inside it are different boxes; the probe
    // measures the item both before and after so its drift is one element's.
    if (id && item) return { id, top: item.getBoundingClientRect().top - portTop };
  }
  return null;
}

async function runSplitTurnPrepend() {
  const label = "the split-turn prepend pass";
  await waitForPagedOpenSettled(1);
  const port = requireScrollElement(label);
  // A backward move inside the lookahead band authorizes the older page, which
  // the fixture holds until this probe releases it.
  port.scrollTop = Math.round((port.scrollHeight - port.clientHeight) / 3);
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors(label);
    const demand = pagingByRef.get(REF)?.paging.getSnapshot();
    if (olderPageCalls === 1 && demand?.loading === true && demand.pending) break;
    if (performance.now() > deadline)
      throw new Error(`transcript harness: ${label} never parked an older page: ${JSON.stringify(demand)}`);
  }
  const placed = await waitForStableSample(
    () => ({ scrollTop: requireScrollElement(label).scrollTop, row: topVisibleRow(requireScrollElement(label)) }),
    label,
  );
  const row = placed.row;
  if (row === null) throw new Error(`transcript harness: ${label} has no visible row`);
  const before = {
    rowId: row.id,
    top: row.top,
    scrollTop: placed.scrollTop,
    items: splitTurnItemCount(),
    pillText: pillElement()?.textContent ?? null,
  };
  releaseOlder?.();
  const mergeDeadline = performance.now() + SETTLE_TRIPWIRE_MS;
  let previous: string | undefined;
  let still = 0;
  let settled: { top: number; scrollTop: number; items: number; pillText: string | null } | undefined;
  for (;;) {
    await nextFrame();
    throwOnPageErrors(`${label} merged page`);
    const now = requireScrollElement(label);
    const anchor = now.querySelector<HTMLElement>(`[data-row-id="${before.rowId}"]`);
    const sample = {
      top: anchor === null ? Number.NaN : anchor.getBoundingClientRect().top - now.getBoundingClientRect().top,
      scrollTop: now.scrollTop,
      items: splitTurnItemCount(),
      pillText: pillElement()?.textContent ?? null,
    };
    const serialized = JSON.stringify(sample);
    still = sample.items > before.items && serialized === previous ? still + 1 : 0;
    previous = serialized;
    if (still >= READING_SETTLE_FRAMES) {
      settled = sample;
      break;
    }
    if (performance.now() > mergeDeadline)
      throw new Error(`transcript harness: ${label} never merged the older page; ${serialized}`);
  }
  return {
    before,
    after: settled,
    itemsAdded: settled.items - before.items,
    rowDrift: settled.top - before.top,
    pillChanged: settled.pillText !== before.pillText,
    errors: pageErrors(),
  };
}

// --- #8025 text-size reader anchor ------------------------------------------
// The transcript's text size is a scale on <body>, so the scroll port keeps its
// exact size while every row reflows. A reader scrolled back into history must
// keep the SAME named entry at the same offset from the port's top through the
// change in either direction; a reader at the live end must stay there.
const FONT_ANCHOR_ID = "turn_42_user";
const FONT_ANCHOR_TOP = -23;

interface FontAnchorSample {
  size: FontSizePref | undefined;
  /** The named anchor's top relative to the port's top, when it is mounted. */
  anchorTop: number | null;
  /** The entry crossing the port's top: who the reader is on, by identity. */
  firstRowAnchorId: string | null;
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
  bottomGap: number;
  pill: boolean;
}

function fontAnchorSample(): FontAnchorSample {
  const el = findScrollElement();
  const size = document.body.dataset.fontSize as FontSizePref | undefined;
  if (el === null) {
    return {
      size,
      anchorTop: null,
      firstRowAnchorId: null,
      scrollTop: 0,
      scrollHeight: 0,
      clientHeight: 0,
      bottomGap: 0,
      pill: pillElement() !== null,
    };
  }
  const anchor = el.querySelector<HTMLElement>(`[data-view-anchor-id="${FONT_ANCHOR_ID}"]`);
  const metrics = metricsFrom(el);
  return {
    size,
    anchorTop: anchor === null ? null : portRelativeTop(anchor),
    // The production rule for who the reader is on, so a failure names the
    // entry the app would call their reading point.
    firstRowAnchorId: readingEntryPoint(el)?.id ?? null,
    scrollTop: metrics.scrollTop,
    scrollHeight: metrics.scrollHeight,
    clientHeight: metrics.clientHeight,
    bottomGap: metrics.bottomGap,
    pill: metrics.pill,
  };
}

// Puts the named anchor's top `top` px below the port's top through the native
// scroll, walking up first if the row is outside the rendered window. Settles
// on the sample holding still, not on a timer.
async function placeFontAnchor(top: number): Promise<FontAnchorSample> {
  const label = "the text-size anchor hold";
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  let still = 0;
  let previous: string | undefined;
  for (;;) {
    const port = requireScrollElement(label);
    const anchor = port.querySelector<HTMLElement>(`[data-view-anchor-id="${FONT_ANCHOR_ID}"]`);
    if (anchor !== null) {
      const delta = portRelativeTop(anchor) - top;
      if (Math.abs(delta) > 0.5) port.scrollTop += delta;
    } else {
      // The row is above the rendered window: read further up until it mounts.
      port.scrollTop = Math.max(0, port.scrollTop - port.clientHeight / 2);
    }
    await nextFrame();
    throwOnPageErrors(label);
    const sample = fontAnchorSample();
    const serialized = JSON.stringify(sample);
    still = serialized === previous ? still + 1 : 0;
    previous = serialized;
    if (still >= READING_SETTLE_FRAMES && sample.anchorTop !== null && Math.abs(sample.anchorTop - top) <= 0.5) {
      return sample;
    }
    if (performance.now() > deadline) {
      throw new Error(`transcript harness: ${label} never placed ${FONT_ANCHOR_ID}; ${serialized}`);
    }
  }
}

async function applyFontSizeAndSettle(size: FontSizePref, label: string): Promise<FontAnchorSample> {
  prefsStore.getState().setFontSize(size);
  const sample = await waitForStableSample(fontAnchorSample, `${label} (${size})`);
  if (sample.size !== size) {
    throw new Error(`transcript harness: ${label} did not apply text size ${size}; ${JSON.stringify(sample)}`);
  }
  return sample;
}

// A reader at the live end, settled at the true bottom. Returns the geometry
// once the bottom gap and the pill's absence hold still.
function settleAtLiveEnd(label: string): Promise<{ bottomGap: number; pill: boolean }> {
  // The sampler runs every frame, so re-asserting the end here keeps the port
  // at the bottom while the quiescence loop watches it hold.
  return waitForStableSample(() => {
    const port = requireScrollElement(label);
    port.scrollTop = port.scrollHeight;
    const metrics = metricsFrom(port);
    return { bottomGap: metrics.bottomGap, pill: metrics.pill };
  }, label);
}

async function runFontSizeAnchorHold() {
  const label = "the text-size anchor hold";
  await waitForTranscriptSettled();
  const before = await placeFontAnchor(FONT_ANCHOR_TOP);
  // The issue's own order: enlarge, then shrink back. The returning direction
  // is what a reader loses, so both changes are measured from a settled read.
  const enlarged = await applyFontSizeAndSettle("xl", `${label} enlargement`);
  const shrunk = await applyFontSizeAndSettle("m", `${label} shrink`);
  const reenlarged = await applyFontSizeAndSettle("xl", `${label} second enlargement`);
  const restored = await applyFontSizeAndSettle("m", `${label} restore`);
  return { before, enlarged, shrunk, reenlarged, restored, errors: pageErrors() };
}

// Split from the anchored pass: each settle loop is bounded by its own
// tripwire, and the whole pass runs inside one CDP evaluate whose ceiling is
// shorter than the sum of the per-loop margins.
async function runFontSizeAnchorHoldAtLiveEnd() {
  const label = "the text-size live-end hold";
  // The same two changes under a reader who is at the live end: they follow
  // the bottom rather than holding a place.
  const atEnd = await settleAtLiveEnd(`${label} live end`);
  const endEnlarged = await applyFontSizeAndSettle("xl", `${label} enlargement`);
  const endShrunk = await applyFontSizeAndSettle("m", `${label} shrink`);
  return { atEnd, endEnlarged, endShrunk, errors: pageErrors() };
}

// The same reader, but through the route a phone actually takes to Settings:
// the shell focuses another pane, which unmounts the reader's whole tree, the
// size changes while it is gone, and focusing the reader back remounts it.
interface PaneFocusSample {
  /** The pane id the shell's focused slot is showing. */
  slot: string | null;
  /** Whether the reader pane is mounted (its scroll port exists). */
  mounted: boolean;
}

function paneFocusSample(): PaneFocusSample {
  return {
    slot: document.querySelector("[data-focused-pane-slot]")?.getAttribute("data-focused-pane-slot") ?? null,
    mounted: findScrollElement() !== null,
  };
}

// Focuses `id` through the workspace's own seam and waits for the slot to show
// it, checking that the reader's mount state matches what the focus implies.
async function focusPaneAndSettle(id: string, expectMounted: boolean, label: string): Promise<PaneFocusSample> {
  workspaceStore.getState().focusPane(id);
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors(label);
    const sample = paneFocusSample();
    if (sample.slot === id && sample.mounted === expectMounted) return sample;
    if (performance.now() > deadline) {
      throw new Error(
        `transcript harness: ${label} never reached focus ${id} (mounted ${expectMounted}); ${JSON.stringify(sample)}`,
      );
    }
  }
}

// The size change itself, applied while the reader is unmounted and confirmed
// on the document before anything mounts again.
function applyFontSizeWhileAway(size: FontSizePref, label: string): { applied: FontSizePref; slot: string | null } {
  prefsStore.getState().setFontSize(size);
  const applied = document.body.dataset.fontSize as FontSizePref | undefined;
  if (applied !== size) {
    throw new Error(`transcript harness: ${label} did not apply text size ${size} while away (body says ${applied})`);
  }
  return { applied, slot: paneFocusSample().slot };
}

// Remounts the reader on the same thread and reads wherever it lands once the
// sample holds still: the place a returning reader actually sees.
async function returnToReader(label: string): Promise<FontAnchorSample> {
  const mounted = await focusPaneAndSettle(READER_PANE_ID, true, `${label} reader`);
  if (!mounted.mounted) throw new Error(`transcript harness: ${label} returned to an unmounted reader`);
  return waitForStableSample(fontAnchorSample, label);
}

async function settleWhereverItIs(label: string): Promise<{ bottomGap: number; pill: boolean }> {
  return waitForStableSample(() => {
    const metrics = metricsFrom(requireScrollElement(label));
    return { bottomGap: metrics.bottomGap, pill: metrics.pill };
  }, label);
}

async function runFontSizeAnchorHoldAcrossSettings() {
  const label = "the text-size settings round trip";
  await waitForTranscriptSettled();
  const before = await placeFontAnchor(FONT_ANCHOR_TOP);
  const toSettings = await focusPaneAndSettle(SETTINGS_PANE_ID, false, `${label} settings`);
  const enlargedWhileAway = applyFontSizeWhileAway("xl", `${label} enlargement`);
  const afterEnlargement = await returnToReader(`${label} after enlargement`);
  const backToSettings = await focusPaneAndSettle(SETTINGS_PANE_ID, false, `${label} second settings`);
  const shrunkWhileAway = applyFontSizeWhileAway("m", `${label} shrink`);
  const afterShrink = await returnToReader(`${label} after shrink`);
  return {
    before,
    toSettings,
    enlargedWhileAway,
    afterEnlargement,
    backToSettings,
    shrunkWhileAway,
    afterShrink,
    errors: pageErrors(),
  };
}

async function runFontSizeAnchorHoldAcrossSettingsAtLiveEnd() {
  const label = "the text-size live-end settings round trip";
  const atEnd = await settleAtLiveEnd(`${label} live end`);
  const toSettings = await focusPaneAndSettle(SETTINGS_PANE_ID, false, `${label} settings`);
  const enlargedWhileAway = applyFontSizeWhileAway("xl", `${label} enlargement`);
  await focusPaneAndSettle(READER_PANE_ID, true, `${label} reader`);
  const afterEnlargement = await settleWhereverItIs(`${label} after enlargement`);
  const backToSettings = await focusPaneAndSettle(SETTINGS_PANE_ID, false, `${label} second settings`);
  const shrunkWhileAway = applyFontSizeWhileAway("m", `${label} shrink`);
  await focusPaneAndSettle(READER_PANE_ID, true, `${label} reader again`);
  const afterShrink = await settleWhereverItIs(`${label} after shrink`);
  return {
    atEnd,
    toSettings,
    enlargedWhileAway,
    afterEnlargement,
    backToSettings,
    shrunkWhileAway,
    afterShrink,
    errors: pageErrors(),
  };
}

// The real route, through the real shell: AppShell's Settings handler IS
// replacePrimary("settings", route.params) (AppShell.tsx:445) and needs no URL
// to dispose a pane - paneLifetime's own subscription (paneLifetime.ts:113-120)
// drops the lifetime of every record that leaves `panes`, and the read view's
// capture goes with it. Returning runs the same replacePrimary("session", ...)
// the session route uses. Driving those two calls keeps the real lifetime
// disposal in the loop; only the router is out of it.
async function replacePrimaryAndSettle(
  type: "settings" | "session",
  params: unknown,
  mounted: boolean,
  label: string,
): Promise<{ paneType: string; paneId: string; mounted: boolean }> {
  workspaceStore.getState().replacePrimary(type, params);
  const deadline = performance.now() + SETTLE_TRIPWIRE_MS;
  for (;;) {
    await nextFrame();
    throwOnPageErrors(label);
    const main = workspaceStore.getState().mainPane();
    const sample = {
      paneType: main?.type ?? "none",
      paneId: main?.id ?? "none",
      mounted: findScrollElement() !== null,
    };
    if (sample.paneType === type && sample.mounted === mounted) return sample;
    if (performance.now() > deadline) {
      throw new Error(
        `transcript harness: ${label} never reached ${type} (mounted ${mounted}); ${JSON.stringify(sample)}`,
      );
    }
  }
}

async function runFontSizeAnchorHoldAcrossSettingsRoute() {
  const label = "the text-size settings-route hold";
  try {
    await waitForTranscriptSettled();
  } catch (error) {
    const state = workspaceStore.getState();
    throw new Error(
      `${error instanceof Error ? error.message : String(error)} | panes ` +
        `${state.panes.map((pane) => pane.type).join(",") || "none"} | focused ${state.focusedPaneId ?? "none"} | ` +
        `text ${document.body.innerText.slice(0, 200)}`,
    );
  }
  // One round trip before the measured one, so the shell has settled into the
  // layout a reader actually sits in (the session header publishes after the
  // session opens; its arrival shortens the port by its own height).
  await replacePrimaryAndSettle("settings", { section: "appearance" }, false, `${label} warm-up settings`);
  await replacePrimaryAndSettle("session", { ref: REF }, true, `${label} warm-up reader`);
  await waitForTranscriptSettled();
  const before = await placeFontAnchor(FONT_ANCHOR_TOP);
  const toSettings = await replacePrimaryAndSettle("settings", { section: "appearance" }, false, `${label} settings`);
  const enlargedWhileAway = applyFontSizeWhileAway("xl", `${label} enlargement`);
  const backToReader = await replacePrimaryAndSettle("session", { ref: REF }, true, `${label} reader`);
  const afterEnlargement = await waitForStableSample(fontAnchorSample, `${label} after enlargement`);
  const backToSettings = await replacePrimaryAndSettle(
    "settings",
    { section: "appearance" },
    false,
    `${label} second settings`,
  );
  const shrunkWhileAway = applyFontSizeWhileAway("m", `${label} shrink`);
  await replacePrimaryAndSettle("session", { ref: REF }, true, `${label} reader again`);
  const afterShrink = await waitForStableSample(fontAnchorSample, `${label} after shrink`);
  return {
    before,
    toSettings,
    enlargedWhileAway,
    backToReader,
    afterEnlargement,
    backToSettings,
    shrunkWhileAway,
    afterShrink,
    errors: pageErrors(),
  };
}

async function runFontSizeAnchorHoldAcrossSettingsRouteAtLiveEnd() {
  const label = "the text-size live-end settings-route hold";
  // A fresh open lands at the live end and follows it; this pass reads that
  // place rather than writing the port to the bottom behind the reader's back.
  const atEnd = await settleWhereverItIs(`${label} live end`);
  const toSettings = await replacePrimaryAndSettle("settings", { section: "appearance" }, false, `${label} settings`);
  const enlargedWhileAway = applyFontSizeWhileAway("xl", `${label} enlargement`);
  await replacePrimaryAndSettle("session", { ref: REF }, true, `${label} reader`);
  const afterEnlargement = await settleWhereverItIs(`${label} after enlargement`);
  const backToSettings = await replacePrimaryAndSettle(
    "settings",
    { section: "appearance" },
    false,
    `${label} second settings`,
  );
  const shrunkWhileAway = applyFontSizeWhileAway("m", `${label} shrink`);
  await replacePrimaryAndSettle("session", { ref: REF }, true, `${label} reader again`);
  const afterShrink = await settleWhereverItIs(`${label} after shrink`);
  return {
    atEnd,
    toSettings,
    enlargedWhileAway,
    afterEnlargement,
    backToSettings,
    shrunkWhileAway,
    afterShrink,
    errors: pageErrors(),
  };
}

declare global {
  interface Window {
    endedPageState: typeof endedPageState;
    waitForEndedPage: typeof waitForEndedPage;
    releaseEndedOlderPage: () => void;
    releaseTranscriptRead: () => void;
    unmountTranscriptScrollGuardPane: () => void;
    waitForTranscriptSettled: typeof waitForTranscriptSettled;
    waitForPagedOpenSettled: typeof waitForPagedOpenSettled;
    waitForStallPagedSettled: typeof waitForStallPagedSettled;
    waitForUnseenOpenSettled: typeof waitForUnseenOpenSettled;
    transcriptScrollMetrics: typeof metrics;
    runFollowingPrepend: typeof runFollowingPrepend;
    runObsoletePrepend: typeof runObsoletePrepend;
    scrollAwayAndWaitForPill: typeof scrollAwayAndWaitForPill;
    appendLargeTurns: typeof appendLargeTurns;
    clickPillAndSettle: typeof clickPillAndSettle;
    growContentAndSettle: typeof growContentAndSettle;
    shrinkPortAndSettle: typeof shrinkPortAndSettle;
    runMermaidGrowthAbove: typeof runMermaidGrowthAbove;
    runGalleryGrowthBelow: typeof runGalleryGrowthBelow;
    runSplitTurnPrepend: typeof runSplitTurnPrepend;
    runFontSizeAnchorHold: typeof runFontSizeAnchorHold;
    runFontSizeAnchorHoldAtLiveEnd: typeof runFontSizeAnchorHoldAtLiveEnd;
    runFontSizeAnchorHoldAcrossSettings: typeof runFontSizeAnchorHoldAcrossSettings;
    runFontSizeAnchorHoldAcrossSettingsAtLiveEnd: typeof runFontSizeAnchorHoldAcrossSettingsAtLiveEnd;
    runFontSizeAnchorHoldAcrossSettingsRoute: typeof runFontSizeAnchorHoldAcrossSettingsRoute;
    runFontSizeAnchorHoldAcrossSettingsRouteAtLiveEnd: typeof runFontSizeAnchorHoldAcrossSettingsRouteAtLiveEnd;
  }
}

window.releaseTranscriptRead = () => {
  releaseRead?.();
};
window.endedPageState = endedPageState;
window.waitForEndedPage = waitForEndedPage;
window.releaseEndedOlderPage = () => {
  releaseOlder?.();
};
// Runner-only probe hook: the non-DOCK harness renders the pane directly rather
// than through workspaceStore, so this is the only way to take the pane down
// mid-pass and prove the waits below report it by name.
window.unmountTranscriptScrollGuardPane = () => root.unmount();
window.waitForTranscriptSettled = waitForTranscriptSettled;
window.waitForPagedOpenSettled = waitForPagedOpenSettled;
window.waitForStallPagedSettled = waitForStallPagedSettled;
window.waitForUnseenOpenSettled = waitForUnseenOpenSettled;
window.transcriptScrollMetrics = metrics;
window.runFollowingPrepend = runFollowingPrepend;
window.runObsoletePrepend = runObsoletePrepend;
window.scrollAwayAndWaitForPill = scrollAwayAndWaitForPill;
window.appendLargeTurns = appendLargeTurns;
window.clickPillAndSettle = clickPillAndSettle;
window.growContentAndSettle = growContentAndSettle;
window.shrinkPortAndSettle = shrinkPortAndSettle;
window.runMermaidGrowthAbove = runMermaidGrowthAbove;
window.runGalleryGrowthBelow = runGalleryGrowthBelow;
window.runSplitTurnPrepend = runSplitTurnPrepend;
window.runFontSizeAnchorHold = runFontSizeAnchorHold;
window.runFontSizeAnchorHoldAtLiveEnd = runFontSizeAnchorHoldAtLiveEnd;
window.runFontSizeAnchorHoldAcrossSettings = runFontSizeAnchorHoldAcrossSettings;
window.runFontSizeAnchorHoldAcrossSettingsAtLiveEnd = runFontSizeAnchorHoldAcrossSettingsAtLiveEnd;
window.runFontSizeAnchorHoldAcrossSettingsRoute = runFontSizeAnchorHoldAcrossSettingsRoute;
window.runFontSizeAnchorHoldAcrossSettingsRouteAtLiveEnd = runFontSizeAnchorHoldAcrossSettingsRouteAtLiveEnd;
