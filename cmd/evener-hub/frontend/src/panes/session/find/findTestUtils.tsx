// Shared test harness for Find over the real transcript renderers. jsdom has no
// CSS Custom Highlight API, so these tests supply the two globals a supporting
// browser has and read back what Find registers.
import {
  projectThread,
  type ThreadModel,
  type TranscriptDisplayConfigV1,
  type TurnModel,
} from "@evener/appwire-client";
import { screen } from "@testing-library/react";
import { useMemo, useRef } from "react";
import { vi } from "vitest";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import type { VirtualListHandle } from "../../../widgets";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { resetMermaidRenderStateForTests } from "../../../widgets/mermaid/renderState";
import { TranscriptBody, transcriptRowsForProjection } from "../transcript/TranscriptBody";
import { FindBar } from "./FindBar";
import { FIND_CURRENT_ATTRIBUTE } from "./findMarks";
import { resetFindRequestsForTests } from "./findRequest";
import { resetFindRevealForTests } from "./findReveal";
import { useFindInSession } from "./useFindInSession";

export const REF = "ref_a";

export class FakeHighlight {
  readonly ranges: Range[];
  constructor(...ranges: Range[]) {
    this.ranges = ranges;
  }
}

let registry = new Map<string, FakeHighlight>();
const rangeRect = Object.getOwnPropertyDescriptor(Range.prototype, "getBoundingClientRect");
let rangeGeometryInstalled = false;

// Install the browser highlight globals and, unless a caller opts out, give
// jsdom the Range geometry a landing measures. The registry is returned for
// direct highlight assertions.
export function installFindHighlights({
  rangeGeometry = true,
}: {
  rangeGeometry?: boolean;
} = {}): Map<string, FakeHighlight> {
  registry = new Map();
  vi.stubGlobal("Highlight", FakeHighlight);
  vi.stubGlobal("CSS", { highlights: registry });
  if (rangeGeometry) {
    // jsdom has no Range geometry; a match occupies its anchor's test geometry.
    Object.defineProperty(Range.prototype, "getBoundingClientRect", {
      configurable: true,
      value: function (this: Range) {
        return this.startContainer.parentElement?.getBoundingClientRect() ?? new DOMRect();
      },
    });
    rangeGeometryInstalled = true;
  }
  return registry;
}

export function restoreFindHighlights(): void {
  vi.unstubAllGlobals();
  if (rangeGeometryInstalled) {
    if (rangeRect) Object.defineProperty(Range.prototype, "getBoundingClientRect", rangeRect);
    else Reflect.deleteProperty(Range.prototype, "getBoundingClientRect");
    rangeGeometryInstalled = false;
  }
}

export function resetFindTestState(): void {
  resetDisclosureStoreForTests();
  resetFindRequestsForTests();
  resetFindRevealForTests();
  resetMermaidRenderStateForTests();
}

export const painted = (name: string) => (registry.get(name)?.ranges ?? []).map((range) => range.toString());
export const currentRanges = () => registry.get("evener-find-current")?.ranges ?? [];

export function turn(items: TurnModel["items"], status: TurnModel["status"] = "completed"): TurnModel {
  return { id: "t1", status, items };
}

export function modelOf(turns: TurnModel[]): ThreadModel {
  return { ...makeTranscriptPreviewModel(), ref: REF, turns };
}

export function FindRowHarness({
  model,
  config,
  scope,
  cwd,
}: {
  model: ThreadModel;
  config: TranscriptDisplayConfigV1;
  scope: string;
  cwd?: string;
}) {
  const port = useRef<HTMLDivElement>(null);
  const list = useRef<VirtualListHandle>({
    scrollToIndex: () => {},
    getScrollElement: () => port.current,
    isLayoutCurrent: () => true,
    getVisibleRange: () => null,
  });
  const rows = useMemo(
    () => transcriptRowsForProjection(projectThread(model, config), undefined, config),
    [model, config],
  );
  const find = useFindInSession({
    ref: REF,
    paneId: "pane_a",
    rows,
    listRef: list,
    ownerDocument: document,
    jumpToRow: () => {},
    holdPosition: () => {},
    releaseHold: () => {},
    markGesture: () => {},
    olderPageKey: null,
    olderLoading: false,
    olderError: null,
    olderPermanent: false,
    findOlder: () => {},
    cancelFindOlder: () => {},
    ownsKeyboard: () => true,
    itemLoaded: () => true,
    transcriptMounted: true,
    config,
    ...(cwd === undefined ? {} : { cwd }),
    disclosureScope: scope,
  });
  return (
    <>
      {find.view && <FindBar view={find.view} />}
      <div ref={port}>
        <TranscriptBody model={model} config={config} surface="preview" disclosureScope={scope} sessionRef={REF} />
      </div>
    </>
  );
}

export const bar = () => screen.getByTestId("find-bar");
export const count = () => Number(bar().getAttribute("data-find-count"));
export const currentAnchor = () => document.querySelector(`[${FIND_CURRENT_ATTRIBUTE}]`) as HTMLElement | null;
