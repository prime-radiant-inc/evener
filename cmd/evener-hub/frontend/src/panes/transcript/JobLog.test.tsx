// The real pane, threads store and AppwireClient consume literal external
// JSON-RPC frames. The original command/identity assertions are preserved.

import type { AppwireClient } from "@evener/appwire-client";
import { connectJobOutputPeer, type JobOutputPeer } from "@evener/appwire-client/testing/jobOutputPeer";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { StubResizeObserver } from "../../resizeObserverTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../../shell/activitybar/activitySidebarStore";
import { chromeStore, resetChromeStoreForTests } from "../../shell/chromeStore";
import { DockHost } from "../../shell/DockHost";
import { conversationPaneLifetime } from "../../shell/paneLifetime";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { acquireSessionActivity } from "../../stores/sessionActivity";
import { activityClient, activitySummary } from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { emptyStateReasons } from "../../widgets/emptystate/emptyStateTestUtils";
import virtualStyles from "../../widgets/virtuallist/virtuallist.module.css";
import { DesktopOverviewButton } from "../session/chrome/SessionInspectionActions";
import { installJobLogGeometry, jobLogCommandText, jobLogOutputText, jobOutputMetadata } from "./JobLogTestUtils";
import { retainedJobLogReader } from "./jobLogReader";
import Transcript from "./Transcript";

let client: AppwireClient;
let peer: JobOutputPeer;
let restoreGeometry: () => void;

beforeEach(async () => {
  installLocalStorage(new MemoryStorage());
  resetWorkspaceStoreForTests();
  resetThreadsStoreForTests();
  restoreGeometry = installJobLogGeometry();
  ({ client, peer } = await connectJobOutputPeer());
  connectionStore.setState({ state: "ready", client });
});

afterEach(() => {
  cleanup();
  resetActivitySidebarStoreForTests();
  resetWorkspaceStoreForTests();
  client.close();
  resetChromeStoreForTests();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  restoreGeometry();
  vi.useRealTimers();
});

function mountJob(jobRef = "job:job_x", parentRef = "ref_root", paneId = "output-pane") {
  const pane = {
    id: paneId,
    type: "transcript" as const,
    params: { ref: jobRef, parentRef },
    slot: "secondary" as const,
  };
  workspaceStore.setState({ panes: [pane], focusedPaneId: pane.id });
  return render(<Transcript params={pane.params} paneId={pane.id} focused />);
}

function outputText() {
  return jobLogOutputText(screen.getByTestId("joblog-content"));
}

function jobLogGap(kind: "unloaded" | "pruned"): HTMLElement | null {
  return screen.getByTestId("joblog-content").querySelector(`[data-joblog-kind="${kind}"]`);
}

function port() {
  const scroller = screen.getByTestId("joblog-content").querySelector<HTMLElement>(`.${virtualStyles.root}`);
  if (!scroller) throw new Error("JobLog did not mount the real VirtualList scroll port");
  return scroller;
}

function scroll(scroller: HTMLElement, top: number) {
  fireEvent.scroll(scroller, { target: { scrollTop: top } });
}

function textPage(offsetBytes: number, data: string, totalBytes = offsetBytes + data.length, retainedStartBytes = 0) {
  return {
    offsetBytes,
    bytesReturned: new TextEncoder().encode(data).length,
    totalBytes,
    retainedStartBytes,
    encoding: "utf8",
    data,
  };
}

async function respond(data: unknown, metadata: unknown = jobOutputMetadata()) {
  const output = await peer.request("evener/jobs/output");
  const get = await peer.request("evener/jobs/get");
  await act(async () => {
    peer.reply(get, metadata);
    peer.reply(output, data);
  });
}

const EMPTY = { offsetBytes: 0, bytesReturned: 0, totalBytes: 0, retainedStartBytes: 0, encoding: "utf8", data: "" };
const HELLO = {
  offsetBytes: 0,
  bytesReturned: 6,
  totalBytes: 6,
  retainedStartBytes: 0,
  encoding: "utf8",
  data: "hello\n",
};

describe("JobLog", () => {
  test("the stationary desktop toggle restores Jobs for the displayed child's log instead of parent Tasks", async () => {
    const main = { id: "main", type: "session" as const, slot: "main" as const, params: { ref: "local:root" } };
    const log = {
      id: "log",
      type: "transcript" as const,
      slot: "secondary" as const,
      params: { ref: "job:job_x", parentRef: "ref_root" },
    };
    workspaceStore.setState({ panes: [main, log], focusedPaneId: "log" });
    const sidebar = activitySidebarStore.getState();
    sidebar.openFor("local:root", "tasks", undefined, "main");
    workspaceStore.getState().focusPane("log");
    sidebar.openFor("ref_root", "jobs", undefined, "log");
    render(
      <>
        <DesktopOverviewButton sessionRef="local:root" paneId="main" />
        <Transcript params={log.params} paneId={log.id} focused />
      </>,
    );
    await respond(HELLO);
    const toggle = () => screen.getByRole("button", { name: /^(Hide|Show) Overview/i });
    fireEvent.click(toggle());
    expect(activitySidebarStore.getState().open).toBe(false);
    fireEvent.click(toggle());
    expect(activitySidebarStore.getState()).toMatchObject({ ref: "ref_root", tab: "jobs", open: true });
    expect(workspaceStore.getState().focusedPaneId).toBe("log");
  });
  test.each(["round-up", "round-down"])(
    "identifies %s in the log, mobile title and tab even for identical commands",
    async (owner) => {
      const fake = activityClient();
      fake.on("evener/thread/activity/read", ({ ref }) => {
        const summary = activitySummary(ref);
        return { ...summary, context: { ...summary.context, delegateName: owner } };
      });
      fake.on("evener/jobs/output", () => ({ data: HELLO }));
      fake.on("evener/jobs/get", () => ({
        data: jobOutputMetadata({ description: "", command: "make lint", terminal: true }),
      }));
      connectionStore.getState().connect(fake);
      // The owning agent already has an activity reader when opening a job.
      const activity = acquireSessionActivity(fake, "ref_root");
      onTestFinished(activity.release);
      mountJob();
      await screen.findByTestId("joblog-command");
      expect((await screen.findByTestId("pane-title-desktop")).textContent).toBe(`${owner} · Job log`);
      expect(chromeStore.getState().paneTitle).toBe(`${owner} · Job`);
      expect(chromeStore.getState().paneTitles.get("output-pane")).toBe(`${owner} · make lint`);
    },
  );

  test("shows the job's full command above its output", async () => {
    // Keep the running job's one-second poll from racing the DOM assertions.
    vi.useFakeTimers();
    mountJob();
    await respond(
      { offsetBytes: 0, bytesReturned: 3, totalBytes: 3, retainedStartBytes: 0, encoding: "utf8", data: "ok\n" },
      jobOutputMetadata({ command: "go test ./... -run Foo -count=1" }),
    );
    expect(jobLogCommandText(screen.getByTestId("joblog-command"))).toBe("go test ./... -run Foo -count=1");
    expect(screen.getByRole("button", { name: "Copy command" })).toBeTruthy();
    expect(screen.getByTestId("joblog-content").textContent).toContain("ok");
    expect(peer.requests("evener/jobs/output").map((request) => request.params)).toEqual([
      { ref: "ref_root", jobId: "job_x", maxBytes: 65536 },
    ]);
    expect(peer.requests("evener/jobs/get").map((request) => request.params)).toEqual([
      { ref: "ref_root", jobId: "job_x" },
    ]);
  });

  test("names the pane by the job's description", async () => {
    mountJob();
    await respond(HELLO, jobOutputMetadata({ description: "Release monitor", command: "make lint" }));
    expect((await screen.findByRole("heading", { level: 2 })).textContent).toBe("Release monitor");
  });

  test("a whitespace-only description leaves the pane title to the command's first line", async () => {
    mountJob();
    await respond(HELLO, jobOutputMetadata({ description: "   ", command: "make lint\n# second line" }));
    expect((await screen.findByRole("heading", { level: 2 })).textContent).toBe("make lint");
  });

  test("shows a loading status until the job's output arrives", async () => {
    mountJob();
    expect(await screen.findByRole("status", { name: "Loading job output" })).toBeTruthy();
    await respond(HELLO, jobOutputMetadata({ command: "make lint" }));
    expect(screen.queryByRole("status", { name: "Loading job output" })).toBeNull();
  });

  test("shows the command even when the job has written no output yet", async () => {
    mountJob();
    await respond(EMPTY, jobOutputMetadata({ command: "make lint", hasOutput: false }));
    expect(jobLogCommandText(await screen.findByTestId("joblog-command"))).toBe("make lint");
    const log = screen.getByTestId("joblog-content");
    expect(
      Array.from(log.querySelectorAll("[data-joblog-kind]"), (row) => row.getAttribute("data-joblog-kind")),
    ).toEqual(["command", "empty"]);
    expect(screen.getByText("No output yet")).toBeTruthy();
    expect(emptyStateReasons(document.body)).toEqual([]);
  });

  test("renders the log with no command line when the job read is unavailable", async () => {
    mountJob();
    const output = await peer.request("evener/jobs/output");
    const get = await peer.request("evener/jobs/get");
    await act(async () => {
      peer.fail(get, "job not available");
      peer.reply(output, HELLO);
    });
    expect((await screen.findByTestId("joblog-content")).textContent).toContain("hello");
    expect(outputText()).toBe("hello\n");
    expect(screen.queryByTestId("joblog-command")).toBeNull();
  });

  test("shows no command line when the job payload is malformed", async () => {
    mountJob();
    await respond(HELLO, { jobId: "job_x" });
    expect(await screen.findByTestId("joblog-content")).toBeTruthy();
    expect(screen.queryByTestId("joblog-command")).toBeNull();
  });

  test("never shows another job's command while the new job's metadata is in flight", async () => {
    const { rerender } = mountJob();
    await respond(HELLO, jobOutputMetadata({ command: "first command" }));
    expect(jobLogCommandText(await screen.findByTestId("joblog-command"))).toBe("first command");
    act(() =>
      workspaceStore.setState({
        panes: [
          {
            id: "output-pane",
            type: "transcript",
            params: { ref: "job:job_y", parentRef: "ref_root" },
            slot: "secondary",
          },
        ],
      }),
    );
    rerender(<Transcript params={{ ref: "job:job_y", parentRef: "ref_root" }} paneId="output-pane" focused />);
    const secondGet = await peer.request("evener/jobs/get", 1);
    const secondOutput = await peer.request("evener/jobs/output", 1);
    expect(secondGet.params).toEqual({ ref: "ref_root", jobId: "job_y" });
    expect(screen.queryByTestId("joblog-command")).toBeNull();
    await act(async () => {
      peer.reply(secondGet, jobOutputMetadata({ jobId: "job_y", command: "second command" }));
      peer.reply(secondOutput, HELLO);
    });
    expect(jobLogCommandText(await screen.findByTestId("joblog-command"))).toBe("second command");
  });
});

test.each(["unavailable", "unnamed"])(
  "%s metadata preserves job identity while real output reads succeed",
  async (kind) => {
    mountJob();
    const get = await peer.request("evener/jobs/get");
    const output = await peer.request("evener/jobs/output");
    await act(async () => {
      if (kind === "unavailable") peer.fail(get, "metadata unavailable");
      else peer.reply(get, jobOutputMetadata({ description: "", command: "" }));
      peer.reply(output, {
        offsetBytes: 0,
        bytesReturned: 19,
        totalBytes: 19,
        retainedStartBytes: 0,
        encoding: "utf8",
        data: "IDENTIFIABLE_OUTPUT",
      });
    });
    expect((await screen.findByTestId("joblog-content")).textContent).toContain("IDENTIFIABLE_OUTPUT");
    expect(screen.getByRole("heading", { name: "job_x" })).toBeTruthy();
    expect(chromeStore.getState().paneTitles.get("output-pane")).toBe("job_x");
    expect(peer.requests("evener/jobs/get").map((request) => request.params)).toEqual([
      { ref: "ref_root", jobId: "job_x" },
    ]);
  },
);

test("forwards an explicit zero selector rather than reading latest output", async () => {
  const pending = threadsStore.getState().jobOutput("ref_root", "job_x", 0, 1);
  const request = await peer.request("evener/jobs/output");
  peer.reply(request, EMPTY);
  await pending;
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 0, maxBytes: 1 });
});

test("decodes split UTF8 bytes only after contiguous earlier output is joined", async () => {
  mountJob();
  await respond({
    offsetBytes: 2,
    bytesReturned: 3,
    totalBytes: 5,
    retainedStartBytes: 0,
    encoding: "base64",
    data: "mIAK",
  });
  expect(outputText()).toBe("��\n");
  scroll(port(), 0);
  const earlier = await peer.request("evener/jobs/output", 1);
  expect(earlier.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 2, maxBytes: 2 });
  await act(async () =>
    peer.reply(earlier, {
      offsetBytes: 0,
      bytesReturned: 2,
      totalBytes: 5,
      retainedStartBytes: 0,
      encoding: "base64",
      data: "8J8=",
    }),
  );
  expect(outputText()).toBe("😀\n");
});

test("captures the complete glyph after a leading split UTF8 scalar", async () => {
  mountJob();
  const text = new TextEncoder().encode(`MARKER\n${"end\n".repeat(100)}`);
  const bytes = new Uint8Array(text.length + 2);
  bytes.set([0x98, 0x80]);
  bytes.set(text, 2);
  await respond(
    {
      offsetBytes: 2000,
      bytesReturned: bytes.length,
      totalBytes: 2000 + bytes.length,
      retainedStartBytes: 0,
      encoding: "base64",
      data: btoa(String.fromCharCode(...bytes)),
    },
    jobOutputMetadata({ status: "completed", terminal: true }),
  );
  await act(async () => {
    scroll(port(), 0);
    await peer.request("evener/jobs/output", 1);
  });
  const pane = workspaceStore.getState().panes[0];
  if (!pane) throw new Error("job output pane is missing");
  const reader = retainedJobLogReader(conversationPaneLifetime(pane), "ref_root", "job_x");
  expect(reader.getSnapshot().scrollCapture?.byteOffset).toBe(2002);
  expect(outputText()).toContain("��MARKER");
});

test("scrolling to the unloaded prefix automatically fetches adjacent source bytes", async () => {
  mountJob();
  await respond(textPage(100, "TAIL\n"));
  const scroller = port();
  scroll(scroller, 0);
  const history = await peer.request("evener/jobs/output", 1);
  expect(history.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 100, maxBytes: 100 });
  await act(async () => peer.reply(history, textPage(90, "OLDER_ROW\n", 105, 90)));
  expect(screen.getByText("OLDER_ROW")).toBeTruthy();
  expect(screen.getByText("TAIL")).toBeTruthy();
  expect(screen.getByText("OLDER_ROW").closest("[data-source-start]")?.getAttribute("data-source-start")).toBe("90");
});

test("running output follows growth without a Refresh click", async () => {
  vi.useFakeTimers();
  mountJob();
  await respond(HELLO);
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  const growth = await peer.request("evener/jobs/output", 1);
  await act(async () => peer.reply(growth, textPage(0, "hello\nLIVE_GROWTH_MARKER\n")));
  expect(screen.getByText("LIVE_GROWTH_MARKER")).toBeTruthy();
  expect(screen.getByTestId("joblog-content").getAttribute("data-joblog-live-bytes")).toBe("25");
});

test("inactive pane unmount and remount retain loaded older output", async () => {
  const mounted = mountJob();
  await respond(textPage(100, "TAIL\n"));
  scroll(port(), 0);
  const history = await peer.request("evener/jobs/output", 1);
  await act(async () => peer.reply(history, textPage(90, "OLDER_ROW\n", 105, 90)));
  mounted.unmount();
  const pane = workspaceStore.getState().panes[0];
  if (!pane) throw new Error("workspace lost the inactive output pane");
  await act(async () => {
    render(<Transcript params={{ ref: "job:job_x", parentRef: "ref_root" }} paneId={pane.id} focused />);
  });
  expect(screen.getByText("OLDER_ROW")).toBeTruthy();
  expect(screen.getByText("TAIL")).toBeTruthy();
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
});

test("Refresh preserves older source rows while updating the live window", async () => {
  vi.useFakeTimers();
  mountJob();
  await respond(textPage(100, "TAIL\n"));
  scroll(port(), 0);
  const history = await peer.request("evener/jobs/output", 1);
  await act(async () => peer.reply(history, textPage(90, "OLDER_ROW\n", 105, 90)));
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  });
  expect(peer.requests("evener/jobs/output")).toHaveLength(3);
  const refreshed = await peer.request("evener/jobs/output", 2);
  await act(async () => peer.reply(refreshed, textPage(100, "TAIL\nFRESH\n", 111, 90)));
  expect(screen.getByText("OLDER_ROW")).toBeTruthy();
  expect(screen.getByText("FRESH")).toBeTruthy();
});

test("a daemon that ignores beforeBytes preserves the output and surfaces the boundary error", async () => {
  mountJob("job:job_x", "ref_parent");
  const get = await peer.request("evener/jobs/get");
  const output = await peer.request("evener/jobs/output");
  await act(async () => {
    peer.fail(get, "job not available");
    peer.reply(output, textPage(6, "6789", 10));
  });
  expect(outputText()).toBe("6789");
  scroll(port(), 0);
  const earlier = await peer.request("evener/jobs/output", 1);
  await act(async () => peer.reply(earlier, textPage(6, "6789", 10)));
  expect((await screen.findByRole("status")).textContent).not.toBe("");
  expect(outputText()).toBe("6789");
  expect(jobLogGap("unloaded")?.getAttribute("data-source-end")).toBe("6");
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
});

test("source row identities count a malformed byte rather than decoded string characters", async () => {
  mountJob();
  await respond({
    offsetBytes: 0,
    bytesReturned: 6,
    totalBytes: 6,
    retainedStartBytes: 0,
    encoding: "base64",
    data: "/wpST1cK",
  });
  expect(screen.getByText("ROW").closest("[data-source-start]")?.getAttribute("data-source-start")).toBe("2");
});

function largePage(label: string) {
  return Array.from({ length: 1024 }, (_, index) => `${`${label}_${index}`.padEnd(63, " ")}\n`).join("");
}

async function laterPage(mount = true) {
  if (mount) mountJob();
  await respond(textPage(196608, largePage("LIVE"), 262144));
  const scroller = port();
  expect(scroller.scrollTop).toBeGreaterThan(19000);
  await act(async () => scroll(scroller, 0));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  await act(async () =>
    peer.reply(await peer.request("evener/jobs/output", 1), textPage(131072, largePage("MIDDLE"), 262144)),
  );
  await act(async () => scroll(scroller, 0));
  const third = await peer.request("evener/jobs/output", 2);
  expect(third.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 131072, maxBytes: 65536 });
  const bytes = new TextEncoder().encode(largePage("LATER_PAGE_MARKER"));
  bytes[0] = 255;
  await act(async () =>
    peer.reply(third, {
      offsetBytes: 65536,
      bytesReturned: 65536,
      totalBytes: 262144,
      retainedStartBytes: 65536,
      encoding: "base64",
      data: btoa(Array.from(bytes, (byte) => String.fromCharCode(byte)).join("")),
    }),
  );
  await act(async () => scroll(scroller, 44));
  const anchor = scroller.querySelector<HTMLElement>('[data-joblog-kind="output"][data-source-start="65600"]');
  expect(anchor?.textContent).toContain("LATER_PAGE_MARKER_1");
  expect(anchor?.getBoundingClientRect().top).toBe(-4);
  return { scroller, anchor };
}

test("growth preserves the actual later-page visible byte row after three pages and malformed input", async () => {
  vi.useFakeTimers();
  const { scroller, anchor } = await laterPage();
  const before = anchor?.getBoundingClientRect().top ?? Number.NaN;
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  const growth = await peer.request("evener/jobs/output", 3);
  const suffix = "LIVE_GROWTH_MARKER\n";
  const data = largePage("LIVE").slice(suffix.length) + suffix;
  await act(async () => peer.reply(growth, textPage(196608 + suffix.length, data, 262144 + suffix.length, 65536)));
  const after = scroller.querySelector<HTMLElement>('[data-source-start="65600"]');
  expect(after?.textContent).toContain("LATER_PAGE_MARKER_1");
  expect(Math.abs((after?.getBoundingClientRect().top ?? Number.NaN) - before)).toBeLessThanOrEqual(2);
  expect(scroller.querySelector('[data-joblog-kind="unloaded"]')).toBeNull();
});

test("bottom follows append and returning to bottom resumes following after older reading", async () => {
  vi.useFakeTimers();
  mountJob();
  const data = Array.from({ length: 40 }, (_, index) => `ROW_${index}\n`).join("");
  await respond(textPage(0, data));
  const scroller = port();
  expect(scroller.scrollTop).toBe(700);
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  await act(async () => peer.reply(await peer.request("evener/jobs/output", 1), textPage(0, `${data}APPEND\n`)));
  expect(scroller.scrollTop).toBe(720);
  await act(async () => scroll(scroller, 105));
  const anchor = scroller.querySelector<HTMLElement>('[data-source-start="30"]');
  expect(anchor?.textContent).toContain("ROW_5");
  const before = anchor?.getBoundingClientRect().top;
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  await act(async () => peer.reply(await peer.request("evener/jobs/output", 2), textPage(0, `${data}APPEND\nAWAY\n`)));
  expect(scroller.scrollTop).toBe(105);
  expect(scroller.querySelector<HTMLElement>('[data-source-start="30"]')?.getBoundingClientRect().top).toBe(before);
  await act(async () => scroll(scroller, scroller.scrollHeight - scroller.clientHeight));
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  await act(async () =>
    peer.reply(await peer.request("evener/jobs/output", 3), textPage(0, `${data}APPEND\nAWAY\nRETURNED\n`)),
  );
  expect(scroller.scrollTop).toBe(760);
  expect(screen.getByText("RETURNED")).toBeTruthy();
});

async function separatedWindows(following: boolean, ansi = false) {
  mountJob();
  const initial = largePage("OLD_LIVE");
  await respond(textPage(524288, ansi ? `${initial.slice(0, 58)}\x1b[31m${initial.slice(63)}` : initial, 589824));
  const scroller = port();
  await act(async () => scroll(scroller, 0));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  const history = await peer.request("evener/jobs/output", 1);
  await act(async () => peer.reply(history, textPage(458752, largePage("OLDER"), 589824, 458752)));
  await act(async () => scroll(scroller, following ? scroller.scrollHeight - 100 : 100));
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  expect(peer.requests("evener/jobs/output")).toHaveLength(3);
  const latest = await peer.request("evener/jobs/output", 2);
  await act(async () => peer.reply(latest, textPage(1048576, largePage("NEW_LIVE"), 1114112, 458752)));
  expect(screen.getByTestId("joblog-content").getAttribute("data-joblog-older-bytes")).toBe("131072");
  return scroller;
}

test("forward gap paging holds the loaded side through a controls-only page", async () => {
  vi.useFakeTimers();
  const scroller = await separatedWindows(false);
  // The frozen initial page and the older page make 2048 rows before the gap.
  await act(async () => scroll(scroller, 41000));
  expect(peer.requests("evener/jobs/output")).toHaveLength(4);
  const request = await peer.request("evener/jobs/output", 3);
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 655360, maxBytes: 65536 });
  const viewport = scroller.getBoundingClientRect();
  const visibleLive = Array.from(scroller.querySelectorAll<HTMLElement>('[data-joblog-kind="output"]')).filter(
    (element) =>
      Number(element.dataset.sourceStart) >= 1048576 && element.getBoundingClientRect().top < viewport.bottom,
  );
  expect(visibleLive).toHaveLength(0);
  const controls = `\x1b]0;${"x".repeat(65531)}\x07`;
  await act(async () => peer.reply(request, textPage(589824, controls, 1114112, 458752)));
  expect(scroller.querySelector('[data-joblog-kind="unloaded"]')).not.toBeNull();
  const next = await peer.request("evener/jobs/output", 4);
  expect(next.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 720896, maxBytes: 65536 });
  await act(async () => peer.reply(next, textPage(655360, largePage("FORWARD_ADJACENT"), 1114112, 458752)));
  expect(screen.getAllByText(/^FORWARD_ADJACENT_/).length).toBeGreaterThan(0);
});

// #4825: the forward counterpart of the stranded backward wheel. The last
// loaded row before the gap ends 20px below the viewport bottom, so the
// unloaded marker below it is off-screen and the reader has not crossed the
// gap; only the forward geometric boundary can request the next page.
test("a forward wheel stranded before the loaded boundary pages from the hidden marker", async () => {
  vi.useFakeTimers();
  const scroller = await separatedWindows(false);
  expect(peer.requests("evener/jobs/output")).toHaveLength(3);
  // 2048 rows of 20px put the unloaded marker at 40960; this scrollTop leaves
  // the last loaded row's bottom (the marker's top) 20px below the 100px port.
  await act(async () => scroll(scroller, 40840));
  expect(peer.requests("evener/jobs/output")).toHaveLength(4);
  const request = await peer.request("evener/jobs/output", 3);
  expect(request.params).toMatchObject({ ref: "ref_root", jobId: "job_x", maxBytes: 65536 });
  expect(request.params.beforeBytes).toBeGreaterThan(589824);
  // A geometric boundary is already at the edge; demanding it must not move
  // the reader.
  expect(scroller.scrollTop).toBe(40840);
});

test("scrolling during a measured remount keeps the unread gap reachable", async () => {
  vi.useFakeTimers();
  await separatedWindows(false);
  const pane = workspaceStore.getState().panes[0];
  if (!pane) throw new Error("job output pane is missing");
  const reader = retainedJobLogReader(conversationPaneLifetime(pane), "ref_root", "job_x");
  cleanup();
  act(() => reader.capture({ byteOffset: 589760, pixelOffset: 0, following: false }));
  expect(reader.getSnapshot().scrollCapture?.byteOffset).toBe(589760);
  restoreGeometry();
  restoreGeometry = installJobLogGeometry(100, 80);
  render(<Transcript params={{ ref: "job:job_x", parentRef: "ref_root" }} paneId={pane.id} focused />);
  const scroller = port();
  scroll(scroller, scroller.scrollHeight - scroller.clientHeight);
  await act(async () => {});
  const captured = reader.getSnapshot().scrollCapture;
  expect(captured?.following).toBe(false);
  expect(captured?.byteOffset).toBeLessThan(1048576);
  expect(peer.requests("evener/jobs/output")).toHaveLength(4);
  const request = await peer.request("evener/jobs/output", 3);
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 655360, maxBytes: 65536 });
  await act(async () => peer.reply(request, textPage(589824, largePage("FORWARD"), 1114112, 458752)));
  await act(async () => scroll(scroller, scroller.scrollHeight - scroller.clientHeight));
  expect(peer.requests("evener/jobs/output")).toHaveLength(5);
  const next = await peer.request("evener/jobs/output", 4);
  expect(next.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 720896, maxBytes: 65536 });
});

test("backward gap paging requests the live-adjacent bytes and keeps its independent ANSI range", async () => {
  vi.useFakeTimers();
  const scroller = await separatedWindows(true, true);
  expect(scroller.querySelector('[data-ansi-fg="red"]')).toBeNull();
  await act(async () => scroll(scroller, 41000));
  expect(peer.requests("evener/jobs/output")).toHaveLength(4);
  const request = await peer.request("evener/jobs/output", 3);
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 1048576, maxBytes: 65536 });
  await act(async () => peer.reply(request, textPage(983040, `\x1b]0;${"x".repeat(65531)}\x07`, 1114112, 458752)));
  expect(scroller.querySelector('[data-joblog-kind="unloaded"]')).not.toBeNull();
  expect(peer.requests("evener/jobs/output")).toHaveLength(5);
  const next = await peer.request("evener/jobs/output", 4);
  expect(next.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 983040, maxBytes: 65536 });
  await act(async () => peer.reply(next, textPage(917504, largePage("BACKWARD_ADJACENT"), 1114112, 458752)));
  expect(screen.getAllByText(/^BACKWARD_ADJACENT_/).length).toBeGreaterThan(0);
  expect(scroller.querySelector('[data-ansi-fg="red"]')).toBeNull();
  const pruned = scroller.querySelector('[data-joblog-kind="pruned"]');
  expect(pruned?.getAttribute("data-source-start")).toBe("0");
  expect(pruned?.getAttribute("data-source-end")).toBe("458752");
  const unloaded = scroller.querySelector('[data-joblog-kind="unloaded"]');
  expect(unloaded?.getAttribute("data-source-start")).toBe("458752");
  expect(unloaded?.getAttribute("data-source-end")).toBe("917504");
});

// #4770: a backward wheel can reach the loaded window's start and still issue
// no history read. TanStack Virtual measures the rows the wheel scrolled past
// and applies their height corrections to scrollTop, replacing the wheel's
// target, so the "Output not loaded" marker ends up just above the viewport.
// Demand inspection must page from the geometric boundary instead: the first
// loaded row is fully above the viewport top.
test("a backward wheel stranded past the loaded boundary pages from the hidden marker", async () => {
  mountJob();
  const data = Array.from({ length: 20 }, (_, index) => `L${String(index).padStart(2, "0")}\n`).join("");
  // Live rows start at 100, so the single unloaded marker covers bytes 0-100.
  await respond(textPage(100, data, 180, 0));
  const scroller = port();
  expect(peer.requests("evener/jobs/output")).toHaveLength(1);
  // One backward wheel from the tail leaves the wheel's target past the first
  // loaded row: its bottom is 20px above the viewport top and the marker is
  // 40px above, so only the geometric boundary can find the gap.
  await act(async () => scroll(scroller, 60));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  const request = await peer.request("evener/jobs/output", 1);
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 100, maxBytes: 100 });
});

test("a geometric boundary demand leaves the viewport where the reader put it", async () => {
  mountJob();
  const data = Array.from({ length: 20 }, (_, index) => `L${String(index).padStart(2, "0")}\n`).join("");
  await respond(textPage(100, data, 180, 0));
  const scroller = port();
  expect(peer.requests("evener/jobs/output")).toHaveLength(1);
  // The boundary row ends 90px above the viewport top: inside the one-viewport
  // allowance, but far enough that scrolling to the gap would jump the reader
  // most of a screen.
  await act(async () => scroll(scroller, 130));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  expect(scroller.scrollTop).toBe(130);
  const first = scroller.querySelector<HTMLElement>('[data-joblog-kind="output"][data-source-start="120"]');
  expect(first?.getBoundingClientRect().top).toBe(-10);
});

test("a fast backward jump pages from the boundary row before it renders", async () => {
  // A viewport taller than the overscan band is what lets the boundary row sit
  // fully above the viewport yet outside the rendered window.
  restoreGeometry();
  restoreGeometry = installJobLogGeometry(500, 20);
  mountJob();
  const data = Array.from({ length: 100 }, (_, index) => `L${String(index).padStart(2, "0")}\n`).join("");
  await respond(textPage(100, data, 500, 0));
  const scroller = port();
  expect(peer.requests("evener/jobs/output")).toHaveLength(1);
  expect(scroller.querySelector('[data-source-start="100"]')).toBeNull();
  // The boundary row (index 1) ends 200px above the viewport top, well outside
  // the six-row overscan, so the rendered window does not contain it when the
  // scroll event inspects. The demand's own scroll to the gap then mounts it.
  await act(async () => scroll(scroller, 240));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  const request = await peer.request("evener/jobs/output", 1);
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 100, maxBytes: 100 });
});

test("measures the boundary row in the viewport's client space when the scroller is offset", async () => {
  // The scroll port starts 150px down the window. A boundary row 80px above the
  // viewport top must still be within the one-viewport boundary allowance.
  restoreGeometry();
  restoreGeometry = installJobLogGeometry(100, 20, 150);
  mountJob();
  const data = Array.from({ length: 20 }, (_, index) => `L${String(index).padStart(2, "0")}\n`).join("");
  await respond(textPage(100, data, 180, 0));
  const scroller = port();
  expect(peer.requests("evener/jobs/output")).toHaveLength(1);
  await act(async () => scroll(scroller, 120));
  await act(async () => scroll(scroller, 90));
  expect(peer.requests("evener/jobs/output")).toHaveLength(2);
  const request = await peer.request("evener/jobs/output", 1);
  expect(request.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 100, maxBytes: 100 });
});

test("a real inactive DockHost tab remounts the later-page byte row at the same pixel", async () => {
  vi.stubGlobal("ResizeObserver", StubResizeObserver);
  await import("../welcome");
  await import("./index");
  workspaceStore.getState().openPane("welcome", {});
  const first = workspaceStore
    .getState()
    .openPane("transcript", { ref: "job:job_x", parentRef: "ref_root" }, { slot: "secondary" });
  await act(async () => {
    render(<DockHost />);
  });
  const { anchor } = await laterPage(false);
  const before = anchor?.getBoundingClientRect().top ?? Number.NaN;
  const count = peer.requests("evener/jobs/output").length;
  await act(async () =>
    workspaceStore
      .getState()
      .openPane("transcript", { ref: "job:job_y", parentRef: "ref_root" }, { slot: "secondary" }),
  );
  expect(screen.queryByText("LATER_PAGE_MARKER_1")).toBeNull();
  const second = await peer.request("evener/jobs/output", count);
  expect(second.params).toEqual({ ref: "ref_root", jobId: "job_y", maxBytes: 65536 });
  await act(async () => workspaceStore.getState().focusPane(first));
  const restored = port().querySelector<HTMLElement>('[data-source-start="65600"]');
  expect(restored?.textContent).toContain("LATER_PAGE_MARKER_1");
  expect(Math.abs((restored?.getBoundingClientRect().top ?? Number.NaN) - before)).toBeLessThanOrEqual(2);
  expect(workspaceStore.getState().focusedPaneId).toBe(first);
  expect(screen.getByRole("heading", { name: "shell job" })).toBeTruthy();
  expect(chromeStore.getState().paneTitles.get(first)).toBe("shell job");
});

test("reconnect preserves the later-page row and resumes owner-scoped reads", async () => {
  const { scroller, anchor } = await laterPage();
  const before = anchor?.getBoundingClientRect().top ?? Number.NaN;
  await act(async () => connectionStore.setState({ state: "reconnecting", client: null }));
  expect(scroller.querySelector('[data-source-start="65600"]')?.textContent).toContain("LATER_PAGE_MARKER_1");
  client.close();
  ({ client, peer } = await connectJobOutputPeer());
  await act(async () => connectionStore.setState({ state: "ready", client }));
  const output = await peer.request("evener/jobs/output");
  const metadata = await peer.request("evener/jobs/get");
  expect(output.params).toEqual({ ref: "ref_root", jobId: "job_x", maxBytes: 65536 });
  await act(async () => {
    peer.reply(metadata, jobOutputMetadata());
    peer.reply(output, textPage(196608, largePage("RECONNECTED_LIVE"), 262144, 65536));
  });
  const restored = scroller.querySelector<HTMLElement>('[data-source-start="65600"]');
  expect(restored?.textContent).toContain("LATER_PAGE_MARKER_1");
  expect(Math.abs((restored?.getBoundingClientRect().top ?? Number.NaN) - before)).toBeLessThanOrEqual(2);
});

test("partial-line replacement restores a captured byte rather than its vanished row key", async () => {
  mountJob();
  const data = Array.from({ length: 40 }, (_, index) => `ROW_${index}\n`).join("");
  await respond(textPage(100, data));
  const scroller = port();
  await act(async () => scroll(scroller, 25));
  const before = scroller.querySelector<HTMLElement>('[data-source-start="100"]');
  expect(before?.textContent).toContain("ROW_0");
  const pixel = before?.getBoundingClientRect().top ?? Number.NaN;
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  const next = await peer.request("evener/jobs/output", 1);
  // A previously unknown prefix has no newline before ROW_0. Its first row's
  // immutable byte start changes, while its captured byte stays readable.
  await act(async () => peer.reply(next, textPage(95, `PART_${data}`, 370, 95)));
  expect(scroller.querySelector('[data-source-start="100"]')).toBeNull();
  const after = scroller.querySelector<HTMLElement>('[data-source-start="95"]');
  expect(after?.textContent).toContain("PART_ROW_0");
  expect(Math.abs((after?.getBoundingClientRect().top ?? Number.NaN) - pixel)).toBeLessThanOrEqual(2);
});

test("forward history trim preserves a visible byte row when controls evict the old prefix", async () => {
  vi.useFakeTimers();
  mountJob();
  await respond(textPage(1048576, largePage("INITIAL"), 1114112, 589824));
  const scroller = port();
  for (let page = 0; page < 7; page++) {
    await act(async () => scroll(scroller, 20));
    expect(peer.requests("evener/jobs/output")).toHaveLength(page + 2);
    const earlier = await peer.request("evener/jobs/output", page + 1);
    await act(async () =>
      peer.reply(earlier, textPage(983040 - page * 65536, largePage(`HISTORY_${page}`), 1114112, 589824)),
    );
  }
  await act(async () => scroll(scroller, 100));
  await act(async () => vi.advanceTimersByTimeAsync(1000));
  await act(async () =>
    peer.reply(await peer.request("evener/jobs/output", 8), textPage(1966080, largePage("LIVE"), 2031616, 589824)),
  );
  await act(async () => scroll(scroller, 163860));
  const forward = await peer.request("evener/jobs/output", 9);
  expect(forward.params).toEqual({ ref: "ref_root", jobId: "job_x", beforeBytes: 1179648, maxBytes: 65536 });
  const anchor = scroller.querySelector<HTMLElement>('[data-source-start="1113856"]');
  expect(anchor?.textContent).toContain("INITIAL_1020");
  const before = anchor?.getBoundingClientRect().top ?? Number.NaN;
  await act(async () => peer.reply(forward, textPage(1114112, `\x1b]0;${"x".repeat(65531)}\x07`, 2031616, 589824)));
  const after = scroller.querySelector<HTMLElement>('[data-source-start="1113856"]');
  expect(after?.textContent).toContain("INITIAL_1020");
  expect(Math.abs((after?.getBoundingClientRect().top ?? Number.NaN) - before)).toBeLessThanOrEqual(2);
  expect(screen.getByTestId("joblog-content").getAttribute("data-joblog-older-bytes")).toBe("524288");
});

test("document visibility preserves later-page capture and pauses new output requests", async () => {
  vi.useFakeTimers();
  const { scroller, anchor } = await laterPage();
  const before = anchor?.getBoundingClientRect().top ?? Number.NaN;
  const visibility = vi.spyOn(document, "visibilityState", "get");
  visibility.mockReturnValue("hidden");
  await act(async () => document.dispatchEvent(new Event("visibilitychange")));
  await act(async () => vi.advanceTimersByTimeAsync(5000));
  expect(peer.requests("evener/jobs/output")).toHaveLength(3);
  visibility.mockReturnValue("visible");
  await act(async () => document.dispatchEvent(new Event("visibilitychange")));
  const output = await peer.request("evener/jobs/output", 3);
  await act(async () => peer.reply(output, textPage(196608, largePage("RESUMED"), 262144, 65536)));
  const after = scroller.querySelector<HTMLElement>('[data-source-start="65600"]');
  expect(after?.textContent).toContain("LATER_PAGE_MARKER_1");
  expect(Math.abs((after?.getBoundingClientRect().top ?? Number.NaN) - before)).toBeLessThanOrEqual(2);
});

test("failed terminal output keeps its true status, full command and exit code", async () => {
  mountJob();
  await respond(
    textPage(0, "FAILURE_OUTPUT\n"),
    jobOutputMetadata({
      status: "failed",
      terminal: true,
      exitCode: 2,
      command: "go test ./... -run Failure -count=1",
    }),
  );
  expect(screen.getByTestId("joblog-status").textContent).toBe("failed · exit 2");
  expect(jobLogCommandText(screen.getByTestId("joblog-command"))).toBe("go test ./... -run Failure -count=1");
  expect(screen.getByText("FAILURE_OUTPUT")).toBeTruthy();
});

// --- the pane as one window onto the log ------------------------------

test("the command is the log's scroll-away preamble inside the output's scroll surface", async () => {
  mountJob();
  await respond(HELLO, jobOutputMetadata({ command: "go test ./..." }));
  const content = screen.getByTestId("joblog-content");
  const command = screen.getByTestId("joblog-command");
  // One scroll surface: the command rides the output's own scroller, ahead
  // of the output rows in reading order.
  expect(content.contains(command)).toBe(true);
  const firstOutput = content.querySelector("[data-joblog-kind=output]");
  expect(firstOutput).not.toBeNull();
  expect((command.compareDocumentPosition(firstOutput as Node) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0).toBe(true);
  // The command's own block renders unclipped: no max-height rule rides the
  // preamble (the stylesheet-loaded browser suites own the scrollbar check;
  // jsdom's computed styles stay empty).
  expect(command.querySelector("pre")).not.toBeNull();
  expect(screen.getByRole("button", { name: "Copy command" }).parentElement).toBe(command);
  expect(jobLogCommandText(content)).toContain("go test");
});

test("a description that repeats the command is not the pane's intent band", async () => {
  mountJob();
  const repeated = "make lint\n# second line";
  await respond(HELLO, jobOutputMetadata({ command: repeated, description: repeated }));
  // The command preamble row owns the full text; no band restates it above.
  expect(screen.queryByTestId("joblog-intent")).toBeNull();
  expect(jobLogCommandText(screen.getByTestId("joblog-command"))).toContain("make lint");
  expect((await screen.findByRole("heading", { level: 2 })).textContent).toBe("make lint");
});

test("the pane body carries the full intent above the log", async () => {
  mountJob();
  await respond(
    HELLO,
    jobOutputMetadata({ description: "Containerized TB 4.1 targeted n≥5 paired AB/BA on galaxy's-edge" }),
  );
  const band = screen.getByTestId("joblog-intent");
  expect(band.textContent).toBe("Containerized TB 4.1 targeted n≥5 paired AB/BA on galaxy's-edge");
  // The intent is the body's top band, outside the log's scroll surface.
  expect(screen.getByTestId("joblog-content").contains(band)).toBe(false);
});

test("the metadata line carries refresh, copy job id, and jump to latest", async () => {
  mountJob();
  await respond(textPage(0, "line\n".repeat(8)));
  expect(screen.getByRole("button", { name: /refresh/i })).toBeTruthy();
  expect(screen.getByRole("button", { name: /copy job id/i }).textContent).toBe("Copy job ID");
  const scroller = port();
  await act(async () => scroll(scroller, 0));
  expect(scroller.scrollTop).toBe(0);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: /jump to latest/i })));
  expect(scroller.scrollTop).toBeGreaterThan(0);
});

test.each([
  { status: "command_exited_nonzero", reason: "exit_nonzero", exitCode: 7, label: "Command failed" },
  { status: "completed", reason: "exit_zero", exitCode: 0, label: "completed" },
])("a job log identifies its result: $status", async ({ status, reason, exitCode, label }) => {
  mountJob("job:job_x", "ref_parent");
  await respond(
    textPage(0, "finished\n"),
    jobOutputMetadata({
      jobId: "job_x",
      ownerSessionId: "sess_ref_parent",
      ownerRef: "ref_parent",
      type: "shell",
      status,
      reason,
      exitCode,
      terminal: true,
      background: true,
      hasOutput: true,
      description: "Verify the release package",
      command: "make verify-release",
      startedAt: "2026-08-05T15:00:00Z",
      outputBytes: 9,
    }),
  );

  expect(await screen.findByRole("heading", { name: "Verify the release package" })).toBeTruthy();
  const result = screen.getByTestId("joblog-status");
  expect(result.textContent).toContain(label);
  // The shared strip states a failing exit; a clean run keeps its outcome word
  // without a zero-exit marker.
  expect(result.textContent).toContain(exitCode !== 0 ? `exit ${exitCode}` : label);
  expect(jobLogCommandText(screen.getByTestId("joblog-command"))).toBe("make verify-release");
  expect(await screen.findByText("finished")).toBeTruthy();
});

test("a job log does not borrow metadata from another owner's equal job id", async () => {
  const metadata = (ownerRef: string, description: string) => ({
    jobId: "shared-id",
    ownerSessionId: ownerRef,
    ownerRef,
    type: "shell",
    status: "completed",
    terminal: true,
    background: true,
    hasOutput: false,
    description,
    command: `echo ${ownerRef}`,
    startedAt: "2026-08-05T15:00:00Z",
    outputBytes: 0,
    exitCode: 0,
  });
  const view = (ownerRef: string) => (
    <Transcript params={{ ref: "job:shared-id", parentRef: ownerRef }} paneId="output-pane" focused />
  );
  const { rerender } = mountJob("job:shared-id", "first-owner");
  const firstGet = await peer.request("evener/jobs/get");
  const firstOutput = await peer.request("evener/jobs/output");
  expect(peer.requests("evener/jobs/get").map((request) => request.params)).toEqual([
    { ref: "first-owner", jobId: "shared-id" },
  ]);
  await act(async () => {
    peer.reply(firstGet, metadata("first-owner", "First owner's job"));
    peer.reply(firstOutput, EMPTY);
  });
  const firstOwnerDrain = await peer.request("evener/jobs/output", 1);
  expect(firstOwnerDrain.params).toEqual({ ref: "first-owner", jobId: "shared-id", maxBytes: 65536 });
  await act(async () => peer.reply(firstOwnerDrain, EMPTY));
  expect(jobLogCommandText(await screen.findByTestId("joblog-command"))).toBe("echo first-owner");

  await act(async () => rerender(view("second-owner")));
  const secondGet = await peer.request("evener/jobs/get", 1);
  const secondOwnerOutput = await peer.request("evener/jobs/output", 2);
  expect(peer.requests("evener/jobs/get").map((request) => request.params)).toEqual([
    { ref: "first-owner", jobId: "shared-id" },
    { ref: "second-owner", jobId: "shared-id" },
  ]);
  expect(secondOwnerOutput.params).toEqual({ ref: "second-owner", jobId: "shared-id", maxBytes: 65536 });
  await act(async () => peer.reply(secondOwnerOutput, EMPTY));
  expect(screen.queryByTestId("joblog-command")).toBeNull();
  expect(screen.queryByTestId("joblog-status")).toBeNull();
  expect(screen.queryByRole("heading", { name: "First owner's job" })).toBeNull();
  await act(async () => peer.reply(secondGet, metadata("second-owner", "Second owner's job")));
  const secondOwnerDrain = await peer.request("evener/jobs/output", 3);
  expect(secondOwnerDrain.params).toEqual({ ref: "second-owner", jobId: "shared-id", maxBytes: 65536 });
  await act(async () => peer.reply(secondOwnerDrain, EMPTY));
  expect(await screen.findByRole("heading", { name: "Second owner's job" })).toBeTruthy();
  expect(jobLogCommandText(screen.getByTestId("joblog-command"))).toBe("echo second-owner");
  expect(peer.requests("evener/jobs/output").map((request) => request.params)).toEqual([
    { ref: "first-owner", jobId: "shared-id", maxBytes: 65536 },
    { ref: "first-owner", jobId: "shared-id", maxBytes: 65536 },
    { ref: "second-owner", jobId: "shared-id", maxBytes: 65536 },
    { ref: "second-owner", jobId: "shared-id", maxBytes: 65536 },
  ]);
});

test("job output renders ANSI SGR sequences as styled runs, not literal escape text", async () => {
  mountJob("job:job_x", "ref_parent");
  const get = await peer.request("evener/jobs/get");
  const output = await peer.request("evener/jobs/output");
  await act(async () => {
    peer.fail(get, "job not available");
    peer.reply(output, textPage(0, "plain \u001b[32m283 passed\u001b[39m done"));
  });
  expect(screen.getByText("283 passed").closest('[data-ansi-fg="green"]')).toBeTruthy();
  // The escape sequences themselves are consumed, never shown as text.
  expect(screen.getByTestId("joblog-content").textContent).toBe("plain 283 passed done");
});

test("a truncated job log identifies the shown source bytes and true pruned prefix", async () => {
  mountJob("job:job_x", "ref_parent");
  const get = await peer.request("evener/jobs/get");
  const output = await peer.request("evener/jobs/output");
  await act(async () => {
    peer.fail(get, "job not available");
    peer.reply(output, textPage(4464, `${" ".repeat(65528)}tail end`, 70000, 4464));
  });
  expect(screen.getByText("tail end")).toBeTruthy();
  expect(screen.getByTestId("joblog-partial")).toBeTruthy();
  expect(screen.getByTestId("joblog-content").getAttribute("data-joblog-source-bytes")).toBe("65536");
  const pruned = jobLogGap("pruned");
  expect(pruned?.getAttribute("data-source-start")).toBe("0");
  expect(pruned?.getAttribute("data-source-end")).toBe("4464");
  expect(jobLogGap("unloaded")).toBeNull();
  // The page starts at the storage floor, so earlier bytes are no longer
  // retained and there is no earlier-page affordance.
  expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
});

test("scroll pages backwards through the job log until the head", async () => {
  mountJob("job:job_x", "ref_parent");
  const get = await peer.request("evener/jobs/get");
  const output = await peer.request("evener/jobs/output");
  await act(async () => {
    peer.fail(get, "job not available");
    peer.reply(output, textPage(6, "6789", 10));
  });
  expect(outputText()).toBe("6789");

  scroll(port(), 0);
  const first = await peer.request("evener/jobs/output", 1);
  await act(async () => peer.reply(first, textPage(2, "2345", 10)));
  expect(outputText()).toBe("23456789");
  expect(screen.getByTestId("joblog-partial")).toBeTruthy();
  expect(screen.getByTestId("joblog-content").getAttribute("data-joblog-source-bytes")).toBe("8");
  expect(jobLogGap("unloaded")?.getAttribute("data-source-end")).toBe("2");

  scroll(port(), 0);
  const second = await peer.request("evener/jobs/output", 2);
  await act(async () => peer.reply(second, textPage(0, "01", 10)));
  expect(outputText()).toBe("0123456789");
  // The whole log is on screen, with no missing interval.
  expect(screen.queryByRole("button", { name: /load earlier/i })).toBeNull();
  expect(jobLogGap("unloaded")).toBeNull();
  expect(jobLogGap("pruned")).toBeNull();
  expect(screen.queryByTestId("joblog-partial")).toBeNull();
  expect(screen.getByTestId("joblog-content").getAttribute("data-joblog-source-bytes")).toBe("10");

  const calls = peer.requests("evener/jobs/output");
  expect(calls.map((call) => (call.params as { beforeBytes?: number }).beforeBytes)).toEqual([undefined, 6, 2]);
});

test("a failed job-output read surfaces the error, not a spinner forever", async () => {
  mountJob("job:job_x", "ref_parent");
  const get = await peer.request("evener/jobs/get");
  const output = await peer.request("evener/jobs/output");
  await act(async () => {
    peer.fail(get, "job not available");
    peer.fail(output, "job not found: job_x");
  });
  expect(await screen.findByText(/job not found: job_x/i)).toBeTruthy();
});
