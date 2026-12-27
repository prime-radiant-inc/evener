import type { ModelListResponse, ThreadModel } from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { manifest as navigationManifest } from "@evener/appwire-client/testing/navigation";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, test } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { navigationStore, resetNavigationStoreForTests } from "../../../stores/navigation/store";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../../../threadTestUtils";
import { Toast } from "../../../widgets";
import { resetToastStoreForTests } from "../../../widgets/toast/store";
import { ModelSwitch } from "./ModelSwitch";
import rawStyles from "./modelswitch.module.css";

// Touch target (UX fix): the trigger is the only way to open the model
// picker, so a coarse pointer (phone/tablet touch) needs the platform's
// 44px tap floor - the same treatment askdock.module.css's own .tab rule
// gets, via (any-pointer: coarse) rather than a width breakpoint since this
// isn't a widgets/button consumer.
test("the trigger exposes the full model label when its visible value truncates", () => {
  render(<ModelSwitch sessionRef="ref_a" model={testModel({ modelProvider: "anthropic", model: "claude-opus-5" })} />);
  const trigger = screen.getByTestId("model-switch-trigger");
  expect(trigger.getAttribute("title")).toBe("anthropic/claude-opus-5");
  expect(trigger.textContent).toContain("anthropic/claude-opus-5");
});

function testModel(overrides: Partial<ThreadModel> = {}): ThreadModel {
  const { jobsTreeRevision = null, ...rest } = overrides;
  return {
    ref: "ref_a",
    threadId: "thr_a",
    name: "",
    status: { type: "idle" },
    modelProvider: "anthropic",
    model: "claude-sonnet-4-5",
    visionModel: "",
    askPending: false,
    awaitingAnswer: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    lastFrameAt: 0,
    capabilities: CAPABILITIES,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: "/tmp/project",
    ...rest,
    jobsTreeRevision,
  };
}

function modelListResponse(): ModelListResponse {
  return {
    data: [
      { provider: "anthropic", model: "claude-sonnet-4-5" },
      { provider: "anthropic", model: "claude-opus-5" },
      { provider: "openai", model: "gpt-5.5" },
    ],
  };
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetNavigationStoreForTests();
  // Toasts are module state and outlive cleanup(); without this a toast from an
  // earlier test in this file is still on screen, and an assertion that a
  // message is ABSENT matches the stale one instead.
  resetToastStoreForTests();
});

const LOCAL_SOURCE = { id: "local", label: "this host", kind: "local", online: true };

// Seeds the navigation manifest — the app's live answer for whether a remote
// host can be reached — the same way the shell holds it.
function seedSources(sources: { id: string; label: string; kind: string; online: boolean }[]) {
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
}

// How many wire reads one hub has received, so a test can tell a cached open
// from one that went back to that hub.
function hostReads(fake: ReturnType<typeof connectReadyFakeClient>, host: string): number {
  return fake.calls.filter(
    (call) => call.method === "evener/host/request" && (call.params as { host?: string }).host === host,
  ).length;
}

// The trigger is addressed by a stable testid rather than by its accessible
// name or its inner markup: the label is plain text in the trigger (no Chip
// box - a bordered chip inside a button that already draws its own hover box
// reads as a double border). The accessible name is still a contract, kept in
// the one deliberate assertion below.
function trigger(): HTMLButtonElement {
  return screen.getByTestId("model-switch-trigger") as HTMLButtonElement;
}

test("shows the current model label alongside a Change-model trigger", () => {
  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  expect(screen.getByTestId("model-switch-value").textContent).toBe("anthropic/claude-sonnet-4-5");
  expect(trigger()).toBeTruthy();
  expect(screen.queryByRole("combobox")).toBeNull();
});

// The visible label is the model id, and the trigger's action ("change
// model") rides along visually-hidden so the spoken name says both.
test("the trigger's spoken name names both the current model and the action", () => {
  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  expect(screen.getByRole("button", { name: "anthropic/claude-sonnet-4-5 — change model" })).toBe(trigger());
});

// The label carries no box of its own - that was the double border.
test("the model label is plain text, not a bordered chip", () => {
  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  const label = screen.getByTestId("model-switch-value");
  expect(label.className).toBe(rawStyles.value);
  expect(label.querySelector("*")).toBeNull();
});

// The picker marks the running row by the catalog's qualified "provider/model"
// identity, not by the display label. A bundled equal pair
// (kimi-for-coding/kimi-for-coding) carries its identity in modelProfile even
// though the visible label collapses to the bare provider string - the row
// must still mark, and the trigger must keep the collapsed text.
test("marks the running row for a bundled equal provider/model pair, keeping the trigger label collapsed", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => ({
    data: [...(modelListResponse().data ?? []), { provider: "kimi-for-coding", model: "kimi-for-coding" }],
  }));

  render(
    <ModelSwitch
      sessionRef="ref_a"
      model={testModel({
        modelProvider: "kimi-for-coding",
        model: "kimi-for-coding",
        modelProfile: "kimi-for-coding",
      })}
    />,
  );
  await user.click(trigger());
  await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(4));

  expect(screen.getByRole("option", { name: /kimi-for-coding/i }).getAttribute("aria-selected")).toBe("true");
  expect(screen.getByTestId("model-switch-value").textContent).toBe("kimi-for-coding");
});

test("the trigger is disabled when the thread's changeModel capability is unavailable", () => {
  render(
    <ModelSwitch sessionRef="ref_a" model={testModel({ capabilities: { ...CAPABILITIES, changeModel: false } })} />,
  );
  expect(trigger().disabled).toBe(true);
});

test("a failed turn's idle capabilities re-enable model switching without reload", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  let called: unknown;
  fake.on("thread/model/set", (params) => {
    called = params;
    return {};
  });

  const view = render(
    <ModelSwitch
      sessionRef="ref_a"
      model={testModel({
        status: { type: "active" },
        activeTurnId: "turn_failed",
        capabilities: { ...CAPABILITIES, changeModel: false },
      })}
    />,
  );
  expect(trigger().disabled).toBe(true);

  view.rerender(
    <ModelSwitch
      sessionRef="ref_a"
      model={testModel({
        status: { type: "idle" },
        activeTurnId: undefined,
        capabilities: { ...CAPABILITIES, changeModel: true },
      })}
    />,
  );
  expect(trigger().disabled).toBe(false);

  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("gpt-5.5");
  await user.click(await screen.findByRole("option", { name: /gpt-5\.5/i }));
  await waitFor(() => expect(called).toEqual({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" }));
});

// The capability is the ONLY gate. Whether a turn is in flight is not a fact
// about whether this session's model can be changed - the wire answers that
// question itself, for a running session and a cold exited one alike, and a
// user should not have to know or care which state theirs is in.
test.each([
  ["a live turn is in flight", { status: { type: "active" }, activeTurnId: "turn_1" }],
  ["the session already exited", { status: { type: "notLoaded" } }],
  ["the session is idle", {}],
] as const)("the trigger is enabled while changeModel is capable, even when %s", (_case, overrides) => {
  render(<ModelSwitch sessionRef="ref_a" model={testModel(overrides)} />);
  expect(trigger().disabled).toBe(false);
});

// A pick made while a turn is running takes the SAME wire call and the SAME
// success path as an at-rest one: the daemon queues the switch for the turn
// boundary (agent/session.go's SetModel queue path), so the next turn runs on
// it. What can still fail - an unresolvable ref, an unknown model - surfaces as
// a toast, not as a control the user can't press.
test("a mid-turn pick sends thread/model/set rather than being refused client-side; a failed set surfaces as a toast", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  let called: unknown;
  fake.on("thread/model/set", (params) => {
    called = params;
    throw new Error("model nope/m-404 is not configured");
  });

  render(
    <>
      <ModelSwitch sessionRef="ref_a" model={testModel({ status: { type: "active" }, activeTurnId: "turn_1" })} />
      <Toast />
    </>,
  );
  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("gpt");
  await user.click(screen.getByRole("option", { name: /gpt-5\.5/i }));

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" }));
  await screen.findByText(/nope\/m-404/i);
});

// A cold exited session takes the SAME wire call as a live one: the hub resumes
// the session behind thread/model/set and retries (cmd/evener-hub/app_model.go's
// setThreadModelWithResume), so the choice is recorded server-side and there is
// no client-side pending-model state to hold.
test("a cold exited session sends the same thread/model/set - the hub owns the resume", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  let called: unknown;
  fake.on("thread/model/set", (params) => {
    called = params;
    return {};
  });

  render(<ModelSwitch sessionRef="ref_a" model={testModel({ status: { type: "notLoaded" } })} />);
  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("gpt");
  await waitFor(() => expect(screen.getByRole("option", { name: /gpt-5\.5/i })).toBeTruthy());
  await user.click(screen.getByRole("option", { name: /gpt-5\.5/i }));

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" }));
});

test("opening the picker fetches the catalog via listModels and shows a loading state until it resolves", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const box: { resolve: ((r: ModelListResponse) => void) | null } = { resolve: null };
  fake.on("model/list", () => new Promise((resolve) => (box.resolve = resolve)));

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());

  expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
  box.resolve?.(modelListResponse());
  await waitFor(() => expect(screen.getByRole("combobox")).toBeTruthy());
});

test("renders every catalog entry as an option immediately once loaded, with no keystroke", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());
  await screen.findByRole("combobox");

  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
});

test("typing filters the option list by provider/model substring", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("opus");

  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  expect(screen.getByRole("option", { name: /claude-opus-5/i })).toBeTruthy();
});

test("picking an option calls setModel with that option's provider/model and closes the picker", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  let called: unknown;
  fake.on("thread/model/set", (params) => {
    called = params;
    return {};
  });

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("gpt");
  await waitFor(() => expect(screen.getByRole("option", { name: /gpt-5\.5/i })).toBeTruthy());
  await user.click(screen.getByRole("option", { name: /gpt-5\.5/i }));

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" }));
  expect(screen.queryByRole("combobox")).toBeNull();
});

type PickCase = {
  name: string;
  model: ThreadModel;
  reenabledModel?: ThreadModel;
  query: string;
  setError?: string;
  toast?: RegExp;
  expectClosed?: boolean;
};

const pickCases: PickCase[] = [
  {
    name: "an at-rest session sends thread/model/set and closes the picker",
    model: testModel(),
    query: "gpt",
    expectClosed: true,
  },
  {
    name: "a mid-turn pick sends thread/model/set and a failed set surfaces as a toast",
    model: testModel({ status: { type: "active" }, activeTurnId: "turn_1" }),
    query: "gpt",
    setError: "model nope/m-404 is not configured",
    toast: /nope\/m-404/i,
  },
  {
    name: "a cold exited session sends the same thread/model/set - the hub owns the resume",
    model: testModel({ status: { type: "notLoaded" } }),
    query: "gpt",
  },
  {
    name: "a failed turn's idle capabilities re-enable model switching without reload",
    model: testModel({
      status: { type: "active" },
      activeTurnId: "turn_failed",
      capabilities: { ...CAPABILITIES, changeModel: false },
    }),
    reenabledModel: testModel({
      status: { type: "idle" },
      activeTurnId: undefined,
      capabilities: { ...CAPABILITIES, changeModel: true },
    }),
    query: "gpt-5.5",
  },
];

// A pick takes the same wire call and the same success path whatever the
// session's turn state is: the daemon queues a switch for the turn boundary
// (agent/session.go's SetModel queue path), and the hub resumes a cold exited
// session behind thread/model/set (cmd/evener-hub/app_model.go's
// setThreadModelWithResume). Only changeModel gates the trigger, and a failed
// set surfaces as a toast rather than a control the user can't press.
test.each(pickCases)("$name", async ({ model, reenabledModel, query, setError, toast, expectClosed }) => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  let called: unknown;
  fake.on("thread/model/set", (params) => {
    called = params;
    if (setError) throw new Error(setError);
    return {};
  });

  const view = render(
    <>
      <ModelSwitch sessionRef="ref_a" model={model} />
      {toast && <Toast />}
    </>,
  );
  if (reenabledModel) {
    expect(trigger().disabled).toBe(true);
    view.rerender(<ModelSwitch sessionRef="ref_a" model={reenabledModel} />);
    expect(trigger().disabled).toBe(false);
  }

  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard(query);
  await user.click(await screen.findByRole("option", { name: /gpt-5\.5/i }));

  await waitFor(() => expect(called).toEqual({ ref: "ref_a", modelProvider: "openai", model: "gpt-5.5" }));
  if (toast) await screen.findByText(toast);
  if (expectClosed) expect(screen.queryByRole("combobox")).toBeNull();
});

test("a remote session picks its owner's provider after a local picker warmed the catalog", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => ({ data: [{ provider: "controller-only", model: "shared" }] }));
  fake.on("evener/host/request", ({ host, method }) => {
    if (host !== "studio" || method !== "model/list") throw new Error("Unexpected host request");
    return { data: [{ provider: "studio-only", model: "shared" }] };
  });
  fake.on("thread/model/set", () => ({}));

  const pane = render(<ModelSwitch sessionRef="local:session" model={testModel({ ref: "local:session" })} />);
  await user.click(trigger());
  await screen.findByRole("option");

  pane.rerender(<ModelSwitch sessionRef="studio:session" model={testModel({ ref: "studio:session" })} />);
  expect(screen.queryByRole("option")).toBeNull();
  await user.click(trigger());
  await user.click(await screen.findByRole("option"));
  expect(fake.calls.filter((call) => call.method === "thread/model/set").map((call) => call.params)).toEqual([
    { ref: "studio:session", modelProvider: "studio-only", model: "shared" },
  ]);
});

// A failed load surfaces the reason inline, in the open panel, over the search
// field (which stays: the panel is still dismissable and the field still holds
// the current model). No option list, since there is no catalog to list.
//
// A plain Error's own message is internal detail (not something the hub
// wrote for a person), so friendlyErrorMessage replaces it with a generic
// sentence rather than leaking "catalog boom" - see protocol/errors.test.ts
// for friendlyErrorMessage's own contract.
test("a failed catalog fetch surfaces a friendly message inline, keeping the field and the trigger", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => {
    throw new Error("catalog boom");
  });

  render(
    <>
      <ModelSwitch sessionRef="ref_a" model={testModel()} />
      <Toast />
    </>,
  );
  await user.click(trigger());

  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe("Couldn't load models: Something went wrong.");
  expect(alert.textContent).not.toMatch(/catalog boom/i);
  expect(screen.queryByRole("listbox")).toBeNull();
  expect(screen.getByRole("combobox")).toBeTruthy();
  expect(trigger()).toBeTruthy();
});

// The verbatim bug report (kata, jesse@primeradiant.com's user testing):
// the model picker showed "AppwireClient: cannot call "model/list" while
// state is "closed"" when the client wasn't ready yet - internal wiring
// detail, never meant for the screen.
test("a client-unreachable rejection (the reported bug) shows the friendly hub-unreachable sentence, not the raw AppwireClient text", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => {
    throw new Error('AppwireClient: cannot call "model/list" while state is "closed"');
  });

  render(
    <>
      <ModelSwitch sessionRef="ref_a" model={testModel()} />
      <Toast />
    </>,
  );
  await user.click(trigger());

  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe("Couldn't load models: Can't reach the hub right now.");
  expect(alert.textContent).not.toMatch(/AppwireClient/i);
});

// T3: the first-run worst moment - the hub answered, but no agent daemon
// could be reached for this session (model/list rejects with the hubLaunch
// WireError family). sessionActionHeadline already renames the headline to
// "Couldn't start this session" for this family; the detail now gets
// actionable copy instead of the launch-check's own raw text.
test("a daemon-missing catalog fetch shows actionable copy under the session-start headline", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => {
    throw new WireError("evener launch-check timed out", -32014, { evenerErrorInfo: "hubLaunch" });
  });

  render(
    <>
      <ModelSwitch sessionRef="ref_a" model={testModel()} />
      <Toast />
    </>,
  );
  await user.click(trigger());

  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe(
    "Couldn't start this session: No agent daemon responded for this project. Start one by running evener in the repo, then retry.",
  );
  expect(alert.textContent).not.toMatch(/launch-check timed out/i);
});

// The picker is dismissable by Escape and by an outside click, not only by
// its Cancel button (parity with the legacy live picker's dismiss affordances).
test("pressing Escape closes an open picker", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());
  await screen.findByRole("combobox");
  await user.keyboard("{Escape}");

  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());
  // Reverts to the plain label + trigger, unchanged.
  expect(trigger()).toBeTruthy();
});

// The picker's own list scrolls, and the transcript behind it can scroll too:
// neither may dismiss it (it used to close on any scroll).
test("a scroll does not close the open picker", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());
  await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  window.dispatchEvent(new Event("scroll"));

  expect(screen.getByRole("combobox")).toBeTruthy();
});

// Popover runs with autoFocus={false} so the panel's input can own focus and
// its selection, which makes restoring focus to the trigger on close
// ModelSwitch's own job. Without it, focus falls to <body>.
test("closing returns focus to the trigger", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());

  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  const triggerButton = trigger();
  await user.click(triggerButton);
  await screen.findByRole("combobox");
  await user.keyboard("{Escape}");

  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());
  expect(document.activeElement).toBe(triggerButton);
});

test("a click outside the open picker closes it", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());

  render(
    <div>
      <button type="button" data-testid="outside">
        outside
      </button>
      <ModelSwitch sessionRef="ref_a" model={testModel()} />
    </div>,
  );
  await user.click(trigger());
  await screen.findByRole("combobox");
  await user.click(screen.getByTestId("outside"));

  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());
});

test("a failed setModel surfaces an error toast - the picker is already closed (optimistic close), no rollback", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  fake.on("thread/model/set", () => {
    throw new Error("switch boom");
  });

  render(
    <>
      <ModelSwitch sessionRef="ref_a" model={testModel()} />
      <Toast />
    </>,
  );
  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("gpt");
  await waitFor(() => expect(screen.getByRole("option", { name: /gpt-5\.5/i })).toBeTruthy());
  await user.click(screen.getByRole("option", { name: /gpt-5\.5/i }));

  await screen.findByText(/switch boom/i);
  expect(screen.queryByRole("combobox")).toBeNull();
});

// thread/model/set resumes a cold session first (cmd/evener-hub/app_model.go's
// setThreadModelWithResume). A failed resume is not a failed model change.
test("a setModel that fails because the session would not start names the start, not the model change", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  fake.on("thread/model/set", () => {
    throw new WireError("evener launch-check timed out", -32014, { evenerErrorInfo: "hubLaunch" });
  });

  render(
    <>
      <ModelSwitch sessionRef="ref_a" model={testModel()} />
      <Toast />
    </>,
  );
  await user.click(trigger());
  const combobox = await screen.findByRole("combobox");
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.clear(combobox);
  await user.keyboard("gpt");
  await waitFor(() => expect(screen.getByRole("option", { name: /gpt-5\.5/i })).toBeTruthy());
  await user.click(screen.getByRole("option", { name: /gpt-5\.5/i }));

  await screen.findByText("Couldn't start this session: evener launch-check timed out");
  expect(screen.queryByText(/couldn't change model/i)).toBeNull();
});

// The hub announces a refreshed model list on evener/auth/updated (#3539): an
// open picker re-reads it and shows the new list without being reopened.
test.each(["local", "studio"])("an open %s picker refreshes only when its hub announces a new list", async (host) => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let response = modelListResponse();
  fake.on("model/list", () => response);
  fake.on("evener/host/request", ({ host: target, method }) => {
    if (target !== host || method !== "model/list") throw new Error("Unexpected host request");
    return response;
  });
  const ref = `${host}:ref_a`;
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);
  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));

  response = { data: [...(modelListResponse().data ?? []), { provider: "openai", model: "gpt-6" }] };
  const announce = (origin: string) =>
    act(() => {
      if (origin === "local") fake.emitNotification({ method: "evener/auth/updated", params: {} });
      else
        fake.emitNotification({
          method: "evener/host/notification",
          params: { host: origin, method: "evener/auth/updated" },
        });
    });
  const callsBefore = fake.calls.length;
  await announce(host === "local" ? "studio" : "local");
  expect(fake.calls).toHaveLength(callsBefore);
  await announce(host);
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(4));
});

// Component + real store integration: the transport models a hub retaining its
// empty successful response until the RPC explicitly requests live discovery.
test("session picker retry refreshes a cached empty catalogue through the RPC", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", (params) =>
    params.refresh
      ? modelListResponse()
      : { data: [], diagnostics: [{ provider: "openai", message: "fixture failure" }] },
  );
  fake.on("thread/model/set", () => ({}));
  render(<ModelSwitch sessionRef="ref_a" model={testModel()} />);
  await user.click(trigger());
  await user.click(await screen.findByRole("button", { name: "Retry models" }));
  const recovered = await screen.findByRole("option", { name: /gpt-5\.5/i });
  await user.click(recovered);
  await waitFor(() =>
    expect(fake.calls.filter((call) => call.method === "thread/model/set").at(-1)?.params).toEqual({
      ref: "ref_a",
      modelProvider: "openai",
      model: "gpt-5.5",
    }),
  );
  expect(fake.calls.filter((call) => call.method === "model/list").at(-1)?.params).toEqual({ refresh: true });
});

test("an unavailable remote catalog offers no local models and retries on its owner", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  fake.on("evener/host/request", ({ host, method, params }) => {
    if (host !== "studio" || method !== "model/list") throw new Error("Unexpected host request");
    if (!(params as { refresh?: boolean }).refresh) throw new WireError("offline", -32014);
    return { data: [{ provider: "studio-only", model: "shared" }] };
  });
  fake.on("thread/model/set", () => ({}));
  const ref = "studio:session";
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);
  await user.click(trigger());
  await screen.findByRole("alert");
  expect(screen.queryAllByRole("option")).toHaveLength(0);

  await user.click(screen.getByRole("button", { name: "Retry models" }));
  await user.click(await screen.findByRole("option"));
  expect(fake.calls.find((c) => c.method === "thread/model/set")?.params).toEqual({
    ref,
    modelProvider: "studio-only",
    model: "shared",
  });
  expect(fake.calls.filter((c) => c.method === "model/list")).toHaveLength(0);
});

// The reproduction from #8044: a remote session whose catalog was warmed, on a
// hub that then goes away while this controller stays connected. Reopening the
// same picker must report the owner's unavailability rather than offer rows the
// user would be led into choosing, must revalidate instead of trusting the
// snapshot, and must come back current when the peer returns — without a
// reload, without touching another hub's cache, and without changing the local
// hub's own cache behavior.
test("a disconnected owning hub reports itself, stops offering its cached models, and recovers in place", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let studioOnline = true;
  const studioCatalog: ModelListResponse = { data: [{ provider: "studio-only", model: "shared" }] };
  const laptopCatalog: ModelListResponse = { data: [{ provider: "laptop-only", model: "shared" }] };
  fake.on("model/list", () => modelListResponse());
  fake.on("evener/host/request", ({ host, method }) => {
    if (method !== "model/list") throw new Error("Unexpected host request");
    if (host === "laptop") return laptopCatalog;
    if (host !== "studio") throw new Error("Unexpected host request");
    if (!studioOnline) throw new WireError('host "studio" is not attached', -32002);
    return studioCatalog;
  });
  const studioSources = (online: boolean) => [
    LOCAL_SOURCE,
    { id: "studio", label: "Studio Mac", kind: "appwire", online },
    { id: "laptop", label: "Laptop", kind: "appwire", online: true },
  ];
  seedSources(studioSources(true));

  // Another hub's catalog and the local hub's are warm too.
  const laptop = await threadsStore.getState().listModels("laptop");
  const localCatalog = await threadsStore.getState().listModels("local");
  const studioReads = () => hostReads(fake, "studio");

  // Warm the remote catalog through the picker itself.
  const ref = "studio:session";
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);
  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  const studioReadsWarm = studioReads();
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());

  // Only that peer goes away; this controller stays connected.
  studioOnline = false;
  act(() => seedSources(studioSources(false)));

  await user.click(trigger());
  // It reports the owning hub as unavailable ...
  expect(await screen.findByRole("alert")).toBeTruthy();
  // ... and offers no cached row as a switch that would land.
  expect(screen.queryAllByRole("option")).toHaveLength(0);
  expect(screen.queryByRole("listbox")).toBeNull();
  expect(screen.getByRole("combobox").getAttribute("aria-expanded")).toBe("false");
  expect(screen.getByRole("button", { name: "Retry models" })).toBeTruthy();
  // Reopening revalidated against the owner instead of trusting the snapshot.
  expect(studioReads()).toBe(studioReadsWarm + 1);
  // The cached response is still the CORRECT hub's, and still held: the chooser
  // withholds it, the store does not discard it.
  expect((await threadsStore.getState().listModels("studio")).data).toEqual(studioCatalog.data);

  // The peer returns: the open picker becomes current again, from a fresh read.
  studioOnline = true;
  act(() => seedSources(studioSources(true)));
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  expect(screen.queryByRole("alert")).toBeNull();
  expect(studioReads()).toBeGreaterThan(studioReadsWarm + 1);

  // Nothing else moved: the other hub's cached list and the local hub's are the
  // same objects, read without a new request.
  expect(await threadsStore.getState().listModels("laptop")).toBe(laptop);
  expect(await threadsStore.getState().listModels("local")).toBe(localCatalog);
  expect(hostReads(fake, "laptop")).toBe(1);
  expect(fake.calls.filter((call) => call.method === "model/list")).toHaveLength(1);
});

// A peer whose manifest entry recovers before its wire does: the return is
// reported by a failed read, so the withheld rows must not reappear as if the
// hub had answered. The failure surfaces with the same Retry a failed load has.
test("a return whose read fails reports the failure instead of restoring withheld rows", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const studioCatalog: ModelListResponse = { data: [{ provider: "studio-only", model: "shared" }] };
  // The wire and the manifest disagree on purpose: the manifest can report the
  // host offline while the reads still land, and online before they do.
  let wireUp = true;
  fake.on("model/list", () => modelListResponse());
  fake.on("evener/host/request", ({ host, method }) => {
    if (host !== "studio" || method !== "model/list") throw new Error("Unexpected host request");
    if (!wireUp) throw new WireError('host "studio" is not attached', -32002);
    return studioCatalog;
  });
  const sources = (online: boolean) => [LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online }];
  seedSources(sources(true));

  const ref = "studio:session";
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);
  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());

  // The manifest drops the host while the wire still answers: the picker
  // reports it unavailable, yet its revalidation read succeeds.
  act(() => seedSources(sources(false)));
  await user.click(trigger());
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(screen.queryAllByRole("option")).toHaveLength(0);
  await act(async () => {
    await Promise.resolve();
  });

  // The manifest reports the host back, but its reads fail.
  wireUp = false;
  act(() => seedSources(sources(true)));
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(screen.queryAllByRole("option")).toHaveLength(0);
  expect(screen.getByRole("button", { name: "Retry models" })).toBeTruthy();

  // Retry reaches the owner again, and its rows come back once it answers.
  wireUp = true;
  await user.click(screen.getByRole("button", { name: "Retry models" }));
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  expect(screen.queryByRole("alert")).toBeNull();
});

// The recovery read is the only current offer: until it answers, the withheld
// pre-outage rows are not choices, and Enter must not turn the input's prefilled
// current model back into a pick that closes the picker and sends a change.
test("a pending or failed recovery read cannot be picked with Enter", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const studioCatalog: ModelListResponse = { data: [{ provider: "anthropic", model: "claude-sonnet-4-5" }] };
  let wireUp = true;
  let hold = false;
  let releaseHeld: (() => void) | null = null;
  fake.on("model/list", () => modelListResponse());
  fake.on("evener/host/request", ({ host, method }) => {
    if (host !== "studio" || method !== "model/list") throw new Error("Unexpected host request");
    if (!wireUp) throw new WireError('host "studio" is not attached', -32002);
    if (!hold) return studioCatalog;
    return new Promise<ModelListResponse>((resolve) => {
      releaseHeld = () => resolve(studioCatalog);
    });
  });
  const sources = (online: boolean) => [LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online }];
  const modelChanges = () => fake.calls.filter((call) => call.method === "thread/model/set").length;
  seedSources(sources(true));

  const ref = "studio:session";
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);
  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());

  // Outage and return while the picker is open, with the return's read held.
  act(() => seedSources(sources(false)));
  await user.click(trigger());
  expect(await screen.findByRole("alert")).toBeTruthy();
  hold = true;
  act(() => seedSources(sources(true)));
  expect(screen.getByRole("combobox")).toBeTruthy();
  await user.keyboard("{Enter}");
  expect(modelChanges()).toBe(0);
  expect(screen.getByRole("combobox")).toBeTruthy();

  // The held read answers: the picker offers the fresh rows again.
  act(() => releaseHeld?.());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));

  // A return whose read fails is an error plus Retry, not a pickable list.
  act(() => seedSources(sources(false)));
  expect(await screen.findByRole("alert")).toBeTruthy();
  hold = false;
  wireUp = false;
  act(() => seedSources(sources(true)));
  expect(await screen.findByRole("alert")).toBeTruthy();
  await user.keyboard("{Enter}");
  expect(modelChanges()).toBe(0);
  expect(screen.getByRole("combobox")).toBeTruthy();

  wireUp = true;
  await user.click(screen.getByRole("button", { name: "Retry models" }));
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
});

// Requirement 2's other half: the peer can also come back while the picker is
// shut. The outage made the snapshot in hand doubtful (the hub may have
// restarted with a different catalog), so the next open must read the owner
// again rather than hand back the pre-outage list.
test("a peer that returns while the picker is closed is re-read when it opens", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let studioOnline = true;
  let studioCatalog: ModelListResponse = { data: [{ provider: "studio-only", model: "shared" }] };
  fake.on("evener/host/request", ({ host, method }) => {
    if (host !== "studio" || method !== "model/list") throw new Error("Unexpected host request");
    if (!studioOnline) throw new WireError('host "studio" is not attached', -32002);
    return studioCatalog;
  });
  const sources = (online: boolean) => [LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online }];
  seedSources(sources(true));
  const studioReads = () => hostReads(fake, "studio");

  const ref = "studio:session";
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);
  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  const readsWarm = studioReads();
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("combobox")).toBeNull());

  // The outage and the return both happen with the picker shut.
  studioOnline = false;
  act(() => seedSources(sources(false)));
  studioOnline = true;
  studioCatalog = { data: [{ provider: "studio-only", model: "renamed" }] };
  act(() => seedSources(sources(true)));

  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(1));
  expect(studioReads()).toBe(readsWarm + 1);
});

// Requirement (d): the availability gate is the owning source's, never the
// local hub's — a local session's picker keeps reading through its cache.
test("a local session's picker still reads through its cache with other hosts configured", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("model/list", () => modelListResponse());
  seedSources([LOCAL_SOURCE, { id: "studio", label: "Studio Mac", kind: "appwire", online: true }]);
  const ref = "local:session";
  render(<ModelSwitch sessionRef={ref} model={testModel({ ref })} />);

  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));
  await user.keyboard("{Escape}");
  await user.click(trigger());
  await waitFor(() => expect(screen.getAllByRole("option")).toHaveLength(3));

  expect(fake.calls.filter((call) => call.method === "model/list")).toHaveLength(1);
});
