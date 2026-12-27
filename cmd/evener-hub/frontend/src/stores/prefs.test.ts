import { decodeLocalConfig } from "@evener/appwire-client";
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, describe, expect, test, vi } from "vitest";
import { FINE_HOVER_POINTER_QUERY } from "../shell/useIsMobile";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import {
  clampOverviewWidth,
  clampSidebarWidth,
  DESKTOP_DUAL_SIDEBAR_CENTER_MIN,
  defaultSessionListStyle,
  hasTranscriptDisplayLocal,
  initPrefs,
  migrateLegacyTranscriptDisplay,
  OVERVIEW_WIDTH_DEFAULT,
  OVERVIEW_WIDTH_MAX,
  OVERVIEW_WIDTH_MIN,
  OVERVIEW_WIDTH_MIN_TOUCH,
  overviewWidthMax,
  overviewWidthMin,
  type PrefsStoreState,
  prefsStore,
  readLegacyPreference,
  readTranscriptDisplayLocal,
  removeTranscriptDisplayLocal,
  resetPrefsStoreForTests,
  SIDEBAR_WIDTH_DEFAULT,
  SIDEBAR_WIDTH_MAX,
  SIDEBAR_WIDTH_MIN,
  SIDEBAR_WIDTH_MIN_TOUCH,
  sidebarWidthMin,
  usePrefsStore,
} from "./prefs";

beforeAll(() => {
  installLocalStorage(new MemoryStorage());
});

// Every key this store reads/writes lives under this prefix - the plan's own
// "evener.prefs.<name>" contract (docs/superpowers/plans/
// 2026-07-21-webui-rewrite-wave7-settings.md). enterToSend is a
// PINNED exact name (the composer reads it through this store), so it gets
// its own named contract test below rather than relying only on the generic
// round-trip coverage every other field gets.
const KEY = (name: string) => `evener.prefs.${name}`;

beforeEach(() => {
  localStorage.clear();
  document.documentElement.removeAttribute("data-theme");
  delete document.body.dataset.phoneDensity;
  delete document.body.dataset.fontSize;
  resetPrefsStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("defaults (empty localStorage)", () => {
  test("theme defaults to system", () => {
    expect(prefsStore.getState().theme).toBe("system");
  });
  test("phoneDensity defaults to compact", () => {
    expect(prefsStore.getState().phoneDensity).toBe("compact");
  });
  test("fontSize defaults to m", () => {
    expect(prefsStore.getState().fontSize).toBe("m");
  });
  test("enterToSend defaults to false", () => {
    expect(prefsStore.getState().enterToSend).toBe(false);
  });
  // #4845's ruling: landing at unread replies is opt-in on the web, so the
  // absent-key default is off even though the phone defaults it on.
  test("openAtUnreadReplies defaults to false (opt-in, as the phone's is not)", () => {
    expect(prefsStore.getState().openAtUnreadReplies).toBe(false);
  });
  // 2026-08-14 reversal (docs/web-ui/decisions.md): title-count is now the
  // one channel that defaults ON - the attention system was otherwise
  // invisible to anyone who never opened Settings. favicon/os/sound stay at
  // the wave-7 code-wins floor (all OFF).
  test("title defaults to true; favicon/os/sound default to false", () => {
    expect(prefsStore.getState().notifications).toEqual({
      title: true,
      favicon: false,
      os: false,
      sound: false,
    });
  });
  test("notificationsLoudScope defaults to asks", () => {
    expect(prefsStore.getState().notificationsLoudScope).toBe("asks");
  });
  // The WCAG 2.1.4 character-key turn-off (the p4 plan's Design decision 3):
  // the turn-off exists, and the default is ON.
  test("characterKeyTriggers defaults to true", () => {
    expect(prefsStore.getState().characterKeyTriggers).toBe(true);
  });
});

describe("hydration from existing localStorage", () => {
  test("reads a previously stored theme", () => {
    localStorage.setItem(KEY("theme"), "light");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().theme).toBe("light");
  });

  test("reads a previously stored phoneDensity", () => {
    localStorage.setItem(KEY("phoneDensity"), "comfortable");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().phoneDensity).toBe("comfortable");
  });

  test("reads a previously stored fontSize", () => {
    localStorage.setItem(KEY("fontSize"), "xl");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().fontSize).toBe("xl");
  });

  // Defaults off, so "1" is the value that actually proves the stored
  // value wins over the fallback rather than coinciding with it.
  test("reads a previously stored enterToSend", () => {
    localStorage.setItem(KEY("enterToSend"), "1");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().enterToSend).toBe(true);
  });

  // Proves "0" never decodes truthy - not branch-reached:
  // the false fallback coincides with "0"'s own decoding.
  test("reads a previously stored enterToSend of '0' as false", () => {
    localStorage.setItem(KEY("enterToSend"), "0");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().enterToSend).toBe(false);
  });

  test("reads a previously stored openAtUnreadReplies", () => {
    localStorage.setItem(KEY("openAtUnreadReplies"), "1");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().openAtUnreadReplies).toBe(true);
  });

  test("reads previously stored notification toggles and loud scope", () => {
    localStorage.setItem(KEY("notificationsOs"), "1");
    localStorage.setItem(KEY("notificationsLoudScope"), "all");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().notifications.os).toBe(true);
    expect(prefsStore.getState().notificationsLoudScope).toBe("all");
  });

  // The migration case the 2026-08-14 default flip must not break: a browser
  // that explicitly turned title OFF before the flip stored a real "0" - that
  // stored value has to keep winning over the new ON default, exactly like
  // the pinned-key-contract's "stored value wins in both directions" case
  // below. Only the ABSENT-key default changed; an existing opt-out is not a
  // hypothetical migration risk here, it round-trips through the same
  // readBool() every other pref uses.
  test("a stored title of '0' beats the new on-by-default (existing opt-out survives the default flip)", () => {
    localStorage.setItem(KEY("notificationsTitle"), "0");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().notifications.title).toBe(false);
  });
});

describe("corrupted/unrecognized localStorage values fall back to the documented default", () => {
  test("an unrecognized theme string falls back to system", () => {
    localStorage.setItem(KEY("theme"), "not-a-real-theme");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().theme).toBe("system");
  });

  test("an unrecognized fontSize falls back to m", () => {
    localStorage.setItem(KEY("fontSize"), "xxl");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().fontSize).toBe("m");
  });

  test("an unrecognized transcriptMeasure falls back to reading", () => {
    localStorage.setItem(KEY("transcriptMeasure"), "huge");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().transcriptMeasure).toBe("reading");
  });

  test("a non-'1'/'0' boolean pref falls back to its default rather than reading as true", () => {
    // Every boolean pref this store holds now defaults off, so the fallback
    // is only observable in this direction: a garbage value must not read as
    // a truthy "something is stored here" the way a naive `!== null` read
    // would. readBool's fallback ARGUMENT is what carries the other
    // direction, and it is a plain parameter shared by every caller.
    localStorage.setItem(KEY("enterToSend"), "yes");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().enterToSend).toBe(false);
  });

  // Pins the exact regression this store must never reintroduce: the
  // literal string "true" is NOT a valid encoding of true under the "1"/"0"
  // contract (see pinned-key-contract describe block below) - a stray
  // "true"/"false" value (e.g. left over from some other app's differently-
  // encoded write to the same localStorage origin) must read as the
  // default, not as true.
  test("the literal string 'true' is not a valid boolean encoding - falls back to default, does not read as true", () => {
    localStorage.setItem(KEY("enterToSend"), "true");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().enterToSend).toBe(false); // default, not true
  });
});

describe("preference defaults, storage round-trips and bad-value fallback", () => {
  type PrefValue = string | boolean;
  type PrefAccess = { read: (state: PrefsStoreState) => PrefValue; save: (value: PrefValue) => void };
  type PrefCase = { key: keyof typeof accessors; fallback: PrefValue; value: PrefValue; stored: string; bad: string };

  const accessors = {
    theme: { read: (s) => s.theme, save: (v) => prefsStore.getState().setTheme(v as "system" | "light" | "dark") },
    phoneDensity: {
      read: (s) => s.phoneDensity,
      save: (v) => prefsStore.getState().setPhoneDensity(v as "compact" | "comfortable"),
    },
    fontSize: { read: (s) => s.fontSize, save: (v) => prefsStore.getState().setFontSize(v as "s" | "m" | "l" | "xl") },
    transcriptMeasure: {
      read: (s) => s.transcriptMeasure,
      save: (v) => prefsStore.getState().setTranscriptMeasure(v as "reading" | "wide"),
    },
    notificationsLoudScope: {
      read: (s) => s.notificationsLoudScope,
      save: (v) => prefsStore.getState().setNotificationsLoudScope(v as "asks" | "all"),
    },
    sidebarGrouping: {
      read: (s) => s.sidebarGrouping,
      save: (v) => prefsStore.getState().setSidebarGrouping(v as "host-project" | "project-host"),
    },
    projectSessionOrder: {
      read: (s) => s.projectSessionOrder,
      save: (v) => prefsStore.getState().setProjectSessionOrder(v as "createdAt" | "lastActivity"),
    },
    liveSessionOrder: {
      read: (s) => s.liveSessionOrder,
      save: (v) => prefsStore.getState().setLiveSessionOrder(v as "createdAt" | "lastActivity"),
    },
    enterToSend: { read: (s) => s.enterToSend, save: (v) => prefsStore.getState().setEnterToSend(v as boolean) },
    openAtUnreadReplies: {
      read: (s) => s.openAtUnreadReplies,
      save: (v) => prefsStore.getState().setOpenAtUnreadReplies(v as boolean),
    },
    characterKeyTriggers: {
      read: (s) => s.characterKeyTriggers,
      save: (v) => prefsStore.getState().setCharacterKeyTriggers(v as boolean),
    },
    notificationsOs: {
      read: (s) => s.notifications.os,
      save: (v) => prefsStore.getState().setNotification("os", v as boolean),
    },
  } satisfies Record<string, PrefAccess>;

  // A non-"1"/"0" boolean value must read as the preference's fallback
  // rather than as a truthy "something is stored here"; readBool's fallback
  // argument carries whichever default each preference declares.
  const cases: PrefCase[] = [
    { key: "theme", fallback: "system", value: "light", stored: "light", bad: "not-a-real-theme" },
    { key: "phoneDensity", fallback: "compact", value: "comfortable", stored: "comfortable", bad: "giant" },
    { key: "fontSize", fallback: "m", value: "xl", stored: "xl", bad: "xxl" },
    { key: "transcriptMeasure", fallback: "reading", value: "wide", stored: "wide", bad: "huge" },
    { key: "notificationsLoudScope", fallback: "asks", value: "all", stored: "all", bad: "sometimes" },
    // sidebarGrouping: how the rail's session tree groups - "host-project"
    // (hosts are the top groups) or "project-host" (today's shape, hosts nested
    // inside projects). The default keeps single-host projects and hubs flat,
    // but a multi-host project changes shape out of the box - its rows sit
    // behind collapsed per-host branches - because the grouping is the
    // feature, not something the control must unlock first.
    { key: "sidebarGrouping", fallback: "project-host", value: "host-project", stored: "host-project", bad: "by-vibe" },
    // projectSessionOrder: the order a project's session rows read in. "Newest
    // created" is the unchanged default; "recent activity" is opt-in, so an
    // empty or unrecognized store must keep today's order.
    {
      key: "projectSessionOrder",
      fallback: "createdAt",
      value: "lastActivity",
      stored: "lastActivity",
      bad: "by-vibes",
    },
    { key: "liveSessionOrder", fallback: "createdAt", value: "lastActivity", stored: "lastActivity", bad: "by-vibes" },
    // Defaults off, so "1" is the value that actually proves the stored value
    // wins over the fallback rather than coinciding with it.
    { key: "enterToSend", fallback: false, value: true, stored: "1", bad: "yes" },
    // #4845's ruling: landing at unread replies is opt-in on the web, so the
    // absent-key default is off even though the phone defaults it on.
    { key: "openAtUnreadReplies", fallback: false, value: true, stored: "1", bad: "yes" },
    // The WCAG 2.1.4 character-key turn-off (the p4 plan's Design decision 3):
    // the turn-off exists, and the default is ON.
    { key: "characterKeyTriggers", fallback: true, value: false, stored: "0", bad: "yes" },
    { key: "notificationsOs", fallback: false, value: true, stored: "1", bad: "yes" },
  ];

  test.each(cases)("$key reads $fallback by default, round-trips $value as $stored, and falls back on $bad", (row) => {
    const { read, save } = accessors[row.key];
    expect(read(prefsStore.getState())).toBe(row.fallback);
    localStorage.setItem(KEY(row.key), row.stored);
    resetPrefsStoreForTests();
    expect(read(prefsStore.getState())).toBe(row.value);
    localStorage.clear();
    resetPrefsStoreForTests();
    save(row.value);
    expect(localStorage.getItem(KEY(row.key))).toBe(row.stored);
    expect(read(prefsStore.getState())).toBe(row.value);
    resetPrefsStoreForTests();
    expect(read(prefsStore.getState())).toBe(row.value);
    localStorage.setItem(KEY(row.key), row.bad);
    resetPrefsStoreForTests();
    expect(read(prefsStore.getState())).toBe(row.fallback);
  });
});

describe("transcriptMeasure (Settings -> Theme -> Transcript width)", () => {
  // Mirrors fontSize/phoneDensity: an enum pref persisted under its own flat
  // evener.prefs.<name> key and mirrored onto <body data-transcript-measure>,
  // which tokens.css keys --session-measure off (44rem reading / 64rem wide).
  test("defaults to reading, persists under evener.prefs.transcriptMeasure, and mirrors onto body", () => {
    expect(prefsStore.getState().transcriptMeasure).toBe("reading");
    expect(document.body.dataset.transcriptMeasure).toBe("reading");
    prefsStore.getState().setTranscriptMeasure("wide");
    expect(localStorage.getItem("evener.prefs.transcriptMeasure")).toBe("wide");
    expect(document.body.dataset.transcriptMeasure).toBe("wide");
    expect(prefsStore.getState().transcriptMeasure).toBe("wide");
  });
});

describe("pinned key contract: evener.prefs.enterToSend", () => {
  // This is a live contract reachable from Settings today, not a
  // hypothetical one - Settings -> Display's own setEnterToSend
  // writes the key, and Composer.tsx reads enterToSend from this same
  // store. The "1"/"0" VALUE ENCODING (this store's own uniform encoding
  // for every persisted boolean - readBool/writeBool, shared across
  // enterToSend and every notifications member, not
  // JS's "true"/"false") already broke this contract once during
  // development: commit 932eeddca ("fix boolean
  // encoding to '1'/'0' (cross-wave contract break)") fixed readBool/
  // writeBool back from a brief "true"/"false" regression. Never repeat it -
  // both the key NAME and the encoding must stay exactly as they are.
  test("setEnterToSend writes the literal key evener.prefs.enterToSend with '1'/'0' encoding", () => {
    prefsStore.getState().setEnterToSend(true);
    expect(localStorage.getItem("evener.prefs.enterToSend")).toBe("1");
    prefsStore.getState().setEnterToSend(false);
    expect(localStorage.getItem("evener.prefs.enterToSend")).toBe("0");
  });

  // The pin covers the key NAME and the value ENCODING. A browser that has
  // ever toggled the switch keeps whatever it stored, whatever the default
  // for an UNSET key happens to be - so a default change can never silently
  // flip an existing user's preference.
  test("a stored value wins over the default in both directions", () => {
    localStorage.setItem("evener.prefs.enterToSend", "1");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().enterToSend).toBe(true);
    localStorage.setItem("evener.prefs.enterToSend", "0");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().enterToSend).toBe(false);
  });
});

describe("openAtUnreadReplies (Settings -> Conversation display)", () => {
  test("persists under evener.prefs.openAtUnreadReplies with the shared '1'/'0' encoding", () => {
    prefsStore.getState().setOpenAtUnreadReplies(true);
    expect(localStorage.getItem("evener.prefs.openAtUnreadReplies")).toBe("1");
    expect(prefsStore.getState().openAtUnreadReplies).toBe(true);
    prefsStore.getState().setOpenAtUnreadReplies(false);
    expect(localStorage.getItem("evener.prefs.openAtUnreadReplies")).toBe("0");
    expect(prefsStore.getState().openAtUnreadReplies).toBe(false);
  });
});

describe("setTheme", () => {
  test("light: persists, updates state, and sets data-theme on the document root", () => {
    prefsStore.getState().setTheme("light");
    expect(localStorage.getItem(KEY("theme"))).toBe("light");
    expect(prefsStore.getState().theme).toBe("light");
    expect(document.documentElement.getAttribute("data-theme")).toBe("light");
  });

  test("dark: persists, updates state, and sets data-theme on the document root", () => {
    prefsStore.getState().setTheme("dark");
    expect(localStorage.getItem(KEY("theme"))).toBe("dark");
    expect(document.documentElement.getAttribute("data-theme")).toBe("dark");
  });

  // Matches the legacy contract exactly (parity-m7-settings.md §3): "system"
  // is represented by ABSENCE of the key, never the literal string "system" -
  // and correspondingly, the DOM attribute is removed rather than set to
  // some placeholder value.
  test("system: removes the localStorage key entirely (not the literal string 'system') and removes data-theme", () => {
    const { mql: prefersDark } = fakeMatchMedia(true);
    vi.stubGlobal("matchMedia", () => prefersDark);
    prefsStore.getState().setTheme("light"); // start from a non-default value
    prefsStore.getState().setTheme("system");
    expect(localStorage.getItem(KEY("theme"))).toBeNull();
    expect(prefsStore.getState().theme).toBe("system");
    expect(document.documentElement.hasAttribute("data-theme")).toBe(false);
  });

  test("updates the browser theme-color meta to the resolved page ground", () => {
    const meta = document.createElement("meta");
    meta.setAttribute("name", "theme-color");
    meta.setAttribute("content", "#111214");
    document.head.append(meta);
    vi.spyOn(window, "getComputedStyle").mockReturnValue({
      getPropertyValue: (name: string) => (name === "--surface-0" ? "#F6F7F9" : ""),
    } as CSSStyleDeclaration);
    prefsStore.getState().setTheme("light");
    expect(meta.getAttribute("content")).toBe("#F6F7F9");
    meta.remove();
  });
});

// fakeMatchMedia stands in for window.matchMedia (jsdom's own answers for one
// fixed light-scheme window) so a test can both seed the OS's current preference and
// simulate it changing later, via the same change-event contract the real
// MediaQueryList carries.
function fakeMatchMedia(initialMatches: boolean) {
  let matches = initialMatches;
  let listener: (() => void) | null = null;
  const mql = {
    get matches() {
      return matches;
    },
    addEventListener: (_event: string, cb: () => void) => {
      listener = cb;
    },
    removeEventListener: () => {
      listener = null;
    },
  };
  return {
    mql,
    setMatches(next: boolean) {
      matches = next;
      listener?.();
    },
  };
}

describe("system theme: live OS-scheme tracking", () => {
  // theme.tsx's own help copy claims "default follows your OS preference" -
  // until this behavior existed, "system" always rendered dark regardless of
  // the OS (see this file's own module-level top comment, pre this task).
  test("system resolves to light when the OS currently prefers light", () => {
    const { mql } = fakeMatchMedia(false); // prefers-color-scheme: dark does NOT match -> prefers light
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => mql),
    );
    resetPrefsStoreForTests();
    expect(document.documentElement.getAttribute("data-theme")).toBe("light");
  });

  test("system resolves to dark when the OS currently prefers dark", () => {
    const { mql } = fakeMatchMedia(true);
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => mql),
    );
    resetPrefsStoreForTests();
    expect(document.documentElement.hasAttribute("data-theme")).toBe(false);
  });

  test("live-tracks a later OS preference change while theme stays 'system'", () => {
    const { mql, setMatches } = fakeMatchMedia(true); // starts OS-prefers-dark
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => mql),
    );
    resetPrefsStoreForTests();
    expect(document.documentElement.hasAttribute("data-theme")).toBe(false);

    setMatches(false); // OS flips to light
    expect(document.documentElement.getAttribute("data-theme")).toBe("light");

    setMatches(true); // OS flips back to dark
    expect(document.documentElement.hasAttribute("data-theme")).toBe(false);
  });

  test("does not react to an OS change while an explicit light/dark theme is selected", () => {
    const { mql, setMatches } = fakeMatchMedia(true);
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => mql),
    );
    resetPrefsStoreForTests();
    prefsStore.getState().setTheme("dark");

    setMatches(false); // OS flips to light - irrelevant, theme is explicitly "dark"
    expect(document.documentElement.getAttribute("data-theme")).toBe("dark");
  });
});

describe("setPhoneDensity", () => {
  test("persists, updates state, and mirrors onto document.body.dataset.phoneDensity", () => {
    prefsStore.getState().setPhoneDensity("comfortable");
    expect(localStorage.getItem(KEY("phoneDensity"))).toBe("comfortable");
    expect(prefsStore.getState().phoneDensity).toBe("comfortable");
    expect(document.body.dataset.phoneDensity).toBe("comfortable");
  });
});

// A stale evener.prefs.sidebarMode key from before collapsed mode's removal
// (2026-07-24) must be inert: never read, never crashing the loader.
describe("stale sidebarMode key", () => {
  test("is ignored by a fresh load", () => {
    localStorage.setItem(KEY("sidebarMode"), "rail");
    resetPrefsStoreForTests();
    expect("sidebarMode" in prefsStore.getState()).toBe(false);
  });
});

// sidebarGrouping: how the rail's session tree groups - "host-project"
// (hosts are the top groups) or "project-host" (today's shape, hosts nested
// inside projects). The default keeps single-host projects and hubs flat,
// but a multi-host project changes shape out of the box - its rows sit
// behind collapsed per-host branches - because the grouping is the
// feature, not something the control must unlock first.
describe("sidebarGrouping", () => {
  test("defaults to project-host with nothing persisted", () => {
    expect(prefsStore.getState().sidebarGrouping).toBe("project-host");
  });

  test("setSidebarGrouping persists the raw value and updates state", () => {
    prefsStore.getState().setSidebarGrouping("host-project");
    expect(localStorage.getItem(KEY("sidebarGrouping"))).toBe("host-project");
    expect(prefsStore.getState().sidebarGrouping).toBe("host-project");
  });

  test("round-trips a persisted grouping across a fresh load", () => {
    prefsStore.getState().setSidebarGrouping("host-project");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().sidebarGrouping).toBe("host-project");
  });

  test("an unrecognized stored value falls back to project-host", () => {
    localStorage.setItem(KEY("sidebarGrouping"), "by-vibe");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().sidebarGrouping).toBe("project-host");
  });
});

// projectSessionOrder: the order a project's session rows read in. "Newest
// created" is the unchanged default; "recent activity" is opt-in, so an
// empty or unrecognized store must keep today's order.
describe("projectSessionOrder", () => {
  test("defaults to newest-created with nothing persisted", () => {
    expect(prefsStore.getState().projectSessionOrder).toBe("createdAt");
  });

  test("setProjectSessionOrder persists the raw value and updates state", () => {
    prefsStore.getState().setProjectSessionOrder("lastActivity");
    expect(localStorage.getItem(KEY("projectSessionOrder"))).toBe("lastActivity");
    expect(prefsStore.getState().projectSessionOrder).toBe("lastActivity");
  });

  test("round-trips a persisted order across a fresh load", () => {
    prefsStore.getState().setProjectSessionOrder("lastActivity");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().projectSessionOrder).toBe("lastActivity");
  });

  test("an unrecognized stored value falls back to newest-created", () => {
    localStorage.setItem(KEY("projectSessionOrder"), "by-vibes");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().projectSessionOrder).toBe("createdAt");
  });
});

describe("liveSessionOrder", () => {
  test("defaults to newest-created with nothing persisted", () => {
    expect(prefsStore.getState().liveSessionOrder).toBe("createdAt");
  });

  test("setLiveSessionOrder persists the raw value and updates state", () => {
    prefsStore.getState().setLiveSessionOrder("lastActivity");
    expect(localStorage.getItem(KEY("liveSessionOrder"))).toBe("lastActivity");
    expect(prefsStore.getState().liveSessionOrder).toBe("lastActivity");
  });

  test("round-trips a persisted order across a fresh load", () => {
    prefsStore.getState().setLiveSessionOrder("lastActivity");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().liveSessionOrder).toBe("lastActivity");
  });

  test("an unrecognized stored value falls back to newest-created", () => {
    localStorage.setItem(KEY("liveSessionOrder"), "by-vibes");
    resetPrefsStoreForTests();
    expect(prefsStore.getState().liveSessionOrder).toBe("createdAt");
  });
});

// The docked rail's dragged width. Unlike every other pref here it carries
// real bounds, and a value outside them would render an unusable (or
// unrecoverable) sidebar - so the clamp is asserted on BOTH the read and the
// write path, not just once.
describe("sidebarWidth", () => {
  test("defaults to SIDEBAR_WIDTH_DEFAULT with nothing persisted", () => {
    expect(prefsStore.getState().sidebarWidth).toBe(SIDEBAR_WIDTH_DEFAULT);
  });

  test("setSidebarWidth persists as a plain number string and updates state", () => {
    prefsStore.getState().setSidebarWidth(320);
    expect(localStorage.getItem(KEY("sidebarWidth"))).toBe("320");
    expect(prefsStore.getState().sidebarWidth).toBe(320);
  });

  test("round-trips a persisted width across a fresh load", () => {
    prefsStore.getState().setSidebarWidth(400);
    resetPrefsStoreForTests();
    expect(prefsStore.getState().sidebarWidth).toBe(400);
  });

  test("setSidebarWidth clamps below the minimum and above the maximum", () => {
    prefsStore.getState().setSidebarWidth(10);
    expect(prefsStore.getState().sidebarWidth).toBe(SIDEBAR_WIDTH_MIN);
    prefsStore.getState().setSidebarWidth(5000);
    expect(prefsStore.getState().sidebarWidth).toBe(SIDEBAR_WIDTH_MAX);
  });

  test("setSidebarWidth rounds a fractional drag position to a whole pixel", () => {
    prefsStore.getState().setSidebarWidth(301.6);
    expect(prefsStore.getState().sidebarWidth).toBe(302);
    expect(localStorage.getItem(KEY("sidebarWidth"))).toBe("302");
  });

  test.each([
    ["a huge value", "99999", SIDEBAR_WIDTH_MAX],
    ["a negative value", "-400", SIDEBAR_WIDTH_MIN],
    ["zero", "0", SIDEBAR_WIDTH_MIN],
    ["non-numeric garbage", "wide-please", SIDEBAR_WIDTH_DEFAULT],
    ["an empty string", "", SIDEBAR_WIDTH_DEFAULT],
    ["NaN", "NaN", SIDEBAR_WIDTH_DEFAULT],
    ["Infinity", "Infinity", SIDEBAR_WIDTH_DEFAULT],
  ])("clamps %s on read (%s -> %i)", (_label, stored, expected) => {
    localStorage.setItem(KEY("sidebarWidth"), stored);
    resetPrefsStoreForTests();
    expect(prefsStore.getState().sidebarWidth).toBe(expected);
  });

  test("clampSidebarWidth keeps an in-bounds value untouched", () => {
    expect(clampSidebarWidth(333)).toBe(333);
  });

  // A coarse pointer makes each icon button 44px instead of 32px, so the
  // header's own content needs a wider rail than 200px (measured in Chrome:
  // 232-249px depending on the font-size pref). The floor follows the input,
  // or Hide sidebar paints outside the sidebar.
  test("clampSidebarWidth holds the touch floor when the pointer is coarse", () => {
    const { mql } = fakeMatchMedia(true);
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => mql),
    );
    expect(sidebarWidthMin()).toBe(SIDEBAR_WIDTH_MIN_TOUCH);
    expect(clampSidebarWidth(SIDEBAR_WIDTH_MIN)).toBe(SIDEBAR_WIDTH_MIN_TOUCH);
    expect(clampSidebarWidth(10)).toBe(SIDEBAR_WIDTH_MIN_TOUCH);
    // The touch floor is a floor, not a cap.
    expect(clampSidebarWidth(400)).toBe(400);
    vi.unstubAllGlobals();
  });

  test("a width persisted below the touch floor is raised on read", () => {
    const { mql } = fakeMatchMedia(true);
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => mql),
    );
    localStorage.setItem(KEY("sidebarWidth"), String(SIDEBAR_WIDTH_MIN));
    resetPrefsStoreForTests();
    expect(prefsStore.getState().sidebarWidth).toBe(SIDEBAR_WIDTH_MIN_TOUCH);
    vi.unstubAllGlobals();
  });
});

describe("overviewWidth", () => {
  test("defaults to OVERVIEW_WIDTH_DEFAULT with nothing persisted", () => {
    expect(OVERVIEW_WIDTH_DEFAULT).toBe(320);
    expect(OVERVIEW_WIDTH_MIN).toBe(280);
    expect(OVERVIEW_WIDTH_MAX).toBe(640);
    expect(prefsStore.getState().overviewWidth).toBe(OVERVIEW_WIDTH_DEFAULT);
  });

  test("setOverviewWidth persists as a plain number string and updates state", () => {
    prefsStore.getState().setOverviewWidth(420);
    expect(localStorage.getItem(KEY("overviewWidth"))).toBe("420");
    expect(prefsStore.getState().overviewWidth).toBe(420);
  });

  test("round-trips a persisted width across a fresh load", () => {
    prefsStore.getState().setOverviewWidth(480);
    resetPrefsStoreForTests();
    expect(prefsStore.getState().overviewWidth).toBe(480);
  });

  test("setOverviewWidth clamps below the minimum and above the maximum and rounds fractional pixels", () => {
    prefsStore.getState().setOverviewWidth(100);
    expect(prefsStore.getState().overviewWidth).toBe(OVERVIEW_WIDTH_MIN);
    prefsStore.getState().setOverviewWidth(2000);
    expect(prefsStore.getState().overviewWidth).toBe(OVERVIEW_WIDTH_MAX);
    prefsStore.getState().setOverviewWidth(355.6);
    expect(prefsStore.getState().overviewWidth).toBe(356);
    expect(localStorage.getItem(KEY("overviewWidth"))).toBe("356");
  });

  test.each([
    ["a huge value", "99999", OVERVIEW_WIDTH_MAX],
    ["a negative value", "-200", OVERVIEW_WIDTH_MIN],
    ["zero", "0", OVERVIEW_WIDTH_MIN],
    ["non-numeric garbage", "huge", OVERVIEW_WIDTH_DEFAULT],
    ["an empty string", "", OVERVIEW_WIDTH_DEFAULT],
    ["NaN", "NaN", OVERVIEW_WIDTH_DEFAULT],
    ["Infinity", "Infinity", OVERVIEW_WIDTH_DEFAULT],
  ])("clamps %s on read (%s -> %i)", (_label, stored, expected) => {
    localStorage.setItem(KEY("overviewWidth"), stored);
    resetPrefsStoreForTests();
    expect(prefsStore.getState().overviewWidth).toBe(expected);
  });

  test("clampOverviewWidth caps narrow desktop viewports to protect the workspace column", () => {
    // Wide desktop permits the full OVERVIEW_WIDTH_MAX.
    expect(overviewWidthMax(1400)).toBe(OVERVIEW_WIDTH_MAX);
    expect(clampOverviewWidth(640, 1400)).toBe(OVERVIEW_WIDTH_MAX);
    expect(clampOverviewWidth(400)).toBe(400);
    // Narrow desktop (900-1200px) caps below OVERVIEW_WIDTH_MAX while staying >= OVERVIEW_WIDTH_MIN
    // and still allowing the default width at 900px.
    const maxAt900 = overviewWidthMax(900);
    expect(maxAt900).toBeGreaterThanOrEqual(OVERVIEW_WIDTH_DEFAULT);
    expect(maxAt900).toBeLessThan(OVERVIEW_WIDTH_MAX);
    expect(clampOverviewWidth(600, 900)).toBe(maxAt900);
    const maxAt1024 = overviewWidthMax(1024);
    expect(maxAt1024).toBeGreaterThan(maxAt900);
    expect(maxAt1024).toBeLessThan(OVERVIEW_WIDTH_MAX);
    expect(clampOverviewWidth(600, 1024)).toBe(maxAt1024);
    // Even a very narrow viewport never pushes max below min.
    expect(overviewWidthMax(600)).toBe(OVERVIEW_WIDTH_MIN);
    expect(clampOverviewWidth(500, 600)).toBe(OVERVIEW_WIDTH_MIN);
  });

  test("overviewWidthMin and clampOverviewWidth enforce the touch floor on coarse pointers", () => {
    expect(OVERVIEW_WIDTH_MIN_TOUCH).toBe(340);
    expect(overviewWidthMin()).toBe(OVERVIEW_WIDTH_MIN);
    expect(clampOverviewWidth(320, 1180)).toBe(320);

    const { mql } = fakeMatchMedia(true);
    vi.stubGlobal(
      "matchMedia",
      vi.fn((query: string) => (query === "(any-pointer: coarse)" ? mql : fakeMatchMedia(false).mql)),
    );
    expect(overviewWidthMin()).toBe(OVERVIEW_WIDTH_MIN_TOUCH);
    expect(clampOverviewWidth(320, 1180)).toBe(OVERVIEW_WIDTH_MIN_TOUCH);
    expect(clampOverviewWidth(OVERVIEW_WIDTH_MIN, 1180)).toBe(OVERVIEW_WIDTH_MIN_TOUCH);
    expect(clampOverviewWidth(420, 1180)).toBe(420);
    expect(overviewWidthMax(600)).toBe(OVERVIEW_WIDTH_MIN_TOUCH);

    localStorage.setItem(KEY("overviewWidth"), String(OVERVIEW_WIDTH_MIN));
    resetPrefsStoreForTests();
    expect(prefsStore.getState().overviewWidth).toBe(OVERVIEW_WIDTH_MIN_TOUCH);

    localStorage.removeItem(KEY("overviewWidth"));
    resetPrefsStoreForTests();
    expect(prefsStore.getState().overviewWidth).toBe(OVERVIEW_WIDTH_MIN_TOUCH);
  });

  test("overviewWidthMax and clampOverviewWidth reserve DESKTOP_DUAL_SIDEBAR_CENTER_MIN beside an open rail", () => {
    expect(DESKTOP_DUAL_SIDEBAR_CENTER_MIN).toBe(460);
    // At 1024px with default 280px rail: 1024 - 280 - 460 = 284.
    expect(overviewWidthMax(1024, OVERVIEW_WIDTH_MIN, SIDEBAR_WIDTH_DEFAULT)).toBe(284);
    expect(clampOverviewWidth(OVERVIEW_WIDTH_DEFAULT, 1024, OVERVIEW_WIDTH_MIN, SIDEBAR_WIDTH_DEFAULT)).toBe(284);
    expect(clampOverviewWidth(OVERVIEW_WIDTH_MIN, 1024, OVERVIEW_WIDTH_MIN, SIDEBAR_WIDTH_DEFAULT)).toBe(280);
    // Once rail is hidden or yielded (railWidth = 0), Overview keeps its un-yielded desktop ceiling.
    expect(overviewWidthMax(1024, OVERVIEW_WIDTH_MIN, 0)).toBe(464);
    expect(clampOverviewWidth(OVERVIEW_WIDTH_DEFAULT, 1024, OVERVIEW_WIDTH_MIN, 0)).toBe(OVERVIEW_WIDTH_DEFAULT);
    // Never drops below min even on narrow viewports with a wide rail.
    expect(overviewWidthMax(1024, OVERVIEW_WIDTH_MIN, 360)).toBe(OVERVIEW_WIDTH_MIN);
  });
});

describe("defaultSessionListStyle", () => {
  test("returns compact on desktop and on narrowed fine-pointer windows, and flat on coarse touch", () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((query: string) => fakeMatchMedia(query === FINE_HOVER_POINTER_QUERY).mql),
    );
    expect(defaultSessionListStyle("desktop")).toBe("compact");
    expect(defaultSessionListStyle("tablet")).toBe("compact");
    expect(defaultSessionListStyle("phone")).toBe("compact");

    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => fakeMatchMedia(false).mql),
    );
    expect(defaultSessionListStyle("desktop")).toBe("compact");
    expect(defaultSessionListStyle("tablet")).toBe("flat");
    expect(defaultSessionListStyle("phone")).toBe("flat");
  });
});

describe("setFontSize", () => {
  test("persists, updates state, and mirrors onto document.body.dataset.fontSize", () => {
    prefsStore.getState().setFontSize("xl");
    expect(localStorage.getItem(KEY("fontSize"))).toBe("xl");
    expect(prefsStore.getState().fontSize).toBe("xl");
    expect(document.body.dataset.fontSize).toBe("xl");
  });
});

describe("setNotification", () => {
  test("persists under a per-key name and updates only the targeted field", () => {
    prefsStore.getState().setNotification("favicon", true);
    expect(localStorage.getItem(KEY("notificationsFavicon"))).toBe("1");
    expect(prefsStore.getState().notifications).toEqual({
      // Untouched by this call, so it stays at its shipped default (on).
      title: true,
      favicon: true,
      os: false,
      sound: false,
    });
  });
});

describe("setNotificationsLoudScope", () => {
  test("persists and updates state", () => {
    prefsStore.getState().setNotificationsLoudScope("all");
    expect(localStorage.getItem(KEY("notificationsLoudScope"))).toBe("all");
    expect(prefsStore.getState().notificationsLoudScope).toBe("all");
  });
});

describe("setCharacterKeyTriggers", () => {
  test("persists under its own evener.prefs.characterKeyTriggers key and updates state", () => {
    prefsStore.getState().setCharacterKeyTriggers(false);
    expect(localStorage.getItem(KEY("characterKeyTriggers"))).toBe("0");
    expect(prefsStore.getState().characterKeyTriggers).toBe(false);
    // A fresh hydration (what the next page load does) reads it back.
    resetPrefsStoreForTests();
    expect(prefsStore.getState().characterKeyTriggers).toBe(false);
    prefsStore.getState().setCharacterKeyTriggers(true);
    expect(localStorage.getItem(KEY("characterKeyTriggers"))).toBe("1");
  });
});

describe("setLastSettingsSection", () => {
  test("persists under its own evener.prefs.lastSettingsSection key and updates state", () => {
    expect(prefsStore.getState().lastSettingsSection).toBeNull();
    prefsStore.getState().setLastSettingsSection("keybindings");
    expect(localStorage.getItem(KEY("lastSettingsSection"))).toBe("keybindings");
    expect(prefsStore.getState().lastSettingsSection).toBe("keybindings");
    // A fresh hydration (what the next page load does) reads it back.
    resetPrefsStoreForTests();
    expect(prefsStore.getState().lastSettingsSection).toBe("keybindings");
    // null is absence: the key is removed, never a literal "null" string.
    prefsStore.getState().setLastSettingsSection(null);
    expect(localStorage.getItem(KEY("lastSettingsSection"))).toBeNull();
    expect(prefsStore.getState().lastSettingsSection).toBeNull();
  });
});

describe("localStorage unavailable (e.g. Safari private mode)", () => {
  test("reading falls back to defaults rather than throwing", () => {
    vi.spyOn(MemoryStorage.prototype, "getItem").mockImplementation(() => {
      throw new Error("SecurityError");
    });
    expect(() => resetPrefsStoreForTests()).not.toThrow();
    expect(prefsStore.getState().theme).toBe("system");
    // Migrated from W5's interim hook (enterToSendPref.test.ts, deleted at the
    // absorb-a2 merge): "degrades to off when localStorage throws" - readBool
    // shares the exact same readRaw try/catch this asserts generically above,
    // but enterToSend's own OFF default was that hook's specifically-named
    // contract, so it gets its own explicit assertion rather than relying on
    // theme's coverage of the shared code path alone.
    expect(prefsStore.getState().enterToSend).toBe(false);
  });

  test("writing is best-effort and never throws", () => {
    vi.spyOn(MemoryStorage.prototype, "setItem").mockImplementation(() => {
      throw new Error("QuotaExceededError");
    });
    expect(() => prefsStore.getState().setTheme("dark")).not.toThrow();
    expect(prefsStore.getState().theme).toBe("dark"); // in-memory state still updates
  });
});

describe("initPrefs (production entry point)", () => {
  // initPrefs is what a caller with no visibility into this store's own
  // internals (the shell's app-root boot sequence, per the wave-7 review's
  // "prefs hydration reachability" finding) imports and calls to GUARANTEE
  // hydration+document-application has happened, rather than relying on it
  // having already fired via whichever section a user happened to open
  // first. These tests deliberately do NOT call resetPrefsStoreForTests()
  // and do NOT render any component - initPrefs() itself is the only thing
  // under test, exercised the same way the shell would call it.
  test("applies a previously-saved theme to document.documentElement with no component mounted", () => {
    localStorage.setItem(KEY("theme"), "light");
    document.documentElement.removeAttribute("data-theme"); // undo whatever this file's own earlier module import already set

    initPrefs();

    expect(document.documentElement.getAttribute("data-theme")).toBe("light");
    expect(prefsStore.getState().theme).toBe("light");
  });

  test("also applies phoneDensity and fontSize to document.body.dataset", () => {
    localStorage.setItem(KEY("phoneDensity"), "comfortable");
    localStorage.setItem(KEY("fontSize"), "xl");
    delete document.body.dataset.phoneDensity;
    delete document.body.dataset.fontSize;

    initPrefs();

    expect(document.body.dataset.phoneDensity).toBe("comfortable");
    expect(document.body.dataset.fontSize).toBe("xl");
  });

  test("idempotent: calling it again with unchanged localStorage is a harmless no-op re-application", () => {
    localStorage.setItem(KEY("theme"), "dark");
    initPrefs();
    expect(() => initPrefs()).not.toThrow();
    expect(document.documentElement.getAttribute("data-theme")).toBe("dark");
  });
});

describe("usePrefsStore hook", () => {
  // Migrated from W5's interim hook (enterToSendPref.test.ts, deleted at the
  // absorb-a2 merge): "useEnterToSendPref reflects the stored value at render
  // time" - a value already persisted BEFORE the component ever mounts, as
  // opposed to the next test's live update-after-mount case.
  test("reflects a value already hydrated from localStorage before the component mounts", () => {
    localStorage.setItem(KEY("enterToSend"), "1");
    resetPrefsStoreForTests();

    const { result } = renderHook(() => usePrefsStore((s) => s.enterToSend));
    expect(result.current).toBe(true);
  });

  test("reflects store state and re-renders on change", () => {
    const { result } = renderHook(() => usePrefsStore((s) => s.enterToSend));
    expect(result.current).toBe(false);

    act(() => {
      prefsStore.getState().setEnterToSend(true);
    });
    expect(result.current).toBe(true);
  });

  test("called with no selector returns the whole state", () => {
    const { result } = renderHook(() => usePrefsStore());
    expect(result.current.theme).toBe("system");
  });
});

describe("transcript display legacy adapters", () => {
  test("migrates legacy values to both layout keys and consumes the old keys", () => {
    localStorage.setItem(KEY("transcriptRoundTimings"), "0");
    localStorage.setItem(KEY("transcriptTokenCounts"), "1");
    localStorage.setItem(KEY("transcriptHookExitsNormal"), "1");
    localStorage.setItem(KEY("transcriptPromptLoaded"), "0");
    localStorage.setItem(KEY("showCost"), "1");

    const migrated = migrateLegacyTranscriptDisplay();

    expect(migrated?.content).toEqual({ kind: "preset", level: "activity" });
    expect(migrated?.advanced).toEqual({
      roundTimings: false,
      tokenCounts: true,
      estimatedCost: true,
      systemEvents: true,
      promptEvents: false,
      hookExits: "successful",
    });
    expect(decodeLocalConfig(readTranscriptDisplayLocal("desktop"))).toEqual(migrated);
    expect(decodeLocalConfig(readTranscriptDisplayLocal("mobile"))).toEqual(migrated);
    expect(hasTranscriptDisplayLocal("desktop")).toBe(true);
    expect(hasTranscriptDisplayLocal("mobile")).toBe(true);
    expect(readLegacyPreference("transcriptRoundTimings")).toBeNull();
    expect(readLegacyPreference("transcriptTokenCounts")).toBeNull();
    expect(readLegacyPreference("transcriptHookExitsNormal")).toBeNull();
    expect(readLegacyPreference("transcriptPromptLoaded")).toBeNull();
    expect(readLegacyPreference("showCost")).toBeNull();
  });

  test("uses the specified defaults when a legacy key is present but malformed", () => {
    localStorage.setItem(KEY("transcriptRoundTimings"), "garbage");
    expect(migrateLegacyTranscriptDisplay()?.advanced).toEqual({
      roundTimings: true,
      tokenCounts: false,
      estimatedCost: false,
      systemEvents: true,
      promptEvents: true,
      hookExits: "none",
    });
  });

  test("does not migrate if either layout key already exists", () => {
    localStorage.setItem(KEY("transcriptRoundTimings"), "1");
    localStorage.setItem(KEY("transcriptDisplay.desktop"), "not-valid-config");
    expect(migrateLegacyTranscriptDisplay()).toBeUndefined();
    expect(readTranscriptDisplayLocal("mobile")).toBeNull();
  });

  test("does not write layout keys when no exact legacy key exists", () => {
    expect(migrateLegacyTranscriptDisplay()).toBeUndefined();
    expect(hasTranscriptDisplayLocal("desktop")).toBe(false);
    expect(hasTranscriptDisplayLocal("mobile")).toBe(false);
  });

  test("maps all-on hooks to all", () => {
    localStorage.setItem(KEY("transcriptHookExitsAll"), "1");
    localStorage.setItem(KEY("transcriptHookExitsNormal"), "1");
    const migrated = migrateLegacyTranscriptDisplay();
    expect(migrated?.advanced.hookExits).toBe("all");
  });

  test("an already-migrated profile drops its stale legacy keys, so clearing overrides stays cleared", () => {
    localStorage.setItem(KEY("showCost"), "1");
    localStorage.setItem(KEY("transcriptDisplay.desktop"), "encoded");
    localStorage.setItem(KEY("transcriptDisplay.mobile"), "encoded");
    expect(migrateLegacyTranscriptDisplay()).toBeUndefined();
    expect(readLegacyPreference("showCost")).toBeNull();
    removeTranscriptDisplayLocal("desktop");
    removeTranscriptDisplayLocal("mobile");
    expect(migrateLegacyTranscriptDisplay()).toBeUndefined();
    expect(hasTranscriptDisplayLocal("desktop")).toBe(false);
  });

  test("a single layout key does not prove migration finished, so the old keys stay", () => {
    localStorage.setItem(KEY("showCost"), "1");
    localStorage.setItem(KEY("transcriptDisplay.desktop"), "encoded");
    expect(migrateLegacyTranscriptDisplay()).toBeUndefined();
    expect(readLegacyPreference("showCost")).toBe("1");
  });

  test("clearing both layout overrides after migration does not resurrect the old flags", () => {
    localStorage.setItem(KEY("showCost"), "1");
    expect(migrateLegacyTranscriptDisplay()).toBeDefined();
    removeTranscriptDisplayLocal("desktop");
    removeTranscriptDisplayLocal("mobile");
    expect(migrateLegacyTranscriptDisplay()).toBeUndefined();
    expect(hasTranscriptDisplayLocal("desktop")).toBe(false);
  });

  test("removal targets only the layout key", () => {
    localStorage.setItem(KEY("showCost"), "0");
    localStorage.setItem(KEY("transcriptDisplay.desktop"), "encoded");
    removeTranscriptDisplayLocal("desktop");
    expect(localStorage.getItem(KEY("transcriptDisplay.desktop"))).toBeNull();
    expect(localStorage.getItem(KEY("showCost"))).toBe("0");
  });
});
