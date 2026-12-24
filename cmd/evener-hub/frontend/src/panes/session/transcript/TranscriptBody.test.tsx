import type {
  ItemModel,
  ThreadItem,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  TranscriptProjection,
  TurnModel,
} from "@evener/appwire-client";
import * as appwireClient from "@evener/appwire-client";
import { makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import {
  type NotificationWireCase,
  notificationWireItem,
} from "@evener/appwire-client/testing/notificationWireFixtures";
import {
  subagentOutcomesDelegatesResponse,
  subagentWireStep,
} from "@evener/appwire-client/testing/subagentWireFixtures";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef, type RefObject, StrictMode, useRef, useState } from "react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import {
  outlineHydratorFor,
  resetOutlineTranscriptSyncForTests,
  setTranscriptCachePortForTests,
} from "../../../stores/outlineTranscriptSync";
import { sessionActivitySnapshot } from "../../../stores/sessionActivity";
import { activityClient, activitySummary } from "../../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { MemoryTranscriptCachePort } from "../../../stores/transcriptCachePort";
import { transcriptDisplayStore } from "../../../stores/transcriptDisplay";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { testThread } from "../../../threadTestUtils";
import type { VirtualListHandle } from "../../../widgets";
import * as disclosureModule from "../../../widgets/disclosure/disclosureStore";
import { resetDisclosureStoreForTests, setDisclosureOpen } from "../../../widgets/disclosure/disclosureStore";
import {
  captureTranscriptViews,
  prepareTranscriptViewRemount,
  resetTranscriptViewRegistryForTests,
  restoreTranscriptViews,
  transitionTranscriptViews,
} from "./flow/transcriptViewRegistry";
import * as flowModule from "./flow/useTranscriptScroll";
import * as registrationModule from "./flow/useTranscriptViewRegistration";
import {
  TranscriptBody,
  type TranscriptBodyRow,
  transcriptAnchorEntriesForRows,
  transcriptRowsForProjection,
} from "./TranscriptBody";
import { installTranscriptGeometry } from "./transcriptReadingGeometryTestUtils";
import * as transcriptRowsModule from "./transcriptRows";
import { threadFingerprintForItem } from "./types";

function preset(level: "chat" | "intent" | "tools" | "activity" | "full") {
  return makeTranscriptDisplayConfig({ kind: "preset", level });
}

const fixture = {
  ref: "preview:test",
  threadId: "thread_preview",
  name: "Preview thread",
  status: { type: "idle" },
  modelProvider: "anthropic",
  model: "claude",
  askPending: false,
  pendingEscalations: [],
  turns: [
    {
      id: "turn_1",
      status: "completed",
      items: [
        {
          id: "user_1",
          turnId: "turn_1",
          type: "userMessage",
          text: "Please inspect the project",
          status: "completed",
        },
        {
          id: "tool_1",
          turnId: "turn_1",
          type: "commandExecution",
          text: "",
          toolName: "read_file",
          description: "Inspect the tree",
          output: "tree output",
          status: "completed",
        },
        { id: "agent_1", turnId: "turn_1", type: "agentMessage", text: "The tree is ready", status: "completed" },
      ],
    },
  ],
} as unknown as ThreadModel;

const ordinaryToolFixture = {
  ...fixture,
  cwd: "/workspace",
  turns: [
    {
      id: "ordinary_turn",
      status: "completed",
      items: [
        { id: "ordinary_user", turnId: "ordinary_turn", type: "userMessage", text: "run tools", status: "completed" },
        {
          id: "ordinary_shell",
          turnId: "ordinary_turn",
          type: "commandExecution",
          toolName: "shell",
          description: "Run tests",
          argumentsJSON: '{"command":"cd /workspace && make test"}',
          status: "completed",
        },
        { id: "ordinary_agent", turnId: "ordinary_turn", type: "agentMessage", text: "done", status: "completed" },
        {
          id: "ordinary_read",
          turnId: "ordinary_turn",
          type: "commandExecution",
          toolName: "read_file",
          description: "Read README",
          argumentsJSON: '{"file_path":"/workspace/README.md"}',
          status: "completed",
        },
        { id: "ordinary_agent_2", turnId: "ordinary_turn", type: "agentMessage", text: "read", status: "completed" },
      ],
    },
  ],
} as unknown as ThreadModel;

// A recorded call whose immutable transcript key differs from its item id, so
// Tools names it by the key while Intent names it `intent:<item id>`. Two
// calls stay standalone in Tools (a run needs three) and share one intent
// group, whose closed anchor in Chat names only the first.
const keyedToolFixture = {
  ...fixture,
  turns: [
    {
      id: "turn_keyed",
      status: "completed",
      items: [
        { id: "keyed_user", turnId: "turn_keyed", type: "userMessage", text: "inspect", status: "completed" },
        {
          id: "tool_a",
          transcriptKey: "key-a",
          turnId: "turn_keyed",
          type: "commandExecution",
          text: "",
          toolName: "read_file",
          description: "Inspect the first file",
          output: "first output",
          status: "completed",
        },
        {
          id: "tool_b",
          transcriptKey: "key-b",
          turnId: "turn_keyed",
          type: "commandExecution",
          text: "",
          toolName: "read_file",
          description: "Inspect the second file",
          output: "second output",
          status: "completed",
        },
        { id: "keyed_agent", turnId: "turn_keyed", type: "agentMessage", text: "Done", status: "completed" },
      ],
    },
  ],
} as unknown as ThreadModel;

const crossTurnFixture = {
  ...fixture,
  turns: [
    {
      id: "turn_a",
      status: "completed",
      items: [
        {
          id: "tool_a",
          turnId: "turn_a",
          type: "commandExecution",
          text: "",
          description: "One",
          toolName: "read_file",
          status: "completed",
        },
      ],
    },
    {
      id: "turn_b",
      status: "completed",
      items: [
        {
          id: "tool_b",
          turnId: "turn_b",
          type: "commandExecution",
          text: "",
          description: "Two",
          toolName: "grep_files",
          status: "completed",
        },
      ],
    },
    {
      id: "turn_c",
      status: "completed",
      items: [
        {
          id: "tool_c",
          turnId: "turn_c",
          type: "commandExecution",
          text: "",
          description: "Three",
          toolName: "read_file",
          status: "completed",
        },
        { id: "agent_c", turnId: "turn_c", type: "agentMessage", text: "done", status: "completed" },
      ],
    },
  ],
} as unknown as ThreadModel;

const boundaryFixture = {
  ...fixture,
  turns: [
    {
      id: "turn_before",
      status: "completed",
      items: [
        {
          id: "tool_before",
          turnId: "turn_before",
          type: "commandExecution",
          text: "",
          description: "Solo",
          toolName: "read_file",
          status: "completed",
        },
      ],
    },
    {
      id: "turn_message",
      status: "completed",
      items: [
        { id: "message", turnId: "turn_message", type: "agentMessage", text: "between", status: "completed" },
        {
          id: "tool_after_message",
          turnId: "turn_message",
          type: "commandExecution",
          text: "",
          description: "After message",
          toolName: "read_file",
          status: "completed",
        },
      ],
    },
    {
      id: "turn_critical",
      status: "completed",
      items: [
        {
          id: "critical_tool",
          turnId: "turn_critical",
          type: "warning",
          text: "critical boundary",
          status: "completed",
        },
      ],
    },
    {
      id: "turn_after",
      status: "completed",
      items: [
        {
          id: "tool_after",
          turnId: "turn_after",
          type: "commandExecution",
          text: "",
          description: "After critical",
          toolName: "read_file",
          status: "completed",
        },
      ],
    },
  ],
} as unknown as ThreadModel;

const mixedBoundaryFixture = {
  ...fixture,
  turns: [
    {
      id: "turn_mixed_a",
      status: "completed",
      items: [
        {
          id: "local_intent",
          turnId: "turn_mixed_a",
          type: "commandExecution",
          text: "",
          description: "Local intent",
          toolName: "read_file",
          status: "completed",
        },
        {
          id: "local_critical",
          turnId: "turn_mixed_a",
          type: "warning",
          text: "critical boundary",
          status: "completed",
        },
        {
          id: "cross_a",
          turnId: "turn_mixed_a",
          type: "commandExecution",
          text: "",
          description: "Cross A",
          toolName: "read_file",
          status: "completed",
        },
      ],
    },
    {
      id: "turn_mixed_b",
      status: "completed",
      items: [
        {
          id: "cross_b",
          turnId: "turn_mixed_b",
          type: "commandExecution",
          text: "",
          description: "Cross B",
          toolName: "grep_files",
          status: "completed",
        },
      ],
    },
  ],
} as unknown as ThreadModel;

afterEach(() => {
  cleanup();
  resetTranscriptViewRegistryForTests();
  resetDisclosureStoreForTests();
  vi.restoreAllMocks();
});

let offsetHeightDescriptor: PropertyDescriptor | undefined;

beforeEach(() => {
  offsetHeightDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", { configurable: true, value: 500 });
});

afterEach(() => {
  if (offsetHeightDescriptor) Object.defineProperty(HTMLElement.prototype, "offsetHeight", offsetHeightDescriptor);
});

describe("TranscriptBody", () => {
  test("Chat presents published source without unfolding tool internals", async () => {
    const displayID = "a".repeat(64);
    const text = "<h1>fixture</h1>";
    const request = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(text));
    const turn = fixture.turns[0]!;
    const model = {
      ...fixture,
      turns: [
        {
          ...turn,
          items: [
            ...turn.items,
            { ...turn.items[1]!, id: "display", toolName: "display_html", raw: { version: 1, display_id: displayID } },
          ],
        },
      ],
    };
    const { container } = render(
      <TranscriptBody
        model={model}
        sessionRef={fixture.ref}
        config={preset("chat")}
        surface="preview"
        disclosureScope="chat:display"
      />,
    );
    const pre = await screen.findByText(text);
    expect(pre.closest("[hidden], details:not([open])")).toBeNull();
    expect(container.querySelector("h1")).toBeNull();
    const button = screen.getByRole("heading", { level: 4 }).querySelector("button")!;
    const user = userEvent.setup();
    button.focus();
    await user.keyboard("{Enter}");
    expect(button.getAttribute("aria-expanded")).toBe("false");
    expect(pre.closest("[hidden]")).not.toBeNull();
    await user.keyboard("{Enter}");
    expect(button.getAttribute("aria-expanded")).toBe("true");
    expect(pre.closest("[hidden]")).toBeNull();
    expect(screen.getByText(text)).toBe(pre);
    expect(request).toHaveBeenCalledTimes(1);
  });
  test("renders Intent through one body without raw tool rows", () => {
    render(
      <TranscriptBody model={fixture} config={preset("intent")} surface="preview" disclosureScope="preview:test" />,
    );

    // The intent text renders head + glued final word (ToolRow's .intentTail);
    // assert it through the row rather than getByText, which only matches text
    // contained in one element.
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Inspect the tree");
    expect(screen.getByText("The tree is ready")).toBeTruthy();
    // ToolCallItem renders eagerly inside the intent group (jsdom does not hide
    // <details> children). The body (raw tool output) is still collapsed.
    expect(screen.getByTestId("tool-call-item")).toBeTruthy();
    expect(screen.queryByText("tree output")).toBeNull();
  });

  test.each(["live", "readOnly"] as const)("uses the projected VirtualList for %s", async (surface) => {
    await act(async () =>
      render(
        <TranscriptBody
          model={fixture}
          config={preset("tools")}
          surface={surface}
          disclosureScope={`${surface}:test`}
        />,
      ),
    );

    expect(screen.getByTestId("transcript-virtual-list")).toBeTruthy();
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Inspect the tree");
    expect(screen.getByTestId("tool-call-item")).toBeTruthy();
    expect(
      document.querySelector('[data-view-anchor-id="tool_1"]')?.getAttribute("data-view-anchor-source-index"),
    ).toBe("1");
  });

  test("registers live/read-only bodies but excludes preview", () => {
    const live = render(
      <TranscriptBody model={fixture} config={preset("tools")} surface="live" disclosureScope="live:registered" />,
    );
    expect(captureTranscriptViews().size).toBe(1);
    live.unmount();

    const readOnly = render(
      <TranscriptBody
        model={fixture}
        config={preset("tools")}
        surface="readOnly"
        disclosureScope="readOnly:registered"
      />,
    );
    expect(captureTranscriptViews().size).toBe(1);
    readOnly.unmount();

    render(<TranscriptBody model={fixture} config={preset("tools")} surface="preview" disclosureScope="preview" />);
    expect(captureTranscriptViews().size).toBe(0);
  });

  test("moves focus from a Tools row to its Chat intent proxy", async () => {
    const external = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [600] }));
    try {
      const announce = vi.fn();
      const listRef = createRef<VirtualListHandle>();
      let showChat: () => void = () => {
        throw new Error("focus harness did not mount");
      };
      function FocusHarness() {
        const [config, setConfig] = useState(preset("tools"));
        showChat = () => setConfig(preset("chat"));
        return (
          <TranscriptBody
            model={fixture}
            config={config}
            surface="live"
            disclosureScope="live:focus-fallback"
            viewId="focus-fallback"
            listRef={listRef}
            onAnnounceViewChange={announce}
          />
        );
      }
      render(<FocusHarness />);
      await act(async () => external.notify());
      const tool = await screen.findByTestId("tool-row-trigger");
      tool.focus();
      expect(document.activeElement).toBe(tool);
      expect(document.querySelector('[data-view-anchor-id="tool_1"]')?.contains(tool)).toBe(true);
      const capturedViews = captureTranscriptViews();
      expect([...capturedViews.keys()]).toEqual(["focus-fallback"]);
      expect(capturedViews.get("focus-fallback")?.focusedEntryId).toBe("tool_1");

      act(() => {
        transitionTranscriptViews(showChat, "Chat", {
          fingerprint: "chat",
        });
      });

      const group = await screen.findByTestId("intent-group");
      const summary = group.querySelector(":scope > summary");
      if (!(summary instanceof HTMLElement)) throw new Error("Chat intent group summary did not render");
      await act(async () => external.notify());
      await waitFor(() => expect(document.activeElement).toBe(summary));
      expect(group.hasAttribute("open")).toBe(false);
      expect(announce).toHaveBeenCalledWith("Chat");
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("moves focus from a keyed Tools call to its Intent action", async () => {
    const external = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [900] }));
    try {
      const listRef = createRef<VirtualListHandle>();
      let showIntent: () => void = () => {
        throw new Error("keyed focus harness did not mount");
      };
      function KeyedFocusHarness() {
        const [config, setConfig] = useState(preset("tools"));
        showIntent = () => setConfig(preset("intent"));
        return (
          <TranscriptBody
            model={keyedToolFixture}
            config={config}
            surface="live"
            disclosureScope="live:keyed-focus"
            viewId="keyed-focus"
            listRef={listRef}
          />
        );
      }
      render(<KeyedFocusHarness />);
      await act(async () => external.notify());
      const call = document.querySelector('[data-view-anchor-id="key-b"]');
      if (!(call instanceof HTMLElement)) throw new Error("the keyed Tools call did not render an anchor");
      const trigger = call.querySelector('[data-testid="tool-row-trigger"]');
      if (!(trigger instanceof HTMLElement)) throw new Error("the keyed Tools call did not render a trigger");
      trigger.focus();
      expect(document.activeElement).toBe(trigger);
      expect(captureTranscriptViews().get("keyed-focus")?.focusedEntryId).toBe("key-b");

      // Intent names the same source item intent:<item id>, never the recorded
      // transcript key the Tools row wears.
      act(() => {
        transitionTranscriptViews(showIntent, "Intent", { fingerprint: "intent" });
      });
      await act(async () => external.notify());
      await waitFor(() => {
        expect(document.activeElement).not.toBe(screen.getByRole("region", { name: "Transcript" }));
        expect(document.activeElement?.closest('[data-view-anchor-id="intent:tool_b"]')).not.toBeNull();
      });
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("falls back to the transcript region when Chat hides a keyed Tools call", async () => {
    const external = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [900] }));
    try {
      const listRef = createRef<VirtualListHandle>();
      let showChat: () => void = () => {
        throw new Error("keyed Chat fallback harness did not mount");
      };
      function KeyedChatFallbackHarness() {
        const [config, setConfig] = useState(preset("tools"));
        showChat = () => setConfig(preset("chat"));
        return (
          <TranscriptBody
            model={keyedToolFixture}
            config={config}
            surface="live"
            disclosureScope="live:keyed-chat-fallback"
            viewId="keyed-chat-fallback"
            listRef={listRef}
          />
        );
      }
      render(<KeyedChatFallbackHarness />);
      await act(async () => external.notify());
      const call = document.querySelector('[data-view-anchor-id="key-b"]');
      if (!(call instanceof HTMLElement)) throw new Error("the keyed Tools call did not render an anchor");
      const trigger = call.querySelector('[data-testid="tool-row-trigger"]');
      if (!(trigger instanceof HTMLElement)) throw new Error("the keyed Tools call did not render a trigger");
      trigger.focus();
      expect(document.activeElement).toBe(trigger);

      // Chat folds both actions into one closed group whose own anchor names
      // only the first action. The focused second action is hidden, so focus
      // falls back to the region rather than matching the group by position.
      act(() => {
        transitionTranscriptViews(showChat, "Chat", { fingerprint: "chat" });
      });
      await act(async () => external.notify());
      await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("region", { name: "Transcript" })));
      expect(document.body.contains(trigger)).toBe(false);
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("keeps newly focused Tools content through Chat while the prior display restore is pending", async () => {
    const geometry = { width: 500, viewportHeight: 300, rowHeights: [600] };
    const external = installTranscriptGeometry(() => geometry);
    try {
      const listRef = createRef<VirtualListHandle>();
      let show: (level: "full" | "tools" | "chat") => void = () => {
        throw new Error("pending focus harness did not mount");
      };
      function PendingFocusHarness() {
        const [config, setConfig] = useState(preset("full"));
        show = (level) => setConfig(preset(level));
        return (
          <TranscriptBody
            model={fixture}
            config={config}
            surface="live"
            disclosureScope="live:pending-focus"
            viewId="pending-focus"
            listRef={listRef}
          />
        );
      }
      render(<PendingFocusHarness />);
      await act(async () => external.notify());
      const before = captureTranscriptViews().get("pending-focus");
      expect(before?.readingPoint?.viewportWidth).toBe(500);

      act(() => {
        transitionTranscriptViews(
          () => {
            geometry.width = 480;
            show("tools");
          },
          "Tools",
          { fingerprint: "tools" },
        );
      });
      const tool = screen.getByTestId("tool-row-trigger");
      tool.focus();
      expect(document.activeElement).toBe(tool);
      const during = captureTranscriptViews().get("pending-focus");
      expect(during?.readingPoint).toEqual(before?.readingPoint);
      expect(during?.focusedEntryId).toBe("tool_1");

      act(() => transitionTranscriptViews(() => show("chat"), "Chat", { fingerprint: "chat" }));
      const group = screen.getByTestId("intent-group");
      const summary = group.querySelector(":scope > summary");
      if (!(summary instanceof HTMLElement)) throw new Error("Chat intent group summary did not render");
      await act(async () => external.notify());
      await waitFor(() => expect(document.activeElement).toBe(summary));
      expect(group.hasAttribute("open")).toBe(false);
      expect(document.body.contains(tool)).toBe(false);
    } finally {
      cleanup();
      external.restore();
    }
  });

  test.each(["width", "viewportHeight"] as const)(
    "moves focus to the Chat intent proxy when the display change also changes %s",
    async (dimension) => {
      const geometry = { width: 500, viewportHeight: 300, rowHeights: [600] };
      const external = installTranscriptGeometry(() => geometry);
      try {
        const listRef = createRef<VirtualListHandle>();
        let showChat: () => void = () => {
          throw new Error("focus reflow harness did not mount");
        };
        function FocusReflowHarness() {
          const [config, setConfig] = useState(preset("tools"));
          showChat = () => setConfig(preset("chat"));
          return (
            <TranscriptBody
              model={fixture}
              config={config}
              surface="live"
              disclosureScope={`live:focus-reflow-${dimension}`}
              viewId={`focus-reflow-${dimension}`}
              listRef={listRef}
            />
          );
        }
        render(<FocusReflowHarness />);
        await act(async () => external.notify());
        const tool = await screen.findByTestId("tool-row-trigger");
        tool.focus();
        expect(document.activeElement).toBe(tool);

        act(() => {
          transitionTranscriptViews(
            () => {
              geometry[dimension] += 36;
              showChat();
            },
            "Chat",
            { fingerprint: "chat" },
          );
        });

        const group = await screen.findByTestId("intent-group");
        const summary = group.querySelector(":scope > summary");
        if (!(summary instanceof HTMLElement)) throw new Error("Chat intent group summary did not render");
        await act(async () => external.notify());
        await waitFor(() => expect(document.activeElement).toBe(summary));
        expect(group.hasAttribute("open")).toBe(false);
        expect(document.body.contains(tool)).toBe(false);
      } finally {
        cleanup();
        external.restore();
      }
    },
  );

  test("focuses the Transcript region when a view change removes the focused row", async () => {
    const external = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [600] }));
    try {
      const announce = vi.fn();
      const listRef = createRef<VirtualListHandle>();
      const hiddenTools = makeTranscriptDisplayConfig({
        kind: "custom",
        toolIntent: false,
        toolCalls: false,
        reasoning: false,
        expandByDefault: false,
        thinkingOpenByDefault: false,
      });
      let hideTools: () => void = () => {
        throw new Error("focus fallback harness did not mount");
      };
      function FocusFallbackHarness() {
        const [config, setConfig] = useState(preset("tools"));
        hideTools = () => setConfig(hiddenTools);
        return (
          <TranscriptBody
            model={fixture}
            config={config}
            surface="live"
            disclosureScope="live:focus-region-fallback"
            viewId="focus-region-fallback"
            listRef={listRef}
            onAnnounceViewChange={announce}
          />
        );
      }
      render(<FocusFallbackHarness />);
      await act(async () => external.notify());
      const tool = await screen.findByTestId("tool-row-trigger");
      tool.focus();
      expect(document.activeElement).toBe(tool);
      expect(captureTranscriptViews().get("focus-region-fallback")?.focusedEntryId).toBe("tool_1");

      act(() => {
        transitionTranscriptViews(hideTools, "Custom content", {
          fingerprint: "custom-without-tools",
        });
      });

      await act(async () => external.notify());
      await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("region", { name: "Transcript" })));
      expect(document.body.contains(tool)).toBe(false);
      expect(screen.queryByTestId("tool-call-item")).toBeNull();
      expect(screen.queryByTestId("intent-group")).toBeNull();
      expect(announce).toHaveBeenCalledWith("Custom content");
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("uses normal page flow for preview without an inner virtual scroller", () => {
    render(
      <TranscriptBody model={fixture} config={preset("tools")} surface="preview" disclosureScope="preview:test" />,
    );

    expect(screen.queryByTestId("transcript-virtual-list")).toBeNull();
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Inspect the tree");
  });

  test.each(["live", "readOnly"] as const)(
    "passes initial snapshot inputs to ordinary %s tool rows",
    async (surface) => {
      const getState = vi.spyOn(threadsStore, "getState");
      render(
        <TranscriptBody
          model={ordinaryToolFixture}
          config={preset("tools")}
          surface={surface}
          disclosureScope={`${surface}:ordinary-initial`}
          sessionRef="ordinary:initial"
          sourcePaneId="pane_fixture"
        />,
      );
      let shellRow: HTMLElement | undefined;
      await waitFor(() => {
        shellRow = screen.getAllByTestId("tool-call-item").find((row) => row.textContent?.includes("make test"));
        expect(shellRow).toBeDefined();
      });
      expect(shellRow?.textContent).not.toContain("cd /workspace && make test");
      expect(screen.getByRole("button", { name: "Open beside: README.md" })).toBeTruthy();
      expect(getState).not.toHaveBeenCalled();
    },
  );

  test("refreshes ordinary ask_user suffix, delegate terminal outcome, and keeps a failed row collapsed", async () => {
    const askItem = {
      id: "ordinary_ask",
      turnId: "ask_turn",
      type: "commandExecution",
      toolName: "ask_user",
      description: "Ask about mode",
      argumentsJSON: JSON.stringify({
        questions: [{ header: "Mode", question: "Choose", options: [{ label: "Fast", detail: "" }] }],
      }),
      status: "completed",
    };
    const askBefore = {
      ...ordinaryToolFixture,
      turns: [{ id: "ask_turn", status: "completed", items: [askItem] }],
    } as unknown as ThreadModel;
    const askAfter = {
      ...askBefore,
      turns: [
        {
          id: "ask_turn",
          status: "completed",
          items: [
            askItem,
            {
              id: "answer",
              turnId: "ask_turn",
              type: "userMessage",
              text: "[answers]\n1. [Mode] → Fast",
              status: "completed",
            },
          ],
        },
      ],
    } as unknown as ThreadModel;
    const { rerender } = render(
      <TranscriptBody model={askBefore} config={preset("tools")} surface="preview" disclosureScope="ordinary:ask" />,
    );
    expect(screen.getByTestId("tool-row-summary").textContent).toContain("Asked: [Mode]");
    const askDetails = screen.getByTestId("tool-call-item");
    const askRow = screen.getByTestId("tool-row");
    const askTrigger = screen.getByTestId("tool-row-trigger");
    askTrigger.focus();
    expect(document.activeElement).toBe(askTrigger);
    rerender(
      <TranscriptBody model={askAfter} config={preset("tools")} surface="preview" disclosureScope="ordinary:ask" />,
    );
    expect(screen.getByTestId("tool-row-summary").textContent).toContain("answered: Fast");
    expect(screen.getByTestId("tool-call-item")).toBe(askDetails);
    expect(screen.getByTestId("tool-row")).toBe(askRow);
    expect(screen.getByTestId("tool-row-trigger")).toBe(askTrigger);
    expect(document.activeElement).toBe(askTrigger);

    const delegateItem = {
      id: "ordinary_delegate",
      turnId: "delegate_turn",
      type: "commandExecution",
      text: "",
      toolName: "delegate",
      description: "Inspect a child session",
      argumentsJSON: '{"prompt":"inspect"}',
      output: JSON.stringify({ delegate_id: "dlg_ordinary", status: "running", transcript_ref: "local:child" }),
      status: "completed",
    };
    const delegateBefore = {
      ...ordinaryToolFixture,
      delegates: [{ delegateId: "dlg_ordinary", transcriptRef: "local:child", status: "running", terminal: false }],
      turns: [{ id: "delegate_turn", status: "completed", items: [delegateItem] }],
    } as unknown as ThreadModel;
    const delegateAfter = {
      ...delegateBefore,
      delegates: [
        { delegateId: "dlg_ordinary", transcriptRef: "local:child", status: "done", outcome: "done", terminal: true },
      ],
    } as unknown as ThreadModel;
    rerender(
      <TranscriptBody
        model={delegateBefore}
        config={preset("tools")}
        surface="preview"
        disclosureScope="ordinary:delegate"
        sessionRef="ordinary:delegate"
      />,
    );
    expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
    rerender(
      <TranscriptBody
        model={delegateAfter}
        config={preset("tools")}
        surface="preview"
        disclosureScope="ordinary:delegate"
        sessionRef="ordinary:delegate"
      />,
    );
    expect(threadFingerprintForItem(delegateItem, delegateBefore)).not.toBe(
      threadFingerprintForItem(delegateItem, delegateAfter),
    );
    await waitFor(() => expect(screen.getByRole("img", { name: "Ended" })).toBeTruthy());

    const failed = {
      id: "ordinary_failed",
      turnId: "supersede_turn",
      type: "commandExecution",
      toolName: "shell",
      description: "Retry shell",
      error: "bad",
      prevalOnly: true,
      status: "failed",
    };
    const corrected = {
      id: "ordinary_corrected",
      turnId: "supersede_turn",
      type: "commandExecution",
      toolName: "shell",
      description: "Retry shell",
      status: "completed",
    };
    const supersedeBefore = {
      ...ordinaryToolFixture,
      turns: [{ id: "supersede_turn", status: "completed", items: [failed] }],
    } as unknown as ThreadModel;
    const supersedeAfter = {
      ...supersedeBefore,
      turns: [{ id: "supersede_turn", status: "completed", items: [failed, corrected] }],
    } as unknown as ThreadModel;
    const firstToolExpanded = () =>
      screen
        .getAllByTestId("tool-call-item")[0]
        ?.querySelector('[data-testid="tool-row-body-trigger"]')
        ?.getAttribute("aria-expanded");
    rerender(
      <TranscriptBody
        model={supersedeBefore}
        config={preset("tools")}
        surface="preview"
        disclosureScope="ordinary:supersede"
      />,
    );
    // A failed row is collapsed at tools level (no auto-open)...
    expect(firstToolExpanded()).toBe("false");
    rerender(
      <TranscriptBody
        model={supersedeAfter}
        config={preset("tools")}
        surface="preview"
        disclosureScope="ordinary:supersede"
      />,
    );
    // ...and stays collapsed once the model's next same-tool call lands.
    expect(firstToolExpanded()).toBe("false");
  });

  test("refreshes delegate exhaustion, reason, usage, and run timing without status or outcome changes", async () => {
    const delegateItem = {
      id: "refresh_delegate",
      turnId: "refresh_turn",
      type: "commandExecution",
      text: "",
      toolName: "delegate",
      description: "Inspect a settled child",
      argumentsJSON: '{"prompt":"inspect"}',
      output: JSON.stringify({ delegate_id: "dlg_refresh", status: "done", transcript_ref: "local:child" }),
      status: "completed",
    };
    const settledDelegate = {
      delegateId: "dlg_refresh",
      transcriptRef: "local:child",
      status: "done",
      outcome: "done",
      terminal: true,
      needsAttention: false,
      projectionRevision: 1,
    };
    const rowBefore = {
      ...ordinaryToolFixture,
      delegates: [settledDelegate],
      turns: [{ id: "refresh_turn", status: "completed", items: [delegateItem] }],
    } as unknown as ThreadModel;
    const { rerender } = render(
      <TranscriptBody
        model={rowBefore}
        config={preset("tools")}
        surface="preview"
        disclosureScope="ordinary:refresh"
        sessionRef="ordinary:refresh"
      />,
    );
    const settledLifecycle = screen.getByTestId("subagent-stats");
    expect(settledLifecycle.getAttribute("data-attention")).toBeNull();
    const settledText = settledLifecycle.textContent;

    // Every field the memoized delegate row renders but the old fingerprint
    // omitted: exhaustion evidence, failure reason, usage, run timing, and
    // the reducer's own revision.
    const onlyChange = (changes: Record<string, unknown>): ThreadModel =>
      ({
        ...rowBefore,
        delegates: [{ ...settledDelegate, ...changes }],
      }) as unknown as ThreadModel;
    const before = threadFingerprintForItem(delegateItem, rowBefore);
    let delegateReads = 0;
    const snapshot = {
      ...rowBefore,
      get delegates() {
        delegateReads++;
        return rowBefore.delegates;
      },
    };
    expect(threadFingerprintForItem(delegateItem, snapshot)).toBe(before);
    expect(threadFingerprintForItem({ ...delegateItem, id: "second" }, snapshot)).toBe(before);
    expect(delegateReads).toBe(1);
    expect(threadFingerprintForItem(delegateItem, snapshot, "changed")).not.toBe(before);
    for (const change of [
      { exhaustionBudget: "0 of 3", exhaustionLimit: 3, projectionRevision: 2 },
      { reason: "exhausted", projectionRevision: 2 },
      { usage: { inputTokens: 100, outputTokens: 20 }, projectionRevision: 2 },
      { runStartedAt: "2026-09-10T00:00:00Z", runEndedAt: "2026-09-10T00:01:00Z", projectionRevision: 2 },
    ]) {
      expect(threadFingerprintForItem(delegateItem, onlyChange(change))).not.toBe(before);
    }

    // Pin the tuple's contents, not production timing: a snapshot change
    // limited to the dead plumbing fields (which left the tuple with the
    // card's attention marker) does not move the fingerprint. Production
    // always pairs such a change with a projectionRevision bump - covered
    // by the rerender half below - so this pins that the fields never
    // re-enter the tuple, not that the row never re-renders.
    for (const change of [{ needsAttention: true }, { resumable: false }]) {
      expect(threadFingerprintForItem(delegateItem, onlyChange(change))).toBe(before);
    }

    // A needsAttention flip re-renders nothing the reader can see: the word
    // stays the lifecycle's own.
    const rowAfter = onlyChange({ needsAttention: true, projectionRevision: 2 });
    rerender(
      <TranscriptBody
        model={rowAfter}
        config={preset("tools")}
        surface="preview"
        disclosureScope="ordinary:refresh"
        sessionRef="ordinary:refresh"
      />,
    );
    await waitFor(() => {
      const statsLine = screen.getByTestId("subagent-stats");
      expect(statsLine.getAttribute("data-attention")).toBeNull();
      expect(statsLine.textContent).toBe(settledText);
    });
  });

  test("Tools/Full previews mount item renderers without threadsStore or RPC access", () => {
    const getState = vi.spyOn(threadsStore, "getState");
    const subscribe = vi.spyOn(threadsStore, "subscribe");
    const getInitialState = vi.spyOn(threadsStore, "getInitialState");
    const fake = new FakeClient("ready");
    const request = vi.spyOn(fake, "request");
    render(
      <>
        <TranscriptBody model={fixture} config={preset("tools")} surface="preview" disclosureScope="preview:one" />
        <TranscriptBody model={fixture} config={preset("full")} surface="preview" disclosureScope="preview:two" />
      </>,
    );
    expect(screen.getAllByTestId("tool-call-item").length).toBeGreaterThanOrEqual(2);
    expect(getState).not.toHaveBeenCalled();
    expect(subscribe).not.toHaveBeenCalled();
    expect(getInitialState).not.toHaveBeenCalled();
    expect(request).not.toHaveBeenCalled();
  });

  test("intent-group defaults are not user choices, while summary activation persists by stable scope", () => {
    const intentOpen = makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: false,
      reasoning: false,
      expandByDefault: true,
      thinkingOpenByDefault: true,
    });
    const intentClosed = makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: false,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    });
    const { rerender } = render(
      <TranscriptBody model={fixture} config={intentOpen} surface="preview" disclosureScope="preview:single" />,
    );
    const single = screen.getAllByTestId("intent-group")[0];
    if (single === undefined) throw new Error("single-turn intent group did not render");
    expect(single).toBeTruthy();
    expect(single.hasAttribute("open")).toBe(true);

    rerender(
      <TranscriptBody model={fixture} config={intentClosed} surface="preview" disclosureScope="preview:single" />,
    );
    expect(single.hasAttribute("open")).toBe(false);
    const singleSummary = single.querySelector("summary");
    if (singleSummary === null) throw new Error("single-turn intent summary did not render");
    fireEvent.click(singleSummary);
    expect(single.hasAttribute("open")).toBe(true);

    rerender(
      <TranscriptBody model={fixture} config={intentClosed} surface="preview" disclosureScope="preview:single" />,
    );
    expect(single.hasAttribute("open")).toBe(true);

    render(
      <TranscriptBody
        model={crossTurnFixture}
        config={preset("intent")}
        surface="preview"
        disclosureScope="preview:cross"
      />,
    );
    const crossGroup = screen.getAllByTestId("intent-group").at(-1);
    if (crossGroup === undefined) throw new Error("cross-turn intent group did not render");
    expect(crossGroup?.parentElement?.getAttribute("data-transcript-row-id")).toBe("intent-group:intent:tool_a");
    expect(crossGroup?.hasAttribute("open")).toBe(true);
    const crossSummary = crossGroup.querySelector("summary");
    if (crossSummary === null) throw new Error("cross-turn intent summary did not render");
    fireEvent.click(crossSummary);
    expect(crossGroup?.hasAttribute("open")).toBe(false);
    expect(single.hasAttribute("open")).toBe(true);
  });

  test("coalesces intent-only actions across adjacent turns into one stable virtual row", async () => {
    const { rerender } = await act(async () =>
      render(
        <TranscriptBody
          model={crossTurnFixture}
          config={preset("intent")}
          surface="live"
          disclosureScope="live:cross-turn"
        />,
      ),
    );

    const group = screen.getAllByTestId("intent-group");
    expect(group).toHaveLength(1);
    expect(group[0]?.textContent).toContain("3 actions");
    expect(group[0]?.textContent).toContain("One");
    expect(group[0]?.textContent).toContain("Two");
    expect(group[0]?.textContent).toContain("Three");
    // ToolCallItem renders eagerly inside the intent group (jsdom does not hide
    // <details> children), so 3 tool-call-items are present for 3 coalesced actions.
    expect(screen.getAllByTestId("tool-call-item")).toHaveLength(3);
    const bodyRows = screen.getAllByTestId("transcript-row");
    // The coalesced group is its own virtual row, ahead of the turn's reply.
    expect(bodyRows.map((row) => row.getAttribute("data-row-id"))).toEqual(["intent-group:intent:tool_a", "agent_c"]);
    expect(
      document.querySelector('[data-view-anchor-id="intent:tool_b"]')?.getAttribute("data-view-anchor-turn-id"),
    ).toBe("turn_b");

    const rowIds = screen.getAllByTestId("transcript-row").map((row) => row.getAttribute("data-row-id"));
    await act(async () =>
      rerender(
        <TranscriptBody
          model={crossTurnFixture}
          config={preset("intent")}
          surface="live"
          disclosureScope="live:cross-turn"
        />,
      ),
    );
    expect(screen.getAllByTestId("transcript-row").map((row) => row.getAttribute("data-row-id"))).toEqual(rowIds);
  });

  test("a growing cross-turn group keeps its first-action row identity and manually closed state (catches last-id row key)", () => {
    const config = makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: true,
      toolCalls: false,
      reasoning: false,
      expandByDefault: true,
      thinkingOpenByDefault: true,
    });
    const initial = { ...crossTurnFixture, turns: crossTurnFixture.turns.slice(0, 2) } as ThreadModel;
    const finalTurn = crossTurnFixture.turns[2];
    if (finalTurn === undefined || finalTurn.items[0] === undefined)
      throw new Error("cross-turn stream fixture is incomplete");
    const streamed = {
      ...crossTurnFixture,
      turns: [...initial.turns, { ...finalTurn, items: [finalTurn.items[0]] }],
    } as ThreadModel;
    const { rerender } = render(
      <TranscriptBody model={initial} config={config} surface="preview" disclosureScope="preview:cross-stream" />,
    );
    const group = screen.getByTestId("intent-group");
    const row = group.closest<HTMLElement>('[data-testid="transcript-row"]');
    if (row === null) throw new Error("intent group row did not render");
    const rowId = row.getAttribute("data-row-id");
    const summary = group.querySelector("summary");
    if (summary === null) throw new Error("cross-turn streaming summary did not render");
    expect(group.hasAttribute("open")).toBe(true);
    fireEvent.click(summary);
    expect(group.hasAttribute("open")).toBe(false);

    rerender(
      <TranscriptBody model={streamed} config={config} surface="preview" disclosureScope="preview:cross-stream" />,
    );

    expect(group.closest('[data-testid="transcript-row"]')).toBe(row);
    expect(row.getAttribute("data-row-id")).toBe(rowId);
    expect(screen.getByTestId("intent-group")).toBe(group);
    expect(group.textContent).toContain("3 actions");
    expect(group.hasAttribute("open")).toBe(false);
  });

  test("a terminal one-turn intent row extends across a streamed second turn without remounting", async () => {
    const initialTurn = crossTurnFixture.turns[0];
    const streamedTurn = crossTurnFixture.turns[1];
    if (initialTurn === undefined || streamedTurn === undefined) throw new Error("streaming fixture is incomplete");
    const initial = { ...crossTurnFixture, turns: [{ ...initialTurn, durationMs: 1500 }] } as ThreadModel;
    const streamed = {
      ...crossTurnFixture,
      turns: [
        { ...initialTurn, durationMs: 1500 },
        { ...streamedTurn, durationMs: 2500 },
      ],
    } as ThreadModel;
    const config = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }, { roundTimings: true });
    const { rerender } = await act(async () =>
      render(
        <TranscriptBody
          model={initial}
          config={config}
          surface="live"
          disclosureScope="live:one-to-two-turns"
          showSeenDividerTurnId="turn_a"
        />,
      ),
    );
    const group = screen.getByTestId("intent-group");
    const row = group.closest<HTMLElement>('[data-testid="transcript-row"]');
    if (row === null) throw new Error("intent group row did not render");
    const divider = screen.getByTestId("seen-divider");
    const separator = screen.getByTestId("turn-separator");
    const firstAnchor = document.querySelector('[data-view-anchor-id="intent:tool_a"]');
    if (!(firstAnchor instanceof HTMLElement)) throw new Error("first streaming intent anchor did not render");
    const summary = group.querySelector(":scope > summary");
    if (!(summary instanceof HTMLElement)) throw new Error("one-turn intent summary did not render");
    expect(row.getAttribute("data-row-id")).toBe("intent-group:intent:tool_a");
    expect(divider.compareDocumentPosition(group) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(group.compareDocumentPosition(separator) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    const separatorBefore = separator.textContent;
    expect(firstAnchor.getAttribute("data-view-anchor-source-index")).toBe("0");
    // Closed, the group mounts no entries and is itself the alias anchor for them.
    expect(firstAnchor).toBe(group.parentElement);
    expect(firstAnchor.getAttribute("data-view-anchor-members")).toBe("intent:tool_a");
    expect(group.querySelector("[data-view-anchor-id]")).toBeNull();
    expect(group.hasAttribute("open")).toBe(false);
    await act(async () => fireEvent.click(summary));
    expect(group.hasAttribute("open")).toBe(true);
    const openAnchor = document.querySelector('[data-view-anchor-id="intent:tool_a"]');
    if (!(openAnchor instanceof HTMLElement)) throw new Error("open intent entry anchor did not render");
    expect(group.contains(openAnchor)).toBe(true);

    await act(async () =>
      rerender(
        <TranscriptBody
          model={streamed}
          config={config}
          surface="live"
          disclosureScope="live:one-to-two-turns"
          showSeenDividerTurnId="turn_a"
        />,
      ),
    );

    expect(group.closest('[data-testid="transcript-row"]')).toBe(row);
    expect(row.getAttribute("data-row-id")).toBe("intent-group:intent:tool_a");
    expect(screen.getByTestId("intent-group")).toBe(group);
    expect(group.querySelectorAll('[data-testid="tool-call-item"]')).toHaveLength(2);
    expect(group.hasAttribute("open")).toBe(true);
    expect(group.parentElement?.getAttribute("data-transcript-source-turn-ids")).toBe("turn_a,turn_b");
    expect(screen.getByTestId("seen-divider")).toBe(divider);
    expect(divider.compareDocumentPosition(group) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    // The first turn folds into the grown group, so its own footer separator
    // goes away and the group's last turn carries the single remaining one.
    const streamedSeparators = screen.getAllByTestId("turn-separator");
    expect(streamedSeparators).toHaveLength(1);
    const streamedSeparator = streamedSeparators[0];
    if (streamedSeparator === undefined) throw new Error("streamed separator did not render");
    expect(group.compareDocumentPosition(streamedSeparator) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    // The separator now reports the streamed turn, not the first one.
    expect(streamedSeparator.textContent).not.toBe(separatorBefore);
    expect(document.querySelector('[data-view-anchor-id="intent:tool_a"]')).toBe(openAnchor);
    expect(openAnchor.getAttribute("data-view-anchor-source-index")).toBe("0");
    expect(
      document.querySelector('[data-view-anchor-id="intent:tool_b"]')?.getAttribute("data-view-anchor-source-index"),
    ).toBe("1");
  });

  test("an actions-only failed turn renders one end cap after its terminal intent group", () => {
    const failed = {
      ...fixture,
      turns: [
        {
          id: "failed_actions_only",
          status: "failed",
          error: { message: "Actions-only turn failed" },
          items: [
            {
              id: "failed_action",
              turnId: "failed_actions_only",
              type: "commandExecution",
              toolName: "shell",
              description: "Run the failing action",
              status: "completed",
            },
          ],
        },
      ],
    } as unknown as ThreadModel;
    render(
      <TranscriptBody model={failed} config={preset("chat")} surface="preview" disclosureScope="failure:actions" />,
    );

    const group = screen.getByTestId("intent-group");
    const failures = screen.getAllByTestId("turn-failure");
    expect(failures).toHaveLength(1);
    const failure = failures[0];
    if (failure === undefined) throw new Error("actions-only failure end cap did not render");
    expect(group.compareDocumentPosition(failure) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  test("a failed turn with earlier visible content renders one end cap after its terminal intent group", () => {
    const failed = {
      ...fixture,
      turns: [
        {
          id: "failed_with_message",
          status: "failed",
          error: { message: "Message turn failed" },
          items: [
            {
              id: "failed_message",
              turnId: "failed_with_message",
              type: "agentMessage",
              text: "Visible before the action",
              status: "completed",
            },
            {
              id: "failed_after_message",
              turnId: "failed_with_message",
              type: "commandExecution",
              toolName: "shell",
              description: "Run after the message",
              status: "completed",
            },
          ],
        },
      ],
    } as unknown as ThreadModel;
    render(
      <TranscriptBody model={failed} config={preset("chat")} surface="preview" disclosureScope="failure:message" />,
    );

    const message = screen.getByText("Visible before the action");
    const group = screen.getByTestId("intent-group");
    const failures = screen.getAllByTestId("turn-failure");
    expect(failures).toHaveLength(1);
    const failure = failures[0];
    if (failure === undefined) throw new Error("message failure end cap did not render");
    expect(message.compareDocumentPosition(group) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(group.compareDocumentPosition(failure) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  test("a renderable failed-turn end cap is a grouping boundary between adjacent intent runs", () => {
    const action = (id: string, turnId: string, description: string) => ({
      id,
      turnId,
      type: "commandExecution",
      toolName: "shell",
      description,
      status: "completed",
    });
    const failedBoundary = {
      ...fixture,
      turns: [
        { id: "clean_before", status: "completed", items: [action("clean_action", "clean_before", "Before")] },
        {
          id: "failed_boundary",
          status: "failed",
          error: { message: "Boundary turn failed" },
          items: [action("boundary_action", "failed_boundary", "Boundary")],
        },
        { id: "clean_after", status: "completed", items: [action("after_action", "clean_after", "After")] },
      ],
    } as unknown as ThreadModel;
    render(
      <TranscriptBody
        model={failedBoundary}
        config={preset("chat")}
        surface="preview"
        disclosureScope="failure:boundary"
      />,
    );

    const groups = screen.getAllByTestId("intent-group");
    expect(groups).toHaveLength(3);
    for (const group of groups) fireEvent.click(group.querySelector("summary")!);
    // One action per group, each the fixture's own description, in order.
    expect(groups.map((group) => group.querySelectorAll('[data-testid="tool-call-item"]').length)).toEqual([1, 1, 1]);
    expect(groups.map((group) => group.querySelector('[data-testid="tool-row-intent"]')?.textContent)).toEqual([
      "Before",
      "Boundary",
      "After",
    ]);
    const boundaryGroup = groups[1];
    const afterGroup = groups[2];
    if (boundaryGroup === undefined || afterGroup === undefined)
      throw new Error("failure boundary groups did not render");
    const failure = screen.getByTestId("turn-failure");
    expect(boundaryGroup.compareDocumentPosition(failure) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
    expect(failure.compareDocumentPosition(afterGroup) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  test("does not merge intents across visible message or critical boundaries", () => {
    render(
      <TranscriptBody
        model={boundaryFixture}
        config={preset("intent")}
        surface="preview"
        disclosureScope="preview:boundaries"
      />,
    );

    const groups = screen.getAllByTestId("intent-group");
    expect(groups).toHaveLength(3);
    expect(groups.map((group) => group.textContent)).toEqual(
      expect.arrayContaining(["1 actionSolo", "1 actionAfter message", "1 actionAfter critical"]),
    );
    expect(screen.getByTestId("warning-item")).toBeTruthy();
  });

  test("preserves a local intent before a critical boundary while coalescing only the suffix across turns", () => {
    render(
      <TranscriptBody
        model={mixedBoundaryFixture}
        config={preset("intent")}
        surface="preview"
        disclosureScope="preview:mixed-boundary"
      />,
    );

    const groups = screen.getAllByTestId("intent-group");
    expect(groups).toHaveLength(2);
    expect(groups[0]?.textContent).toContain("Local intent");
    expect(groups[1]?.textContent).toContain("2 actions");
    expect(groups[1]?.textContent).toContain("Cross A");
    expect(groups[1]?.textContent).toContain("Cross B");
    expect(screen.getByTestId("warning-item")).toBeTruthy();

    const bodyText = screen.getByTestId("transcript-preview-flow").textContent ?? "";
    expect(bodyText.indexOf("Local intent")).toBeLessThan(bodyText.indexOf("critical boundary"));
    expect(bodyText.indexOf("critical boundary")).toBeLessThan(bodyText.indexOf("Cross A"));
    expect(screen.queryAllByTestId("intent-group")).toHaveLength(2);
  });
});

describe("trailingRow", () => {
  test("renders the trailing row as the last virtual transcript row on the live surface", async () => {
    await act(async () =>
      render(
        <TranscriptBody
          model={fixture}
          config={preset("tools")}
          surface="live"
          disclosureScope="live:trailing-row"
          trailingRow={{ id: "live-edge", content: <div data-testid="trailing-sentinel">Answer me</div> }}
        />,
      ),
    );

    const rows = screen.getAllByTestId("transcript-row");
    expect(rows.map((row) => row.getAttribute("data-row-id"))).toEqual(["user_1", "tool_1", "agent_1", "live-edge"]);
    const last = rows.at(-1);
    expect(last?.getAttribute("data-row-id")).toBe("live-edge");
    const sentinel = screen.getByTestId("trailing-sentinel");
    expect(last?.contains(sentinel)).toBe(true);
  });

  test("a rerender keeps the trailing row's identity stable and after every transcript row", async () => {
    const config = preset("tools");
    const heights = [100, 100, 100, 100, 0];
    const external = installTranscriptGeometry(() => ({ width: 480, viewportHeight: 500, rowHeights: heights }));
    const first = vi.fn();
    const current = vi.fn();
    const body = (version: number, onMeasurementsChange: () => void) => (
      <TranscriptBody
        model={fixture}
        config={config}
        surface="live"
        disclosureScope="live:trailing-row-stable"
        onMeasurementsChange={onMeasurementsChange}
        trailingRow={{ id: "live-edge", content: <div data-testid="trailing-sentinel" data-version={version} /> }}
      />
    );
    try {
      const { rerender } = render(body(1, first));
      await act(async () => external.notify());
      const before = screen.getAllByTestId("transcript-row").map((row) => row.getAttribute("data-row-id"));
      const sentinel = screen.getByTestId("trailing-sentinel");
      first.mockClear();
      rerender(body(2, current));
      expect(screen.getAllByTestId("transcript-row").map((row) => row.getAttribute("data-row-id"))).toEqual(before);
      expect(screen.getByTestId("trailing-sentinel")).toBe(sentinel);
      expect(sentinel.dataset.version).toBe("2");
      expect(current).not.toHaveBeenCalled();
      heights[3] = 240;
      await act(async () => external.notify());
      expect(current).toHaveBeenCalled();
      expect(first).not.toHaveBeenCalled();
    } finally {
      external.restore();
    }
  });

  test("omitting trailingRow renders exactly the transcript rows", async () => {
    await act(async () =>
      render(
        <TranscriptBody model={fixture} config={preset("tools")} surface="live" disclosureScope="live:no-trailing" />,
      ),
    );
    const rows = screen.getAllByTestId("transcript-row");
    expect(rows.map((row) => row.getAttribute("data-row-id"))).toEqual(["user_1", "tool_1", "agent_1"]);
    expect(rows.some((row) => row.getAttribute("data-row-id") === "live-edge")).toBe(false);
  });
});

describe("append height stability", () => {
  // Long enough that the row height estimate differs between the reading
  // width and the estimator's no-port fallback width.
  const LONG_TEXT = "word ".repeat(800);

  function manyTurns(turns: number): ThreadModel {
    return {
      ...fixture,
      turns: Array.from({ length: turns }, (_, turn) => ({
        id: `turn_${turn}`,
        status: "completed",
        items: [
          {
            id: `agent_${turn}`,
            turnId: `turn_${turn}`,
            type: "agentMessage",
            text: `reply ${turn} ${LONG_TEXT}`,
            status: "completed",
          },
        ],
      })),
    } as unknown as ThreadModel;
  }

  test("offscreen estimates share the current port width on each render", async () => {
    const turns = 100;
    const model = manyTurns(turns);
    const geometry = { width: 960, viewportHeight: 300, rowHeights: Array.from({ length: turns }, () => 5000) };
    const external = installTranscriptGeometry(() => geometry);
    const listRef = createRef<VirtualListHandle>();
    const body = () => (
      <TranscriptBody
        model={model}
        config={preset("chat")}
        surface="live"
        disclosureScope="live:width"
        listRef={listRef}
      />
    );
    try {
      const { rerender } = render(body());
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");
      await act(async () => rerender(body()));
      const wide = port.scrollHeight;
      const reads = vi.spyOn(port, "clientWidth", "get");
      geometry.width = 480;
      await act(async () => rerender(body()));
      expect(port.scrollHeight).toBeGreaterThan(wide);
      expect(reads.mock.calls.length).toBeLessThan(turns / 2);

      // Leave measured rows offscreen, then resize without a parent render.
      await act(async () => external.notify());
      await act(async () => {
        port.scrollTop = port.scrollHeight / 2;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      const narrow = port.scrollHeight;
      geometry.width = 800;
      await act(async () => external.notify());
      expect(port.scrollHeight).toBeLessThan(narrow);
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("appending a turn never shrinks the transcript's scrollable height", async () => {
    const geometry = {
      width: 480,
      viewportHeight: 300,
      rowHeights: Array.from({ length: 400 }, () => 5000),
    };
    const external = installTranscriptGeometry(() => geometry);
    const listRef = createRef<VirtualListHandle>();
    try {
      const body = (model: ThreadModel) => (
        <TranscriptBody
          model={model}
          config={preset("chat")}
          surface="live"
          disclosureScope="live:append-height"
          listRef={listRef}
        />
      );
      const { rerender } = render(body(manyTurns(20)));
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");
      const sizerHeight = () => Number.parseFloat((port.firstElementChild as HTMLElement).style.height);

      // Measure the end window, then leave those rows cached and unmounted at
      // the top. Appending rows adds height; re-seeding the cached rows at the
      // fallback width would instead shrink them.
      await act(async () => {
        port.scrollTop = port.scrollHeight - port.clientHeight;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      await act(async () => {
        port.scrollTop = 0;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      const before = sizerHeight();

      await act(async () => rerender(body(manyTurns(21))));

      expect(sizerHeight()).toBeGreaterThan(before);
    } finally {
      cleanup();
      external.restore();
    }
  });
});

describe("trailingRow scroll coordination", () => {
  test("the view registration's rendered row count includes the trailing row", async () => {
    const realRegistration = registrationModule.useTranscriptViewRegistration;
    const capturedCounts: Array<number | undefined> = [];
    const spy = vi
      .spyOn(registrationModule, "useTranscriptViewRegistration")
      .mockImplementation((options: Parameters<typeof realRegistration>[0]) => {
        capturedCounts.push(options.renderedRowCount);
        return realRegistration(options);
      });
    try {
      await act(async () =>
        render(
          <TranscriptBody
            model={fixture}
            config={preset("tools")}
            surface="live"
            disclosureScope="live:trailing-count"
            trailingRow={{ id: "live-edge", content: <div data-testid="trailing-sentinel" /> }}
          />,
        ),
      );
      // Every transcript row + the synthetic trailing row + the end inset
      // row: the inset is always last (the floating-composer reserve on the
      // phone), so following-bottom view's restore target of
      // renderedRowCount - 1 lands on it - showing the last turn clear of the
      // composer - and the count must cover both synthetic rows or the dock
      // restores one row short.
      const renderedRows = screen.getAllByTestId("transcript-row");
      expect(capturedCounts.at(-1)).toBe(renderedRows.length + 1);
    } finally {
      spy.mockRestore();
    }
  });
});

describe("prepared view", () => {
  test("consumes a prepared view without re-deriving it", async () => {
    const project = vi.spyOn(appwireClient, "projectThread");
    const projection = appwireClient.projectThread(fixture, preset("tools"));
    const rows = transcriptRowsForProjection(projection);
    const anchorEntries = transcriptAnchorEntriesForRows(rows);
    project.mockClear();

    await act(async () =>
      render(
        <TranscriptBody
          model={fixture}
          config={preset("tools")}
          preparedView={{ projection, rows, anchorEntries }}
          surface="live"
          disclosureScope="live:prepared"
        />,
      ),
    );

    expect(project).not.toHaveBeenCalled();
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Inspect the tree");
  });

  test("consumes a prepared view without re-deriving rows when its seen divider matches", async () => {
    const project = vi.spyOn(appwireClient, "projectThread");
    const deriveRows = vi.spyOn(transcriptRowsModule, "transcriptRowsForProjection");
    const projection = appwireClient.projectThread(fixture, preset("tools"));
    const rows = transcriptRowsForProjection(projection, "turn_1");
    const anchorEntries = transcriptAnchorEntriesForRows(rows);
    project.mockClear();
    deriveRows.mockClear();

    try {
      await act(async () =>
        render(
          <TranscriptBody
            model={fixture}
            config={preset("tools")}
            preparedView={{ projection, rows, anchorEntries, seenDividerTurnId: "turn_1" }}
            showSeenDividerTurnId="turn_1"
            surface="live"
            disclosureScope="live:prepared-divider"
          />,
        ),
      );

      expect(project).not.toHaveBeenCalled();
      expect(deriveRows).not.toHaveBeenCalled();
      expect(screen.getByTestId("seen-divider")).toBeTruthy();
    } finally {
      project.mockRestore();
      deriveRows.mockRestore();
    }
  });

  test("a caller without a prepared view still derives its own (preview/read-only unchanged)", () => {
    const project = vi.spyOn(appwireClient, "projectThread");

    render(
      <TranscriptBody model={fixture} config={preset("tools")} surface="preview" disclosureScope="preview:own-view" />,
    );

    expect(project).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Inspect the tree");
  });
});

describe("coalesced group disclosure migration", () => {
  test("splitting a cross-turn intent group preserves the surviving leader's explicit disclosure choice", async () => {
    const config = preset("chat");
    const { rerender } = await act(async () =>
      render(
        <TranscriptBody model={crossTurnFixture} config={config} surface="live" disclosureScope="live:split-intent" />,
      ),
    );
    const initialGroup = screen.getByTestId("intent-group");
    expect(initialGroup.hasAttribute("open")).toBe(false);
    const summary = initialGroup.querySelector("summary");
    if (summary === null) throw new Error("intent group summary did not render");
    fireEvent.click(summary);
    expect(initialGroup.hasAttribute("open")).toBe(true);

    // Stamping the second member turn failed splits the single cross-turn run
    // into the surviving leader (turn_a) and a new tail group (turn_b + turn_c).
    const splitFixture = {
      ...crossTurnFixture,
      turns: crossTurnFixture.turns.map((turn) =>
        turn.id === "turn_b" ? { ...turn, status: "failed", error: { message: "tool failed" } } : turn,
      ),
    } as unknown as ThreadModel;

    await act(async () =>
      rerender(
        <TranscriptBody model={splitFixture} config={config} surface="live" disclosureScope="live:split-intent" />,
      ),
    );

    const groups = screen.getAllByTestId("intent-group");
    expect(groups.length).toBeGreaterThanOrEqual(2);
    const leader = groups.find(
      (el) => el.parentElement?.getAttribute("data-transcript-row-id") === "intent-group:intent:tool_a",
    );
    const tail = groups.find(
      (el) => el.parentElement?.getAttribute("data-transcript-row-id") === "intent-group:intent:tool_b",
    );
    if (leader === undefined || tail === undefined) throw new Error("split intent groups did not render");
    expect(leader.hasAttribute("open")).toBe(true);
    expect(tail.hasAttribute("open")).toBe(false);
  });
});

describe("row disclosure defaults", () => {
  // A scope's baseline inventory names the row's own id (beginBaseline stores
  // raw ids), so the height context must ask for the default with that same
  // id - never one already scoped, which no inventory entry can match.
  test("an intent group's height context resolves its default from the row id", async () => {
    const items = ["a", "b"].map(
      (id) =>
        ({
          id,
          turnId: "turn_intent",
          type: "commandExecution",
          text: "",
          toolName: "shell",
          description: `Look at ${id}`,
          status: "completed",
        }) as ItemModel,
    );
    const source = { id: "turn_intent", status: "completed", items } as TurnModel;
    const entries = items.map((item, sourceIndex) => ({
      kind: "intent" as const,
      id: `intent:${item.id}` as const,
      turnId: "turn_intent",
      sourceIndex,
      sourceItemId: item.id,
      rationale: "",
      failed: false,
      item,
    }));
    const projection = {
      turns: [{ id: "turn_intent", source, entries, visibleItems: items }],
      metadata: {},
      eligibleDisclosureIds: [],
    } as unknown as TranscriptProjection;
    const rows = transcriptRowsForProjection(projection);
    const group = rows.find((row) => row.kind === "intentGroup");
    if (group === undefined) throw new Error("the projection produced no intent group row");
    const defaults = vi.spyOn(disclosureModule, "disclosureDefault");
    try {
      await act(async () =>
        render(
          <TranscriptBody
            model={{ ...fixture, turns: [source] } as unknown as ThreadModel}
            config={preset("chat")}
            preparedView={{ projection, rows, anchorEntries: transcriptAnchorEntriesForRows(rows) }}
            surface="live"
            disclosureScope="live:intent-default"
          />,
        ),
      );
      // The height context and the rendered group both resolve this one
      // disclosure's default, and both must name the id its baseline uses.
      const resolvedIds = defaults.mock.calls.map(([, id]) => id);
      expect(resolvedIds.length).toBeGreaterThan(0);
      expect(new Set(resolvedIds)).toEqual(new Set([group.id]));
    } finally {
      defaults.mockRestore();
    }
  });
});

test.each([
  ["retained completion", "done"],
  ["new run", "running"],
  ["wrong owner", "unknown"],
  ["wrong child", "unknown"],
  ["ambiguous child", "unknown"],
  ["missing delegate", "unknown"],
] as const)("retained delegate receipt uses current activity authority: %s", async (scenario, expectedKind) => {
  const response = subagentOutcomesDelegatesResponse();
  const reported = response.delegates.find((row) => row.delegateId === "dlg_reported");
  if (!reported) throw new Error("recorded reported delegate missing");
  if (scenario === "new run")
    Object.assign(reported, {
      runGeneration: reported.runGeneration + 1,
      status: "running",
      lifecycle: "running",
      terminal: false,
    });
  if (scenario === "wrong owner") reported.ownerRef = "local:other";
  if (scenario === "ambiguous child") response.delegates.push({ ...reported, childRef: "local:other-child" });
  if (scenario === "missing delegate") response.delegates = response.delegates.filter((row) => row !== reported);
  const recorded = subagentWireStep("call_delegate_1");
  if (scenario === "wrong child") reported.childRef = "local:wrong-child";
  const receipt = {
    ...recorded,
    output: JSON.stringify({
      ...JSON.parse(recorded.output ?? "{}"),
      delegate_id: reported.delegateId,
      transcript_ref: scenario === "wrong child" ? "local:child-dlg_reported" : reported.childRef,
    }),
  };
  const client = activityClient();
  client.on("evener/thread/delegates/list", ({ scope }) => ({
    ...response,
    context: { ...response.context, availability: "retained" },
    scope: scope ?? "subtree",
  }));
  client.on("evener/thread/activity/read", ({ scope }) => ({
    ...activitySummary(response.context.ref, scope),
    context: response.context,
  }));
  client.on("evener/thread/jobs/list", () => ({
    context: response.context,
    scope: "session",
    jobs: [],
    page: { complete: true, issues: [] },
  }));
  const model: ThreadModel = {
    ...fixture,
    ref: response.context.ref,
    delegates: undefined,
    turns: [{ id: receipt.turnId, status: "completed", items: [receipt] }],
  };
  connectionStore.setState({ client, state: "ready" });
  try {
    render(
      <TranscriptBody
        model={model}
        config={preset("tools")}
        surface="preview"
        sessionRef={response.context.ref}
        disclosureScope="retained:delegate"
      />,
    );
    await waitFor(() =>
      expect(sessionActivitySnapshot(client, response.context.ref, "subtree")?.delegates.rows).toHaveLength(
        response.delegates.length,
      ),
    );
    await waitFor(() =>
      expect(screen.getByTestId("delegate-status-word").getAttribute("data-kind")).toBe(expectedKind),
    );
    const bodyId = screen.getByTestId("tool-call-body").id;
    const toggle = screen.getByTestId("tool-row").querySelector(`button[aria-controls="${bodyId}"]`);
    if (!toggle) throw new Error("delegate disclosure missing");
    fireEvent.click(toggle);
    expect(screen.getByTestId("delegate-lifecycle").getAttribute("data-kind")).toBe(expectedKind);
    expect(client.calls.filter((call) => call.method === "thread/read").map((call) => call.params)).toEqual([
      { ref: response.context.ref, includeTurns: false, subscribe: true, replaceSubscription: false },
    ]);
  } finally {
    cleanup();
    resetConnectionStoreForTests();
  }
});

// Real Body + registry + ordinary parent coordinator + TanStack VirtualList.
// jsdom supplies no layout: only browser geometry and native resize delivery
// are controlled here. No Evener component, hook, registry or widget is mocked.
describe("retained transcript placement", () => {
  let rowHeight: number;
  const descriptors = new Map<string, PropertyDescriptor | undefined>();
  const observers = new Set<GeometryObserver>();
  class GeometryObserver {
    readonly elements = new Set<Element>();
    constructor(readonly callback: ResizeObserverCallback) {
      observers.add(this);
    }
    observe(element: Element) {
      this.elements.add(element);
    }
    unobserve(element: Element) {
      this.elements.delete(element);
    }
    disconnect() {
      this.elements.clear();
      observers.delete(this);
    }
  }
  const longModel = {
    ...fixture,
    turns: [
      {
        id: "long-turn",
        status: "completed",
        items: [
          {
            id: "long-message",
            turnId: "long-turn",
            type: "agentMessage",
            text: "Long assistant reply",
            status: "completed",
          },
        ],
      },
    ],
  } as ThreadModel;

  function isPort(element: HTMLElement) {
    return element.parentElement?.dataset.testid === "transcript-virtual-list";
  }
  function rect(top: number, height: number): DOMRect {
    return { x: 0, y: top, top, bottom: top + height, left: 0, right: 490, width: 490, height, toJSON: () => ({}) };
  }
  beforeEach(() => {
    rowHeight = 4368;
    for (const property of [
      "offsetHeight",
      "offsetWidth",
      "clientWidth",
      "clientHeight",
      "scrollHeight",
      "getBoundingClientRect",
      "scrollTo",
    ]) {
      descriptors.set(property, Object.getOwnPropertyDescriptor(HTMLElement.prototype, property));
    }
    Object.defineProperties(HTMLElement.prototype, {
      offsetHeight: {
        configurable: true,
        get() {
          return this.hasAttribute("data-index") ? rowHeight : 656;
        },
      },
      offsetWidth: {
        configurable: true,
        get() {
          return 490;
        },
      },
      clientWidth: {
        configurable: true,
        get() {
          return isPort(this) ? 490 : 0;
        },
      },
      clientHeight: {
        configurable: true,
        get() {
          return isPort(this) ? 656 : 0;
        },
      },
      scrollHeight: {
        configurable: true,
        get() {
          return isPort(this) ? Math.max(656, Number.parseFloat(this.firstElementChild?.style.height ?? "0")) : 0;
        },
      },
      getBoundingClientRect: {
        configurable: true,
        value: function (this: HTMLElement) {
          const port = this.closest('[data-testid="transcript-virtual-list"]')?.firstElementChild as HTMLElement | null;
          return this.hasAttribute("data-view-anchor-id")
            ? rect(-(port?.scrollTop ?? 0), rowHeight)
            : rect(
                0,
                isPort(this)
                  ? 656
                  : this.parentElement && isPort(this.parentElement)
                    ? Number.parseFloat(this.style.height)
                    : rowHeight,
              );
        },
      },
      scrollTo: {
        configurable: true,
        value: function (this: HTMLElement, options: ScrollToOptions) {
          this.scrollTop = Math.max(0, Math.min(options.top ?? 0, this.scrollHeight - this.clientHeight));
        },
      },
    });
    vi.stubGlobal("ResizeObserver", GeometryObserver);
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    for (const [property, descriptor] of descriptors) {
      if (descriptor) Object.defineProperty(HTMLElement.prototype, property, descriptor);
      else Reflect.deleteProperty(HTMLElement.prototype, property);
    }
    descriptors.clear();
    observers.clear();
  });
  async function resized() {
    await act(async () => {
      for (const observer of [...observers]) {
        const entries = [...observer.elements].map((target) => {
          const size = { blockSize: (target as HTMLElement).offsetHeight, inlineSize: 490 };
          return {
            target,
            borderBoxSize: [size],
            contentBoxSize: [size],
            devicePixelContentBoxSize: [size],
            contentRect: target.getBoundingClientRect(),
          } satisfies ResizeObserverEntry;
        });
        observer.callback(entries, observer as unknown as ResizeObserver);
      }
    });
  }
  const keepMountedView = () => true;
  function Harness({
    loaded = true,
    session = fixture.ref,
    keepRemount,
    viewId = "retained-pane",
    empty = false,
    listRef: suppliedListRef,
  }: {
    loaded?: boolean;
    session?: string;
    keepRemount?: () => boolean;
    viewId?: string;
    empty?: boolean;
    listRef?: RefObject<VirtualListHandle | null>;
  }) {
    const internalListRef = useRef<VirtualListHandle>(null);
    const listRef = suppliedListRef ?? internalListRef;
    const currentModel = loaded ? { ...longModel, ref: session, turns: empty ? [] : longModel.turns } : undefined;
    const flow = flowModule.useTranscriptScroll({
      ref: session,
      model: currentModel,
      listRef,
      loadOlder: async () => {},
      viewId,
      keepViewRemount: keepRemount,
      // Every item-level row plus the end inset row (the floating-composer
      // reserve), mirroring ConversationBody's count; empty keeps zero.
      renderedRowCount: loaded && !empty ? longRows.length + 1 : 0,
    });
    return currentModel ? (
      <TranscriptBody
        model={currentModel}
        config={preset("full")}
        surface="live"
        disclosureScope="retained"
        sessionRef={session}
        viewId={viewId}
        listRef={listRef}
        onMeasurementsChange={flow.restoreViewAnchorAfterMeasurement}
      />
    ) : (
      <p>Loading same view</p>
    );
  }
  function port() {
    return screen.getByTestId("transcript-virtual-list").firstElementChild as HTMLElement;
  }
  function readBack(top: number, element = port()) {
    act(() => {
      fireEvent.scroll(element);
      fireEvent.wheel(element, { deltaY: -420 });
      element.scrollTop = top;
      fireEvent.scroll(element);
    });
  }

  const longRows = transcriptRowsForProjection(appwireClient.projectThread(longModel, preset("full")));
  // Every seam row measures at the stubbed height, so the sizer's extent is
  // the fixture's transcript rows plus the always-last end inset row.
  function seamExtent(height: number) {
    return (longRows.length + 1) * height;
  }
  function latestTop(height: number) {
    return seamExtent(height) - port().clientHeight;
  }

  test("keeps the coherent long-row anchor when CSS reflows before viewport capture", async () => {
    await act(async () => render(<Harness />));
    readBack(3292);
    expect(captureTranscriptViews().get("retained-pane")).toMatchObject({
      anchorId: "long-message",
      anchorOffset: -3292,
    });
    // CSS has reflowed the DOM, but ResizeObserver has not yet updated the sizer.
    rowHeight = 2639;
    expect(captureTranscriptViews().get("retained-pane")).toMatchObject({
      anchorId: "long-message",
      anchorOffset: -3292,
      followingBottom: false,
    });
  });

  test.each([false, true])(
    "coherent geometry keeps current focus ownership rather than cached focus, focused %s",
    async (focused) => {
      await act(async () =>
        render(
          <>
            <button type="button">Outside transcript</button>
            <Harness />
          </>,
        ),
      );
      readBack(3292);
      const anchor = port().querySelector<HTMLElement>('[data-view-anchor-id="long-message"]');
      if (!anchor) throw new Error("long message anchor missing");
      anchor.tabIndex = -1;
      anchor.focus();
      if (!focused) {
        captureTranscriptViews();
        screen.getByRole("button", { name: "Outside transcript" }).focus();
      }
      rowHeight = 2639;
      const captured = captureTranscriptViews().get("retained-pane");
      expect(captured?.anchorOffset).toBe(-3292);
      expect(captured?.focusedEntryId).toBe(focused ? "long-message" : undefined);
    },
  );

  test("does not consume normalized restoration in the initial zero-range measurement", async () => {
    rowHeight = 96;
    await act(async () => render(<Harness />));
    await act(async () =>
      restoreTranscriptViews(
        new Map([
          [
            "retained-pane",
            {
              anchorOffset: 0,
              normalizedOffset: 0.5,
              followingBottom: false,
            },
          ],
        ]),
      ),
    );
    await resized();
    expect(port().scrollTop).toBe(0);
    rowHeight = 4368;
    await resized();
    // The end inset measures at the seam's row height like any other row, and
    // the normalized 0.5 restore lands at half of the full extent.
    expect((port().firstElementChild as HTMLElement).style.height).toBe(`${seamExtent(4368)}px`);
    expect(port().scrollTop).toBe(seamExtent(4368) / 2 - port().clientHeight / 2);
  });

  test("an actually empty transcript consumes its normalized fallback without waiting for nonexistent rows", async () => {
    const { rerender } = await act(async () => render(<Harness empty />));
    await act(async () =>
      restoreTranscriptViews(
        new Map([
          [
            "retained-pane",
            {
              anchorOffset: 0,
              normalizedOffset: 0.5,
              followingBottom: false,
            },
          ],
        ]),
      ),
    );
    // An empty list has no row resize to publish. Its next real Body commit
    // is the measurement boundary, just as for a view/configuration change.
    await act(async () => rerender(<Harness empty />));
    await resized();
    expect(port().scrollTop).toBe(0);
    expect(captureTranscriptViews().get("retained-pane")?.followingBottom).toBe(true);
  });

  test.each([false, true])("same exact view rehydrates away from latest, StrictMode %s", async (strict) => {
    const view = (loaded: boolean, session = fixture.ref) =>
      strict ? (
        <StrictMode>
          <Harness loaded={loaded} session={session} />
        </StrictMode>
      ) : (
        <Harness loaded={loaded} session={session} />
      );
    const { rerender } = await act(async () => render(view(true)));
    readBack(3292);
    await act(async () => rerender(view(false)));
    expect(screen.getByText("Loading same view")).toBeTruthy();
    await act(async () => rerender(view(true)));
    await resized();
    expect(port().scrollTop).toBe(3292);
  });

  test("a new ref in the same mounted pane rejects the old pending placement and opens at latest", async () => {
    rowHeight = 96;
    const { rerender } = await act(async () => render(<Harness />));
    await act(async () =>
      restoreTranscriptViews(
        new Map([
          [
            "retained-pane",
            {
              anchorOffset: 0,
              normalizedOffset: 0.5,
              followingBottom: false,
            },
          ],
        ]),
      ),
    );
    await resized();
    expect(port().scrollTop).toBe(0);
    rowHeight = 4368;
    await act(async () => rerender(<Harness session="local:new-session" />));
    await resized();
    // Every seam row and the end inset at the seam height: latest sits one
    // port above the sizer end.
    expect(port().scrollTop).toBe(latestTop(4368));
  });

  test.each([false, true])(
    "a completed A placement cannot suppress latest after same-DOM A→B→A, StrictMode %s",
    async (strict) => {
      const listRef = createRef<VirtualListHandle>();
      const view = (session: string) => {
        const body = <Harness session={session} listRef={listRef} />;
        return strict ? <StrictMode>{body}</StrictMode> : body;
      };
      const { rerender } = await act(async () => render(view(fixture.ref)));
      const scrollingElement = port();
      await resized();
      expect(listRef.current?.isMeasurementReady?.()).toBe(true);
      // Every transcript row plus the end inset, all at the seam's row height.
      expect(scrollingElement.scrollHeight).toBe(seamExtent(4368));
      expect(scrollingElement.clientHeight).toBe(656);
      expect(scrollingElement.scrollTop).toBe(latestTop(4368));

      readBack(3292);
      const captured = captureTranscriptViews();
      expect(captured.get("retained-pane")).toMatchObject({
        anchorId: "long-message",
        anchorOffset: -3292,
        followingBottom: false,
      });
      readBack(3000);
      await act(async () => restoreTranscriptViews(captured));
      // Unchanged row size need not notify the virtualizer again. Its real
      // Body commit also retries placement against the useful measurement.
      await act(async () => rerender(view(fixture.ref)));
      await resized();
      expect(port()).toBe(scrollingElement);
      expect(scrollingElement.scrollTop).toBe(3292);
      // The production restore completed, rather than remaining pending and
      // being consumed by B. A subsequent measurement respects reader input.
      readBack(3200);
      await act(async () => rerender(view(fixture.ref)));
      await resized();
      expect(scrollingElement.scrollTop).toBe(3200);

      await act(async () => rerender(view("local:session-b")));
      await resized();
      expect(port()).toBe(scrollingElement);
      expect(listRef.current?.isMeasurementReady?.()).toBe(true);
      expect(scrollingElement.scrollTop).toBe(latestTop(4368));
      readBack(3000);
      expect(captureTranscriptViews().get("retained-pane")).toMatchObject({
        anchorOffset: -3000,
        followingBottom: false,
      });

      await act(async () => rerender(view(fixture.ref)));
      await resized();
      expect(port()).toBe(scrollingElement);
      expect(listRef.current?.isMeasurementReady?.()).toBe(true);
      expect(scrollingElement.scrollTop).toBe(latestTop(4368));
    },
  );

  test("same-A child registration hands measured retained placement to parent initialization", async () => {
    const listRef = createRef<VirtualListHandle>();
    const { rerender } = await act(async () => render(<Harness key="outgoing" listRef={listRef} />));
    await resized();
    expect(listRef.current?.isMeasurementReady?.()).toBe(true);
    // Every transcript row plus the end inset at the seam height, latest at the end.
    expect(port().scrollTop).toBe(latestTop(4368));
    readBack(3292);
    await act(async () => prepareTranscriptViewRemount(captureTranscriptViews(), "desktop"));
    // Registration is the only incoming restore. Do not replay a transition's
    // finally restore after the parent's initialization could overwrite it.
    await act(async () => rerender(<Harness key="incoming" listRef={listRef} />));
    expect(port().scrollTop).toBe(3292);
    await resized();
    expect(listRef.current?.isMeasurementReady?.()).toBe(true);
    expect(port().scrollTop).toBe(3292);
  });

  test("closing and reopening the same pane id starts at latest rather than its previous session position", async () => {
    const { rerender } = await act(async () => render(<Harness />));
    readBack(3292);
    await act(async () => rerender(<p>Closed pane</p>));
    await act(async () => rerender(<Harness />));
    await resized();
    // Latest again spans every row plus the end inset at the seam height.
    expect(port().scrollTop).toBe(latestTop(4368));
  });

  test("two exact views keep distinct positions through same-view content reload", async () => {
    const views = (loaded: boolean) => (
      <>
        <Harness loaded={loaded} viewId="view-a" />
        <Harness loaded={loaded} viewId="view-b" />
      </>
    );
    const { rerender } = await act(async () => render(views(true)));
    const ports = () =>
      screen.getAllByTestId("transcript-virtual-list").map((list) => list.firstElementChild as HTMLElement);
    readBack(3292, ports()[0]);
    readBack(3000, ports()[1]);
    await act(async () => rerender(views(false)));
    await act(async () => rerender(views(true)));
    await resized();
    expect(ports().map((element) => element.scrollTop)).toEqual([3292, 3000]);
  });

  test("keeps the pending host placement through StrictMode replay while its model hydrates", async () => {
    transcriptDisplayStore.setState({ viewport: "mobile" });
    const { rerender } = await act(async () => render(<Harness key="phone" keepRemount={keepMountedView} />));
    readBack(3292);
    const desktop = (loaded: boolean) => (
      <StrictMode>
        <Harness key="desktop" loaded={loaded} keepRemount={keepMountedView} />
      </StrictMode>
    );
    await act(async () =>
      transitionTranscriptViews(
        () => {
          transcriptDisplayStore.setState({ viewport: "desktop" });
          rerender(desktop(false));
        },
        "Desktop",
        { force: true, prepareRemount: true, targetLayout: "desktop" },
      ),
    );
    expect(screen.getByText("Loading same view")).toBeTruthy();
    await act(async () => rerender(desktop(true)));
    await resized();
    expect(port().scrollTop).toBe(3292);
  });

  test("captures the restored phone position before its native scroll event and returns to desktop", async () => {
    transcriptDisplayStore.setState({ viewport: "desktop" });
    const { rerender } = await act(async () => render(<Harness key="desktop" />));
    readBack(3292);
    rowHeight = 2639;
    await act(async () =>
      transitionTranscriptViews(
        () => {
          rowHeight = 4368;
          transcriptDisplayStore.setState({ viewport: "mobile" });
          rerender(<Harness key="phone" />);
        },
        "Phone",
        { force: true, prepareRemount: true, targetLayout: "mobile" },
      ),
    );
    expect(port().scrollTop).toBe(3292);
    // No fabricated scroll event after restore. The next CSS reflow precedes
    // viewport publication just as in the unchanged Chrome guard.
    rowHeight = 2639;
    expect(captureTranscriptViews().get("retained-pane")).toMatchObject({
      anchorId: "long-message",
      anchorOffset: -3292,
    });
    await act(async () =>
      transitionTranscriptViews(
        () => {
          rowHeight = 4368;
          transcriptDisplayStore.setState({ viewport: "desktop" });
          rerender(<Harness key="desktop-again" />);
        },
        "Desktop",
        { force: true, prepareRemount: true, targetLayout: "desktop" },
      ),
    );
    expect(port().scrollTop).toBe(3292);
  });
});

describe("consecutive quiet_yield cross-turn grouping", () => {
  function quietTurn(id: string, commentary?: string) {
    return {
      id,
      status: "completed" as const,
      items: [
        {
          id: `item_${id}`,
          turnId: id,
          type: "systemMessage" as const,
          text: "quiet-sentinel",
          eventKind: "quiet_yield",
          ...(commentary === undefined ? {} : { raw: { commentary } }),
        },
      ],
    };
  }

  /** The rows are item-level; the coalesced wake group is one row among them. */
  function quietGroupIn(rows: readonly TranscriptBodyRow[]) {
    const index = rows.findIndex((row) => row.kind === "quietYieldGroup");
    if (index < 0) throw new Error("expected quietYieldGroup");
    const found = rows[index];
    if (found?.kind !== "quietYieldGroup") throw new Error("expected quietYieldGroup");
    return { index, group: found };
  }

  test("folds 2+ consecutive quiet-only turns into one collapsed group while keeping a single quiet yield after actions standalone", () => {
    const model: ThreadModel = {
      ...fixture,
      turns: [
        {
          id: "turn_actions",
          status: "completed",
          items: [
            {
              id: "tool_a",
              turnId: "turn_actions",
              type: "commandExecution",
              text: "",
              toolName: "shell",
              description: "Check status",
              status: "completed",
            },
            {
              id: "qy_after_action",
              turnId: "turn_actions",
              type: "systemMessage",
              text: "quiet-sentinel",
              eventKind: "quiet_yield",
            },
          ],
        },
        quietTurn("turn_q1", "commentary-1"),
        quietTurn("turn_q2"),
      ],
    };

    const twoQuietProjection = appwireClient.projectThread(model, preset("intent"));
    const twoQuietRows = transcriptRowsForProjection(twoQuietProjection);
    const twoQuiet = quietGroupIn(twoQuietRows);
    // The action turn's own rows precede the group, and the group is last.
    expect(twoQuiet.index).toBeGreaterThan(0);
    expect(twoQuietRows.slice(twoQuiet.index)).toHaveLength(1);
    const group = twoQuiet.group;
    expect(group.sourceTurnIds).toEqual(["turn_q1", "turn_q2"]);

    const threeQuietModel: ThreadModel = {
      ...model,
      turns: [...model.turns, quietTurn("turn_q3", "commentary-3")],
    };
    const threeQuietRows = transcriptRowsForProjection(appwireClient.projectThread(threeQuietModel, preset("intent")));
    expect(threeQuietRows[twoQuiet.index]?.id).toBe(group.id);
    expect(transcriptAnchorEntriesForRows(threeQuietRows).map((a) => a.id)).toContain("item_turn_q3");

    render(
      <TranscriptBody model={threeQuietModel} config={preset("full")} surface="preview" disclosureScope="qy:group" />,
    );
    const collapsed = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
    expect(collapsed.open).toBe(false);
    expect(collapsed.querySelector("[data-count]")?.getAttribute("data-count")).toBe("3");
    expect(screen.queryByText("commentary-1")).toBeNull();
    const summary = collapsed.querySelector(":scope > summary");
    if (!summary) throw new Error("missing summary");
    fireEvent.click(summary);
    expect(collapsed.open).toBe(true);
  });

  function notificationThenNote(kind: NotificationWireCase, level: "chat" | "intent" | "tools") {
    const { steeringKind, text } = notificationWireItem(kind);
    const model: ThreadModel = {
      ...fixture,
      turns: [
        {
          id: "delivery",
          status: "completed",
          items: [{ id: "notice", turnId: "delivery", type: "steering", steeringKind, text: text ?? "" }],
        },
        quietTurn("manager"),
      ],
    };
    return <TranscriptBody model={model} config={preset(level)} surface="preview" disclosureScope="report" />;
  }

  test.each(["intent", "tools"] as const)(
    "%s shows the delegate answer separately from the manager's note",
    (level) => {
      const view = notificationThenNote("delegate-reported", level);
      const { unmount } = render(view);
      const card = screen.getByTestId("notification-card");
      const note = screen.getByTestId("system-notice-line");
      expect(card.contains(screen.getByTestId("notification-message"))).toBe(true);
      expect(card.contains(note)).toBe(false);
      expect(card.compareDocumentPosition(note) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);

      const summary = card.querySelector("summary");
      if (!summary) throw new Error("missing summary");
      fireEvent.click(summary);
      unmount();
      render(view);
      expect(screen.queryByTestId("notification-message")).toBeNull();
      expect(screen.getByTestId("system-notice-line")).toBeTruthy();
    },
  );

  test("Chat keeps the manager's note without the delegate card", () => {
    render(notificationThenNote("delegate-reported", "chat"));
    expect(screen.queryByTestId("notification-card")).toBeNull();
    expect(screen.getByTestId("system-notice-line")).toBeTruthy();
  });

  test("Tools leaves a one-line delegate failure without a report static", () => {
    render(notificationThenNote("delegate-failed-unnamed", "tools"));
    expect(screen.getByTestId("notification-card").querySelector("details")).toBeNull();
  });

  test.each(["delegate-update", "job-shell-completed"] as const)("Tools keeps %s compact", (kind) => {
    render(notificationThenNote(kind, "tools"));
    expect(screen.getByTestId("notification-card").querySelector("details")?.open).toBe(false);
  });

  test.each(["chat", "intent", "tools", "activity", "full"] as const)(
    "folds consecutive notification-bearing quiet wakes into one collapsed group at %s preset",
    (level) => {
      const notificationWake = (id: string, jobId: string) => ({
        id,
        status: "completed" as const,
        items: [
          {
            id: `steer_${id}`,
            turnId: id,
            type: "steering" as const,
            steeringKind: "notification",
            text: `<job-notification job_id="${jobId}" event="progress" job_type="shell" status="running">\nworking\n</job-notification>`,
            status: "completed" as const,
          },
          {
            id: `qy_${id}`,
            turnId: id,
            type: "systemMessage" as const,
            text: "quiet-sentinel",
            eventKind: "quiet_yield",
          },
        ],
      });
      const model: ThreadModel = {
        ...fixture,
        turns: [
          {
            id: "turn_u",
            status: "completed",
            items: [{ id: "u1", turnId: "turn_u", type: "userMessage", text: "watch", status: "completed" }],
          },
          notificationWake("turn_w1", "job_1"),
          notificationWake("turn_w2", "job_2"),
        ],
      };
      const rows = transcriptRowsForProjection(appwireClient.projectThread(model, preset(level)));
      const { group } = quietGroupIn(rows);
      expect(rows.at(-1)?.kind).toBe("quietYieldGroup");
      expect(group.sourceTurnIds).toEqual(["turn_w1", "turn_w2"]);
      expect(group.quietCount).toBe(2);

      render(<TranscriptBody model={model} config={preset(level)} surface="preview" disclosureScope={`qy:${level}`} />);
      const collapsed = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
      expect(collapsed.open).toBe(false);
      expect(collapsed.querySelector("[data-count]")?.getAttribute("data-count")).toBe("2");
      const summary = collapsed.querySelector(":scope > summary");
      if (!summary) throw new Error("missing summary");
      fireEvent.click(summary);
      expect(collapsed.open).toBe(true);
      if (level !== "chat") {
        expect(
          screen.getByTestId("quiet-yield-group-body").querySelectorAll('[data-testid="notification-card"]'),
        ).toHaveLength(2);
      }
    },
  );

  test("keeps cross-turn intentGroup contiguous across an empty hidden-steering turn", () => {
    const model: ThreadModel = {
      ...fixture,
      turns: [
        {
          id: "turn_1",
          status: "completed",
          items: [
            {
              id: "tool_1",
              turnId: "turn_1",
              type: "commandExecution",
              text: "",
              toolName: "shell",
              description: "Step 1",
              status: "completed",
            },
          ],
        },
        {
          id: "turn_hidden",
          status: "completed",
          items: [
            {
              id: "steer_hidden",
              turnId: "turn_hidden",
              type: "steering",
              steeringKind: "notification",
              text: "tick",
              status: "completed",
            },
          ],
        },
        {
          id: "turn_2",
          status: "completed",
          items: [
            {
              id: "tool_2",
              turnId: "turn_2",
              type: "commandExecution",
              text: "",
              toolName: "shell",
              description: "Step 2",
              status: "completed",
            },
          ],
        },
      ],
    };
    const rows = transcriptRowsForProjection(appwireClient.projectThread(model, preset("chat")));
    expect(rows.some((row) => row.kind === "intentGroup")).toBe(true);
  });

  test.each(["intent", "tools", "activity", "full"] as const)(
    "breaks quietYieldGroup on a failed job notification while grouping routine wakes at %s preset",
    (level) => {
      const completedNotif = notificationWireItem("job-shell-completed");
      const failedNotif = notificationWireItem("job-shell-failed");
      const watchNotif = notificationWireItem("job-watch-send");
      const wake = (id: string, notif: typeof completedNotif, suffix: string) => ({
        id,
        status: "completed" as const,
        items: [
          {
            id: `steer_${id}_${suffix}`,
            turnId: id,
            type: "steering" as const,
            steeringKind: notif.steeringKind,
            text: notif.text ?? "",
            status: "completed" as const,
          },
          {
            id: `qy_${id}_${suffix}`,
            turnId: id,
            type: "systemMessage" as const,
            text: "quiet-sentinel",
            eventKind: "quiet_yield",
          },
        ],
      });
      const model: ThreadModel = {
        ...fixture,
        turns: [
          {
            id: "turn_u",
            status: "completed",
            items: [{ id: "u1", turnId: "turn_u", type: "userMessage", text: "watch", status: "completed" }],
          },
          wake("turn_fail", failedNotif, "f"),
          wake("turn_ok1", completedNotif, "1"),
          wake("turn_ok2", watchNotif, "2"),
        ],
      };
      const rows = transcriptRowsForProjection(appwireClient.projectThread(model, preset(level)));
      const { group } = quietGroupIn(rows);
      // The failed wake is rendered outside the group, before it.
      expect(rows.filter((row) => row.kind === "item" && row.entry.turnId === "turn_fail")).not.toHaveLength(0);
      expect(rows.at(-1)?.kind).toBe("quietYieldGroup");
      expect(group.sourceTurnIds).toEqual(["turn_ok1", "turn_ok2"]);
      expect(group.quietCount).toBe(2);
    },
  );

  test.each(["intent", "tools", "activity", "full"] as const)(
    "folds settled healthy reasoning into quietYieldGroup while breaking on live or failed reasoning at %s preset",
    (level) => {
      const settledWake = (id: string, thought: string) => ({
        id,
        status: "completed" as const,
        items: [
          {
            id: `reason_${id}`,
            turnId: id,
            type: "reasoning" as const,
            text: "",
            reasoningSummaries: [[thought]],
            status: "completed" as const,
          },
          {
            id: `qy_${id}`,
            turnId: id,
            type: "systemMessage" as const,
            text: "quiet-sentinel",
            eventKind: "quiet_yield",
          },
        ],
      });
      const model: ThreadModel = {
        ...fixture,
        turns: [
          {
            id: "turn_u",
            status: "completed",
            items: [{ id: "u1", turnId: "turn_u", type: "userMessage", text: "watch", status: "completed" }],
          },
          settledWake("turn_r1", "thought-wake-1"),
          settledWake("turn_r2", "thought-wake-2"),
        ],
      };
      const rows = transcriptRowsForProjection(appwireClient.projectThread(model, preset(level)));
      const { group } = quietGroupIn(rows);
      expect(rows.at(-1)?.kind).toBe("quietYieldGroup");
      expect(group.sourceTurnIds).toEqual(["turn_r1", "turn_r2"]);
      expect(group.quietCount).toBe(2);

      render(
        <TranscriptBody model={model} config={preset(level)} surface="preview" disclosureScope={`qyr:${level}`} />,
      );
      const collapsed = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
      expect(collapsed.open).toBe(false);
      const summary = collapsed.querySelector(":scope > summary");
      if (!summary) throw new Error("missing summary");
      fireEvent.click(summary);
      expect(collapsed.open).toBe(true);
      const body = screen.getByTestId("quiet-yield-group-body");
      expect(body.children.length).toBe(4);

      // Failed or live reasoning breaks the quiet group.
      const brokenModel: ThreadModel = {
        ...fixture,
        turns: [
          ...model.turns,
          {
            id: "turn_failed_r",
            status: "failed",
            items: [
              {
                id: "reason_fail",
                turnId: "turn_failed_r",
                type: "reasoning",
                text: "",
                reasoningSummaries: [["failed-thought"]],
                status: "failed",
              },
            ],
          },
          {
            id: "turn_live_r",
            status: "inProgress",
            items: [
              {
                id: "qy_pre",
                turnId: "turn_live_r",
                type: "systemMessage",
                text: "quiet-sentinel",
                eventKind: "quiet_yield",
              },
              {
                id: "reason_live",
                turnId: "turn_live_r",
                type: "reasoning",
                text: "",
                reasoningSummaries: [["live-thought"]],
                status: "inProgress",
              },
            ],
          },
        ],
      };
      const brokenRows = transcriptRowsForProjection(appwireClient.projectThread(brokenModel, preset(level)));
      const brokenGroups = brokenRows.flatMap((row, index) => (row.kind === "quietYieldGroup" ? [index] : []));
      expect(brokenGroups).toHaveLength(1);
      // The failed thought and the live one are ordinary rows after the group.
      expect(brokenRows.some((row) => row.kind === "item" && row.entry.turnId === "turn_failed_r")).toBe(true);
      expect(brokenRows.some((row) => row.kind === "item" && row.entry.turnId === "turn_live_r")).toBe(true);
    },
  );

  test("keeps a standalone quiet_yield's commentary visible at Full while the quietYieldGroup stays collapsed until opened", async () => {
    const initialModel: ThreadModel = {
      ...fixture,
      turns: [
        {
          id: "turn_u",
          status: "completed",
          items: [{ id: "u1", turnId: "turn_u", type: "userMessage", text: "watch", status: "completed" }],
        },
      ],
    };
    const rendered = await act(async () =>
      render(
        <TranscriptBody
          model={initialModel}
          config={preset("full")}
          surface="readOnly"
          disclosureScope="qy:full-baseline"
        />,
      ),
    );
    const updatedModel: ThreadModel = {
      ...fixture,
      turns: [
        ...initialModel.turns,
        {
          id: "turn_action_qy",
          status: "completed",
          items: [
            {
              id: "act_1",
              turnId: "turn_action_qy",
              type: "commandExecution",
              text: "",
              toolName: "shell",
              status: "completed",
            },
            {
              id: "qy_standalone",
              turnId: "turn_action_qy",
              type: "systemMessage",
              text: "quiet-sentinel",
              eventKind: "quiet_yield",
              raw: { commentary: "standalone-full-commentary" },
            },
          ],
        },
        {
          id: "turn_w1",
          status: "completed",
          items: [
            {
              id: "r_w1",
              turnId: "turn_w1",
              type: "reasoning",
              text: "",
              reasoningSummaries: [["thought-w1"]],
              status: "completed",
            },
            { id: "qy_w1", turnId: "turn_w1", type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
          ],
        },
        {
          id: "turn_w2",
          status: "completed",
          items: [
            {
              id: "qy_w2",
              turnId: "turn_w2",
              type: "systemMessage",
              text: "quiet-sentinel",
              eventKind: "quiet_yield",
              raw: { commentary: "grouped-full-commentary" },
            },
          ],
        },
      ],
    };
    await act(async () =>
      rendered.rerender(
        <TranscriptBody
          model={updatedModel}
          config={preset("full")}
          surface="readOnly"
          disclosureScope="qy:full-baseline"
        />,
      ),
    );

    // A standalone quiet yield reads as a chat message at Full: its note and
    // demoted commentary are both visible, with no disclosure to open.
    expect(screen.getByText("standalone-full-commentary")).toBeTruthy();
    expect(screen.queryByTestId("system-notice-quiet-yield")).toBeNull();

    const group = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
    expect(group.open).toBe(false);
    // The group still ignores the Full baseline: its members stay hidden
    // until the reader opens it.
    expect(screen.queryByText("grouped-full-commentary")).toBeNull();

    const groupSummary = group.querySelector(":scope > summary");
    if (!groupSummary) throw new Error("missing group summary");
    await act(async () => {
      fireEvent.click(groupSummary);
    });
    expect(group.open).toBe(true);
    // Members render flat inside the opened group - no fold anywhere.
    expect(screen.getByText("grouped-full-commentary")).toBeTruthy();
    expect(screen.queryByTestId("system-notice-quiet-yield")).toBeNull();

    await act(async () =>
      rendered.rerender(
        <TranscriptBody
          model={updatedModel}
          config={preset("full")}
          surface="readOnly"
          disclosureScope="qy:full-baseline"
        />,
      ),
    );
    expect((screen.getByTestId("quiet-yield-group") as HTMLDetailsElement).open).toBe(true);
    expect(screen.getByText("grouped-full-commentary")).toBeTruthy();
  });

  test("folds quiet wakes carrying routine housekeeping (round_timings, exit-0 hooks) while breaking on boundaries", () => {
    const config = makeTranscriptDisplayConfig(
      { kind: "preset", level: "full" },
      { roundTimings: true, hookExits: "all", systemEvents: true },
    );
    const wake = (id: string, extraItems: TurnModel["items"] = []): TurnModel => ({
      id,
      status: "completed",
      items: [
        ...extraItems,
        { id: `qy_${id}`, turnId: id, type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
      ],
    });
    const timingItem = (id: string, turnId: string): ItemModel => ({
      id,
      turnId,
      type: "systemMessage",
      eventKind: "round_timings",
      text: "Round 1 timing",
      status: "completed",
    });
    const hookOk = (id: string, turnId: string): ItemModel => ({
      id,
      turnId,
      type: "systemMessage",
      eventKind: "hook_completed",
      text: "Hook ok",
      exitCode: 0,
      status: "completed",
    });
    const hookFail = (id: string, turnId: string): ItemModel => ({
      id,
      turnId,
      type: "systemMessage",
      eventKind: "hook_completed",
      text: "Hook failed",
      exitCode: 1,
      status: "completed",
    });
    const model: ThreadModel = {
      ...fixture,
      turns: [
        {
          id: "turn_u",
          status: "completed",
          items: [{ id: "u1", turnId: "turn_u", type: "userMessage", text: "watch", status: "completed" }],
        },
        wake("turn_rt1", [timingItem("rt_1", "turn_rt1"), hookOk("hk_1", "turn_rt1")]),
        {
          id: "turn_rt2",
          status: "completed",
          items: [
            {
              id: "qy_turn_rt2",
              turnId: "turn_rt2",
              type: "systemMessage",
              text: "quiet-sentinel",
              eventKind: "quiet_yield",
            },
            timingItem("rt_2", "turn_rt2"),
          ],
        },
        wake("turn_hk_fail", [hookFail("hk_fail", "turn_hk_fail")]),
        wake("turn_warn", [{ id: "w_1", turnId: "turn_warn", type: "warning", text: "Heads up", status: "completed" }]),
        wake("turn_tool", [
          {
            id: "t_1",
            turnId: "turn_tool",
            type: "commandExecution",
            text: "",
            toolName: "shell",
            status: "completed",
          },
        ]),
        wake("turn_msg", [{ id: "m_1", turnId: "turn_msg", type: "agentMessage", text: "Hello", status: "completed" }]),
      ],
    };
    const rows = transcriptRowsForProjection(appwireClient.projectThread(model, config));
    const { group } = quietGroupIn(rows);
    expect(rows.filter((row) => row.kind === "quietYieldGroup")).toHaveLength(1);
    expect(group.sourceTurnIds).toEqual(["turn_rt1", "turn_rt2"]);
    expect(group.quietCount).toBe(2);
  });

  test("renders each wake's TurnSeparator inside an expanded quietYieldGroup even when followed by another turn, while keeping collapsed one-line", async () => {
    const config = makeTranscriptDisplayConfig({ kind: "preset", level: "full" }, { tokenCounts: true });
    const makeModel = (withFollowingTurn: boolean): ThreadModel => ({
      ...fixture,
      turns: [
        {
          id: "turn_u",
          status: "completed",
          usage: { inputTokens: 10, outputTokens: 2 },
          items: [{ id: "u1", turnId: "turn_u", type: "userMessage", text: "watch", status: "completed" }],
        },
        {
          id: "turn_w1",
          status: "completed",
          usage: { inputTokens: 111, outputTokens: 11 },
          items: [
            {
              id: "r_w1",
              turnId: "turn_w1",
              type: "reasoning",
              text: "",
              reasoningSummaries: [["thought-w1"]],
              status: "completed",
            },
            { id: "qy_w1", turnId: "turn_w1", type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
          ],
        },
        {
          id: "turn_w2",
          status: "completed",
          usage: { inputTokens: 222, outputTokens: 22 },
          items: [
            { id: "qy_w2", turnId: "turn_w2", type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
          ],
        },
        ...(withFollowingTurn
          ? [
              {
                id: "turn_next",
                status: "completed" as const,
                usage: { inputTokens: 333, outputTokens: 33 },
                items: [
                  {
                    id: "a_next",
                    turnId: "turn_next",
                    type: "agentMessage" as const,
                    text: "next",
                    status: "completed" as const,
                  },
                ],
              },
            ]
          : []),
      ],
    });

    const rendered = await act(async () =>
      render(
        <TranscriptBody
          model={makeModel(true)}
          config={config}
          surface="readOnly"
          disclosureScope="qy:turn-separators-followed"
        />,
      ),
    );
    const group = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
    const groupRow = group.closest('[data-testid="transcript-row"]');
    expect(group.open).toBe(false);
    expect(groupRow?.querySelectorAll('[data-testid="turn-separator"]')).toHaveLength(0);

    const groupSummary = group.querySelector(":scope > summary");
    if (!groupSummary) throw new Error("missing group summary");
    await act(async () => {
      fireEvent.click(groupSummary);
    });
    expect(group.open).toBe(true);
    const groupBody = screen.getByTestId("quiet-yield-group-body");
    const bodySeparators = [...groupBody.querySelectorAll('[data-testid="turn-separator"]')];
    expect(bodySeparators).toHaveLength(2);
    expect(bodySeparators[0]?.textContent).toContain("111");
    expect(bodySeparators[1]?.textContent).toContain("222");
    // Reasoning entry r_w1 is NOT the last entry of turn_w1, so separator sits with qy_w1 rather than r_w1.
    expect(bodySeparators[0]?.closest("[data-view-anchor-id]")?.getAttribute("data-view-anchor-id")).toBe("qy_w1");
    expect(bodySeparators[1]?.closest("[data-view-anchor-id]")?.getAttribute("data-view-anchor-id")).toBe("qy_w2");

    // Trailing group: collapsed shows trailing separator once; expanded renders per-wake separators without duplicating the trailing one.
    await act(async () => {
      resetDisclosureStoreForTests();
      rendered.rerender(
        <TranscriptBody
          model={makeModel(false)}
          config={config}
          surface="readOnly"
          disclosureScope="qy:turn-separators-trailing"
        />,
      );
    });
    const trailingGroup = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
    const trailingRow = trailingGroup.closest('[data-testid="transcript-row"]');
    expect(trailingRow?.querySelectorAll('[data-testid="turn-separator"]')).toHaveLength(1);
    const trailingSummary = trailingGroup.querySelector(":scope > summary");
    if (!trailingSummary) throw new Error("missing trailing summary");
    await act(async () => {
      fireEvent.click(trailingSummary);
    });
    expect(trailingRow?.querySelectorAll('[data-testid="turn-separator"]')).toHaveLength(2);
  });
});

describe("item-level tool cards", () => {
  const call = (id: string, turnId: string): ItemModel => ({
    id,
    turnId,
    type: "commandExecution",
    text: "",
    toolName: "read_file",
    description: `Read ${id}`,
    status: "completed",
  });

  test("item rows carry their call's tool card position on both surfaces", () => {
    // A live turn never folds, so three calls render as three item rows and
    // take the card's first, middle, and last positions.
    const model = {
      ...fixture,
      turns: [
        {
          id: "turn_cards",
          status: "inProgress",
          items: [call("a", "turn_cards"), call("b", "turn_cards"), call("c", "turn_cards")],
        },
      ],
    } as ThreadModel;
    const planned = transcriptRowsForProjection(appwireClient.projectThread(model, preset("tools")))
      .map((row) => (row.kind === "item" ? row.toolCardPosition : undefined))
      .filter((position) => position !== undefined);
    expect(planned).toEqual(["first", "middle", "last"]);

    for (const surface of ["preview", "live"] as const) {
      const view = render(
        <TranscriptBody
          model={model}
          config={preset("tools")}
          surface={surface}
          disclosureScope={`cards:${surface}`}
        />,
      );
      expect(screen.getAllByTestId("run-content").map((node) => node.getAttribute("data-tool-card"))).toEqual(planned);
      view.unmount();
    }

    // A lone call between prose is the whole card.
    const single = {
      ...fixture,
      turns: [{ id: "turn_one", status: "completed", items: [call("only", "turn_one")] }],
    } as ThreadModel;
    render(<TranscriptBody model={single} config={preset("tools")} surface="preview" disclosureScope="cards:one" />);
    expect(screen.getAllByTestId("run-content").map((node) => node.getAttribute("data-tool-card"))).toEqual(["only"]);
  });
});

describe("coalesced group disclosure migration on prepend", () => {
  interface PrependCase {
    readonly name: string;
    readonly config: ReturnType<typeof preset>;
    readonly before: ThreadModel;
    readonly after: ThreadModel;
    readonly testId: string;
    readonly rowIdBefore: string;
    readonly rowIdAfter: string;
  }

  const toolCall = (id: string): ItemModel => ({
    id,
    turnId: "turn_tools",
    type: "commandExecution",
    text: "",
    toolName: "read_file",
    description: `Read ${id}`,
    status: "completed",
  });
  const toolModel = (ids: string[]): ThreadModel => ({
    ...fixture,
    turns: [{ id: "turn_tools", status: "completed", items: ids.map(toolCall) }],
  });

  const notice = (id: string): ItemModel => ({ id, turnId: "turn_sys", type: "systemMessage", text: `notice ${id}` });
  const noticeModel = (ids: string[]): ThreadModel => ({
    ...fixture,
    turns: [{ id: "turn_sys", status: "completed", items: ids.map(notice) }],
  });

  const intentCall = (id: string, description: string): ItemModel => ({
    id,
    turnId: "turn_intent",
    type: "commandExecution",
    text: "",
    toolName: "read_file",
    description,
    status: "completed",
  });
  const intentModel = (items: ItemModel[]): ThreadModel => ({
    ...fixture,
    turns: [{ id: "turn_intent", status: "completed", items }],
  });

  test("prepending a separate group checks each existing leader at most once", () => {
    const group = (id: string): ItemModel[] => [
      intentCall(id, id),
      { id: `reply_${id}`, turnId: "turn_intent", type: "agentMessage", text: id, status: "completed" },
    ];
    const ids = ["a", "b", "c", "d", "e", "f"];
    const items = ids.flatMap(group);
    const config = preset("chat");
    const body = (model: ThreadModel) => (
      <TranscriptBody model={model} config={config} surface="preview" disclosureScope="prepend:separate" />
    );
    const { rerender } = render(body(intentModel(items)));
    expect(screen.getAllByTestId("intent-group")).toHaveLength(ids.length);
    const has = vi.spyOn(Set.prototype, "has");
    try {
      rerender(body(intentModel([...group("older"), ...items])));
      const lookups = has.mock.calls.filter(([key]) => typeof key === "string" && key.startsWith("intentGroup\0"));
      expect(lookups.length).toBeLessThanOrEqual(ids.length);
    } finally {
      has.mockRestore();
    }
    expect(screen.getAllByTestId("intent-group")).toHaveLength(ids.length + 1);
  });

  const quietTurn = (id: string): TurnModel => ({
    id,
    status: "completed",
    items: [{ id: `item_${id}`, turnId: id, type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" }],
  });
  const quietModel = (ids: string[]): ThreadModel => ({ ...fixture, turns: ids.map(quietTurn) });

  const systemNoticeConfig = makeTranscriptDisplayConfig(
    {
      kind: "custom",
      toolIntent: false,
      toolCalls: false,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    },
    { roundTimings: true, systemEvents: true, promptEvents: true },
  );

  const cases: PrependCase[] = [
    {
      name: "a folded tool run",
      config: preset("tools"),
      before: toolModel(["call_b", "call_c", "call_d"]),
      after: toolModel(["call_a", "call_b", "call_c", "call_d"]),
      testId: "tool-run",
      rowIdBefore: "run:call_b",
      rowIdAfter: "run:call_a",
    },
    {
      name: "a system notice group",
      config: systemNoticeConfig,
      before: noticeModel(["s2", "s3", "s4"]),
      after: noticeModel(["s1", "s2", "s3", "s4"]),
      testId: "system-notice-group",
      rowIdBefore: "system-group:s2",
      rowIdAfter: "system-group:s1",
    },
    {
      name: "an intent group",
      config: makeTranscriptDisplayConfig({
        kind: "custom",
        toolIntent: true,
        toolCalls: false,
        reasoning: false,
        expandByDefault: false,
        thinkingOpenByDefault: false,
      }),
      before: intentModel([intentCall("tool_b", "Two")]),
      after: intentModel([intentCall("tool_a", "One"), intentCall("tool_b", "Two")]),
      testId: "intent-group",
      rowIdBefore: "intent-group:intent:tool_b",
      rowIdAfter: "intent-group:intent:tool_a",
    },
    {
      name: "a quiet-yield group",
      config: preset("full"),
      before: quietModel(["turn_q1", "turn_q2"]),
      after: quietModel(["turn_q0", "turn_q1", "turn_q2"]),
      testId: "quiet-yield-group",
      rowIdBefore: "quiet-yield-group:item_turn_q1",
      rowIdAfter: "quiet-yield-group:item_turn_q0",
    },
  ];

  test.each(cases)(
    "$name keeps the reader's expansion when older items prepend into its leader",
    async ({ config, before, after, testId, rowIdBefore, rowIdAfter }) => {
      const scope = `prepend:${testId}`;
      const { rerender } = render(
        <TranscriptBody model={before} config={config} surface="preview" disclosureScope={scope} />,
      );
      const group = screen.getByTestId(testId) as HTMLDetailsElement;
      expect(group.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe(rowIdBefore);
      expect(group.open).toBe(false);
      const summary = group.querySelector(":scope > summary");
      if (summary === null) throw new Error("group summary did not render");
      await act(async () => {
        fireEvent.click(summary);
      });
      expect(group.open).toBe(true);

      await act(async () => {
        rerender(<TranscriptBody model={after} config={config} surface="preview" disclosureScope={scope} />);
      });
      const grown = screen.getByTestId(testId) as HTMLDetailsElement;
      expect(grown.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe(rowIdAfter);
      expect(grown.open).toBe(true);
    },
  );

  test("an appended notice keeps the group's mounted row so the reader's selection survives", async () => {
    const scope = "append:system-notice-group";
    const { rerender } = render(
      <TranscriptBody
        model={noticeModel(["s2", "s3", "s4"])}
        config={systemNoticeConfig}
        surface="live"
        disclosureScope={scope}
      />,
    );
    const group = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
    const summary = group.querySelector(":scope > summary");
    if (summary === null) throw new Error("group summary did not render");
    await act(async () => {
      fireEvent.click(summary);
    });
    const row = group.closest('[data-testid="transcript-row"]');
    expect(row?.getAttribute("data-row-id")).toBe("system-group:s2");

    await act(async () => {
      rerender(
        <TranscriptBody
          model={noticeModel(["s2", "s3", "s4", "s5"])}
          config={systemNoticeConfig}
          surface="live"
          disclosureScope={scope}
        />,
      );
    });
    const grown = screen.getByTestId("system-notice-group") as HTMLDetailsElement;
    expect(grown.closest('[data-testid="transcript-row"]')).toBe(row);
    expect(grown.open).toBe(true);
  });
});

describe("stream settlement", () => {
  test("a live sibling can change and add a disclosure without rereading a settled thought", async () => {
    let reads = 0;
    const summary = [["settled"]];
    const thought: ItemModel = {
      id: "thought",
      turnId: "turn_1",
      type: "reasoning",
      text: "",
      status: "completed",
      get reasoningSummaries() {
        reads++;
        return summary;
      },
    };
    const message: ItemModel = {
      id: "reply",
      turnId: "turn_1",
      type: "agentMessage",
      text: "",
      status: "inProgress",
      pendingText: ["a"],
    };
    const body = (siblings: ItemModel[], level: "tools" | "full" = "tools") => (
      <TranscriptBody
        model={{ ...fixture, turns: [{ id: "turn_1", status: "inProgress", items: [thought, ...siblings] }] }}
        config={preset(level)}
        surface="live"
        disclosureScope="sibling:thought"
      />
    );
    const { rerender } = await act(async () => render(body([message])));
    const details = screen.getByTestId("think-block").querySelector("details");
    expect(details?.open).toBe(false);
    expect(reads).toBeGreaterThan(0);
    reads = 0;
    const next = { ...message, pendingText: ["a", "b"] };
    await act(async () => rerender(body([next])));
    expect(screen.getByTestId("agent-message-stream").textContent?.trim()).toBe(next.pendingText.join(""));
    expect.soft(reads).toBe(0);
    reads = 0;
    const command: ItemModel = {
      id: "command",
      turnId: "turn_1",
      type: "commandExecution",
      text: "",
      toolName: "read_file",
      status: "inProgress",
    };
    await act(async () => rerender(body([next, command])));
    expect.soft(reads).toBe(0);
    await act(async () => rerender(body([next, command], "full")));
    expect(screen.getByTestId("think-block").querySelector("details")?.open).toBe(true);
    expect(reads).toBeGreaterThan(0);
  });

  test("a settled streamed thought keeps its DOM node and the reader's expansion", async () => {
    const streamId = "stream:r1/0:reasoning";
    const summary = [["thinking about the needle"]];
    const live = {
      ...fixture,
      turns: [
        {
          id: "turn_reason",
          status: "inProgress",
          items: [
            {
              id: streamId,
              turnId: "turn_reason",
              type: "reasoning",
              text: "",
              status: "inProgress",
              roundId: "r1",
              reasoningSummaries: summary,
            },
          ],
        },
      ],
    } as ThreadModel;
    const settled = {
      ...fixture,
      turns: [
        {
          id: "turn_reason",
          status: "completed",
          items: [
            {
              id: "recorded_reason",
              turnId: "turn_reason",
              type: "reasoning",
              text: "thinking about the needle",
              status: "completed",
              roundId: "r1",
              reasoningSummaries: summary,
            },
          ],
        },
      ],
    } as ThreadModel;

    const { rerender } = await act(async () =>
      render(<TranscriptBody model={live} config={preset("tools")} surface="live" disclosureScope="settle:thought" />),
    );
    const thought = screen.getByTestId("think-block");
    const details = thought.querySelector("details");
    const thoughtSummary = details?.querySelector<HTMLElement>(":scope > summary");
    if (details === null || details === undefined || thoughtSummary === null || thoughtSummary === undefined)
      throw new Error("thought disclosure did not render");
    expect(details.open).toBe(false);
    await act(async () => {
      fireEvent.click(thoughtSummary);
    });
    expect(details.open).toBe(true);

    await act(async () => {
      rerender(
        <TranscriptBody model={settled} config={preset("tools")} surface="live" disclosureScope="settle:thought" />,
      );
    });
    const grown = screen.getByTestId("think-block");
    expect(grown).toBe(thought);
    const grownDetails = grown.querySelector("details");
    expect(grownDetails?.open).toBe(true);
  });

  test("a settled streamed thought inside an action group keeps its DOM node and expansion", async () => {
    const streamId = "stream:r1/0:reasoning";
    const summary = [["thinking about the needle"]];
    const call = {
      id: "call_reason",
      turnId: "turn_reason",
      type: "commandExecution",
      toolName: "read_file",
      description: "Read the file",
      status: "completed",
    };
    const live = {
      ...fixture,
      turns: [
        {
          id: "turn_reason",
          status: "inProgress",
          items: [
            call,
            {
              id: streamId,
              turnId: "turn_reason",
              type: "reasoning",
              text: "",
              status: "inProgress",
              roundId: "r1",
              reasoningSummaries: summary,
            },
          ],
        },
      ],
    } as ThreadModel;
    const settled = {
      ...fixture,
      turns: [
        {
          id: "turn_reason",
          status: "completed",
          items: [
            call,
            {
              id: "recorded_reason",
              turnId: "turn_reason",
              type: "reasoning",
              text: "thinking about the needle",
              status: "completed",
              roundId: "r1",
              reasoningSummaries: summary,
            },
          ],
        },
      ],
    } as ThreadModel;
    const config = preset("intent");
    const body = (model: ThreadModel) => (
      <TranscriptBody model={model} config={config} surface="live" disclosureScope="settle:group-thought" />
    );

    const { rerender } = await act(async () => render(body(live)));
    expect(screen.getByTestId("intent-group")).toBeTruthy();
    const thought = screen.getByTestId("think-block");
    const details = thought.querySelector("details");
    const thoughtSummary = details?.querySelector(":scope > summary");
    if (details === null || details === undefined || thoughtSummary === null || thoughtSummary === undefined)
      throw new Error("thought disclosure did not render");
    if (!details.open) await act(async () => fireEvent.click(thoughtSummary));
    expect(details.open).toBe(true);

    await act(async () => {
      rerender(body(settled));
    });
    const grown = screen.getByTestId("think-block");
    expect(grown).toBe(thought);
    expect(grown.querySelector("details")?.open).toBe(true);
  });
});

describe("quiet-yield group disclosures", () => {
  test("a settled thought inside a quiet-yield group opens under its stable key", async () => {
    // The thought's display key names its round; its stable key is the
    // recorded identity. Find's `opens` and settlement migration both name the
    // stable key, so the nested ThinkBlock must be keyed by it too.
    const config = preset("tools");
    const quietTurn = (id: string, items: ItemModel[]): TurnModel => ({ id, status: "completed", items });
    const model = {
      ...fixture,
      turns: [
        quietTurn("turn_q1", [
          {
            id: "reason_streamed",
            transcriptKey: "reason_stable",
            turnId: "turn_q1",
            type: "reasoning",
            text: "looked at it",
            status: "completed",
            roundId: "r1",
            reasoningSummaries: [["thinking it over"]],
          },
          { id: "qy_1", turnId: "turn_q1", type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
        ]),
        quietTurn("turn_q2", [
          { id: "qy_2", turnId: "turn_q2", type: "systemMessage", text: "quiet-sentinel", eventKind: "quiet_yield" },
        ]),
      ],
    } as ThreadModel;
    const rows = transcriptRowsForProjection(appwireClient.projectThread(model, config));
    const groupRow = rows.find((row) => row.kind === "quietYieldGroup");
    if (groupRow?.kind !== "quietYieldGroup") throw new Error("quiet group did not project");
    const thought = groupRow.entries.find((entry) => entry.item.type === "reasoning");
    if (thought === undefined) throw new Error("quiet group did not carry the thought");
    expect(appwireClient.entryDisplayKey(thought)).toBe("round:r1:reasoning");
    expect(thought.item.transcriptKey).toBe("reason_stable");

    render(<TranscriptBody model={model} config={config} surface="preview" disclosureScope="quiet-thought:scope" />);
    const group = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
    const groupSummary = group.querySelector(":scope > summary");
    if (groupSummary === null) throw new Error("quiet group summary did not render");
    await act(async () => {
      fireEvent.click(groupSummary);
    });
    const details = screen.getByTestId("think-block").querySelector("details");
    if (details === null) throw new Error("nested thought disclosure did not render");
    expect(details.open).toBe(false);

    await act(async () => {
      setDisclosureOpen(appwireClient.scopedDisclosureId("quiet-thought:scope", "reason_stable"), true);
    });
    expect(details.open).toBe(true);
  });

  test("a quiet-yield group born when a stream retires keys its row and members by recorded entries", async () => {
    const streamId = "stream:r1/0:reasoning";
    const summary = [["thinking quietly"]];
    const quietTurn = (id: string, items: ItemModel[]): TurnModel => ({ id, status: "completed", items });
    const quietItem = (id: string, turnId: string): ItemModel => ({
      id,
      turnId,
      type: "systemMessage",
      text: "quiet-sentinel",
      eventKind: "quiet_yield",
      status: "completed",
    });
    const live = {
      ...fixture,
      turns: [
        {
          id: "turn_q1",
          status: "inProgress",
          items: [
            {
              id: streamId,
              turnId: "turn_q1",
              type: "reasoning",
              text: "",
              status: "inProgress",
              roundId: "r1",
              reasoningSummaries: summary,
            },
          ],
        },
      ],
    } as ThreadModel;
    const settled = {
      ...fixture,
      turns: [
        quietTurn("turn_q1", [
          {
            id: "recorded_reason",
            turnId: "turn_q1",
            type: "reasoning",
            text: "thinking quietly",
            status: "completed",
            roundId: "r1",
            reasoningSummaries: summary,
          },
          quietItem("qy_1", "turn_q1"),
        ]),
        quietTurn("turn_q2", [quietItem("qy_2", "turn_q2")]),
      ],
    } as ThreadModel;
    const config = preset("tools");
    const body = (model: ThreadModel) => (
      <TranscriptBody model={model} config={config} surface="live" disclosureScope="settle:quiet-group" />
    );

    const { rerender } = await act(async () => render(body(live)));
    await act(async () => {
      rerender(body(settled));
    });
    const grown = screen.getByTestId("quiet-yield-group") as HTMLDetailsElement;
    expect(grown.closest('[data-testid="transcript-row"]')?.getAttribute("data-row-id")).toBe(
      "quiet-yield-group:recorded_reason",
    );
    expect(grown.closest("[data-view-anchor-id]")?.getAttribute("data-view-anchor-id")).toBe("recorded_reason");
  });
});

describe("outline midpoint prefetch", () => {
  const REF = "local:outline-midpoint";

  beforeEach(() => {
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    resetOutlineTranscriptSyncForTests();
    setTranscriptCachePortForTests(new MemoryTranscriptCachePort());
  });

  afterEach(() => {
    resetOutlineTranscriptSyncForTests();
    resetThreadsStoreForTests();
    resetConnectionStoreForTests();
  });

  function outlineItem(id: string, turnId: string, entry: number): ThreadItem {
    return {
      id,
      turnId,
      type: "agentMessage",
      text: `item ${id}`,
      status: "completed",
      position: { entry, item: 0 },
      transcriptKey: id,
      version: 1,
    } as ThreadItem;
  }

  function initialRead(): ThreadReadResponse {
    return {
      thread: testThread(REF, {
        turns: [
          {
            id: "turn_1",
            status: "completed",
            itemsView: "outline",
            items: [10, 12, 14, 16, 18, 20].map((entry, index) => outlineItem(`item_${index}`, "turn_1", entry)),
          },
        ],
      }),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 40 },
      olderCursor: "cursor-1",
    } as ThreadReadResponse;
  }

  function olderRead(): ThreadTurnsListResponse {
    return {
      data: [
        {
          id: "turn_0",
          version: 1,
          status: "completed",
          itemsView: "outline",
          items: [outlineItem("item_older", "turn_0", 1)],
        },
      ],
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 40 },
    } as ThreadTurnsListResponse;
  }

  test("scrolling past the midpoint asks for the next older outline chunk once", async () => {
    const external = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight: 300,
      rowHeights: Array.from({ length: 24 }, () => 5000),
    }));
    try {
      const reads: Array<{ cursor?: string; itemsView?: string }> = [];
      let resolveOlder: ((value: ThreadTurnsListResponse) => void) | undefined;
      connectReadyFakeClient((fake) => {
        fake.scriptHandshake({
          serverInfo: { name: "outline-fake", version: "0.0.0" },
          protocolVersion: 1,
          sourceId: "outline-test",
          features: {
            threadList: false,
            threadTurnsList: true,
            turnStart: false,
            turnSteer: false,
            threadClear: false,
            threadShutdown: false,
            forkFromTurn: false,
            tasks: false,
            transcriptList: false,
            modelList: false,
            directoryComplete: false,
            auth: false,
            historyOutlineV1: true,
          },
        } as never);
        fake.on("thread/read", () => initialRead());
        fake.on("thread/turns/list", (params) => {
          const page = params as { cursor?: string; itemsView?: string };
          reads.push(page);
          if (page.cursor === "cursor-1") {
            return new Promise<ThreadTurnsListResponse>((resolve) => {
              resolveOlder = resolve;
            });
          }
          return olderRead();
        });
      });
      await threadsStore.getState().ensureThread(REF);
      const model = threadsStore.getState().threads.get(REF);
      if (model === undefined) throw new Error("the outline thread did not hydrate");
      const listRef = createRef<VirtualListHandle>();
      render(
        <TranscriptBody
          model={model}
          config={preset("chat")}
          surface="live"
          disclosureScope="live:midpoint"
          hydrator={outlineHydratorFor(REF)}
          listRef={listRef}
        />,
      );
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");
      // The first paint has not scrolled: no page is requested.
      expect(reads.some((read) => read.cursor === "cursor-1")).toBe(false);
      await act(async () => {
        port.scrollTop = port.scrollHeight - port.clientHeight;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      expect(reads.some((read) => read.cursor === "cursor-1")).toBe(false);

      await act(async () => {
        port.scrollTop = 1;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      await waitFor(() => expect(reads.some((read) => read.cursor === "cursor-1")).toBe(true));
      const asked = reads.filter((read) => read.cursor === "cursor-1");
      expect(asked[0]?.itemsView).toBe("outline");

      // Crossing the same chunk's midpoint again while the page is in flight
      // reuses the one request.
      await act(async () => {
        port.scrollTop = 40;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      await act(async () => {
        port.scrollTop = 1;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      expect(reads.filter((read) => read.cursor === "cursor-1")).toHaveLength(1);

      await act(async () => resolveOlder?.(olderRead()));
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("a held place keeps the midpoint prefetch local until the reader moves", async () => {
    const external = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight: 300,
      rowHeights: Array.from({ length: 24 }, () => 5000),
    }));
    try {
      const reads: Array<{ cursor?: string }> = [];
      connectReadyFakeClient((fake) => {
        fake.scriptHandshake({
          serverInfo: { name: "outline-fake", version: "0.0.0" },
          protocolVersion: 1,
          sourceId: "outline-test",
          features: {
            threadList: false,
            threadTurnsList: true,
            turnStart: false,
            turnSteer: false,
            threadClear: false,
            threadShutdown: false,
            forkFromTurn: false,
            tasks: false,
            transcriptList: false,
            modelList: false,
            directoryComplete: false,
            auth: false,
            historyOutlineV1: true,
          },
        } as never);
        fake.on("thread/read", () => initialRead());
        fake.on("thread/turns/list", (params) => {
          reads.push(params as { cursor?: string });
          return olderRead();
        });
      });
      await threadsStore.getState().ensureThread(REF);
      const model = threadsStore.getState().threads.get(REF);
      if (model === undefined) throw new Error("the outline thread did not hydrate");
      const listRef = createRef<VirtualListHandle>();
      const props = {
        model,
        config: preset("chat"),
        surface: "live",
        disclosureScope: "live:midpoint-held",
        hydrator: outlineHydratorFor(REF),
        listRef,
      } as const;
      const view = render(<TranscriptBody {...props} holdsPlace />);
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");

      // A held place near the oldest chunk's midpoint is where Find or a jump
      // put the reader, not a place they scrolled to.
      await act(async () => {
        port.scrollTop = 1;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      expect(reads.some((read) => read.cursor === "cursor-1")).toBe(false);

      // The reader moves, which lifts the hold in the real flow.
      await act(async () => {
        view.rerender(<TranscriptBody {...props} holdsPlace={false} />);
      });
      await act(async () => external.notify());
      await waitFor(() => expect(reads.some((read) => read.cursor === "cursor-1")).toBe(true));
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("following the live bottom keeps the midpoint prefetch idle until the reader scrolls away", async () => {
    const external = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight: 300,
      rowHeights: Array.from({ length: 24 }, () => 5000),
    }));
    try {
      const reads: Array<{ cursor?: string }> = [];
      connectReadyFakeClient((fake) => {
        fake.scriptHandshake({
          serverInfo: { name: "outline-fake", version: "0.0.0" },
          protocolVersion: 1,
          sourceId: "outline-test",
          features: {
            threadList: false,
            threadTurnsList: true,
            turnStart: false,
            turnSteer: false,
            threadClear: false,
            threadShutdown: false,
            forkFromTurn: false,
            tasks: false,
            transcriptList: false,
            modelList: false,
            directoryComplete: false,
            auth: false,
            historyOutlineV1: true,
          },
        } as never);
        fake.on("thread/read", () => initialRead());
        fake.on("thread/turns/list", (params) => {
          reads.push(params as { cursor?: string });
          return olderRead();
        });
      });
      await threadsStore.getState().ensureThread(REF);
      const model = threadsStore.getState().threads.get(REF);
      if (model === undefined) throw new Error("the outline thread did not hydrate");
      const listRef = createRef<VirtualListHandle>();
      let following = true;
      render(
        <TranscriptBody
          model={model}
          config={preset("chat")}
          surface="live"
          disclosureScope="live:midpoint-following"
          hydrator={outlineHydratorFor(REF)}
          listRef={listRef}
          followingBottom={() => following}
        />,
      );
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");

      await act(async () => {
        port.scrollTop = 1;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      expect(reads.some((read) => read.cursor === "cursor-1")).toBe(false);

      following = false;
      await act(async () => {
        port.scrollTop = 2;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      await waitFor(() => expect(reads.some((read) => read.cursor === "cursor-1")).toBe(true));
    } finally {
      cleanup();
      external.restore();
    }
  });
});

describe("TranscriptBody viewport bindings", () => {
  function positionedWindow(start: number): ThreadModel {
    const items = Array.from({ length: 20 }, (_, index) => {
      const entry = start + index;
      return {
        id: `item_${entry}`,
        turnId: "turn_viewport",
        type: "userMessage",
        text: `message ${entry}`,
        status: "completed",
        position: entry === 4 || entry === 7 ? undefined : { entry, item: 0 },
        version: 1,
        transcriptKey: `tk_${entry}`,
      } as ItemModel;
    });
    return {
      ref: "preview:viewport",
      threadId: "thread_viewport",
      name: "Viewport",
      status: { type: "idle" },
      modelProvider: "anthropic",
      model: "claude",
      askPending: false,
      pendingEscalations: [],
      turns: [{ id: "turn_viewport", status: "completed", items }],
    } as unknown as ThreadModel;
  }

  test("reports the visible positioned range once and keeps the anchored row across a rolling-window replacement", async () => {
    const external = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight: 300,
      rowHeights: Array.from({ length: 30 }, () => 100),
    }));
    try {
      const firstWindow = positionedWindow(1);
      const secondWindow = positionedWindow(3);
      const listRef = createRef<VirtualListHandle>();
      const onVisiblePosition =
        vi.fn<(first: ThreadItemPosition | undefined, last: ThreadItemPosition | undefined) => void>();
      let following = false;
      const followingBottom = () => following;
      const config = preset("chat");
      const renderWindow = (model: ThreadModel) => (
        <TranscriptBody
          model={model}
          config={config}
          surface="live"
          disclosureScope="viewport:bindings"
          listRef={listRef}
          followingBottom={followingBottom}
          onVisiblePosition={onVisiblePosition}
        />
      );
      const view = render(renderWindow(firstWindow));
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");
      const topVisibleAnchor = () => {
        const portTop = port.getBoundingClientRect().top;
        const intersecting = Array.from(port.querySelectorAll<HTMLElement>('[data-testid="transcript-row"]'))
          .map((row) => ({ id: row.dataset.rowId ?? "", rect: row.getBoundingClientRect() }))
          .filter((row) => row.rect.bottom > portTop && row.rect.top <= portTop)
          .sort((a, b) => b.rect.top - a.rect.top);
        const top = intersecting[0];
        if (top === undefined) throw new Error("no transcript row intersects the viewport top");
        return { id: top.id, offset: top.rect.top - portTop };
      };

      await act(async () => {
        port.scrollTop = 350;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      // The visible window edges (entries 4 and 7) carry no position; the
      // reported range names the real positioned items inside the window.
      await waitFor(() =>
        expect(onVisiblePosition).toHaveBeenLastCalledWith({ entry: 5, item: 0 }, { entry: 6, item: 0 }, false),
      );
      const calls = onVisiblePosition.mock.calls.length;
      const anchorBefore = topVisibleAnchor();

      view.rerender(renderWindow(firstWindow));
      await act(async () => external.notify());
      expect(onVisiblePosition.mock.calls.length).toBe(calls);

      view.rerender(renderWindow(secondWindow));
      await act(async () => external.notify());
      await act(async () => external.notify());
      expect(topVisibleAnchor()).toEqual(anchorBefore);
      following = true;
      view.rerender(renderWindow(secondWindow));
      await act(async () => external.notify());
      expect(onVisiblePosition).toHaveBeenLastCalledWith(undefined, undefined, false);
    } finally {
      external.restore();
    }
  });

  test.each([8, 0])("rechecks the measured end as hidden rows advance past %i messages", async (visible) => {
    function chatWindow(count: number) {
      const model = positionedWindow(1);
      const turn = model.turns[0]!;
      turn.items = turn.items.slice(0, count).map((item, i) => (i < visible ? item : { ...item, type: "reasoning" }));
      return model;
    }
    const external = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight: 300,
      rowHeights: Array.from({ length: 12 }, () => 100),
    }));
    try {
      const listRef = createRef<VirtualListHandle>();
      const onVisiblePosition =
        vi.fn<
          (first: ThreadItemPosition | undefined, last: ThreadItemPosition | undefined, measuredEnd?: boolean) => void
        >();
      const config = preset("chat");
      const renderWindow = (model: ThreadModel) => (
        <TranscriptBody
          model={model}
          config={config}
          surface="live"
          disclosureScope="viewport:chat-end"
          listRef={listRef}
          followingBottom={() => false}
          onVisiblePosition={onVisiblePosition}
        />
      );
      const view = render(renderWindow(chatWindow(18)));
      await act(async () => external.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript port did not mount");

      await act(async () => {
        port.scrollTop = Math.max(0, port.scrollHeight - port.clientHeight);
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      const checkEnd = () => {
        const lastCall = onVisiblePosition.mock.calls.at(-1);
        if (!visible) expect(lastCall?.[0]).toBeUndefined();
        expect(lastCall?.[1]).toEqual(visible ? { entry: visible, item: 0 } : undefined);
        expect(lastCall?.[2]).toBe(true);
      };
      await waitFor(checkEnd);

      const callsAtEnd = onVisiblePosition.mock.calls.length;
      view.rerender(renderWindow(chatWindow(20)));
      await act(async () => external.notify());
      await waitFor(() => {
        expect(onVisiblePosition.mock.calls.length).toBeGreaterThan(callsAtEnd);
        checkEnd();
      });
    } finally {
      external.restore();
    }
  });
});
