import { describe, expect, it, vi } from "vitest";
import { getToasts } from "../../../widgets/toast/store";
import {
  captureRecoverySendIntent,
  pushRecoveryRefusal,
  pushSelectionRefusal,
  selectionRefusal,
  spelledImageMarkers,
  unbackedAttachmentRangesIn,
} from "./submitProtocol";

describe("selectionRefusal", () => {
  it("refuses staged selections the target never advertised", () => {
    expect(selectionRefusal({ skillNames: ["a"] }, undefined)).toBe("skill-unsupported");
    expect(selectionRefusal({ skillNames: ["a"] }, { skillInput: false })).toBe("skill-unsupported");
    expect(selectionRefusal({ commandNames: ["c"] }, { skillInput: true })).toBe("command-unsupported");
  });

  it("accepts selections the target advertises and empty selections anywhere", () => {
    expect(selectionRefusal({ skillNames: ["a"], commandNames: ["c"] }, { skillInput: true, commandInput: true })).toBe(
      undefined,
    );
    expect(selectionRefusal({ skillNames: [], commandNames: [] }, undefined)).toBe(undefined);
    expect(selectionRefusal({}, undefined)).toBe(undefined);
  });

  it("refuses files the target never advertised, and keeps images separate", () => {
    expect(selectionRefusal({ hasFiles: true }, undefined)).toBe("file-unsupported");
    expect(selectionRefusal({ hasFiles: true }, { fileInput: false })).toBe("file-unsupported");
    expect(selectionRefusal({ hasFiles: true }, { fileInput: true })).toBe(undefined);
    // Images are not files: a target with no file capability still takes an
    // image-only draft.
    expect(selectionRefusal({ hasFiles: false }, undefined)).toBe(undefined);
    // A skill refusal outranks a file refusal: neither would be sendable, and
    // the selection is the more specific thing the person can act on.
    expect(selectionRefusal({ skillNames: ["a"], hasFiles: true }, undefined)).toBe("skill-unsupported");
  });
});

describe("refusal toasts", () => {
  it("names each refusal outcome by reason so surfaces report the same thing", () => {
    const before = getToasts().length;
    pushSelectionRefusal("skill-unsupported");
    pushSelectionRefusal("command-unsupported");
    pushSelectionRefusal("file-unsupported");
    pushRecoveryRefusal("changed");
    pushRecoveryRefusal("consumed");
    expect(
      getToasts()
        .slice(before)
        .map((toast) => [toast.kind, toast.reason]),
    ).toEqual([
      ["error", "skill-unsupported"],
      ["error", "command-unsupported"],
      ["error", "file-unsupported"],
      ["info", "changed"],
      ["info", "consumed"],
    ]);
  });
});

describe("unbacked image markers", () => {
  it("reads every marker the text spells, deduplicated and ascending", () => {
    expect(spelledImageMarkers("no anchors here")).toEqual([]);
    expect(spelledImageMarkers("[image 2] then [image 1] then [image 2]")).toEqual([1, 2]);
    // A near miss is not a marker: the pattern is the one markerText renders.
    expect(spelledImageMarkers("[image two] [image ] image 3")).toEqual([]);
  });

  it("reports adopted markers the outgoing text still spells, and nothing else", () => {
    expect(unbackedAttachmentRangesIn("Cascade reader draft[image 1]", [], [1])).toEqual([
      { marker: 1, start: 20, end: 29 },
    ]);
    // Typed prose is never adopted, so it is never refused.
    expect(unbackedAttachmentRangesIn("look at [image 1]", [], [])).toEqual([]);
    // The person deleted the adopted reference: the anchor is gone with it.
    expect(unbackedAttachmentRangesIn("Cascade reader draft", [], [1])).toEqual([]);
    // An adopted marker that no longer appears is not reported, while one that
    // still does is - the pair is read as it stands.
    expect(unbackedAttachmentRangesIn("[image 2][image 3]", [], [1, 3])).toEqual([{ marker: 3, start: 9, end: 18 }]);
  });
});

describe("unbacked attachment ranges", () => {
  it("reports an adopted file anchor the same way as an adopted image anchor", () => {
    const fileRange = { kind: "file", marker: 1, start: 8, end: 16 } as const;
    expect(unbackedAttachmentRangesIn("look at [file 1]", [], [])).toEqual([]);
    expect(unbackedAttachmentRangesIn("look at [file 1]", [fileRange])).toEqual([fileRange]);
    // The person deleted the adopted anchor: nothing is reported.
    expect(unbackedAttachmentRangesIn("look at", [fileRange])).toEqual([]);
  });

  it("never conflates a file anchor with an image anchor of the same number", () => {
    const fileRange = { kind: "file", marker: 1, start: 0, end: 8 } as const;
    const imageRange = { kind: "image", marker: 1, start: 14, end: 23 } as const;
    const text = "[file 1] plus [image 1]";
    // Only the file occurrence was staged by a writer; the typed image literal
    // beside it is prose and stays sendable.
    expect(unbackedAttachmentRangesIn(text, [fileRange])).toEqual([fileRange]);
    // A legacy bare number names images only, so it can never adopt "[file 1]".
    expect(unbackedAttachmentRangesIn("[file 1][image 1]", [], [1])).toEqual([{ marker: 1, start: 8, end: 17 }]);
    // Both adopted occurrences are reported, in document order.
    expect(unbackedAttachmentRangesIn(text, [fileRange, imageRange])).toEqual([fileRange, imageRange]);
  });
});

// Round-5 review L2: the press-time capture derives two promises from ONE
// snapshot, and a submission that exits through one half's rejection (the
// capture read failed while the Send waited) leaves the other half forever
// unobserved - a rejected promise with no handler that surfaces as an
// unhandled rejection. Each derived half needs its own inert rejection sink.
import { IDBFactory } from "fake-indexeddb";
import { MutationOutboxIndexedDB } from "../../../stores/mutationOutboxIndexedDB";
import { setMutationStorageForTests } from "../../../stores/threads";

class CaptureFailingStorage extends MutationOutboxIndexedDB {
  getRecoveryWithStopEpoch(): Promise<never> {
    return Promise.reject(new Error("capture read failed"));
  }
}

it("a failed capture leaves the unobserved half no unhandled rejection", async () => {
  const indexedDB = new IDBFactory();
  vi.stubGlobal("indexedDB", indexedDB);
  try {
    const storage = new CaptureFailingStorage({ indexedDB, databaseName: "capture-fails" });
    setMutationStorageForTests(storage);
    const intent = captureRecoverySendIntent("ref-a", "mutation-a");
    // The submission observes one half and exits through its rejection; the
    // other half is never awaited. The no-unhandled-rejection claim is pinned
    // by this file run's exit, not an in-test listener (vitest intercepts
    // process-level unhandledRejection dispatch, so a per-test listener cannot
    // discriminate - the threads.backpressure and transcript-scroll precedents):
    // with the sinks removed this run exits 1 naming the capture failure as
    // the unobserved half's unhandled rejection; with them it exits 0.
    await expect(intent.durableSnapshot).rejects.toBeDefined();
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
  } finally {
    vi.unstubAllGlobals();
  }
});
