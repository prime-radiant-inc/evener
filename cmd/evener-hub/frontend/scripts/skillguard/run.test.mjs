// Pins the skillguard driver's rail readiness predicate. The wait that gates
// the "two live sessions in the rail" assertion evaluates railRowsExpr's
// expression in the page; when that expression returned an always-truthy
// { rows: [...] } the wait could never wait, so the following >= 2 assertion
// raced the rail (observed: "found 0" while the failure dump held 2 rows).
//
// These cases evaluate the REAL expression string in jsdom, so the
// not-ready (null) / ready (rows) contract is pinned without a browser.

import { EventEmitter } from "node:events";
import { rmSync } from "node:fs";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";

import {
  CHROME_ANNOUNCEMENT_DEADLINE_MS,
  CHROME_SOCKET_PATH_LIMIT,
  chromeSingletonSocketPath,
} from "../browserGuardProcess.mjs";
import { Driver, skillGuardChromeProfileDir } from "./run.mjs";

const driver = new Driver({ url: "http://127.0.0.1/", artifactDir: "", controlPath: "", milestonePath: "" });

// Evaluate the driver's own expression the way waitPage does: in a page scope
// where `document` resolves. jsdom supplies that global.
function evaluateExpr(expr) {
  return new Function(`return (${expr});`)();
}

// A fresh driver with no browser; tests assign `page` or stub the methods they
// exercise.
function newDriver() {
  return new Driver({ url: "http://127.0.0.1/", artifactDir: "", controlPath: "", milestonePath: "" });
}

// A fake CDP page: Runtime.evaluate runs the driver's own expression in jsdom
// and returns the envelope `evaluate` unwraps.
function fakePage() {
  return {
    send: async (method, params) => {
      if (method !== "Runtime.evaluate") throw new Error(`unexpected CDP method ${method}`);
      return { result: { result: { value: evaluateExpr(params.expression) } } };
    },
  };
}

function renderRail(refs) {
  document.body.innerHTML = refs.map((ref) => `<div data-session-ref="${ref}">row ${ref}</div>`).join("");
}

beforeEach(() => {
  document.body.innerHTML = "";
  Reflect.deleteProperty(document, "elementFromPoint");
});

describe("railRowsExpr readiness predicate", () => {
  test("reports not ready (null) while the rail is empty", () => {
    expect(evaluateExpr(driver.railRowsExpr({ atLeast: 2 }))).toBeNull();
  });

  test("reports not ready (null) with only one row", () => {
    renderRail(["a"]);
    expect(evaluateExpr(driver.railRowsExpr({ atLeast: 2 }))).toBeNull();
  });

  test("returns the rows once at least two are present", () => {
    renderRail(["a", "b", "c"]);
    const ready = evaluateExpr(driver.railRowsExpr({ atLeast: 2 }));
    expect(ready).not.toBeNull();
    expect(ready.rows.map((row) => row.ref)).toEqual(["a", "b", "c"]);
  });

  test("keeps the always-truthy { rows } shape when no minimum is given", () => {
    expect(evaluateExpr(driver.railRowsExpr())).toEqual({ rows: [] });
  });
});

// settleExpression is the one consecutive-reads barrier: settleComposer's editor
// state and cascadeguard's scroll geometry both delegate to it (#3686). These
// cases drive the REAL expression through a fake CDP send, so the two-equal-read
// contract, the null break, and the per-settle key scoping are pinned without a
// browser.
describe("settleExpression holds two consecutive equal readings", () => {
  // The expressions consume the scripted window.__samples on each poll.
  const script = (samples) => {
    window.__samples = [...samples];
  };

  afterEach(() => {
    Reflect.deleteProperty(window, "__samples");
    Reflect.deleteProperty(window, "__driverSettleSamples");
  });

  test("returns the value two non-null polls agree on", async () => {
    script([{ text: "a" }, { text: "a" }]);
    const d = newDriver();
    d.page = fakePage();
    await expect(d.settleExpression("window.__samples.shift()", { timeoutMs: 2000, label: "sample" })).resolves.toEqual(
      {
        text: "a",
      },
    );
    expect(window.__samples).toHaveLength(0);
  });

  test("a null poll between equal readings breaks the run", async () => {
    script([{ text: "b" }, null, { text: "b" }, { text: "b" }]);
    const d = newDriver();
    d.page = fakePage();
    await expect(d.settleExpression("window.__samples.shift()", { timeoutMs: 3000, label: "sample" })).resolves.toEqual(
      {
        text: "b",
      },
    );
    expect(window.__samples).toHaveLength(0);
  });

  test("a second settle cannot reuse the first settle's sample", async () => {
    script([{ text: "c" }, { text: "c" }, { text: "c" }, { text: "c" }]);
    const d = newDriver();
    d.page = fakePage();
    await d.settleExpression("window.__samples.shift()", { timeoutMs: 2000, label: "sample" });
    await d.settleExpression("window.__samples.shift()", { timeoutMs: 2000, label: "sample" });
    // Each settle consumed two readings; an unscoped stamp would let the second
    // settle confirm off the first, leaving one sample unread.
    expect(window.__samples).toHaveLength(0);
  });

  test("false is a reading, not 'not ready'", async () => {
    script([false, false]);
    const d = newDriver();
    d.page = fakePage();
    await expect(d.settleExpression("window.__samples.shift()", { timeoutMs: 2000, label: "sample" })).resolves.toBe(
      false,
    );
  });

  test("rejects when the reading never repeats", async () => {
    script(Array.from({ length: 40 }, (_, index) => ({ n: index })));
    const d = newDriver();
    d.page = fakePage();
    await expect(
      d.settleExpression("window.__samples.shift()", { timeoutMs: 300, label: "changing sample" }),
    ).rejects.toBeInstanceOf(Error);
  });
});

// composerState used to return null whenever a call site raced the mount, and
// the next `.text` crashed with a TypeError under load (#3686). The read owns
// its mount wait now, so it cannot hand a caller null.
describe("composerState waits for the composer to mount", () => {
  test("resolves with the state once the composer and its pane appear", async () => {
    document.body.innerHTML = `<div data-pane-scaffold="session:ref_a"></div>`;
    const d = newDriver();
    d.page = fakePage();
    const pending = d.composerState("ref_a", { timeoutMs: 2000 });
    setTimeout(() => {
      document.body.innerHTML = `<div><div data-pane-scaffold="session:ref_a"></div><div data-composer="ref_a"><div contenteditable="true" role="textbox" aria-label="Message">hello</div></div></div>`;
    }, 60);
    await expect(pending).resolves.toMatchObject({ text: "hello" });
  });

  test("the mount wait is not recorded as a reaction that widens later waits", async () => {
    document.body.innerHTML = `<div data-pane-scaffold="session:ref_a"></div>`;
    const d = newDriver();
    d.page = fakePage();
    const pending = d.composerState("ref_a", { timeoutMs: 2000 });
    setTimeout(() => {
      document.body.innerHTML = `<div><div data-pane-scaffold="session:ref_a"></div><div data-composer="ref_a"><div contenteditable="true" role="textbox" aria-label="Message">hello</div></div></div>`;
    }, 60);
    await expect(pending).resolves.toMatchObject({ text: "hello" });
    expect(d.reactions.slowestMs).toBe(0);
  });
});

// openSession presses a rail row in the same page turn it finds and measures
// it. A press measured in one turn and sent in the next landed on the
// neighbouring session's row once the rail shifted, and the target's composer
// never mounted (#3874).
describe("pressRailRowExpr finds, hit-tests and presses in one turn", () => {
  // jsdom has no hit test, so each case stubs elementFromPoint on the
  // document; dropping that own property leaves later tests without one again.
  afterEach(() => {
    Reflect.deleteProperty(document, "elementFromPoint");
  });

  function renderRows() {
    document.body.innerHTML = `<button data-session-ref="target">status chip</button><nav data-sidebar-rail>${[
      "other",
      "target",
    ]
      .map((ref) => `<span data-session-ref="${ref}"><span class="text"><b>${ref}</b></span><span>now</span></span>`)
      .join("")}</nav>`;
    const clicks = [];
    for (const text of document.querySelectorAll(".text")) {
      text.addEventListener("click", () => clicks.push(text.textContent));
      text.scrollIntoView = () => {};
    }
    // A pressed control needs real area: the shared uncoveredCenter refuses a
    // zero-area element, whose center belongs to whatever holds that pixel.
    for (const el of document.querySelectorAll("*"))
      el.getBoundingClientRect = () => ({ x: 0, y: 0, width: 10, height: 10 });
    return clicks;
  }

  test("presses the target row's text when it is topmost at its center", () => {
    const clicks = renderRows();
    document.elementFromPoint = () => document.querySelector('[data-session-ref="target"] .text');
    expect(evaluateExpr(driver.pressRailRowExpr("target"))).toBe(true);
    expect(clicks).toEqual(["target"]);
  });

  test("presses the row when its center hits a child of the text, as in a browser", () => {
    const clicks = renderRows();
    document.elementFromPoint = () => document.querySelector('[data-session-ref="target"] .text b');
    expect(evaluateExpr(driver.pressRailRowExpr("target"))).toBe(true);
    expect(clicks).toEqual(["target"]);
  });

  test("presses nothing and reports not ready while another row is at its center", () => {
    const clicks = renderRows();
    document.elementFromPoint = () => document.querySelector('[data-session-ref="other"] .text');
    expect(evaluateExpr(driver.pressRailRowExpr("target"))).toBeNull();
    expect(clicks).toEqual([]);
  });

  test("reports not ready while the row is absent", () => {
    document.elementFromPoint = () => null;
    expect(evaluateExpr(driver.pressRailRowExpr("target"))).toBeNull();
  });
});

// The slash menu row keeps its native press (its mousedown keeps the editor
// focused), but is found, scrolled to and hit-tested in the turn that returns
// the point, never measured a turn earlier (#4071).
describe("slashRowPointExpr hit-tests the skill's own row", () => {
  function renderMenu() {
    document.body.innerHTML = `<ul role="listbox" data-testid="composer-slash-menu"><li role="option"><span>/other</span></li><li role="option"><span>/review</span></li></ul>`;
    for (const el of document.querySelectorAll("*")) {
      el.scrollIntoView = () => {};
      el.getBoundingClientRect = () => ({ x: 0, y: 0, width: 10, height: 10 });
    }
  }

  test("returns the row's center while the row is topmost there", () => {
    renderMenu();
    document.elementFromPoint = () => document.querySelectorAll("[role='option'] span")[1];
    expect(evaluateExpr(driver.slashRowPointExpr("/review"))).toEqual({ x: 5, y: 5 });
  });

  test("reports not ready while another row is at its center", () => {
    renderMenu();
    document.elementFromPoint = () => document.querySelector("[role='option'] span");
    expect(evaluateExpr(driver.slashRowPointExpr("/review"))).toBeNull();
  });

  test("reports not ready while the row is absent", () => {
    document.body.innerHTML = `<ul role="listbox" data-testid="composer-slash-menu"><li role="option"><span>/other</span></li></ul>`;
    expect(evaluateExpr(driver.slashRowPointExpr("/review"))).toBeNull();
  });
});

// A tile's remove button is clicked in the turn it is found and hit-tested.
describe("removeAttachmentExpr presses the first tile's remove button in one turn", () => {
  function renderTiles() {
    document.body.innerHTML = `<div><div data-pane-scaffold="session:a"></div>${["one.png", "two.png"]
      .map((name) => `<div data-testid="attachment-tile"><button aria-label="Remove ${name}"><b>x</b></button></div>`)
      .join("")}</div>`;
    const removed = [];
    for (const button of document.querySelectorAll("button")) {
      button.scrollIntoView = () => {};
      button.addEventListener("click", () => removed.push(button.getAttribute("aria-label")));
    }
    for (const el of document.querySelectorAll("*"))
      el.getBoundingClientRect = () => ({ x: 0, y: 0, width: 10, height: 10 });
    return removed;
  }

  test("clicks the first remove button and returns its label", () => {
    const removed = renderTiles();
    document.elementFromPoint = () => document.querySelector("button b");
    expect(evaluateExpr(driver.removeAttachmentExpr("a"))).toBe("Remove one.png");
    expect(removed).toEqual(["Remove one.png"]);
  });

  test("clicks nothing while the button is covered", () => {
    const removed = renderTiles();
    document.elementFromPoint = () => null;
    expect(evaluateExpr(driver.removeAttachmentExpr("a"))).toBe("covered");
    expect(removed).toEqual([]);
  });

  test("reports a pane with no tile", () => {
    document.body.innerHTML = `<div><div data-pane-scaffold="session:a"></div></div>`;
    expect(evaluateExpr(driver.removeAttachmentExpr("a"))).toBe("missing");
  });
});

// selectAll feeds the queue journey's replacement edit: the driver selects the
// draft a queued entry returned and types over it. The editor adopts a DOM
// selection asynchronously, so a render landing in between can leave the caret
// where it was and the next typeText would then read -- and type into -- a
// position the scenario never meant. These pin the confirm/re-apply/fail
// contract against a scripted state sequence, no browser needed.
describe("selectAll holds the whole-text selection", () => {
  const editState = (start, end, value = "PROSE_QUEUE_14c first pass /pkg:probe") => ({
    value,
    start,
    end,
    focused: true,
  });

  function scriptedDriver(script) {
    const driver = new Driver({ url: "http://127.0.0.1/", artifactDir: "", controlPath: "", milestonePath: "" });
    const ranges = [];
    // Both reads come from the same script: the pre-selection state, then the
    // state the editor settled on.
    driver.composerEditState = async () => script.shift();
    driver.settleComposer = async () => script.shift();
    driver.selectRange = async (_ref, start, end) => {
      ranges.push([start, end]);
    };
    return { driver, ranges };
  }

  // Each re-selection is announced on stderr, the log a failing skillguard run
  // leaves behind; the tests that re-select assert those lines.
  const reselecting = (attempt) =>
    `skillguard: ref_a: a render reset the selection after selectAll; re-selecting (attempt ${attempt}/4)`;

  afterEach(() => {
    vi.restoreAllMocks();
  });

  test("returns after one selection when the editor holds it", async () => {
    const { driver: d, ranges } = scriptedDriver([editState(0, 0), editState(0, 37)]);
    await d.selectAll("ref_a");
    expect(ranges).toEqual([[0, 37]]);
  });

  test("re-applies the selection a render reset, then returns", async () => {
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
    const { driver: d, ranges } = scriptedDriver([
      editState(0, 0),
      editState(37, 37),
      editState(37, 37),
      editState(0, 37),
    ]);
    await d.selectAll("ref_a");
    expect(ranges).toEqual([
      [0, 37],
      [0, 37],
    ]);
    expect(consoleError.mock.calls).toEqual([[reselecting(1)]]);
  });

  test("re-applies when the draft grew after the selection was placed", async () => {
    // The range was placed for the short draft; the editor then rendered a
    // longer one and mapped the selection to the old prefix. Comparing against
    // the length read before the range (11) would read that as a whole-text
    // hold and strand the tail, so the settled text is the yardstick.
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
    const { driver: d, ranges } = scriptedDriver([
      editState(0, 0, "SHORT_DRAFT"),
      editState(0, 11),
      editState(0, 37),
      editState(0, 37),
    ]);
    await d.selectAll("ref_a");
    expect(ranges).toEqual([
      [0, 11],
      [0, 37],
    ]);
    expect(consoleError.mock.calls).toEqual([[reselecting(1)]]);
  });

  test("reports an editor that will not hold the selection", async () => {
    // Every settle reports the reset caret, so no attempt ever holds: the guard
    // must fail, not type into the collapsed caret.
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
    const { driver: d, ranges } = scriptedDriver([
      editState(0, 0),
      editState(37, 37),
      editState(37, 37),
      editState(37, 37),
      editState(37, 37),
      editState(37, 37),
      editState(37, 37),
      editState(37, 37),
    ]);
    await expect(d.selectAll("ref_a")).rejects.toThrow(/would not hold the whole-text selection/);
    expect(ranges.length).toBe(4);
    // The fourth, last attempt fails the guard instead of announcing a retry.
    expect(consoleError.mock.calls).toEqual([[reselecting(1)], [reselecting(2)], [reselecting(3)]]);
  });
});

// The guard runs under a deep ambient TMPDIR (a test harness nested in an agent
// sandbox is two temp layers deep). Minting the profile straight under
// os.tmpdir() there pushed Chrome's singleton socket past sun_path, so Chrome
// aborted with "Socket path too long" before DevTools was ready and the guard
// failed on a path-length accident (issue #3198). The profile must be minted
// under a short root and its derived socket path must fit, whatever TMPDIR is.
describe("skillguard Chrome profile fits the singleton socket budget", () => {
  test("mints under a short root when the ambient TMPDIR is too deep", () => {
    const ambient = `/tmp/${"nested/".repeat(16)}sandbox`;
    expect(ambient.length).toBeGreaterThan(CHROME_SOCKET_PATH_LIMIT);
    const dir = skillGuardChromeProfileDir({ ambient });
    try {
      expect(chromeSingletonSocketPath(dir).length).toBeLessThanOrEqual(CHROME_SOCKET_PATH_LIMIT);
      expect(dir.startsWith(ambient)).toBe(false);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

// The transcript is a virtual list: a row exists in the DOM only while the
// reader's position (plus a small overscan) keeps it mounted, and a reader
// away from the bottom does not follow appends. A reply that arrived while the
// guard was editing a newer draft was therefore rendered by the app yet absent
// from every mounted transcript row, and the old wait polled those blocks until
// its 25s timeout -- the failure reported as "timed out ... waiting for the
// reply to PROSE_DELAY_14i ..." (#4823). waitForReply must put the tail in view
// first, the reader's own jump-to-latest gesture, and only then look for the
// turn. This scripts that exact virtual-list behaviour: the reply's row mounts
// only once the transcript port is scrolled to the bottom.
describe("waitForReply brings a virtualized transcript tail into view", () => {
  const PROSE = "PROSE_DELAY_14i submitted then edited while held";

  function renderVirtualTranscript({ atBottom }) {
    document.body.innerHTML = `<div><div data-pane-scaffold="session:ref_a">
      <section data-testid="transcript-virtual-list"><div id="port"></div></section>
    </div></div>`;
    const port = document.getElementById("port");
    let scrollTopValue = atBottom ? 900 : 0;
    const mountTailRow = () => {
      if (scrollTopValue < 896) return;
      if (document.querySelector("[data-testid='transcript-row']")) return;
      const row = document.createElement("div");
      row.setAttribute("data-testid", "transcript-row");
      row.setAttribute("data-turn-id", "turn_m12");
      row.textContent = `${PROSE} /pkg:probe skillguard turn complete`;
      document.querySelector("[data-pane-scaffold='session:ref_a']").appendChild(row);
    };
    Object.defineProperty(port, "scrollHeight", { configurable: true, get: () => 1000 });
    Object.defineProperty(port, "clientHeight", { configurable: true, get: () => 100 });
    Object.defineProperty(port, "scrollTop", {
      configurable: true,
      get: () => scrollTopValue,
      set: (value) => {
        scrollTopValue = value;
        mountTailRow();
      },
    });
    if (atBottom) mountTailRow();
    return port;
  }

  // The driver's waitPage loop, minus the clock: it re-evaluates the real
  // expression until it reads non-null, as the real poll does once per tick.
  function scriptWaitPage(d, { attempts = 20, delayMs = 0 } = {}) {
    d.waitPage = async (exprSource, { label } = {}) => {
      for (let attempt = 0; attempt < attempts; attempt += 1) {
        const value = evaluateExpr(exprSource);
        if (value !== null && value !== undefined && value !== false) return value;
        await new Promise((resolve) => setTimeout(resolve, delayMs));
      }
      throw new Error(`timed out waiting for ${label}`);
    };
  }

  test("the reply predicate alone cannot see the unmounted tail row", () => {
    renderVirtualTranscript({ atBottom: false });
    const replyExpr = `(() => ${driver.turnTextsExpr("ref_a")}.some((text) => text.includes(${JSON.stringify(PROSE)}) && text.includes("skillguard turn complete")) ? true : null)()`;
    expect(evaluateExpr(replyExpr)).toBeNull();
  });

  test("waitForReply scrolls the tail into view, mounting and observing the reply", async () => {
    const port = renderVirtualTranscript({ atBottom: false });
    const d = new Driver({ url: "http://127.0.0.1/", artifactDir: "", controlPath: "", milestonePath: "" });
    scriptWaitPage(d);
    await expect(d.waitForReply("ref_a", PROSE)).resolves.toBeUndefined();
    // The barrier moved the port to the end (the row mounted), it did not
    // poll a row the reader's position never exposed.
    expect(port.scrollTop).toBeGreaterThanOrEqual(896);
    expect(document.querySelector("[data-testid='transcript-row']")?.getAttribute("data-turn-id")).toBe("turn_m12");
  });

  test("an already-following transcript needs no scroll", async () => {
    const port = renderVirtualTranscript({ atBottom: true });
    const d = new Driver({ url: "http://127.0.0.1/", artifactDir: "", controlPath: "", milestonePath: "" });
    scriptWaitPage(d);
    await expect(d.waitForReply("ref_a", PROSE)).resolves.toBeUndefined();
    expect(port.scrollTop).toBe(900);
  });

  // The app applies a retained-view restore only after its measurements and
  // opening settlement, so the restore can land AFTER a one-shot barrier has
  // already observed the bottom. This scripts that ordering: the restore fires
  // 5ms into the wait, brings the reply with it, and scrolls back to the top.
  // A barrier that resolved on the first bottom observation would leave the
  // reply unmounted for the rest of the wait; correcting the tail on every
  // poll brings it back and observes the reply.
  test("a retained-view restore that lands after the first bottom observation is corrected", async () => {
    document.body.innerHTML = `<div><div data-pane-scaffold="session:ref_a">
      <section data-testid="transcript-virtual-list"><div id="port"></div></section>
    </div></div>`;
    const pane = document.querySelector("[data-pane-scaffold='session:ref_a']");
    const port = document.getElementById("port");
    const replyExpr = `(() => ${driver.turnTextsExpr("ref_a")}.some((text) => text.includes(${JSON.stringify(PROSE)}) && text.includes("skillguard turn complete")) ? true : null)()`;
    let scrollTopValue = 0;
    let replyReady = false;
    let restoredAwayWithReplyUnseen = false;
    const mountReplyIfReady = () => {
      if (!replyReady || scrollTopValue < 896) return;
      if (pane.querySelector("[data-testid='transcript-row']")) return;
      const row = document.createElement("div");
      row.setAttribute("data-testid", "transcript-row");
      row.setAttribute("data-turn-id", "turn_m12");
      row.textContent = `${PROSE} /pkg:probe skillguard turn complete`;
      pane.appendChild(row);
    };
    Object.defineProperty(port, "scrollHeight", { configurable: true, get: () => 1000 });
    Object.defineProperty(port, "clientHeight", { configurable: true, get: () => 100 });
    Object.defineProperty(port, "scrollTop", {
      configurable: true,
      get: () => scrollTopValue,
      set: (value) => {
        scrollTopValue = value;
        mountReplyIfReady();
      },
    });
    const restore = setTimeout(() => {
      replyReady = true;
      scrollTopValue = 0;
      for (const row of pane.querySelectorAll("[data-testid='transcript-row']")) row.remove();
      // At this instant the wait's own predicate cannot see the reply: the
      // restore moved the reader away from the row the virtual list unmounted.
      restoredAwayWithReplyUnseen = evaluateExpr(replyExpr) === null;
    }, 5);
    try {
      const d = new Driver({ url: "http://127.0.0.1/", artifactDir: "", controlPath: "", milestonePath: "" });
      // A timed-out wait dumps the page; with no CDP page, let that dump fail
      // through its own catch instead of masking the timeout with a TypeError.
      d.page = { send: () => Promise.reject(new Error("no page in this scripted test")) };
      scriptWaitPage(d, { attempts: 200, delayMs: 1 });
      await expect(d.waitForReply("ref_a", PROSE)).resolves.toBeUndefined();
    } finally {
      clearTimeout(restore);
    }
    expect(restoredAwayWithReplyUnseen).toBe(true);
    expect(port.scrollTop).toBeGreaterThanOrEqual(896);
    expect(document.querySelector("[data-testid='transcript-row']")?.getAttribute("data-turn-id")).toBe("turn_m12");
  });
});

// The turn-idle barrier waits INSIDE journeys that leave the reader scrolled
// away on purpose (cascadeguard's away-reader legs wheel away, then prove the
// new-content pill). A barrier that pins the tail on every poll would undo the
// wheel the moment the first poll runs, the reply would land on a reader held
// at the bottom, and the pill the journey exists to observe could never
// appear - reported as the cascadeguard timeout "a real new turn surfaces the
// New Content pill for an away reader" on every head that carried the wrapper.
// The barrier must read "idle" without moving the reader: its DOM veto is
// conditional (a pending stack unmounted by a scrolled-away reader cannot
// veto), and the durable-store checks it falls back on are scroll-independent.
describe("turnIdleExpr reads idle without moving an away reader", () => {
  // A pane whose transcript port is 900px from the bottom of a 1000px scroll:
  // the away geometry every away-reader leg creates with a real wheel. The
  // composer wrapper mounts too, because the barrier reads composerStateExpr
  // first and returns null when it cannot see a composer at all.
  function renderAwayPane() {
    document.body.innerHTML = `<div><div data-pane-scaffold="session:ref_a">
      <section data-testid="pane-cadence-slot"><div role="img" aria-label="Idle"></div></section>
      <section data-testid="transcript-virtual-list"><div id="port"></div></section>
      <div data-composer="ref_a"><div id="editor" contenteditable="true" role="textbox" aria-label="Message"></div></div>
    </div></div>`;
    const port = document.getElementById("port");
    let scrollTopValue = 0;
    Object.defineProperty(port, "scrollHeight", { configurable: true, get: () => 1000 });
    Object.defineProperty(port, "clientHeight", { configurable: true, get: () => 100 });
    Object.defineProperty(port, "scrollTop", {
      configurable: true,
      get: () => scrollTopValue,
      set: (value) => {
        scrollTopValue = value;
      },
    });
    return port;
  }

  // The durable-store reads are async (indexedDB round trips in a real page);
  // jsdom has none here, so the expression's own reads are answered by
  // stubbing the two store expressions the barrier awaits.
  function stubIdleStores(d, { recovery = [], outbox = [], optimistic = [] }) {
    d.durableRecordsExpr = () =>
      `(async () => ({ recovery: ${JSON.stringify(recovery)}, outbox: ${JSON.stringify(outbox)}, optimistic: ${JSON.stringify(optimistic)} }))()`;
  }

  test("an away reader with nothing pending is idle, and the poll never writes scrollTop", async () => {
    const port = renderAwayPane();
    const d = newDriver();
    stubIdleStores(d, {});
    const idle = await evaluateExpr(d.turnIdleExpr("ref_a"));
    // The composer's steerVisible is read from composerStateExpr, which the
    // scripted pane satisfies through its real expression (no Steer control
    // in the DOM): the reading is idle with the reader 900px away.
    expect(idle).toBe(true);
    expect(port.scrollTop).toBe(0);
  });

  test("a busy pending row that IS mounted still vetoes while the reader stays away", async () => {
    const port = renderAwayPane();
    const d = newDriver();
    stubIdleStores(d, {});
    const pane = document.querySelector("[data-pane-scaffold='session:ref_a']");
    const stack = document.createElement("ul");
    stack.setAttribute("data-testid", "pending-row-stack");
    const row = document.createElement("li");
    row.dataset.kind = "waiting";
    stack.appendChild(row);
    pane.appendChild(stack);
    const idle = await evaluateExpr(d.turnIdleExpr("ref_a"));
    expect(idle).toBeNull();
    expect(port.scrollTop).toBe(0);
  });

  test("a durable outbox record vetoes even though the away reader keeps the stack unmounted", async () => {
    const port = renderAwayPane();
    const d = newDriver();
    stubIdleStores(d, { outbox: [{ targetRef: "ref_a", method: "turn/input" }] });
    const idle = await evaluateExpr(d.turnIdleExpr("ref_a"));
    expect(idle).toBeNull();
    expect(port.scrollTop).toBe(0);
  });
});

// This driver starts Chrome itself. Its announcement wait used to be
// CHILD_EXIT_GRACE_MS * 5 (10s) while every other guard used the shared
// CHROME_ANNOUNCEMENT_DEADLINE_MS (120s), so a loaded runner that took longer
// than 10s to print the DevTools line dropped a 5-PR merge-queue batch. The
// fake browser below never announces; the faked clock makes the deadline the
// only thing that decides when start() rejects.
describe("Chrome DevTools announcement budget", () => {
  class SilentChrome extends EventEmitter {
    constructor() {
      super();
      this.stderr = new EventEmitter();
      this.exitCode = null;
      this.signalCode = null;
    }
  }

  afterEach(() => {
    vi.useRealTimers();
  });

  test("keeps waiting past 10s and fails only at the shared 120s budget", async () => {
    vi.useFakeTimers();
    const spawned = [];
    const d = new Driver({
      url: "http://127.0.0.1/",
      artifactDir: "",
      controlPath: "",
      milestonePath: "",
      chromeBinary: "/fake/chrome",
      spawnChrome: () => {
        const child = new SilentChrome();
        spawned.push(child);
        return child;
      },
    });
    let settled = false;
    const started = d.start().then(
      () => {
        settled = true;
        return null;
      },
      (error) => {
        settled = true;
        return error;
      },
    );
    try {
      await vi.advanceTimersByTimeAsync(10_000);
      expect(settled).toBe(false);
      await vi.advanceTimersByTimeAsync(CHROME_ANNOUNCEMENT_DEADLINE_MS - 10_000 - 1);
      expect(settled).toBe(false);
      await vi.advanceTimersByTimeAsync(1);
      await expect(started).resolves.toBeInstanceOf(Error);
      expect(spawned).toHaveLength(1);
    } finally {
      for (const child of spawned) child.exitCode = 0;
      vi.useRealTimers();
      await d.lifecycle?.cleanup();
    }
  });
});

// A repositioning reader fits several stages inside one retry budget, so each
// stage carries a hard slice. The driver's load-derived widening is right for
// a standalone wait but must not spend that slice: an earlier 2s reaction
// turns a 100ms floor into a 400ms tripwire, and a stage that then waited
// 400ms has already outlived a 300ms retry budget.
describe("waitPage hard cap", () => {
  function silentPage() {
    return { send: async () => ({ result: { result: { value: null } } }) };
  }

  afterEach(() => {
    vi.useRealTimers();
  });

  test("a hard-capped wait expires at its slice, not the load-widened budget", async () => {
    vi.useFakeTimers();
    const d = newDriver();
    d.page = silentPage();
    d.reactions.observe(2000);
    let settled = false;
    const waited = d.waitPage("null", { timeoutMs: 100, hardTimeoutMs: 100, label: "hard-capped" }).then(
      () => {
        settled = true;
        return null;
      },
      (error) => {
        settled = true;
        return error;
      },
    );
    await vi.advanceTimersByTimeAsync(250);
    expect(settled).toBe(true);
    await expect(waited).resolves.toBeInstanceOf(Error);
  });

  test("a wait without a hard cap still widens from the slowest observed reaction", async () => {
    vi.useFakeTimers();
    const d = newDriver();
    d.page = silentPage();
    d.reactions.observe(2000);
    let settled = false;
    const waited = d.waitPage("null", { timeoutMs: 100, label: "load-widened" }).then(
      () => {
        settled = true;
        return null;
      },
      (error) => {
        settled = true;
        return error;
      },
    );
    await vi.advanceTimersByTimeAsync(250);
    expect(settled).toBe(false);
    await vi.advanceTimersByTimeAsync(500);
    expect(settled).toBe(true);
    await expect(waited).resolves.toBeInstanceOf(Error);
  });

  test("a capped wait ends at its slice when a poll reply stalls", async () => {
    vi.useFakeTimers();
    const d = newDriver();
    let sends = 0;
    d.page = {
      send: () => {
        sends += 1;
        return new Promise((resolve) =>
          setTimeout(() => resolve({ result: { result: { value: null } } }), 30000),
        );
      },
    };
    let settled = false;
    const waited = d.waitPage("null", { timeoutMs: 100, hardTimeoutMs: 100, label: "stalled poll" }).then(
      () => {
        settled = true;
        return null;
      },
      (error) => {
        settled = true;
        return error;
      },
    );
    await vi.advanceTimersByTimeAsync(250);
    expect(settled).toBe(true);
    await expect(waited).resolves.toBeInstanceOf(Error);
    expect(sends).toBe(1);
  });
});
