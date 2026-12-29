import { afterEach, beforeEach, expect, test, vi } from "vitest";
import type { PaneTypeId } from "./paneRegistry";
import {
  navigate,
  observeRouteHistory,
  openSessionRoute,
  paneToURL,
  routeHistoryEntryId,
  sameParams,
  settingsReturnURL,
  urlToPane,
} from "./routing";

beforeEach(() => {
  window.history.pushState({}, "", "/");
});

afterEach(() => {
  window.history.pushState({}, "", "/");
});

// --- urlToPane: every deep link in the Global Constraints contract -------

test.each<[string, string, ReturnType<typeof urlToPane>]>([
  ["urlToPane resolves / to the welcome pane", "/", { type: "welcome", params: {} }],
  ["urlToPane resolves /new to the spawn pane", "/new", { type: "spawn", params: {} }],
  [
    "urlToPane resolves /s/{ref} to a session pane",
    "/s/local:abc123",
    { type: "session", params: { ref: "local:abc123" } },
  ],
  ["urlToPane resolves /settings to the settings pane with no section", "/settings", { type: "settings", params: {} }],
  [
    "urlToPane resolves /settings/{section} to the settings pane with that section",
    "/settings/appearance",
    { type: "settings", params: { section: "appearance" } },
  ],
  [
    "urlToPane resolves /credentials to the settings pane's credentials section",
    "/credentials",
    { type: "settings", params: { section: "credentials" } },
  ],
  [
    "urlToPane resolves /settings/providers to the credentials section (old-bookmark redirect)",
    "/settings/providers",
    { type: "settings", params: { section: "credentials" } },
  ],
  // /thread/{ref} is the share-link target: it opens the SESSION pane, which
  // the shell then renders chrome-stripped (isSinglePaneRoute). It no longer
  // maps to the never-URL'd read-only transcript pane.
  [
    "urlToPane resolves /thread/{ref} to a session pane (single-pane share link)",
    "/thread/local:abc123",
    { type: "session", params: { ref: "local:abc123" } },
  ],
  ["urlToPane returns null for an unknown path", "/not/a/real/route", null],
  ["urlToPane returns null for a session path with an empty ref", "/s/", null],
  // One canonical ref form. hubapi.ParseRef (hubapi/refs.go) has always
  // required "<host>:<session>" - a bare session id is not a ref. The frontend
  // used to accept one anyway, which meant the SAME session could occupy two
  // panes at once: the rail opens "local:<id>", a bare-id deep link opens
  // "<id>", and sameParams sees two different panes. Observed in a browser.
  ["a bare session id is not a ref and /s/{id} does not resolve to a session pane", "/s/033vPyFQqNrAhgoiyUvUEy", null],
  [
    "a bare session id is not a ref and /thread/{id} does not resolve to a session pane",
    "/thread/033vPyFQqNrAhgoiyUvUEy",
    null,
  ],
  ["a ref with an empty local host is rejected", "/s/local:", null],
  ["a ref with an empty session id is rejected", "/s/:abc123", null],
  ["a non-local host ref still resolves", "/s/laptop:abc123", { type: "session", params: { ref: "laptop:abc123" } }],
  [
    "urlToPane decodes a URI-encoded ref",
    "/s/local%3Aref%20with%20space",
    { type: "session", params: { ref: "local:ref with space" } },
  ],
])("%s", (_name, url, want) => {
  expect(urlToPane(url)).toEqual(want);
});

// --- paneToURL: the reverse direction -------------------------------------

test.each<[string, PaneTypeId, unknown, string | null]>([
  ["paneToURL formats the welcome pane as /", "welcome", {}, "/"],
  ["paneToURL formats the spawn pane as /new", "spawn", {}, "/new"],
  ["paneToURL formats a session pane as /s/{ref}", "session", { ref: "local:abc123" }, "/s/local%3Aabc123"],
  // The read-only transcript pane is reached via openBeside, not a URL - the
  // same as the doc pane. /thread/{ref} belongs to the session pane now.
  [
    "paneToURL returns null for a transcript pane (open-beside only, no deep link)",
    "transcript",
    { ref: "ref_abc123" },
    null,
  ],
  [
    "paneToURL returns null for a contextual agent cascade",
    "sessionZoom",
    { ref: "child", source: { type: "session", params: { ref: "root" } }, edges: [] },
    null,
  ],
  ["paneToURL formats settings with no section as /settings", "settings", {}, "/settings"],
  [
    "paneToURL formats settings with a section as /settings/{section}",
    "settings",
    { section: "appearance" },
    "/settings/appearance",
  ],
  // /credentials is an inbound-only alias urlToPane accepts for old
  // bookmarks/links; paneToURL always emits the canonical nested form so
  // there is exactly one URL the app itself ever constructs.
  [
    "paneToURL formats the credentials section as /settings/credentials, not the /credentials alias",
    "settings",
    { section: "credentials" },
    "/settings/credentials",
  ],
  ["paneToURL returns null for a session pane with no ref", "session", {}, null],
  ["paneToURL returns null for a transcript pane with an empty ref", "transcript", { ref: "" }, null],
  ["paneToURL returns null for a transcript pane with a non-empty ref", "transcript", { ref: "ref_xyz" }, null],
  [
    "paneToURL returns null for a doc pane (no deep link defined yet)",
    "doc",
    { ref: "ref_abc123", path: "README.md" },
    null,
  ],
  [
    "paneToURL encodes a ref that needs it",
    "session",
    { ref: "local:ref with space" },
    "/s/local%3Aref%20with%20space",
  ],
])("%s", (_name, type, params, want) => {
  expect(paneToURL(type, params)).toBe(want);
});

// --- round trip: every URL paneToURL produces resolves back via urlToPane --

test("round trip: session URL", () => {
  const url = paneToURL("session", { ref: "local:xyz" });
  expect(url).not.toBeNull();
  expect(urlToPane(url!)).toEqual({ type: "session", params: { ref: "local:xyz" } });
});

test("inbound alias: /thread/{ref} resolves to a session pane, which serializes back to /s/{ref}", () => {
  // /thread/{ref} has no round trip of its own (like /credentials): it is an
  // inbound-only share link. It resolves to a session pane, and a session
  // pane's own canonical URL is /s/{ref}, so the app never emits /thread.
  const inbound = urlToPane("/thread/local:xyz");
  expect(inbound).toEqual({ type: "session", params: { ref: "local:xyz" } });
  expect(paneToURL("session", { ref: "local:xyz" })).toBe("/s/local%3Axyz");
});

test("round trip: settings with section URL", () => {
  const url = paneToURL("settings", { section: "appearance" });
  expect(url).not.toBeNull();
  expect(urlToPane(url!)).toEqual({ type: "settings", params: { section: "appearance" } });
});

test("round trip: welcome, spawn, and bare settings URLs", () => {
  expect(urlToPane(paneToURL("welcome", {})!)).toEqual({ type: "welcome", params: {} });
  expect(urlToPane(paneToURL("spawn", {})!)).toEqual({ type: "spawn", params: {} });
  expect(urlToPane(paneToURL("settings", {})!)).toEqual({ type: "settings", params: {} });
});

// --- navigate: pushState + same-tab notification --------------------------

test("navigate pushes the new pathname onto history", () => {
  navigate("/new");
  expect(window.location.pathname).toBe("/new");
});

test("navigate dispatches a popstate event so same-tab listeners can react", () => {
  const handler = vi.fn();
  window.addEventListener("popstate", handler);
  navigate("/new");
  window.removeEventListener("popstate", handler);
  expect(handler).toHaveBeenCalledTimes(1);
});

test("navigate reports replacement as an in-place history change, not a push", () => {
  const observer = vi.fn();
  const unobserve = observeRouteHistory(observer);
  const initialLength = history.length;
  const previousState = history.state;
  try {
    navigate("/new", { replace: true });
  } finally {
    unobserve();
  }
  expect(history.length).toBe(initialLength);
  expect(observer).toHaveBeenCalledTimes(1);
  expect(observer).toHaveBeenCalledWith(previousState, history.state, "/", "/new", "replace");
  expect(routeHistoryEntryId(history.state)).not.toBeNull();
});

test("navigate is a no-op when already at the target pathname", () => {
  window.history.pushState({}, "", "/new");
  const handler = vi.fn();
  window.addEventListener("popstate", handler);
  navigate("/new");
  window.removeEventListener("popstate", handler);
  expect(handler).not.toHaveBeenCalled();
});

// RoboRev PR1131 finding 4: navigate() compared only the pathname, so a target
// with a query is never treated as the same document as the bare path. The
// review described the inverse symptom (a /new -> /new?dir= navigate returning
// early); that does not happen because the argument carries the query and so
// never equals window.location.pathname. The real defects of a pathname-only
// identity are below. The bare-path case is the closest match to the finding's
// "returns without updating the query": when already at /new?dir=A, navigating
// to "/new" must clear the query and notify listeners, not silently return.
test("navigate clears the query when the target is the bare path of the current URL", () => {
  window.history.pushState({}, "", "/new?dir=/tmp/project-a");
  const handler = vi.fn();
  window.addEventListener("popstate", handler);
  navigate("/new");
  window.removeEventListener("popstate", handler);
  expect(window.location.pathname).toBe("/new");
  expect(window.location.search).toBe("");
  expect(handler).toHaveBeenCalledTimes(1);
});

test("navigate is a no-op when already at the identical path and query", () => {
  window.history.pushState({}, "", "/new?dir=/tmp/project-a");
  const handler = vi.fn();
  window.addEventListener("popstate", handler);
  navigate("/new?dir=/tmp/project-a");
  window.removeEventListener("popstate", handler);
  expect(window.location.search).toBe("?dir=/tmp/project-a");
  expect(handler).not.toHaveBeenCalled();
});

test("ordinary session routes use navigation without an attention binding", () => {
  window.history.replaceState({ unrelated: "preserved" }, "", "/");
  const initialLength = history.length;
  openSessionRoute("local:route-test");
  expect(history.length).toBe(initialLength + 1);
  expect(window.location.pathname).toBe("/s/local%3Aroute-test");
  expect(history.state.__evenerAttention).toBeUndefined();
  expect(routeHistoryEntryId(history.state)).not.toBeNull();
  openSessionRoute("local:route-test");
  expect(history.length).toBe(initialLength + 1);
});

test("separate ordinary entries at the same URL have distinct history identities", () => {
  openSessionRoute("local:first");
  const first = routeHistoryEntryId(history.state);
  openSessionRoute("local:middle");
  openSessionRoute("local:first");
  const second = routeHistoryEntryId(history.state);
  expect(first).not.toBeNull();
  expect(second).not.toBe(first);
  expect(history.state.__evenerAttention).toBeUndefined();
});

// Evidence that the finding's literal symptom does not reproduce: the argument
// carries the query, so it never equals the bare window.location.pathname.
test("navigate to /new?dir=... from /new updates the query and notifies", () => {
  window.history.pushState({}, "", "/new");
  const handler = vi.fn();
  window.addEventListener("popstate", handler);
  navigate("/new?dir=/tmp/project-b");
  window.removeEventListener("popstate", handler);
  expect(window.location.pathname).toBe("/new");
  expect(window.location.search).toBe("?dir=/tmp/project-b");
  expect(handler).toHaveBeenCalledTimes(1);
});

// --- navigate: the settings route carries its host (component 07b) --------
//
// The selected host is part of the settings route, so an app-built navigation
// to a settings URL keeps the host the address bar already names. That is what
// lets every builder which cannot know the selection (the palette's
// navigate("/settings"), AppShell's settings.open chord, the mobile shell's own
// URL sync, a hand-off from another pane) avoid silently dropping it - and what
// makes a hostless settings URL mean the local hub. The opt-out exists for the
// one navigation whose point IS to remove the parameter.

test.each<[string, string, string, Parameters<typeof navigate>[1] | undefined, string, string]>([
  [
    "navigate carries the current host onto a settings target",
    "/settings/credentials?host=beta",
    "/settings/theme",
    undefined,
    "/settings/theme",
    "?host=beta",
  ],
  [
    "navigate carries the host onto the bare settings route",
    "/settings/credentials?host=beta",
    "/settings",
    undefined,
    "/settings",
    "?host=beta",
  ],
  [
    "navigate leaves a settings target that already names a host alone",
    "/settings/credentials?host=beta",
    "/settings/credentials?host=gamma",
    undefined,
    "/settings/credentials",
    "?host=gamma",
  ],
  [
    "carrySettingsHost: false leaves the target without a host",
    "/settings/credentials?host=beta",
    "/settings/credentials",
    { carrySettingsHost: false },
    "/settings/credentials",
    "",
  ],
  [
    "navigate carries a host alongside a settings target's other query parameters",
    "/settings/credentials?host=beta",
    "/settings/project?cwd=/x",
    undefined,
    "/settings/project",
    "?cwd=%2Fx&host=beta",
  ],
  ["navigate does not touch a non-settings target", "/settings/credentials?host=beta", "/new", undefined, "/new", ""],
  [
    "navigate carries nothing when the current route names no host",
    "/settings/credentials",
    "/settings/theme",
    undefined,
    "/settings/theme",
    "",
  ],
  // M-4: the host belongs to the settings route, so only a settings route may
  // carry one out of itself. A non-settings URL that merely carries a `host`
  // parameter must not leak it onto a settings target.
  [
    "navigate does not carry a host out of a non-settings route",
    "/new?host=ghost",
    "/settings/theme",
    undefined,
    "/settings/theme",
    "",
  ],
  [
    "navigate does not carry a host out of a session route",
    "/s/local:abc?host=ghost",
    "/settings",
    undefined,
    "/settings",
    "",
  ],
  // L-2 (round 4): the carry check only looked for an ABSENT parameter, so a
  // current `?host=local` - or an empty `?host=` - was propagated onto a settings
  // target as a non-canonical URL instead of the canonical hostless local one.
  [
    "navigate does not carry a local host parameter",
    "/settings/credentials?host=local",
    "/settings/theme",
    undefined,
    "/settings/theme",
    "",
  ],
  [
    "navigate does not carry an empty host parameter",
    "/settings/credentials?host=",
    "/settings/theme",
    undefined,
    "/settings/theme",
    "",
  ],
])("%s", (_name, from, to, options, expectedPath, expectedSearch) => {
  window.history.pushState({}, "", from);
  navigate(to, options);
  expect(window.location.pathname).toBe(expectedPath);
  expect(window.location.search).toBe(expectedSearch);
});

test("urlToPane and paneToURL round-trip /schedules", () => {
  expect(urlToPane("/schedules")).toEqual({ type: "schedules", params: {} });
  expect(paneToURL("schedules", {})).toBe("/schedules");
});

// --- sameParams: the one structural params comparison ---------------------

test("sameParams compares params bags by their JSON, key order included", () => {
  expect(sameParams({ ref: "local:a" }, { ref: "local:a" })).toBe(true);
  expect(sameParams({}, {})).toBe(true);
  expect(sameParams({ ref: "local:a" }, { ref: "local:b" })).toBe(false);
  expect(sameParams({ ref: "local:a" }, { ref: "local:a", path: "x" })).toBe(false);
  // JSON-string semantics are the contract: a reordered bag is a different
  // pane even though it carries the same entries.
  expect(sameParams({ ref: "local:a", path: "x" }, { path: "x", ref: "local:a" })).toBe(false);
});

test("settings keeps the opener through section switches and host selection, without leaking it elsewhere", () => {
  navigate("/s/buildbox%3Aalpha?view=wide#turn");
  navigate("/settings");
  navigate("/settings/credentials?host=buildbox", { replace: true });
  navigate("/settings/agents");
  expect(settingsReturnURL()).toBe("/s/buildbox%3Aalpha?view=wide#turn");
  navigate("/s/local%3Abeta");
  expect(settingsReturnURL()).toBeNull();
  navigate("/settings/agents");
  expect(settingsReturnURL()).toBe("/s/local%3Abeta");
});

test("settings direct links and invalid opener history cannot redirect out of the workspace", () => {
  for (const opener of [undefined, "//untrusted.test", "/settings/theme", "/s/%ZZ"]) {
    history.pushState({ __evenerSettingsReturn: opener }, "", "/settings/agents");
    navigate("/settings/theme");
    expect(settingsReturnURL()).toBeNull();
  }
});
