import type { ThreadModel, TurnModel } from "@evener/appwire-client";
import { effectiveContextStatus, tokenUnitLabel } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { manifest as navigationManifest } from "@evener/appwire-client/testing/navigation";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../../../stores/navigation/store";
import { resetThreadsStoreForTests } from "../../../stores/threads";
import { testThreadModel } from "../../../threadTestUtils";
import { Toast } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import rawMeterStyles from "../../../widgets/meter/meter.module.css";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds } from "../../../widgets/toast/toastTestUtils";
import { DetailsPanelBody } from "./DetailsPanel";

function testModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  return testThreadModel({
    ref: "local:033uaztQj6XPP6eF7pS0OW",
    threadId: "033uaztQj6XPP6eF7pS0OW",
    contextUsed: 42_000,
    contextWindow: 100_000,
    contextPressure: 0.42,
    usage: { inputTokens: 100_000, outputTokens: 20_000 },
    cost: "~$1.00",
    workMillis: 4200,
    ...overrides,
  });
}

// A turn carrying only the fields the panel's token derivation reads.
function usageTurn(id: string, inputTokens: number, outputTokens: number): TurnModel {
  return { id, status: "completed", items: [], usage: { inputTokens, outputTokens } };
}

function openPanel(model: ThreadModel, now = 0) {
  return render(<DetailsPanelBody model={model} now={now} />);
}

function panelText(): string {
  return document.body.textContent ?? "";
}

// The term a row's value is listed under: the testid sits on the value, inside
// the row's dd, so the term is the dd's sibling dt.
function rowTerm(value: HTMLElement): string | null | undefined {
  return value.closest("dd")?.parentElement?.querySelector("dt")?.textContent;
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  resetToastStoreForTests();
  resetThreadsStoreForTests();
  resetNavigationStoreForTests();
  resetConnectionStoreForTests();
});

const LOCAL_SOURCE = { id: "local", label: "this host", kind: "local", online: true };

// Seeds the navigation manifest the shell holds with these launch sources, on
// a hub whose connection is (or is not) ready.
function seedHosts(sources: { id: string; label: string; kind: string; online: boolean }[], hubReady = true) {
  navigationStore.setState({
    manifest: {
      key: { kind: "manifest" },
      data: navigationManifest({ sources }),
      loadedRevision: 1,
      targetRevision: 1,
      forceToken: 0,
      etag: '"manifest"',
      loading: false,
      stale: false,
      error: null,
      generationID: "test-generation",
    },
  });
  connectionStore.setState({ state: hubReady ? "ready" : "reconnecting" });
}

test.each([
  { name: "an ordinary session", role: {}, scope: null },
  { name: "a default Global Manager", role: { manager: true }, scope: "global" },
  { name: "a Project Manager", role: { manager: true, projectManager: true }, scope: "project" },
  { name: "an ordinary Manager flag", role: { manager: false }, scope: null },
  { name: "a lone ProjectManager modifier", role: { manager: false, projectManager: true }, scope: null },
])("$name projects a read-only role in session details", ({ role, scope }) => {
  openPanel(testModel(role));
  expect(screen.queryByRole("switch")).toBeNull();
  const indication = screen.queryByTestId("session-details-manager");
  if (scope !== null) {
    expect(indication?.closest("dd")).toBeTruthy();
    expect(indication?.closest("button")).toBeNull();
    expect(indication?.querySelector("[data-scope]")?.getAttribute("data-scope")).toBe(scope);
    expect(indication?.textContent?.trim()).toBeTruthy();
  } else {
    expect(indication).toBeNull();
  }
});

test("Global and Project Manager roles render distinct visible scope labels", () => {
  render(
    <>
      <DetailsPanelBody model={testModel({ manager: true })} now={0} />
      <DetailsPanelBody model={testModel({ manager: true, projectManager: true })} now={0} />
    </>,
  );
  const indications = screen.getAllByTestId("session-details-manager");
  expect(indications).toHaveLength(2);
  expect(indications[0]?.querySelector("[data-scope]")?.getAttribute("data-scope")).toBe("global");
  expect(indications[1]?.querySelector("[data-scope]")?.getAttribute("data-scope")).toBe("project");
  expect(indications[0]?.textContent).not.toBe(indications[1]?.textContent);
});

test("details body shows a locally resolved pair when the wire carries none", () => {
  render(
    <DetailsPanelBody
      model={testModel()}
      now={0}
      resolvedGit={{ branch: "trunk", originUrl: "git@github.com:lookup/repo.git" }}
    />,
  );
  expect(screen.getByTestId("session-details-branch").textContent).toBe("trunk");
  expect(screen.getByTestId("session-details-repo").textContent).toBe("lookup/repo");
});

// The overview sheet's Session facts include the reasoning effort
// (design-system.md section 12): the same readout the status row shows,
// display-only. Setting effort stays on the settings surface, so the row
// never renders a control.
test("the details body lists the session's reasoning effort when its ladder exists", () => {
  render(
    <DetailsPanelBody
      model={testModel({ reasoningEffortLevels: ["low", "high"], supportsReasoning: true, reasoningEffort: "high" })}
      now={0}
    />,
  );
  const row = screen.getByTestId("session-details-effort");
  expect(row.textContent?.toLowerCase()).toContain("high");
  expect(row.closest("button")).toBeNull();
});

test("the details body omits the effort row when the model has no ladder", () => {
  render(<DetailsPanelBody model={testModel({ reasoningEffortLevels: [], supportsReasoning: false })} now={0} />);
  expect(screen.queryByTestId("session-details-effort")).toBeNull();
});

// Queue depth rides the usage group beside cost and tokens, absent at zero like
// the status row's own figure: an empty queue is the normal case and a "0
// queued" row would be noise on every session.
test("the details body lists queue depth only while a queue holds work", () => {
  render(<DetailsPanelBody model={testModel({ queue: { revision: 1, depth: 2 } })} now={0} />);
  expect(screen.getByTestId("session-details-queue").textContent).toContain("2");
  cleanup();
  render(<DetailsPanelBody model={testModel()} now={0} />);
  expect(screen.queryByTestId("session-details-queue")).toBeNull();
});

test("details body keeps the wire's branch over a locally resolved one", () => {
  render(
    <DetailsPanelBody
      model={testModel({ gitBranch: "feature/wire" })}
      now={0}
      resolvedGit={{ branch: "trunk", originUrl: "git@github.com:lookup/repo.git" }}
    />,
  );
  expect(screen.getByTestId("session-details-branch").textContent).toBe("feature/wire");
  expect(screen.queryByTestId("session-details-repo")).toBeNull();
});

test.each([
  ["github.com", "git@github.com:snapshot/source.git", true],
  ["github.com", "git@github.com:other/source.git", false],
  ["code.example.org", "git@code.example.org:snapshot/source.git", true],
  ["code.example.org", "git@different.example.org:snapshot/source.git", false],
  ["code.example.org", "ssh://git@code.example.org:2222/snapshot/source.git", false],
] as const)("details body pairs %s only with its own checkout: %s", (host, originUrl, sameRepo) => {
  render(
    <DetailsPanelBody
      model={testModel({ gitOriginUrl: `https://reader@${host}/snapshot/source.git?ref=main` })}
      now={0}
      resolvedGit={{ branch: "current", originUrl }}
    />,
  );
  expect(screen.getByTestId("session-details-repo").textContent).toBe("snapshot/source");
  expect(screen.queryByTestId("session-details-branch")?.textContent).toBe(sameRepo ? "current" : undefined);
});

test.each(["/srv/git/work.git", "file://storage.example.org/srv/git/work.git"])(
  "a file remote supplies no owner/repo label: %s",
  (originUrl) => {
    const { rerender } = render(<DetailsPanelBody model={testModel({ gitBranch: "main" })} now={0} />);
    expect(screen.queryByTestId("session-details-repo")).toBeNull();
    rerender(<DetailsPanelBody model={testModel({ gitBranch: "main", gitOriginUrl: originUrl })} now={0} />);
    expect(screen.queryByTestId("session-details-repo")).toBeNull();
    expect(screen.getByTestId("session-details-branch").textContent).toBe("main");
  },
);

test("details body omits the branch row when neither wire nor lookup has one", () => {
  render(<DetailsPanelBody model={testModel()} now={0} />);
  expect(screen.queryByTestId("session-details-branch")).toBeNull();
});

// --- context ----------------------------------------------------------------

// The exact figures are the panel's whole reason to exist: the status row
// shows the context meter, this shows what the meter is made of.
test("a live session's context row shows percent used, used / window, and how much is left", () => {
  openPanel(testModel());
  const row = screen.getByTestId("session-details-context");
  // The figures, not the words around them: 42% of a 100K window, 42K used, 58K left.
  for (const figure of ["42%", "42K", "100K", "58K"]) expect(row.textContent).toContain(figure);
});

test("the context row carries a circular ring meter at the session's pressure", () => {
  openPanel(testModel());
  const meter = screen.getByRole("meter", { name: /Context/ });
  expect(meter.dataset.variant).toBe("ring");
  expect(meter.getAttribute("aria-valuenow")).toBe("42000");
  expect(meter.getAttribute("aria-valuemax")).toBe("100000");
});

// An assumed window (#4596): the capacity figures - the window, and the
// remaining headroom derived from it - carry the "~" estimate mark; the used
// figure stays plain, because usage is measured and only the capacity is
// assumed. Asserted structurally - figures, values, and the mark's
// presence/absence - so wording tweaks don't break this while the estimate
// indicator stays pinned, including its absence once a window something
// vouches for arrives.
test("an assumed context window marks only the capacity figures as estimates", () => {
  openPanel(testModel({ contextAssumed: true }));
  const row = screen.getByTestId("session-details-context");
  const text = row.textContent ?? "";
  expect(text).toContain("~100K");
  expect(text).toContain("~58K");
  expect(text).not.toContain("~42K");
  const meter = screen.getByRole("meter", { name: /Context/ });
  expect(meter.getAttribute("aria-valuenow")).toBe("42000");
  expect(meter.getAttribute("aria-valuemax")).toBe("100000");
  expect(meter.getAttribute("aria-label") ?? "").toContain("~100K");
  cleanup();
  openPanel(testModel({ contextAssumed: false }));
  expect(screen.getByTestId("session-details-context").textContent ?? "").not.toContain("~");
});

// The gauge's severity comes from the shared contextTone ladder (see
// statusFormat.ts), which the status row reads too - the same session must
// never look calm on one surface and alarming on the other. These pin the
// rendered tone class at each tier, so a drifted threshold shows up here as a
// wrong class rather than only as a helper-level unit failure.
const meterToneClass = {
  neutral: requireClass(rawMeterStyles.fillNeutral, "meter.module.css", "fillNeutral"),
  attention: requireClass(rawMeterStyles.fillAttention, "meter.module.css", "fillAttention"),
  danger: requireClass(rawMeterStyles.fillDanger, "meter.module.css", "fillDanger"),
};

test.each([
  { pressure: 0.42, tone: "neutral" as const },
  { pressure: 0.8, tone: "attention" as const },
  { pressure: 0.95, tone: "danger" as const },
])("the context meter renders the $tone tone at pressure $pressure", ({ pressure, tone }) => {
  openPanel(testModel({ contextUsed: pressure * 100_000, contextPressure: pressure }));
  expect(screen.getByTestId("meter-fill").classList.contains(meterToneClass[tone])).toBe(true);
});

test("a closed session gets the same no-context treatment as an ended one", () => {
  openPanel(testModel({ status: { type: "closed" } }));
  expect(screen.queryByTestId("session-details-context")).toBeNull();
});

test("a live session whose daemon reports no context window shows no context row", () => {
  openPanel(testModel({ contextWindow: 0, contextUsed: 0, contextPressure: 0 }));
  expect(screen.queryByTestId("session-details-context")).toBeNull();
});

test("uses compactionThreshold for the context meter and readout, showing window parenthetical or unknown window", () => {
  const knownModel = testModel({
    contextUsed: 200_000,
    contextWindow: 1_000_000,
    contextPressure: 0.2,
    contextAssumed: false,
    compactionThreshold: 250_000,
  });
  expect(effectiveContextStatus(knownModel)).toEqual({
    ceiling: 250_000,
    pressure: 0.8,
    remaining: 50_000,
    hasCustomThreshold: true,
  });
  openPanel(knownModel);
  const text = screen.getByTestId("session-details-context").textContent ?? "";
  expect(text).toContain("80%");
  expect(text).toContain("1M");
  const meter = screen.getByRole("meter", { name: /Context/ });
  expect(meter.getAttribute("aria-valuenow")).toBe("200000");
  expect(meter.getAttribute("aria-valuemax")).toBe("250000");
  expect(screen.getByTestId("meter-fill").classList.contains(meterToneClass.attention)).toBe(true);

  cleanup();
  const unknownWindowModel = testModel({
    contextUsed: 200_000,
    contextWindow: 277_778,
    contextPressure: 200_000 / 277_778,
    contextAssumed: true,
    compactionThreshold: 250_000,
  });
  expect(effectiveContextStatus(unknownWindowModel)).toEqual({
    ceiling: 250_000,
    pressure: 0.8,
    remaining: 50_000,
    hasCustomThreshold: true,
  });
  openPanel(unknownWindowModel);
  const unknownMeter = screen.getByRole("meter", { name: /Context/ });
  expect(unknownMeter.getAttribute("aria-valuenow")).toBe("200000");
  expect(unknownMeter.getAttribute("aria-valuemax")).toBe("250000");
  expect(screen.getByTestId("meter-fill").classList.contains(meterToneClass.attention)).toBe(true);
  const unknownText = screen.getByTestId("session-details-context").textContent ?? "";
  expect(unknownText).not.toContain("278K");
  expect(unknownText).not.toContain("~");
});

// --- work time --------------------------------------------------------------

test("work time is formatted with the daemon's own duration convention", () => {
  openPanel(testModel({ workMillis: 4200 }));
  expect(screen.getByTestId("session-details-work-time").textContent).toContain("4s");
});

test("the live in-flight turn's elapsed time is added to the banked work time", () => {
  render(
    <DetailsPanelBody
      model={testModel({ workMillis: 60_000, activeTurnStartedAt: "1970-01-01T00:01:00.000Z" })}
      now={180_000}
    />,
  );
  // 60s banked + (180s now - 60s start) = 180s.
  expect(screen.getByTestId("session-details-work-time").textContent).toContain("3m");
});

// The bug Jesse saw: a session whose meta carries no work_millis was the ONE
// row that still rendered, reading a fabricated "1s" (formatWorkDuration
// clamps its minimum up so a real sub-second duration never prints "0s" - but
// an unmeasured session has no duration to round at all).
test("no work-time row at all when the session has no measured work time", () => {
  openPanel(testModel({ workMillis: 0 }));
  expect(screen.queryByTestId("session-details-work-time")).toBeNull();
  expect(panelText()).not.toContain("1s");
});

test("an active turn's elapsed time alone is enough to show work time on a session with nothing banked", () => {
  render(
    <DetailsPanelBody
      model={testModel({ workMillis: 0, activeTurnStartedAt: "1970-01-01T00:00:00.500Z" })}
      now={9_500}
    />,
  );
  expect(screen.getByTestId("session-details-work-time").textContent).toContain("9s");
});

// --- tokens -----------------------------------------------------------------

test("tokens read as up/down arrows over the session's cumulative usage", () => {
  openPanel(testModel());
  const row = screen.getByTestId("session-details-tokens");
  expect(row.textContent).toContain("↑100K");
  expect(row.textContent).toContain("↓20K");
});

test("no tokens row at all when neither the thread nor any loaded turn has token data", () => {
  openPanel(testModel({ usage: null, turns: [] }));
  expect(screen.queryByTestId("session-details-tokens")).toBeNull();
});

// The root cause of Jesse's empty panel: a fork child's persisted meta carries
// no CumulativeUsage (agent/session_restore.go's writeForkChild never stamps one), so the
// thread-level total is absent even though every loaded turn has real usage -
// which is why the transcript's per-turn stamps rendered right beside a panel
// that showed nothing.
test("a session with no thread-level total falls back to summing the loaded turns", () => {
  openPanel(
    testModel({ usage: null, turns: [usageTurn("t1", 6961, 73), usageTurn("t2", 1276, 47)], olderCursor: undefined }),
  );
  const row = screen.getByTestId("session-details-tokens");
  expect(row.textContent).toContain("↑8.2K");
  expect(row.textContent).toContain("↓120");
});

// thread/read windows items via itemLimit and reports the truncation through
// olderCursor. A sum over that window is NOT the session total, so the label
// must say what it actually counts instead of overstating its scope.
test("a derived total over a truncated turn window is labelled as covering only the loaded turns", () => {
  openPanel(testModel({ usage: null, turns: [usageTurn("t1", 500, 20)], olderCursor: "cursor_1" }));
  const row = screen.getByTestId("session-details-tokens");
  expect(row.textContent).toContain("↑500");
  expect(row.getAttribute("data-scope")).toBe("loaded");
  expect(rowTerm(row)).toBe(tokenUnitLabel("loaded"));
});

test("the thread's own cumulative total is labelled plainly as the session's tokens", () => {
  openPanel(testModel({ olderCursor: "cursor_1" }));
  const row = screen.getByTestId("session-details-tokens");
  expect(row.getAttribute("data-scope")).toBe("session");
  expect(rowTerm(row)).toBe(tokenUnitLabel("session"));
});

// --- cost -------------------------------------------------------------------

// Cost is a server-formatted string (appwire.EstimateCost) - shown verbatim,
// because the pricing table it came from never crosses the wire.
test("cost is rendered exactly as the server formatted it", () => {
  openPanel(testModel({ cost: "~$1.00" }));
  expect(screen.getByTestId("session-details-cost").textContent).toBe("~$1.00");
});

test("no cost row when the daemon omits cost, rather than a bogus zero", () => {
  openPanel(testModel({ cost: null }));
  expect(screen.queryByTestId("session-details-cost")).toBeNull();
  expect(panelText()).not.toContain("$");
});

// The client cannot derive a cost even when it CAN derive tokens: EstimateCost
// deliberately returns empty for an uncataloged model, and the pricing table
// never crosses the wire, so there is nothing to multiply by. A derived token
// sum must not grow a cost row out of thin air.
test("a derived token total never invents a cost the server did not send", () => {
  openPanel(testModel({ usage: null, cost: null, turns: [usageTurn("t1", 6961, 73)] }));
  expect(screen.getByTestId("session-details-tokens")).toBeTruthy();
  expect(screen.queryByTestId("session-details-cost")).toBeNull();
  expect(panelText()).not.toContain("$");
});

// --- identity and location --------------------------------------------------

test("the model row shows the provider/model label the status row's switch shows", () => {
  openPanel(testModel({ modelProvider: "openai", model: "gpt-5.6-luna" }));
  expect(screen.getByTestId("session-details-model").textContent).toContain("openai/gpt-5.6-luna");
});

// The State row is About's shared SessionStateValue: the cadence state rides
// one decorative StatusDot beside the session list's status word, and no second
// StatusDot may appear anywhere in the panel.
test("the details body renders its state through one decorative dot matched to the cadence state", () => {
  const view = openPanel(testModel({ status: { type: "active" } }));
  const state = screen.getByTestId("session-details-state");
  expect(state.textContent).toContain("Working");
  const dots = state.querySelectorAll('[aria-hidden="true"][data-state]');
  expect(dots).toHaveLength(1);
  expect(dots[0]?.getAttribute("data-state")).toBe("working");
  expect(view.container.querySelectorAll('[aria-hidden="true"][data-state]')).toHaveLength(1);
});

test("session id, cwd, and branch each render when the wire carried them", async () => {
  const user = userEvent.setup();
  openPanel(testModel({ threadId: "033uaztQj6XPP6eF7pS0OW", cwd: "/Users/jesse/evener", gitBranch: "details-empty" }));
  await user.click(screen.getByText("Launch settings"));
  expect(screen.getByTestId("session-details-id").textContent).toContain("033uaztQj6XPP6eF7pS0OW");
  expect(screen.getByTestId("session-details-cwd").textContent).toContain("/Users/jesse/evener");
  expect(screen.getByTestId("session-details-branch").textContent).toContain("details-empty");
});

test("a project path distinct from the cwd gets its own row (a linked worktree)", () => {
  openPanel(testModel({ cwd: "/Users/jesse/evener/.claude/worktrees/x", projectPath: "/Users/jesse/evener" }));
  expect(screen.getByTestId("session-details-project").textContent).toContain("/Users/jesse/evener");
});

// Repeating the cwd verbatim under a second label teaches a reader nothing.
test("no project row when the project path is just the cwd again", () => {
  openPanel(testModel({ cwd: "/Users/jesse/evener", projectPath: "/Users/jesse/evener" }));
  expect(screen.queryByTestId("session-details-project")).toBeNull();
});

test("location rows the wire did not carry are omitted rather than shown blank", () => {
  openPanel(testModel({ gitBranch: undefined, projectPath: undefined }));
  expect(screen.queryByTestId("session-details-branch")).toBeNull();
  expect(screen.queryByTestId("session-details-project")).toBeNull();
});

test("started, updated and work time share a section separate from accounting", () => {
  const created = "2026-07-23T18:02:46.000Z";
  const updated = "2026-07-24T06:01:17.000Z";
  openPanel(testModel({ createdAt: created, updatedAt: updated }), Date.parse(updated) + 120_000);
  const started = screen.getByTestId("session-details-created");
  const timing = started.closest("section");
  expect(started.querySelector("time")?.title).toBe(new Date(created).toLocaleString());
  expect(started.querySelector("time")?.dateTime).toBe(created);
  expect(started.textContent).toBeTruthy();
  const lastUpdate = screen.getByTestId("session-details-updated");
  expect(timing).toBe(lastUpdate.closest("section"));
  expect(timing).toBe(screen.getByTestId("session-details-work-time").closest("section"));
  expect(timing).not.toBe(screen.getByTestId("session-details-context").closest("section"));
  expect(within(screen.getByRole("region", { name: "Usage" })).queryByTestId("session-details-work-time")).toBeNull();
  expect(lastUpdate.querySelector("time")?.dateTime).toBe(updated);
  expect(lastUpdate.textContent?.match(/\d+/g)).toEqual(["2"]);
});

test("no created/updated rows when the source did not know the instants", () => {
  openPanel(testModel({ createdAt: undefined, updatedAt: undefined }));
  expect(screen.queryByTestId("session-details-created")).toBeNull();
  expect(screen.queryByTestId("session-details-updated")).toBeNull();
});

// --- grouping ---------------------------------------------------------------

// The legacy panel grouped its rows under titled sections (Session / Usage /
// Runtime), which is what keeps a dozen rows scannable.
test("rows are grouped into semantic regions", () => {
  openPanel(testModel());
  expect(screen.getByRole("region", { name: "Session" })).toBeTruthy();
  expect(screen.getByRole("region", { name: "Usage" })).toBeTruthy();
  expect(screen.getByRole("region", { name: "Workspace" })).toBeTruthy();
});

// A section whose every row was omitted for want of data is dropped completely.
test("a section with no rows to show is dropped", () => {
  openPanel(
    testModel({
      failedToolCalls: 3,
      status: { type: "ended" },
      contextWindow: 0,
      usage: null,
      cost: null,
      workMillis: 0,
      turns: [],
    }),
  );
  expect(screen.queryByRole("region", { name: "Usage" })).toBeNull();
});

// The whole failure this panel is being fixed for: a session with no accounting
// to report must drop that section rather than present one fabricated number as
// if it were the session's whole accounting.
test("a session with no accounting data at all keeps its identity rows and drops the usage section", () => {
  openPanel(
    testModel({
      status: { type: "ended" },
      contextWindow: 0,
      usage: null,
      cost: null,
      workMillis: 0,
      turns: [],
      gitBranch: undefined,
      projectPath: undefined,
      createdAt: undefined,
      updatedAt: undefined,
    }),
  );
  expect(screen.getByTestId("session-details-model").textContent).toBeTruthy();
  expect(screen.queryByRole("region", { name: "Usage" })).toBeNull();
});

// An ended session has no live context pressure - work time, tokens, and cost
// are all still real (persisted), so the panel opens and shows them.
test("an ended session shows work time, tokens, and cost but no context row", () => {
  openPanel(testModel({ status: { type: "ended" }, contextUsed: 42_000, contextWindow: 100_000 }));
  const usage = screen.getByRole("region", { name: "Usage" });
  expect(usage).toBeTruthy();
  expect(within(usage).queryByTestId("session-details-work-time")).toBeNull();
  expect(screen.queryByTestId("session-details-context")).toBeNull();
  expect(screen.getByTestId("session-details-work-time")).toBeTruthy();
  expect(screen.getByTestId("session-details-tokens")).toBeTruthy();
  expect(screen.getByTestId("session-details-cost")).toBeTruthy();
});

// A hub with one host runs every session in the same place; a host row there
// would repeat one fixed value on every session.
test("no host row on a hub whose only host is its own", () => {
  seedHosts([LOCAL_SOURCE]);
  render(<DetailsPanelBody model={testModel()} now={0} />);
  expect(screen.queryByTestId("session-details-host")).toBeNull();
});

test("a session on a remote host names that host by its manifest label without duplicating an online indicator", () => {
  seedHosts([LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online: true }]);
  render(
    <DetailsPanelBody
      model={testModel({
        ref: "studio:abc",
        status: { type: "active" },
        goal: { objective: "Verify deployment", status: "blocked", iterations: 1 },
      })}
      now={0}
    />,
  );
  expect(screen.getByTestId("session-details-host").textContent).toContain("Studio Mac");
  expect(screen.queryByTestId("session-details-host-state")).toBeNull();
  expect(screen.getByTestId("session-details-goal-status").dataset.state).toBe("blocked");
  expect(screen.getByTestId("session-details-state").querySelector('[data-state="working"]')).toBeTruthy();
});

test("an active goal does not duplicate the session's active status indicator", () => {
  render(
    <DetailsPanelBody
      model={testModel({
        status: { type: "active" },
        goal: { objective: "Ship overview", status: "active", iterations: 1 },
      })}
      now={0}
    />,
  );
  expect(screen.queryByTestId("session-details-goal-status")).toBeNull();
  expect(screen.getByTestId("session-details-state").querySelector('[data-state="working"]')).toBeTruthy();
});

test("goal is inline-editable through goal/set with explicit Save, Clear, Cancel, and error preservation", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient();
  let failNext = false;
  fake.on("goal/set", () => {
    if (failNext) throw new Error("daemon offline");
    return { started: false };
  });
  connectionStore.getState().connect(fake);

  const model = testModel({ goal: null });
  const view = render(
    <>
      <DetailsPanelBody model={model} now={0} />
      <Toast />
    </>,
  );

  await user.click(screen.getByRole("button", { name: /Add a goal/i }));
  const field = screen.getByRole("textbox", { name: /goal/i }) as HTMLTextAreaElement;
  expect(field.value).toBe("");
  await user.click(field);
  const setButton = screen.getByRole("button", { name: "Set goal" });
  expect(setButton.hasAttribute("disabled")).toBe(true);

  await user.type(field, "Ship 6-tab Overview");
  expect(setButton.hasAttribute("disabled")).toBe(false);
  await user.click(setButton);
  expect(fake.calls.filter((call) => call.method === "goal/set").map((call) => call.params)).toEqual([
    { ref: model.ref, objective: "Ship 6-tab Overview" },
  ]);

  // Unchanged active goal keeps Save disabled, Escape cancels without calling goal/set,
  // and Clear sends an empty objective.
  view.rerender(
    <>
      <DetailsPanelBody
        model={testModel({ goal: { objective: "Ship 6-tab Overview", status: "active", iterations: 1 } })}
        now={0}
      />
      <Toast />
    </>,
  );
  const editField = screen.getByRole("textbox", { name: /goal/i }) as HTMLTextAreaElement;
  expect(editField.value).toBe("Ship 6-tab Overview");
  await user.click(editField);
  expect(screen.getByRole("button", { name: "Save" }).hasAttribute("disabled")).toBe(true);
  await user.type(editField, " extra");
  await user.keyboard("{Escape}");
  expect(fake.calls.filter((call) => call.method === "goal/set")).toHaveLength(1);
  expect(editField.value).toBe("Ship 6-tab Overview");

  await user.click(editField);
  await user.click(screen.getByRole("button", { name: "Clear" }));
  expect(fake.calls.filter((call) => call.method === "goal/set").map((call) => call.params)).toEqual([
    { ref: model.ref, objective: "Ship 6-tab Overview" },
    { ref: model.ref, objective: "" },
  ]);

  // A failing goal/set surfaces an error toast and keeps the editor open with the user's draft intact.
  failNext = true;
  await user.click(editField);
  await user.clear(editField);
  await user.type(editField, "Keep my unsaved draft");
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(toastKinds()).toEqual(["error"]));
  expect(screen.getByRole("button", { name: "Save" })).toBeTruthy();
  expect((screen.getByRole("textbox", { name: /goal/i }) as HTMLTextAreaElement).value).toBe("Keep my unsaved draft");
});

test("working directory and session id each carry a click-to-copy control", async () => {
  const user = userEvent.setup();
  render(
    <DetailsPanelBody model={testModel({ cwd: "/Users/jesse/evener", threadId: "033uaztQj6XPP6eF7pS0OW" })} now={0} />,
  );
  expect(screen.getByRole("button", { name: "Copy working directory" })).toBeTruthy();
  await user.click(screen.getByText("Launch settings"));
  expect(screen.getByRole("button", { name: "Copy session ID" })).toBeTruthy();
});

test("a session whose host has dropped reads offline", () => {
  seedHosts([LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online: false }]);
  render(<DetailsPanelBody model={testModel({ ref: "studio:abc" })} now={0} />);
  expect(screen.getByTestId("session-details-host-state").dataset.online).toBe("false");
});

test("every host reads offline while the hub itself is unreachable", () => {
  seedHosts([LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online: true }], false);
  render(<DetailsPanelBody model={testModel({ ref: "studio:abc" })} now={0} />);
  expect(screen.getByTestId("session-details-host-state").dataset.online).toBe("false");
});

test("a local session on a hub with other hosts gets a host row too", () => {
  seedHosts([LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online: true }]);
  render(<DetailsPanelBody model={testModel()} now={0} />);
  expect(screen.getByTestId("session-details-host").textContent).toContain(LOCAL_SOURCE.label);
  expect(screen.queryByTestId("session-details-host-state")).toBeNull();
});

test("a host the manifest does not list is named by its id, with no claim about its connection", () => {
  seedHosts([LOCAL_SOURCE]);
  render(<DetailsPanelBody model={testModel({ ref: "attic:abc" })} now={0} />);
  expect(screen.getByTestId("session-details-host").textContent).toContain("attic");
  expect(screen.queryByTestId("session-details-host-state")).toBeNull();
});

test("the sandbox and network a session was started with sit inside Launch settings", async () => {
  const user = userEvent.setup();
  render(<DetailsPanelBody model={testModel({ access: { sandbox: "workspace-write", network: false } })} now={0} />);
  expect(screen.queryByTestId("session-details-sandbox")).toBeNull();
  await user.click(screen.getByText("Launch settings"));
  const sandbox = screen.getByTestId("session-details-sandbox").textContent;
  const network = screen.getByTestId("session-details-network").textContent;
  cleanup();
  render(<DetailsPanelBody model={testModel({ access: { sandbox: "read-only", network: true } })} now={0} />);
  await user.click(screen.getByText("Launch settings"));
  expect(sandbox).toBeTruthy();
  expect(screen.getByTestId("session-details-sandbox").textContent).not.toBe(sandbox);
  expect(network).toBeTruthy();
  expect(screen.getByTestId("session-details-network").textContent).not.toBe(network);
});

test("the plugins a session loaded are listed by name inside Launch settings", async () => {
  const user = userEvent.setup();
  render(
    <DetailsPanelBody
      model={testModel({ diagnostics: { plugins: [{ name: "superpowers" }, { name: "go" }] } })}
      now={0}
    />,
  );
  await user.click(screen.getByText("Launch settings"));
  const text = screen.getByTestId("session-details-plugins").textContent ?? "";
  expect(text).toContain("superpowers");
  expect(text).toContain("go");
});

test("the tools a session can call are listed by name inside Launch settings", async () => {
  const user = userEvent.setup();
  render(
    <DetailsPanelBody
      model={testModel({
        diagnostics: {
          tools: [
            { name: "read_file", source: "core" },
            { name: "linear__search", source: "mcp:linear" },
          ],
        },
      })}
      now={0}
    />,
  );
  await user.click(screen.getByText("Launch settings"));
  const text = screen.getByTestId("session-details-tools").textContent ?? "";
  expect(text).toContain("read_file");
  expect(text).toContain("linear__search");
});

test("a session whose tool inventory is unknown shows no Tools row beside its other launch settings", async () => {
  const user = userEvent.setup();
  render(
    <DetailsPanelBody
      model={testModel({
        access: { sandbox: "off", network: true },
        diagnostics: { plugins: [{ name: "tools-plugin" }] },
      })}
      now={0}
    />,
  );
  await user.click(screen.getByText("Launch settings"));
  expect(screen.getByTestId("session-details-plugins")).toBeTruthy();
  expect(screen.queryByTestId("session-details-tools")).toBeNull();
});

test("a session that loaded no plugins says so, and one whose inventory is unknown says nothing", async () => {
  const user = userEvent.setup();
  render(<DetailsPanelBody model={testModel({ diagnostics: { plugins: [] } })} now={0} />);
  await user.click(screen.getByText("Launch settings"));
  expect(screen.getByTestId("session-details-plugins").textContent).toBeTruthy();
  cleanup();
  render(<DetailsPanelBody model={testModel({ diagnostics: {} })} now={0} />);
  await user.click(screen.getByText("Launch settings"));
  expect(screen.queryByTestId("session-details-plugins")).toBeNull();
});

test("launch settings keep the session ID even when no access or plugins were reported", async () => {
  const user = userEvent.setup();
  render(<DetailsPanelBody model={testModel()} now={0} />);
  await user.click(screen.getByText("Launch settings"));
  expect(screen.getByTestId("session-details-id")).toBeTruthy();
  expect(screen.queryByTestId("session-details-sandbox")).toBeNull();
  expect(screen.queryByTestId("session-details-plugins")).toBeNull();
  cleanup();
  render(<DetailsPanelBody model={testModel({ access: { sandbox: "off", network: true } })} now={0} />);
  expect(screen.getByText("Launch settings")).toBeTruthy();
});

test.each([3, 0, undefined])("no failed-tool-calls row when the count is %s", (failedToolCalls) => {
  render(<DetailsPanelBody model={testModel({ failedToolCalls })} now={0} />);
  expect(screen.queryByTestId("session-details-failed-tool-calls")).toBeNull();
});
