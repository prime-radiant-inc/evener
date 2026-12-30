import {
  type ItemModel,
  makeTranscriptDisplayConfig,
  type ThreadModel,
  type ThreadReadResponse,
  type TranscriptDisplayConfigV1,
  type TurnModel,
} from "@evener/appwire-client";
import { act, fireEvent, render } from "@testing-library/react";
import { createRef, type ReactNode, type RefObject } from "react";
import { useStore } from "zustand";
import { installKeybindings } from "../../../shell/installKeybindings";
import { conversationPaneLifetime } from "../../../shell/paneLifetime";
import { type OpenPaneRecord, workspaceStore } from "../../../shell/workspace";
import { transcriptDisplayStore } from "../../../stores/transcriptDisplay";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import { type CommittedVirtualListLayout, VirtualList, type VirtualListHandle } from "../../../widgets";
import {
  type CapturedTranscriptView,
  captureTranscriptView,
  resetTranscriptViewRegistryForTests,
} from "./flow/transcriptViewRegistry";
import { useTranscriptScroll } from "./flow/useTranscriptScroll";
import { useTranscriptScrollKeys } from "./flow/useTranscriptScrollKeys";
import { useTranscriptViewRegistration } from "./flow/useTranscriptViewRegistration";
import { readingEntryPoint } from "./flow/viewAnchor";
import { TranscriptBody, type TranscriptBodyProps } from "./TranscriptBody";
import {
  holdReaderFrames,
  installTranscriptGeometry,
  type TranscriptTestGeometry,
} from "./transcriptReadingGeometryTestUtils";
import { retainedTranscriptReadView } from "./transcriptReadView";

/** Configuration a read-only transcript body renders with, or a hook that selects it. */
type ReadingBodyConfig = TranscriptDisplayConfigV1 | (() => TranscriptDisplayConfigV1);

export interface MountReadingBodyOptions {
  /** Geometry the installed transcript geometry source serves to the mounted body. */
  geometry: TranscriptTestGeometry;
  /** Turns rendered over the preview fixture when no complete model is supplied. */
  turns?: ThreadModel["turns"];
  /** Complete thread model the mounted body renders. */
  model?: ThreadModel;
  /** Display configuration the mounted body renders with, or a hook that selects it. */
  config: ReadingBodyConfig;
  /** Disclosure scope the mounted body uses for its rows and disclosures. */
  disclosureScope: string;
  /** View id the mounted body registers in the transcript view registry. */
  viewId: string;
  /** List handle the mounted body populates for its scroll port and layout reads. */
  listRef?: RefObject<VirtualListHandle | null>;
  /** Element rendered before the mounted body. */
  before?: ReactNode;
  /** Following-bottom callback passed to the mounted body. */
  followingBottom?: TranscriptBodyProps["followingBottom"];
  /** Synthetic trailing row passed to the mounted body. */
  trailingRow?: TranscriptBodyProps["trailingRow"];
  /** Initial view capture passed to the mounted body. */
  initialViewCapture?: CapturedTranscriptView;
}

interface ReadingBodyProps {
  model: ThreadModel;
  disclosureScope: string;
  viewId: string;
  listRef: RefObject<VirtualListHandle | null>;
  followingBottom?: TranscriptBodyProps["followingBottom"];
  trailingRow?: TranscriptBodyProps["trailingRow"];
  initialViewCapture?: CapturedTranscriptView;
}

function StaticConfigReadingBody({ config, ...props }: ReadingBodyProps & { config: TranscriptDisplayConfigV1 }) {
  return <TranscriptBody {...props} config={config} surface="readOnly" />;
}

function HookConfigReadingBody({
  useConfig,
  ...props
}: ReadingBodyProps & { useConfig: () => TranscriptDisplayConfigV1 }) {
  return <TranscriptBody {...props} config={useConfig()} surface="readOnly" />;
}

function readingBodyFor(options: MountReadingBodyOptions, listRef: RefObject<VirtualListHandle | null>): ReactNode {
  if (options.turns === undefined && options.model === undefined) {
    throw new Error("Read-only transcript body needs turns or a model");
  }
  const model =
    options.model === undefined
      ? { ...makeTranscriptPreviewModel(), turns: options.turns ?? [] }
      : options.turns === undefined
        ? options.model
        : { ...options.model, turns: options.turns };
  const bodyProps: ReadingBodyProps = {
    model,
    disclosureScope: options.disclosureScope,
    viewId: options.viewId,
    listRef,
    followingBottom: options.followingBottom,
    trailingRow: options.trailingRow,
    initialViewCapture: options.initialViewCapture,
  };
  const body =
    typeof options.config === "function" ? (
      <HookConfigReadingBody {...bodyProps} useConfig={options.config} />
    ) : (
      <StaticConfigReadingBody {...bodyProps} config={options.config} />
    );
  return options.before === undefined ? (
    body
  ) : (
    <>
      {options.before}
      {body}
    </>
  );
}

/** Mounts a read-only transcript body over one geometry and returns its reading handle. */
export async function mountReadingBody(options: MountReadingBodyOptions) {
  let current = { ...options };
  const listRef = options.listRef ?? createRef<VirtualListHandle>();
  const external = installTranscriptGeometry(() => current.geometry);
  let rendered: ReturnType<typeof render> | undefined;

  const port = () => {
    const element = listRef.current?.getScrollElement();
    if (!element) throw new Error("Read-only transcript body has no scroll port");
    return element;
  };

  function unmount() {
    rendered?.unmount();
    rendered = undefined;
  }

  function dispose() {
    unmount();
    external.restore();
    resetTranscriptViewRegistryForTests();
  }

  async function mount(update?: Partial<MountReadingBodyOptions>) {
    if (rendered) throw new Error("Read-only transcript body is already mounted");
    current = { ...current, ...update };
    // Attachment measurements run after commit, before browser rendering updates or
    // reader input. Keep that ordering before establishing a measured reading point.
    await act(async () => {
      rendered = render(readingBodyFor(current, listRef));
    });
    port();
  }

  try {
    await mount();
  } catch (error) {
    dispose();
    throw error;
  }

  return {
    port,
    rerender(update: Partial<MountReadingBodyOptions>) {
      if (!rendered) throw new Error("Read-only transcript body is not mounted");
      current = { ...current, ...update };
      rendered.rerender(readingBodyFor(current, listRef));
    },
    notify(include?: (target: HTMLElement) => boolean) {
      external.notify(include);
    },
    observedTargets() {
      return external.observedTargets();
    },
    unmount,
    mount,
    dispose,
  };
}

/** A real retained reader, shared gesture hook and focused key dispatcher. */
export function mountReaderScene(
  id: string,
  rowHeights = [1600, 1000],
  widget?: { estimate: number; viewportHeight: number },
  loadOlder?: () => Promise<void>,
) {
  const pane: OpenPaneRecord = { id, type: "transcript", params: { ref: id }, slot: "main" };
  workspaceStore.setState((state) => ({ panes: [...state.panes, pane], focusedPaneId: id }));
  const lifetime = conversationPaneLifetime(pane);
  const view = retainedTranscriptReadView(lifetime, id, "transcript");
  const geometry = { width: 152, viewportHeight: widget?.viewportHeight ?? 400, rowHeights };
  const external = installTranscriptGeometry(() => geometry);
  const frames = holdReaderFrames();
  const listRef = createRef<VirtualListHandle>();
  const model = {
    ...makeTranscriptPreviewModel(),
    ref: id,
    turns: rowHeights.map((_, index) => {
      const name = index === 0 ? "current" : `tail-${index}`;
      return {
        id: name,
        status: "completed",
        items: [{ id: `${name}-entry`, turnId: name, type: "userMessage", text: name, status: "completed" }],
      };
    }),
  };
  const anchorEntries = model.turns.map((turn, index) => ({
    id: turn.items[0]?.id ?? "",
    index,
    sourceIndex: index,
    isMessage: true,
  }));
  let layout: CommittedVirtualListLayout | undefined;
  let scrollFlow: ReturnType<typeof useTranscriptScroll> | undefined;
  const tools = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const requestOlder = loadOlder ?? (async () => {});
  function Reader({ initial }: { initial?: CapturedTranscriptView }) {
    const config = useStore(transcriptDisplayStore, (state) => state.local.desktop ?? tools);
    const flow = useTranscriptScroll({
      ref: id,
      model,
      listRef,
      initialViewCapture: initial,
      loadOlder: requestOlder,
      renderedRowCount: model.turns.length,
      anchorEntries,
      onReaderIntent: view.supersedePositioning,
      onReaderMovement: view.syncPositioningMovement,
    });
    scrollFlow = flow;
    useTranscriptScrollKeys({
      paneId: id,
      listRef,
      jumpToBottom: flow.jumpToBottom,
      markGesture: flow.markGesture,
      pageAtBoundary: flow.pageAtBoundary,
      onPositioningCommand: view.supersedePositioning,
    });
    const registration = useTranscriptViewRegistration({
      enabled: widget !== undefined,
      id: view.id,
      readView: view,
      listRef,
      renderedRowCount: model.turns.length,
      anchorEntries,
      followingBottom: flow.isFollowingBottom,
      initialViewCapture: initial,
    });
    return (
      <>
        <textarea aria-label="Neighbor editor" defaultValue="keep this selection" />
        <button type="button">Inspector focus</button>
        <button type="button" onClick={flow.jumpToBottom}>
          Jump to live
        </button>
        {widget ? (
          <section data-testid="transcript-virtual-list">
            <VirtualList
              ref={listRef}
              dynamic
              anchorToEnd={!registration.hasRetainedPlacement()}
              readingPoint={() => {
                const port = listRef.current?.getScrollElement();
                return port ? readingEntryPoint(port) : undefined;
              }}
              count={rowHeights.length}
              estimateSize={() => widget.estimate}
              getItemKey={(index) => model.turns[index]?.id ?? index}
              renderRow={(index) => (
                <div
                  data-view-anchor-id={anchorEntries[index]?.id}
                  data-view-anchor-index={index}
                  data-view-anchor-source-index={index}
                  data-view-anchor-message="true"
                >
                  {model.turns[index]?.items[0]?.text}
                </div>
              )}
              onChange={() => flow.restoreViewAnchorAfterMeasurement()}
              onLayout={(value) => {
                layout = value;
                registration.restoreAfterLayout(value);
                if (!registration.isPlacementPending() && value.isCurrent()) {
                  flow.restoreViewAnchorAfterMeasurement(value);
                }
              }}
            />
          </section>
        ) : (
          <TranscriptBody
            model={model}
            config={config}
            surface="readOnly"
            disclosureScope={view.id}
            viewId={view.id}
            readView={view}
            initialViewCapture={initial}
            listRef={listRef}
            followingBottom={flow.isFollowingBottom}
            historyPosition={flow.historyPosition}
            onMeasurementsChange={flow.restoreViewAnchorAfterMeasurement}
          />
        )}
      </>
    );
  }
  installKeybindings();
  view.setReadable(true);
  let mounted = render(<Reader />);
  const port = () => {
    const element = listRef.current?.getScrollElement();
    if (!element) throw new Error("Actual retained reader has no scroll port");
    return element;
  };
  return {
    view,
    lifetime,
    pane,
    geometry,
    external,
    frames,
    listRef,
    port,
    flow() {
      if (!scrollFlow) throw new Error("Actual shared scroll hook has not rendered");
      return scrollFlow;
    },
    layout() {
      if (!layout) throw new Error("Actual committed widget payload has not published");
      return layout;
    },
    async start(offset = 900) {
      await act(async () => external.notify());
      await act(async () => frames.release());
      await act(async () => frames.release());
      await act(async () => {
        fireEvent.wheel(port(), { deltaY: -100 });
        port().scrollTop = offset + 100;
        fireEvent.scroll(port());
      });
      await act(async () => {
        port().scrollTop = offset;
        fireEvent.scroll(port());
      });
    },
    async holdReflow(nextHeight = 700) {
      geometry.width = 352;
      geometry.rowHeights[0] = nextHeight;
      await act(async () => external.notify((target) => target === port()));
    },
    capture() {
      return captureTranscriptView(view.id);
    },
    appendRow(height: number) {
      const index = rowHeights.length;
      const name = `tail-${index}`;
      rowHeights.push(height);
      model.turns.push({
        id: name,
        status: "completed",
        items: [{ id: `${name}-entry`, turnId: name, type: "userMessage", text: name, status: "completed" }],
      });
      anchorEntries.push({ id: `${name}-entry`, index, sourceIndex: index, isMessage: true });
      mounted.rerender(<Reader />);
    },
    remount(initial = view.getCapture()) {
      view.setReadable(false);
      mounted.unmount();
      view.setReadable(true);
      mounted = render(<Reader initial={initial ?? view.getCapture()} />);
    },
    dispose() {
      mounted.unmount();
      lifetime.dispose();
      external.restore();
      frames.restore();
      if (workspaceStore.getState().panes.includes(pane)) workspaceStore.getState().closePane(id);
    },
  };
}

export function readerTouch(target: HTMLElement, type: string, clientY: number) {
  const event = new Event(type, { bubbles: true, cancelable: true });
  Object.defineProperty(event, "touches", { value: [{ clientY }] });
  target.dispatchEvent(event);
}

/** Wire rows supplied at the scripted transport boundary, not a mocked reader. */
export function readerWireTurns(ref: string): ThreadReadResponse["thread"]["turns"] {
  return ["current", "tail"].map((name) => ({
    id: `${ref}-${name}`,
    status: "completed",
    itemsView: "full",
    items: [
      {
        id: `${ref}-${name}-entry`,
        turnId: `${ref}-${name}`,
        type: "userMessage",
        text: `${ref} ${name} reading content`,
        status: "completed",
      },
    ],
  }));
}

/** A system notice item whose id and text use the given id. */
export function noticeItem(id: string): ItemModel {
  return {
    id,
    turnId: "t1",
    type: "systemMessage",
    text: `notice ${id}`,
    status: "completed",
  };
}

/** One completed t1 turn holding the item built for each id in order. */
export function turnWithItems(ids: readonly string[], buildItem: (id: string) => ItemModel): TurnModel {
  return {
    id: "t1",
    status: "completed",
    items: ids.map((id) => buildItem(id)),
  };
}

/** The completed head turn holding its one user message entry. */
export function headTurn(): TurnModel {
  return {
    id: "head",
    status: "completed",
    items: [{ id: "head-entry", turnId: "head", type: "userMessage", text: "head", status: "completed" }],
  };
}
