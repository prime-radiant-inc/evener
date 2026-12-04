import { MAX_ATTACHMENT_BYTES, MAX_FILE_BYTES, MAX_SOURCE_BYTES, MAX_SOURCE_PIXELS } from "@evener/appwire-client";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import * as ImageEncoding from "./encodeImage";
import { type TextEditor, useAttachments } from "./useAttachments";

// Same jsdom canvas-stub technique as encodeImage.test.ts (see that file's
// own header comment) - useAttachments calls the REAL encodeImage
// internally, so its tests exercise the real orchestration end to end
// rather than mocking the module it depends on.
const realEncodeImage = ImageEncoding.encodeImage;
let originalGetContext: typeof HTMLCanvasElement.prototype.getContext;
let originalToBlob: typeof HTMLCanvasElement.prototype.toBlob;
let originalImage: typeof Image;
let originalCreateObjectURL: typeof URL.createObjectURL;
let originalRevokeObjectURL: typeof URL.revokeObjectURL;
let decodes: Promise<void>[];
let pendingEncodes: Promise<unknown>[];
let encodeSpy: ReturnType<typeof vi.spyOn>;

beforeEach(() => {
  decodes = [];
  pendingEncodes = [];
  encodeSpy = vi.spyOn(ImageEncoding, "encodeImage").mockImplementation((blob) => {
    const completion = realEncodeImage(blob);
    pendingEncodes.push(completion);
    return completion;
  });
  originalGetContext = HTMLCanvasElement.prototype.getContext;
  originalToBlob = HTMLCanvasElement.prototype.toBlob;
  originalImage = globalThis.Image;
  originalCreateObjectURL = URL.createObjectURL;
  originalRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => "blob:fake";
  URL.revokeObjectURL = () => {};

  HTMLCanvasElement.prototype.getContext = (() => ({
    drawImage() {},
    fillRect() {},
  })) as unknown as typeof originalGetContext;
  HTMLCanvasElement.prototype.toBlob = function (this: HTMLCanvasElement, callback: BlobCallback, type?: string): void {
    callback(new Blob([new Uint8Array([1, 2, 3])], { type: type ?? "image/png" }));
  };
  class FakeImage {
    onload: (() => void) | null = null;
    onerror: (() => void) | null = null;
    width = 8;
    height = 4;
    private _src = "";
    set src(value: string) {
      this._src = value;
      decodes.push(Promise.resolve().then(() => this.onload?.()));
    }
    get src(): string {
      return this._src;
    }
  }
  // @ts-expect-error stubbing the global Image constructor for this test file only
  globalThis.Image = FakeImage;
});

afterEach(() => {
  HTMLCanvasElement.prototype.getContext = originalGetContext;
  HTMLCanvasElement.prototype.toBlob = originalToBlob;
  globalThis.Image = originalImage;
  URL.createObjectURL = originalCreateObjectURL;
  URL.revokeObjectURL = originalRevokeObjectURL;
  vi.restoreAllMocks();
});

function installImageDimensionsStub(width: number, height: number): void {
  class SizedImage {
    onload: (() => void) | null = null;
    onerror: (() => void) | null = null;
    naturalWidth = width;
    naturalHeight = height;
    width = width;
    height = height;
    private _src = "";
    set src(value: string) {
      this._src = value;
      decodes.push(Promise.resolve().then(() => this.onload?.()));
    }
    get src(): string {
      return this._src;
    }
  }
  // @ts-expect-error stubbing the global Image constructor for this test file only
  globalThis.Image = SizedImage;
}

function installDecodeErrorStub(): void {
  class FailingImage {
    onload: (() => void) | null = null;
    onerror: (() => void) | null = null;
    private _src = "";
    set src(value: string) {
      this._src = value;
      Promise.resolve().then(() => this.onerror?.());
    }
    get src(): string {
      return this._src;
    }
  }
  // @ts-expect-error stubbing the global Image constructor for this test file only
  globalThis.Image = FailingImage;
}

function installControlledImageStub(): {
  resolve(index?: number): Promise<void>;
  reject(index?: number): Promise<void>;
  count(): number;
} {
  const images: ControlledImage[] = [];
  const baseEncodeIndex = pendingEncodes.length;
  class ControlledImage {
    onload: (() => void) | null = null;
    onerror: (() => void) | null = null;
    width = 8;
    height = 4;
    src = "";

    constructor() {
      images.push(this);
    }
  }
  // @ts-expect-error stubbing the global Image constructor for this test file only
  globalThis.Image = ControlledImage;
  return {
    count: () => images.length,
    resolve: (index = images.length - 1) => {
      const image = images[index];
      if (!image) throw new Error(`No controlled image at ${index}`);
      const completion = pendingEncodes[baseEncodeIndex + index];
      image.onload?.();
      return Promise.resolve(completion).then(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
    },
    reject: (index = images.length - 1) => {
      const image = images[index];
      if (!image) throw new Error(`No controlled image at ${index}`);
      const completion = pendingEncodes[baseEncodeIndex + index];
      image.onerror?.();
      return Promise.resolve(completion)
        .catch(() => {})
        .then(async () => {
          await Promise.resolve();
          await Promise.resolve();
        });
    },
  };
}

// A fake TextEditor backed by a plain in-memory variable - useAttachments'
// own contract (see its header comment) is that it never touches a DOM
// node directly, so its tests need no real textarea element at all, only
// something implementing read()/write().
//
// Deliberately NOT a regression vector for the per-render-closure
// staleness class Composer.tsx's own TextEditor implementation once had
// (read()/write() closing over a specific render's `text` const, so a
// callback resuming at a LATER render silently reverted everything typed
// since - see Composer.tsx's textRef/cursorToRestoreRef comments and
// Composer.test.tsx's "critical" regression test). This fake's read()
// always sees write()'s latest value, by construction (one shared closure
// over `text`/`cursor`, not one per render) - useAttachments itself never
// creates multiple TextEditor instances or holds one across renders, so
// there is nothing IN THIS MODULE that staleness could come from; it is
// entirely a property of how a REAL caller wires read()/write() to its own
// per-render state. Composer.test.tsx is what has to (and does) catch that
// class - this file's job is only to prove useAttachments' own
// orchestration (limits, markers, encode, marker bookkeeping) is correct
// against a TextEditor that behaves exactly to contract.
interface FakeEditor extends TextEditor {
  getText(): string;
  getCursor(): number;
}

function makeFakeEditor(
  initialText = "",
  initialCursor = initialText.length,
  initialSelection: { start: number; end: number } = { start: initialCursor, end: initialCursor },
): FakeEditor {
  let text = initialText;
  let cursor = initialCursor;
  let selection: { start: number; end: number } = initialSelection;
  return {
    read: () => ({ text, cursor, selection }),
    write: (nextText, nextCursor) => {
      text = nextText;
      cursor = nextCursor;
      selection = { start: nextCursor, end: nextCursor };
    },
    getText: () => text,
    getCursor: () => cursor,
  };
}

function makeFile(name: string, type = "image/png", size = 1024): File {
  const bytes = new Uint8Array(size);
  return new File([bytes], name, { type });
}

/** A small real File that reports a chosen byte size, so a budget test never
 * allocates the megabytes it is only counting. */
function makeSizedFile(name: string, type: string, size: number): File {
  const file = makeFile(name, type, 16);
  Object.defineProperty(file, "size", { value: size });
  return file;
}

async function flush(): Promise<void> {
  await act(async () => {
    for (;;) {
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
      await new Promise((resolve) => setTimeout(resolve, 0));
      const settledDecodes = decodes.splice(0);
      const settledEncodes = pendingEncodes.splice(0);
      if (settledDecodes.length === 0 && settledEncodes.length === 0) break;
      await Promise.allSettled([...settledDecodes, ...settledEncodes]);
    }
  });
}

test("an accepted attachment replaces a non-collapsed selection with its marker", async () => {
  const editor = makeFakeEditor("keep SELECTED tail", 13, { start: 5, end: 13 });
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("shot.png")], () => {});
  });

  // The selection is replaced, not pushed aside: everything outside it survives
  // and the cursor lands after the marker.
  expect(editor.getText()).toBe("keep [image 1] tail");
  expect(editor.getCursor()).toBe("keep [image 1]".length);

  // ingestFiles also starts the encode; drain it so the test leaves nothing
  // settling after it returns, as its siblings in this file do.
  await flush();
  expect(result.current.items[0]).toMatchObject({ pending: false });
});

test("replaceWithSettled hydrates recovery attachments without re-encoding", () => {
  const editor = makeFakeEditor();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.replaceWithSettled([
      {
        marker: 4,
        name: "proof.png",
        mediaType: "image/png",
        data: "AQID",
        pending: false,
      },
    ]);
  });

  expect(result.current.items).toEqual([
    {
      marker: 4,
      name: "proof.png",
      mediaType: "image/png",
      data: "AQID",
      pending: false,
    },
  ]);
  expect(result.current.toInputAttachments()).toEqual([
    { marker: 4, name: "proof.png", mediaType: "image/png", data: "AQID" },
  ]);
});

test("a new attachment after recovery hydration uses the next marker", async () => {
  const editor = makeFakeEditor("[image 4]");
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.replaceWithSettled([
      {
        marker: 4,
        name: "old.png",
        mediaType: "image/png",
        data: "AQID",
        pending: false,
      },
    ]);
    result.current.ingestFiles([makeFile("new.png")], () => {});
  });
  await flush();

  expect(editor.getText()).toBe("[image 4][image 5]");
  expect(result.current.items.map((item) => item.marker)).toEqual([4, 5]);
});

test("reset clears settled items and restarts markers at one", async () => {
  const editor = makeFakeEditor();
  const { result } = renderHook(() => useAttachments(editor));
  act(() => result.current.ingestFiles([makeFile("old.png")], () => {}));
  await flush();
  expect(result.current.items[0]).toMatchObject({ marker: 1, pending: false });

  act(() => {
    result.current.reset();
    editor.write("", 0);
    result.current.ingestFiles([makeFile("new.png")], () => {});
  });

  expect(result.current.items).toHaveLength(1);
  expect(result.current.items[0]).toMatchObject({ marker: 1, name: "new.png" });
  await flush();
});

test("reset invalidates a pending encode success", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor();
  const { result } = renderHook(() => useAttachments(editor));
  act(() => result.current.ingestFiles([makeFile("old.png")], () => {}));
  expect(result.current.hasPending).toBe(true);

  act(() => {
    result.current.reset();
    editor.write("/goal replacement", "/goal replacement".length);
    gate.resolve();
  });
  await flush();

  expect(result.current.items).toEqual([]);
  expect(editor.getText()).toBe("/goal replacement");
});

test("reset invalidates a pending encode failure without stripping replacement text or reporting rejection", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor();
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));
  act(() => result.current.ingestFiles([makeFile("old.png")], onRejected));

  act(() => {
    result.current.reset();
    editor.write("/goal replacement", "/goal replacement".length);
    gate.reject();
  });
  await flush();

  expect(result.current.items).toEqual([]);
  expect(editor.getText()).toBe("/goal replacement");
  expect(onRejected).not.toHaveBeenCalled();
});

test("a rejected pending encode strips its remapped marker, not a literal marker", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor();
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));
  act(() => result.current.ingestFiles([makeSizedFile("pending.png", "image/png", MAX_FILE_BYTES + 1)], onRejected));
  const pending = result.current.items[0];
  if (!pending) throw new Error("missing pending image fixture");
  editor.write("[image 2]\n\n[image 1]", 20);
  act(() =>
    result.current.replaceWithSettled([
      { ...pending, marker: 2 },
      { marker: 1, name: "recovered.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  await act(async () => {
    gate.reject();
    await flush();
  });

  expect(editor.getText()).toBe("\n\n[image 1]");
  expect(result.current.items).toEqual([
    {
      stagedId: expect.any(String),
      marker: 1,
      name: "recovered.png",
      mediaType: "image/png",
      data: "AQID",
      pending: false,
    },
  ]);
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(result.current.hasPending).toBe(false);
});

test("removing a remapped pending encode prevents its later completion from resurrecting it", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor();
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));
  act(() => result.current.ingestFiles([makeFile("pending.png")], onRejected));
  const pending = result.current.items[0];
  if (!pending) throw new Error("missing pending image fixture");
  editor.write("[image 2]\n\n[image 1]", 20);
  act(() =>
    result.current.replaceWithSettled([
      { ...pending, marker: 2 },
      { marker: 1, name: "recovered.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  act(() => result.current.removeItem(2));
  await act(async () => {
    gate.resolve();
    await flush();
  });

  expect(editor.getText()).toBe("\n\n[image 1]");
  expect(result.current.items).toEqual([
    { marker: 1, name: "recovered.png", mediaType: "image/png", data: "AQID", pending: false },
  ]);
  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.hasPending).toBe(false);
});

test("ingesting an image synchronously splices its marker into the editor text and flags the item pending", async () => {
  const editor = makeFakeEditor("hello", 5);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });

  expect(editor.getText()).toBe("hello[image 1]");
  expect(editor.getCursor()).toBe("hello[image 1]".length);
  expect(result.current.items).toHaveLength(1);
  expect(result.current.items[0]).toMatchObject({ marker: 1, pending: true, name: "a.png" });
  expect(result.current.hasPending).toBe(true);
  expect(result.current.refusalReason()).toBeDefined();
  await flush();
});

test("after the async re-encode resolves, the item flips to settled with the encoded blob/width/height", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();

  expect(result.current.items[0]).toMatchObject({
    marker: 1,
    kind: "image",
    pending: false,
    width: 8,
    height: 4,
    size: 3,
  });
  expect(result.current.items[0]?.blob).toBeInstanceOf(Blob);
  expect(result.current.items[0]?.data).toBeUndefined();
  expect(typeof result.current.items[0]?.contentSha).toBe("string");
  expect(result.current.hasPending).toBe(false);
  expect(result.current.refusalReason()).toBeUndefined();
});

test("two files in the same ingest call get sequential markers spliced side by side", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png"), makeFile("b.png")], () => {});
  });

  expect(editor.getText()).toBe("[image 1][image 2]");
  expect(result.current.items.map((i) => i.marker)).toEqual([1, 2]);
  await flush();
  expect(result.current.items.every((i) => !i.pending)).toBe(true);
});

test("stages a PDF as a file with a kind-qualified marker and raw bytes", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles([makeFile("report.pdf", "application/pdf", 2048)], onRejected);
  });

  expect(editor.getText()).toBe("[file 1]");
  expect(result.current.items).toHaveLength(1);
  expect(result.current.items[0]).toMatchObject({
    marker: 1,
    kind: "file",
    name: "report.pdf",
    mediaType: "application/pdf",
    size: 2048,
    pending: true,
  });
  expect(result.current.items[0]?.blob).toBeInstanceOf(Blob);

  await flush();

  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.items[0]).toMatchObject({ kind: "file", pending: false });
  expect(result.current.items[0]?.data).toBeUndefined();
  expect(typeof result.current.items[0]?.contentSha).toBe("string");
  expect(result.current.toInputAttachments()).toEqual([
    {
      marker: 1,
      kind: "file",
      mediaType: "application/pdf",
      blob: expect.any(Blob),
      size: 2048,
      contentSha: expect.any(String),
      name: "report.pdf",
    },
  ]);
});

test("stages CSV, SVG and a zero-byte file through the same file door", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles(
      [
        makeFile("rows.csv", "text/csv", 10),
        makeFile("icon.svg", "image/svg+xml", 20),
        makeFile("empty.bin", "application/octet-stream", 0),
      ],
      onRejected,
    );
  });

  expect(editor.getText()).toBe("[file 1][file 2][file 3]");
  expect(result.current.items.map((item) => item.kind)).toEqual(["file", "file", "file"]);

  await flush();

  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.items.map((item) => item.pending)).toEqual([false, false, false]);
  expect(result.current.items.map((item) => typeof item.contentSha)).toEqual(["string", "string", "string"]);
  expect(result.current.items[2]?.size).toBe(0);
});

test("a mixed image and PDF batch uses one monotonic counter", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("shot.png"), makeFile("notes.pdf", "application/pdf", 512)], () => {});
  });

  expect(editor.getText()).toBe("[image 1][file 2]");
  expect(result.current.items.map((item) => ({ marker: item.marker, kind: item.kind }))).toEqual([
    { marker: 1, kind: "image" },
    { marker: 2, kind: "file" },
  ]);
  await flush();
  expect(result.current.items.every((item) => !item.pending)).toBe(true);
});

test("an oversized image is rejected before decode, naming the file", () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles([makeFile("big.png", "image/png", MAX_SOURCE_BYTES + 1)], onRejected);
  });

  expect(result.current.items).toHaveLength(0);
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(onRejected.mock.calls[0]?.[0]).toContain("big.png");
  expect(encodeSpy).not.toHaveBeenCalled();
});

test("a mixed accept+reject batch combines all rejections into one onRejected call while still accepting the good files", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles(
      [
        makeFile("ok.png"),
        makeSizedFile("a.txt", "text/plain", 1),
        makeSizedFile("b.pdf", "application/pdf", MAX_FILE_BYTES + 1),
      ],
      onRejected,
    );
  });

  expect(result.current.items).toHaveLength(2);
  expect(onRejected).toHaveBeenCalledTimes(1);
  const message = onRejected.mock.calls[0]?.[0] as string;
  expect(message).toContain("b.pdf");
  expect(message).not.toContain("a.txt");
  await flush();
});

test("the 9th image in one session is rejected on the count cap, naming the file", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles(
      Array.from({ length: 8 }, (_, i) => makeFile(`${i}.png`)),
      () => {},
    );
  });
  expect(result.current.items).toHaveLength(8);

  const onRejected = vi.fn();
  act(() => {
    result.current.ingestFiles([makeFile("ninth.png")], onRejected);
  });
  expect(result.current.items).toHaveLength(8);
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(onRejected.mock.calls[0]?.[0]).toContain("ninth.png");
  await flush();
});

test("a decode failure settles a raster image as a file and rewrites its marker without touching prose", async () => {
  const editor = makeFakeEditor("keep ", 5);
  installDecodeErrorStub();
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles([makeFile("bad.png")], onRejected);
  });
  expect(editor.getText()).toBe("keep [image 1]");
  await flush();

  expect(editor.getText()).toBe("keep [file 1]");
  expect(result.current.items).toHaveLength(1);
  expect(result.current.items[0]).toMatchObject({ marker: 1, kind: "file", name: "bad.png", pending: false });
  expect(result.current.items[0]?.blob).toBeInstanceOf(Blob);
  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.hasPending).toBe(false);
});

// kata kt4j: removing a pending attachment must not toast its later decode
// failure - the user already discarded it, so a decode that finishes
// afterward (the browser has no way to cancel an in-flight Image/canvas
// decode) must be silently swallowed instead of reported.
test("removing a pending attachment before its decode fails suppresses the later rejection entirely", async () => {
  const editor = makeFakeEditor("", 0);
  installDecodeErrorStub();
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles([makeFile("bad.png")], onRejected);
  });
  expect(editor.getText()).toBe("[image 1]");

  act(() => {
    result.current.removeItem(1);
  });
  expect(editor.getText()).toBe("");
  expect(result.current.items).toHaveLength(0);

  await flush(); // let the decode's rejection actually settle

  expect(onRejected).not.toHaveBeenCalled();
  expect(editor.getText()).toBe(""); // the late rejection must not re-touch already-clean text
});

test("images fall back to files while the cumulative file budget has room, and are refused past it", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  act(() => {
    result.current.ingestFiles([makeSizedFile("big.pdf", "application/pdf", 15 * 1024 * 1024)], onRejected);
  });
  await flush();
  expect(editor.getText()).toBe("[file 1]");

  encodeSpy.mockRejectedValueOnce(new ImageEncoding.ImageEncodeError("decodeFailed", "image decode failed"));
  act(() => {
    result.current.ingestFiles([makeSizedFile("broken.png", "image/png", 10 * 1024 * 1024)], onRejected);
  });
  expect(editor.getText()).toBe("[file 1][image 2]");

  await flush();

  expect(editor.getText()).toBe("[file 1]");
  expect(result.current.items.map((item) => ({ marker: item.marker, kind: item.kind }))).toEqual([
    { marker: 1, kind: "file" },
  ]);
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(onRejected.mock.calls[0]?.[0]).toContain("broken.png");
  expect(result.current.hasPending).toBe(false);
});

test("image fallback rechecks live file and total byte budgets after hashing and preserves concurrent files", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  // Hold the unreadable PNG's source read so a 10 MiB PDF arrives while the
  // fallback hash is still in flight and the PNG still counts as a pending image.
  const brokenPng = makeSizedFile("broken.png", "image/png", 15 * 1024 * 1024);
  let releaseHash: ((buf: ArrayBuffer) => void) | undefined;
  let hashStarted = false;
  brokenPng.arrayBuffer = () => {
    hashStarted = true;
    return new Promise<ArrayBuffer>((resolve) => {
      releaseHash = resolve;
    });
  };

  encodeSpy.mockRejectedValueOnce(new ImageEncoding.ImageEncodeError("decodeFailed", "image decode failed"));
  act(() => {
    result.current.ingestFiles([brokenPng], onRejected);
  });
  await flush();
  expect(hashStarted).toBe(true);
  expect(editor.getText()).toBe("[image 1]");

  // Admit a 10 MiB PDF while broken.png is hashing its fallback bytes.
  act(() => {
    result.current.ingestFiles([makeSizedFile("concurrent.pdf", "application/pdf", 10 * 1024 * 1024)], onRejected);
  });
  expect(editor.getText()).toBe("[image 1][file 2]");

  // Finish the PNG fallback hash: 10 MiB + 15 MiB exceeds the 20 MiB file cap,
  // so broken.png must be rejected while concurrent.pdf settles cleanly.
  releaseHash?.(new Uint8Array([1, 2, 3, 4]).buffer);
  await flush();

  expect(editor.getText()).toBe("[file 2]");
  expect(result.current.items.map((item) => ({ marker: item.marker, kind: item.kind, pending: item.pending }))).toEqual(
    [{ marker: 2, kind: "file", pending: false }],
  );
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(onRejected.mock.calls[0]?.[0]).toContain("broken.png");
  expect(result.current.hasPending).toBe(false);
});

test("image fallback rechecks live combined attachment byte budget after hashing", async () => {
  const editor = makeFakeEditor("[image 1][image 2][image 3][image 4][image 5][image 6]", 54);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  // Seed 48 MiB of settled inline images (6 x 8 MiB).
  act(() => {
    result.current.replaceWithSettled(
      Array.from({ length: 6 }, (_, index) => ({
        marker: index + 1,
        kind: "image" as const,
        name: `img-${index + 1}.png`,
        mediaType: "image/png",
        blob: new Blob(["x"], { type: "image/png" }),
        size: 8 * 1024 * 1024,
        contentSha: `sha-${index + 1}`,
        pending: false,
      })),
    );
  });

  // Drop a 15 MiB unreadable PNG (fits 48 + 15 = 63 <= 64 MiB at decode fail)
  // and hold its fallback hash while a 4 MiB file arrives (48 + 4 = 52 MiB).
  const brokenPng = makeSizedFile("broken-total.png", "image/png", 15 * 1024 * 1024);
  let releaseHash: ((buf: ArrayBuffer) => void) | undefined;
  let hashStarted = false;
  brokenPng.arrayBuffer = () => {
    hashStarted = true;
    return new Promise<ArrayBuffer>((resolve) => {
      releaseHash = resolve;
    });
  };
  encodeSpy.mockRejectedValueOnce(new ImageEncoding.ImageEncodeError("decodeFailed", "image decode failed"));
  act(() => {
    result.current.ingestFiles([brokenPng], onRejected);
  });
  await flush();
  expect(hashStarted).toBe(true);

  act(() => {
    result.current.ingestFiles([makeSizedFile("four.pdf", "application/pdf", 4 * 1024 * 1024)], onRejected);
  });
  // Now live budget is 48 MiB images + 4 MiB file = 52 MiB total; 52 + 15 = 67 > 64 MiB,
  // even though fileBytes alone is 4 + 15 = 19 <= 20 MiB.
  releaseHash?.(new Uint8Array([5, 6, 7, 8]).buffer);
  await flush();

  expect(result.current.items.map((item) => item.name)).toContain("four.pdf");
  expect(result.current.items.map((item) => item.name)).not.toContain("broken-total.png");
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(onRejected.mock.calls[0]?.[0]).toContain("broken-total.png");
  expect(result.current.hasPending).toBe(false);
});

test("a failed decode settles as a file without rewriting the user's typed [image N] prose", async () => {
  const editor = makeFakeEditor("", 0);
  // The staged marker had positional provenance but is no longer in the text:
  // the user deleted it and typed the same literal themselves.
  editor.stagedRangeFor = () => ({ positioned: true, range: undefined });
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  encodeSpy.mockRejectedValueOnce(new ImageEncoding.ImageEncodeError("decodeFailed", "image decode failed"));
  act(() => {
    result.current.ingestFiles([makeFile("broken.png")], onRejected);
  });
  act(() => {
    editor.write("[image 1]", "[image 1]".length);
  });

  await flush();

  expect(editor.getText()).toBe("[image 1]");
  expect(result.current.items.map(({ marker, kind, pending }) => ({ marker, kind, pending }))).toEqual([
    { marker: 1, kind: "file", pending: false },
  ]);
  expect(onRejected).not.toHaveBeenCalled();
});

test("enforces per-file, cumulative file, and cumulative total byte caps in one combined batch error", async () => {
  const editor = makeFakeEditor("[image 1][image 2][image 3][image 4][image 5][image 6]", 54);
  const { result } = renderHook(() => useAttachments(editor));
  const onRejected = vi.fn();

  // Seed 48 MiB of already-settled inline images (6 × 8 MiB) so a raw file batch
  // exercises the 20 MiB per-file, 20 MiB cumulative file, and 64 MiB combined caps.
  act(() => {
    result.current.replaceWithSettled(
      Array.from({ length: 6 }, (_, index) => ({
        marker: index + 1,
        kind: "image" as const,
        name: `settled-${index + 1}.png`,
        mediaType: "image/png",
        size: 8 * 1024 * 1024,
        blob: new Blob([new Uint8Array([1])], { type: "image/png" }),
        pending: false,
      })),
    );
  });

  act(() => {
    result.current.ingestFiles(
      [
        makeSizedFile("fifteen.pdf", "application/pdf", 15 * 1024 * 1024),
        makeSizedFile("huge.pdf", "application/pdf", 21 * 1024 * 1024),
        makeSizedFile("ten.pdf", "application/pdf", 10 * 1024 * 1024),
        makeSizedFile("overflow.bin", "application/octet-stream", 2 * 1024 * 1024),
      ],
      onRejected,
    );
  });

  const message = onRejected.mock.calls[0]?.[0] as string;
  expect(message).toBeDefined();
  // huge.pdf breaches per-file 20 MiB, ten.pdf breaches cumulative 20 MiB file total,
  // and overflow.bin breaches the 64 MiB combined total (48 + 15 + 2 = 65 MiB).
  expect(message).toContain("huge.pdf");
  expect(message).toContain("ten.pdf");
  expect(message).toContain("overflow.bin");
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(result.current.items.slice(6).map(({ marker, kind }) => ({ marker, kind }))).toEqual([
    { marker: 7, kind: "file" },
  ]);
  await flush();
});

test("removeItem strips the marker text and removes exactly that item", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png"), makeFile("b.png")], () => {});
  });
  await flush();

  act(() => {
    result.current.removeItem(1);
  });

  expect(editor.getText()).toBe("[image 2]");
  expect(result.current.items.map((i) => i.marker)).toEqual([2]);
});

test("removeItem strips a file marker by its own kind, leaving an image marker untouched", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png"), makeFile("b.pdf", "application/pdf", 512)], () => {});
  });
  await flush();
  expect(editor.getText()).toBe("[image 1][file 2]");

  act(() => result.current.removeItem(2));

  expect(editor.getText()).toBe("[image 1]");
  expect(result.current.items.map((item) => item.marker)).toEqual([1]);
});

test("clearSubmitted strips a submitted file marker by its own kind", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png"), makeFile("b.pdf", "application/pdf", 512)], () => {});
  });
  await flush();

  act(() => result.current.clearSubmitted(new Set(["image:1", "file:2"])));

  expect(editor.getText()).toBe("");
  expect(result.current.items).toEqual([]);
});

test("marker numbering never reuses a number removed via removeItem", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();
  act(() => {
    result.current.removeItem(1);
  });
  expect(result.current.items).toHaveLength(0);

  act(() => {
    result.current.ingestFiles([makeFile("b.png")], () => {});
  });
  expect(result.current.items[0]?.marker).toBe(2);
  await flush();
});

test("clearSubmitted removes exactly the submitted markers, leaving items added mid-flight intact", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();
  const submittedMarkers = new Set(result.current.items.map((i) => `${i.kind ?? "image"}:${i.marker}`));

  // Simulate a new attachment arriving while that submit is still in flight.
  act(() => {
    result.current.ingestFiles([makeFile("b.png")], () => {});
  });
  await flush();

  act(() => {
    result.current.clearSubmitted(submittedMarkers);
  });

  expect(result.current.items).toHaveLength(1);
  expect(result.current.items[0]?.name).toBe("b.png");
});

// clearSubmitted previously only ever filtered `items` state, never the
// editor's own text - harmless when the whole textarea gets blanked
// alongside it (Composer.tsx's own clearIfUnchanged, the common case), but
// a genuinely stale, un-removable "[image N]" marker was left orphaned in
// the textarea/draft whenever the text had ALREADY diverged from the
// submitted snapshot (a concurrent edit mid-flight) - the marker's own
// backing item vanishes from `items` (no tile, no bytes) while its literal
// text lingers with nothing left to represent it.
test("clearSubmitted strips the submitted markers' own text from the editor too - a concurrent edit must not leave an orphaned marker behind", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();
  const submittedMarkers = new Set(result.current.items.map((i) => `${i.kind ?? "image"}:${i.marker}`));

  // A concurrent composer edit lands (via the SAME editor, bypassing this
  // hook) while the submission carrying marker 1 is still in flight -
  // mirrors Composer.tsx's own textEditor.write() being called from a
  // fireEvent.change handler mid-submit (Composer.test.tsx's own "text
  // typed while a send is still in flight" idiom).
  act(() => {
    const newText = `${editor.getText()} plus more`;
    editor.write(newText, newText.length);
  });

  act(() => {
    result.current.clearSubmitted(submittedMarkers);
  });

  expect(editor.getText()).toBe(" plus more"); // marker 1's text is gone; the concurrent edit survives
  expect(result.current.items).toHaveLength(0);
});

test("clearSubmitted resets the marker counter to restart at 1 once the result is empty", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();
  const submittedMarkers = new Set(result.current.items.map((i) => `${i.kind ?? "image"}:${i.marker}`));

  act(() => {
    result.current.clearSubmitted(submittedMarkers);
  });
  expect(result.current.items).toHaveLength(0);

  act(() => {
    result.current.ingestFiles([makeFile("fresh.png")], () => {});
  });
  expect(result.current.items[0]?.marker).toBe(1);
  await flush();
});

test("clearSubmitted does NOT reset the counter when surviving (mid-flight) items remain", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();
  const submittedMarkers = new Set(result.current.items.map((i) => `${i.kind ?? "image"}:${i.marker}`));

  act(() => {
    result.current.ingestFiles([makeFile("b.png")], () => {});
  });
  await flush();

  act(() => {
    result.current.clearSubmitted(submittedMarkers);
  });
  expect(result.current.items).toHaveLength(1);

  act(() => {
    result.current.ingestFiles([makeFile("c.png")], () => {});
  });
  // b.png kept marker 2; c.png must be 3, never reusing 1.
  expect(result.current.items.map((i) => i.marker)).toEqual([2, 3]);
  await flush();
});

test("toInputAttachments carries the encoded blob, size and hash instead of eager base64", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png")], () => {});
  });
  await flush();

  const attachments = result.current.toInputAttachments();
  expect(attachments).toHaveLength(1);
  expect(attachments[0]).toEqual({
    marker: 1,
    kind: "image",
    mediaType: "image/png",
    blob: expect.any(Blob),
    size: 3,
    contentSha: expect.any(String),
    name: "a.png",
  });
});

test("hasPending stays true until every in-flight item has settled", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("a.png"), makeFile("b.png")], () => {});
  });
  expect(result.current.hasPending).toBe(true);
  await flush();
  expect(result.current.hasPending).toBe(false);
});

// RoboRev PR1131 finding 1: removeItem records EVERY removed marker in
// removedWhilePendingRef, including already-settled ones, and clearSubmitted
// resets nextMarkerRef to zero (restarting numbering at 1) without clearing
// that set. The next attachment then reuses marker 1 and its successful encode
// is discarded as if the user had removed it, leaving the item pending forever.
test("an attachment that reuses a retired marker after clearSubmitted still settles", async () => {
  const editor = makeFakeEditor("", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => result.current.ingestFiles([makeFile("old.png")], () => {}));
  await flush();
  expect(result.current.items[0]).toMatchObject({ marker: 1, pending: false });

  act(() => result.current.removeItem(1));
  expect(result.current.items).toHaveLength(0);

  // Numbering restarts at 1 once the result is empty (clearSubmitted), so the
  // fresh attachment takes marker 1 again - the retired marker must not poison it.
  act(() => result.current.clearSubmitted(new Set()));
  act(() => result.current.ingestFiles([makeFile("fresh.png")], () => {}));
  expect(result.current.items[0]?.marker).toBe(1);

  await flush();
  expect(result.current.items[0]).toMatchObject({ marker: 1, name: "fresh.png", pending: false });
});

// The rebind repair: a retained tile's number can name an occurrence the
// incoming draft spells as ordinary prose. The tile must move off it, and the
// text must not change at all - this text belongs to the writer that produced
// it, not to this composer's older tiles.
test("renumberOff moves a retained tile off a marker the text spells, leaving the text byte-identical", async () => {
  const editor = makeFakeEditor("");
  const { result } = renderHook(() => useAttachments(editor));
  act(() =>
    result.current.replaceWithSettled([
      { marker: 1, name: "retained.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  act(() => result.current.renumberOff("incoming prose [image 1] tail"));

  expect(result.current.items).toEqual([
    { marker: 2, name: "retained.png", mediaType: "image/png", data: "AQID", pending: false },
  ]);
  // Byte-identical: the text was never written through the editor at all.
  expect(editor.getText()).toBe("");
  expect(result.current.toInputAttachments()).toEqual([
    { marker: 2, name: "retained.png", mediaType: "image/png", data: "AQID" },
  ]);
});

test("renumberOff leaves a tile whose marker the text does not spell", () => {
  const editor = makeFakeEditor("");
  const { result } = renderHook(() => useAttachments(editor));
  act(() =>
    result.current.replaceWithSettled([
      { marker: 1, name: "retained.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  act(() => result.current.renumberOff("incoming prose [image 2] tail"));

  expect(result.current.items.map((item) => item.marker)).toEqual([1]);
});

test("renumberOff skips numbers the caller and the store reserve", () => {
  const editor = makeFakeEditor("");
  const { result } = renderHook(() => useAttachments(editor));
  act(() =>
    result.current.replaceWithSettled([
      { marker: 1, name: "a.png", mediaType: "image/png", data: "AQID", pending: false },
      { marker: 2, name: "b.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  // 1 is spelled; 3 is reserved by the caller. The free number is 4.
  act(() => result.current.renumberOff("[image 1]", [3]));

  expect(result.current.items.map((item) => item.marker)).toEqual([4, 2]);
});

// Every moved tile takes a distinct number: two tiles spelled in one text must
// never collapse onto a single marker, which would make them one identity.
test("renumberOff gives each moved tile its own number", () => {
  const editor = makeFakeEditor("");
  const { result } = renderHook(() => useAttachments(editor));
  act(() =>
    result.current.replaceWithSettled([
      { marker: 1, name: "a.png", mediaType: "image/png", data: "AQID", pending: false },
      { marker: 2, name: "b.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  act(() => result.current.renumberOff("[image 1] and [image 2]"));

  const markers = result.current.items.map((item) => item.marker);
  expect(new Set(markers).size).toBe(2);
  expect(markers.every((marker) => marker > 2)).toBe(true);
});

// A moved tile keeps its identity through the move: the encode continuation
// that is still in flight must settle the MOVED tile, not leave it pending.
test("renumberOff preserves an in-flight encode's identity across the move", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor("");
  const { result } = renderHook(() => useAttachments(editor));
  act(() => result.current.ingestFiles([makeFile("pending.png")], () => {}));
  expect(result.current.items[0]).toMatchObject({ marker: 1, pending: true });

  act(() => result.current.renumberOff("incoming [image 1]"));

  await act(async () => {
    gate.resolve();
    await flush();
  });

  expect(result.current.items).toEqual([
    {
      stagedId: expect.any(String),
      marker: 2,
      kind: "image",
      name: "pending.png",
      mediaType: "image/png",
      pending: false,
      blob: expect.any(Blob),
      size: 3,
      contentSha: expect.any(String),
      width: 8,
      height: 4,
    },
  ]);
  expect(result.current.hasPending).toBe(false);
});

test("renumberOff leaves the numbering high-water mark above every number it assigned", async () => {
  const editor = makeFakeEditor("[image 1]");
  const { result } = renderHook(() => useAttachments(editor));
  act(() =>
    result.current.replaceWithSettled([
      { marker: 1, name: "retained.png", mediaType: "image/png", data: "AQID", pending: false },
    ]),
  );

  act(() => result.current.renumberOff("[image 1]"));
  act(() => result.current.ingestFiles([makeFile("fresh.png")], () => {}));
  await flush();

  // 1 is spelled by the text AND held by the moved tile at 2, so the fresh
  // gesture starts at 3 rather than reusing either.
  expect(result.current.items.map((item) => item.marker)).toEqual([2, 3]);
});

test("a 10 MB JPEG passes pre-decode admission and settles with image/jpeg mediaType and resized dimensions", async () => {
  installImageDimensionsStub(4032, 3024);
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("photo.jpg", "image/jpeg", 10 * 1024 * 1024)], onRejected);
  });

  expect(onRejected).not.toHaveBeenCalled();
  expect(editor.getText()).toBe("[image 1]");
  expect(encodeSpy).toHaveBeenCalledTimes(1);

  await flush();

  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.hasPending).toBe(false);
  expect(result.current.items).toEqual([
    {
      stagedId: expect.any(String),
      marker: 1,
      kind: "image",
      name: "photo.jpg",
      mediaType: "image/jpeg",
      width: 2048,
      height: 1536,
      blob: expect.any(Blob),
      size: 3,
      contentSha: expect.any(String),
      pending: false,
    },
  ]);
  expect(result.current.toInputAttachments()).toEqual([
    {
      marker: 1,
      kind: "image",
      name: "photo.jpg",
      mediaType: "image/jpeg",
      blob: expect.any(Blob),
      size: 3,
      contentSha: expect.any(String),
    },
  ]);
});

test("a 26 MB JPEG fails pre-decode admission with zero staged markers", () => {
  const editor = makeFakeEditor("keep ", 5);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("huge.jpg", "image/jpeg", 26 * 1024 * 1024)], onRejected);
  });

  expect(editor.getText()).toBe("keep ");
  expect(result.current.items).toEqual([]);
  expect(onRejected).toHaveBeenCalledTimes(1);
  expect(onRejected.mock.calls[0]?.[0]).toContain("huge.jpg");
  expect(encodeSpy).not.toHaveBeenCalled();
});

test("post-decode ImageEncodeError maps tooManyPixels, tooLarge, and decodeFailed, stripping tile and marker", async () => {
  const reasons: string[] = [];

  for (const mode of ["tooManyPixels", "tooLarge", "decodeFailed"] as const) {
    const defaultToBlob = HTMLCanvasElement.prototype.toBlob;
    try {
      if (mode === "tooManyPixels") {
        expect(8064 * 6049).toBeGreaterThan(MAX_SOURCE_PIXELS);
        installImageDimensionsStub(8064, 6049);
      } else if (mode === "tooLarge") {
        installImageDimensionsStub(800, 600);
        HTMLCanvasElement.prototype.toBlob = (callback: BlobCallback): void => {
          callback(new Blob([new Uint8Array(MAX_ATTACHMENT_BYTES + 1)], { type: "image/jpeg" }));
        };
      } else {
        installDecodeErrorStub();
      }

      const editor = makeFakeEditor("keep ", 5);
      const onRejected = vi.fn();
      const { result } = renderHook(() => useAttachments(editor));

      act(() => {
        result.current.ingestFiles([makeSizedFile("bad.jpg", "image/jpeg", MAX_FILE_BYTES + 1)], onRejected);
      });
      expect(editor.getText()).toBe("keep [image 1]");
      expect(result.current.items).toHaveLength(1);

      await flush();

      expect(editor.getText()).toBe("keep ");
      expect(result.current.items).toEqual([]);
      expect(result.current.hasPending).toBe(false);
      expect(onRejected).toHaveBeenCalledTimes(1);
      const reason = onRejected.mock.calls[0]?.[0] as string;
      expect(reason).toContain("bad.jpg");
      reasons.push(reason);
    } finally {
      HTMLCanvasElement.prototype.toBlob = defaultToBlob;
    }
  }

  expect(new Set(reasons).size).toBe(3);
});

test("a multi-file batch runs one encodeImage call at a time in FIFO order", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("first.png"), makeFile("second.png"), makeFile("third.png")], onRejected);
  });

  expect(editor.getText()).toBe("[image 1][image 2][image 3]");
  expect(result.current.items.map((item) => ({ marker: item.marker, pending: item.pending }))).toEqual([
    { marker: 1, pending: true },
    { marker: 2, pending: true },
    { marker: 3, pending: true },
  ]);
  expect(encodeSpy).toHaveBeenCalledTimes(1);
  expect(gate.count()).toBe(1);

  await act(async () => {
    await gate.resolve(0);
  });
  expect(result.current.items.map((item) => item.pending)).toEqual([false, true, true]);
  expect(encodeSpy).toHaveBeenCalledTimes(2);
  expect(gate.count()).toBe(2);

  await act(async () => {
    await gate.resolve(1);
  });
  expect(result.current.items.map((item) => item.pending)).toEqual([false, false, true]);
  expect(encodeSpy).toHaveBeenCalledTimes(3);
  expect(gate.count()).toBe(3);

  await act(async () => {
    await gate.resolve(2);
  });
  expect(result.current.items.map((item) => item.pending)).toEqual([false, false, false]);
  expect(result.current.hasPending).toBe(false);
  expect(onRejected).not.toHaveBeenCalled();
});

test("removing a queued attachment before its serial turn starts skips encodeImage and suppresses onRejected", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("first.png"), makeFile("queued.png"), makeFile("third.png")], onRejected);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(1);

  act(() => {
    result.current.removeItem(2);
  });
  expect(editor.getText()).toBe("[image 1][image 3]");
  expect(result.current.items.map((item) => item.marker)).toEqual([1, 3]);

  await act(async () => {
    await gate.resolve(0);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(2);
  expect(gate.count()).toBe(2);

  await act(async () => {
    await gate.resolve(1);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(2);
  expect(result.current.items.map((item) => ({ marker: item.marker, name: item.name, pending: item.pending }))).toEqual(
    [
      { marker: 1, name: "first.png", pending: false },
      { marker: 3, name: "third.png", pending: false },
    ],
  );
  expect(editor.getText()).toBe("[image 1][image 3]");
  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.hasPending).toBe(false);
});

test("resetting before queued attachments start skips encodeImage, preserves replacement text, and suppresses onRejected", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("first.png"), makeFile("queued.png")], onRejected);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(1);

  act(() => {
    result.current.reset();
    editor.write("/goal replacement", "/goal replacement".length);
  });

  await act(async () => {
    await gate.reject(0);
  });

  expect(encodeSpy).toHaveBeenCalledTimes(1);
  expect(result.current.items).toEqual([]);
  expect(editor.getText()).toBe("/goal replacement");
  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.hasPending).toBe(false);
});

test("resetting while an encode is in flight still serializes a subsequent ingest behind it", async () => {
  const gate = installControlledImageStub();
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("stale.png"), makeFile("queued-stale.png")], onRejected);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(1);

  act(() => {
    result.current.reset();
    editor.write("/goal ", "/goal ".length);
    result.current.ingestFiles([makeFile("fresh.png")], onRejected);
  });
  expect(editor.getText()).toBe("/goal [image 1]");
  expect(result.current.items.map((item) => ({ marker: item.marker, name: item.name, pending: item.pending }))).toEqual(
    [{ marker: 1, name: "fresh.png", pending: true }],
  );
  // stale.png is still decoding in the browser, so fresh.png waits until it settles.
  expect(encodeSpy).toHaveBeenCalledTimes(1);

  await act(async () => {
    await gate.resolve(0);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(2);
  expect(gate.count()).toBe(2);

  await act(async () => {
    await gate.resolve(1);
  });
  expect(encodeSpy).toHaveBeenCalledTimes(2);
  expect(result.current.items).toEqual([
    {
      stagedId: expect.any(String),
      marker: 1,
      kind: "image",
      name: "fresh.png",
      mediaType: "image/png",
      width: 8,
      height: 4,
      blob: expect.any(Blob),
      size: 3,
      contentSha: expect.any(String),
      pending: false,
    },
  ]);
  expect(editor.getText()).toBe("/goal [image 1]");
  expect(onRejected).not.toHaveBeenCalled();
});

test("restores replaced selection when a staged image fails pixel-limit encoding while preserving later edits elsewhere", async () => {
  const initial = "before important draft after";
  const selectionStart = "before ".length;
  const selectionEnd = "before important draft".length;
  const editor = makeFakeEditor(initial, selectionEnd, { start: selectionStart, end: selectionEnd });
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  let rejectEncode!: () => void;
  const heldEncode = new Promise<never>((_, reject) => {
    rejectEncode = () => reject(new ImageEncoding.ImageEncodeError("tooManyPixels", "over 48 MP"));
  });
  encodeSpy.mockReturnValueOnce(heldEncode);

  act(() => {
    result.current.ingestFiles([makeSizedFile("panorama.jpg", "image/jpeg", MAX_FILE_BYTES + 1)], onRejected);
  });
  expect(editor.getText()).toBe("before [image 1] after");

  // User keeps typing elsewhere in the draft while the oversized panorama decodes.
  act(() => {
    const edited = `${editor.getText()} tail`;
    editor.write(edited, edited.length);
  });
  expect(editor.getText()).toBe("before [image 1] after tail");

  await act(async () => {
    rejectEncode();
    await heldEncode.catch(() => {});
    await Promise.resolve();
  });

  expect(result.current.items).toEqual([]);
  expect(editor.getText()).toBe("before important draft after tail");
  expect(editor.getCursor()).toBe("before important draft after tail".length);
  expect(onRejected).toHaveBeenCalledWith("panorama.jpg (image too large; maximum 48 MP)");
});

test("keeps replaced selection removed when a staged image encodes successfully", async () => {
  const gate = installControlledImageStub();
  const initial = "before replace me after";
  const selectionStart = "before ".length;
  const selectionEnd = "before replace me".length;
  const editor = makeFakeEditor(initial, selectionEnd, { start: selectionStart, end: selectionEnd });
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.ingestFiles([makeFile("ok.png")], onRejected);
  });
  expect(editor.getText()).toBe("before [image 1] after");

  await act(async () => {
    await gate.resolve(0);
  });

  expect(editor.getText()).toBe("before [image 1] after");
  expect(onRejected).not.toHaveBeenCalled();
});

test("removeItem and clearSubmitted qualify by kind so opposite-kind items sharing a marker are unaffected", () => {
  const editor = makeFakeEditor("[image 1] and [file 1]", 0);
  const { result } = renderHook(() => useAttachments(editor));

  act(() => {
    result.current.replaceWithSettled([
      {
        marker: 1,
        kind: "image",
        name: "a.png",
        mediaType: "image/png",
        size: 3,
        blob: new Blob([new Uint8Array([1, 2, 3])], { type: "image/png" }),
        pending: false,
      },
      {
        marker: 1,
        kind: "file",
        name: "b.pdf",
        mediaType: "application/pdf",
        size: 4,
        blob: new Blob([new Uint8Array([4, 5, 6, 7])], { type: "application/pdf" }),
        pending: false,
      },
    ]);
  });

  act(() => {
    result.current.removeItem(1, "image");
  });
  expect(result.current.items.map((i) => [i.kind, i.marker])).toEqual([["file", 1]]);
  expect(editor.getText()).toBe(" and [file 1]");

  act(() => {
    result.current.clearSubmitted(new Set(["image:1"]));
  });
  expect(result.current.items.map((i) => [i.kind, i.marker])).toEqual([["file", 1]]);
  expect(editor.getText()).toBe(" and [file 1]");

  act(() => {
    result.current.clearSubmitted(new Set(["file:1"]));
  });
  expect(result.current.items).toEqual([]);
  expect(editor.getText()).toBe(" and ");
});

test("admits eight 9 MiB PNG screenshots in one batch and checks combined bytes after encoding", async () => {
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  const nineMiB = 9 * 1024 * 1024;
  const files = Array.from({ length: 8 }, (_, index) => makeFile(`shot-${index + 1}.png`, "image/png", nineMiB));
  await act(async () => {
    result.current.ingestFiles(files, onRejected);
    await Promise.resolve();
  });
  await waitFor(() => expect(result.current.hasPending).toBe(false));

  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.items).toHaveLength(8);
  expect(result.current.items.every((item) => item.kind === "image" && !item.pending)).toBe(true);
});

test("staging an encoded PNG hashes its Blob directly without base64 round-trips and honors removal during hashing", async () => {
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));
  const btoaSpy = vi.spyOn(globalThis, "btoa");
  const atobSpy = vi.spyOn(globalThis, "atob");

  act(() => {
    result.current.ingestFiles([makeFile("direct.png")], onRejected);
  });
  await flush();

  expect(btoaSpy).not.toHaveBeenCalled();
  expect(atobSpy).not.toHaveBeenCalled();
  expect(result.current.items).toHaveLength(1);
  expect(result.current.items[0]?.blob).toBeInstanceOf(Blob);
  expect(result.current.items[0]?.contentSha).toMatch(/^[0-9a-f]{128}$/);

  // Removing a tile while its encode+hash is still awaiting discards it cleanly.
  let releaseEncode: ((value: ImageEncoding.EncodedImage) => void) | undefined;
  const heldBlob = new Blob([new Uint8Array([9, 8, 7])], { type: "image/png" });
  encodeSpy.mockReturnValueOnce(
    new Promise<ImageEncoding.EncodedImage>((resolve) => {
      releaseEncode = resolve;
    }),
  );
  act(() => {
    result.current.ingestFiles([makeFile("removed-during-hash.png")], onRejected);
  });
  expect(releaseEncode).toBeDefined();

  act(() => {
    result.current.removeItem(2, "image");
  });
  releaseEncode?.({
    blob: heldBlob,
    contentSha: "a".repeat(64),
    mediaType: "image/png",
    width: 100,
    height: 80,
  });
  await flush();

  expect(result.current.items.map((item) => item.name)).toEqual(["direct.png"]);
  expect(onRejected).not.toHaveBeenCalled();
});

test("ordinary files and raster-to-file fallback snapshot bytes into a detached Blob during staging", async () => {
  const editor = makeFakeEditor("", 0);
  const onRejected = vi.fn();
  const { result } = renderHook(() => useAttachments(editor));

  // Simulate disk-backed Files whose backing file moves after the first read.
  const pdf = new File([new Uint8Array([0x25, 0x50, 0x44, 0x46])], "report.pdf", { type: "application/pdf" });
  const originalPdfRead = pdf.arrayBuffer.bind(pdf);
  let pdfReads = 0;
  pdf.arrayBuffer = async () => {
    pdfReads += 1;
    if (pdfReads > 1) throw new DOMException("file moved", "NotReadableError");
    return originalPdfRead();
  };

  const brokenPng = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "broken.png", { type: "image/png" });
  const originalPngRead = brokenPng.arrayBuffer.bind(brokenPng);
  let pngReads = 0;
  brokenPng.arrayBuffer = async () => {
    pngReads += 1;
    if (pngReads > 1) throw new DOMException("file moved", "NotReadableError");
    return originalPngRead();
  };

  encodeSpy.mockRejectedValueOnce(new ImageEncoding.ImageEncodeError("decodeFailed", "image decode failed"));
  act(() => {
    result.current.ingestFiles([pdf, brokenPng], onRejected);
  });
  await flush();

  expect(onRejected).not.toHaveBeenCalled();
  expect(result.current.items).toHaveLength(2);
  expect(pdfReads).toBe(1);
  expect(pngReads).toBe(1);

  // Reading the settled tiles' Blobs (as wire hydration does on Start/Send)
  // must succeed from the in-memory snapshot without touching the moved File.
  const settledPdf = result.current.items[0]?.blob;
  const settledPng = result.current.items[1]?.blob;
  if (!settledPdf || !settledPng) throw new Error("expected both settled Blobs");
  expect(settledPdf).not.toBe(pdf);
  expect(settledPng).not.toBe(brokenPng);
  expect(Array.from(new Uint8Array(await settledPdf.arrayBuffer()))).toEqual([0x25, 0x50, 0x44, 0x46]);
  expect(Array.from(new Uint8Array(await settledPng.arrayBuffer()))).toEqual([0x89, 0x50, 0x4e, 0x47]);
});
