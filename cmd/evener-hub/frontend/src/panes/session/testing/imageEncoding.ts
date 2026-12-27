import { vi } from "vitest";
import * as encoding from "../composer/attachments/encodeImage";

export interface ControlledImageDecode {
  resolve(index?: number): Promise<void>;
  reject(index?: number): Promise<void>;
  count(): number;
}

export interface ImageDecodeOptions {
  mode?: "settle" | "stall" | "gated" | "fail" | "controlled";
  width?: number;
  height?: number;
  bytes?: readonly number[];
  /** Encode completions recorded by the caller's own encodeImage spy. When
   * given, controlled resolve/reject await them without wrapping encodeImage
   * a second time. */
  encodeCompletions?: Promise<unknown>[];
}

/**
 * Stub the browser decode boundary while the real attachment pipeline runs.
 * `settle` resolves on a microtask, `stall` never settles, `gated` settles
 * when release() is called, `fail` rejects on a microtask, and `controlled`
 * hands each image to the test to resolve or reject.
 */
export function installImageDecode(options: ImageDecodeOptions & { mode: "controlled" }): ControlledImageDecode;
export function installImageDecode(options: ImageDecodeOptions & { mode: "gated" }): { release: () => Promise<void> };
export function installImageDecode(options?: ImageDecodeOptions): void;
export function installImageDecode(
  options: ImageDecodeOptions = {},
): ControlledImageDecode | { release: () => Promise<void> } | void {
  const mode = options.mode ?? "settle";
  // The controlled decode keeps the dimensions and bytes its callers assert
  // on; the settle, stall and gated stubs use the composer's 4x4 fixture.
  const imageWidth = options.width ?? (mode === "controlled" ? 8 : 4);
  const imageHeight = options.height ?? 4;
  const bytes = new Uint8Array(options.bytes ?? (mode === "controlled" ? [1, 2, 3] : [9, 9, 9]));

  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation((() => ({
    drawImage() {},
    fillRect() {},
  })) as unknown as typeof HTMLCanvasElement.prototype.getContext);
  vi.spyOn(URL, "createObjectURL").mockReturnValue("blob:fake");
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});

  if (mode === "stall") {
    vi.spyOn(HTMLCanvasElement.prototype, "toBlob").mockImplementation(() => {}); // never invokes its callback
    class NeverLoadsImage {
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      src = ""; // a plain field: assigning it never schedules onload/onerror
    }
    vi.stubGlobal("Image", NeverLoadsImage);
    return;
  }

  if (mode === "gated") {
    let markDelivered!: () => void;
    const delivered = new Promise<void>((resolve) => {
      markDelivered = resolve;
    });
    vi.spyOn(HTMLCanvasElement.prototype, "toBlob").mockImplementation((callback, type) => {
      const blob = new Blob([bytes], { type: type ?? "image/png" });
      const readBytes = blob.arrayBuffer.bind(blob);
      blob.arrayBuffer = async () => {
        const buffer = await readBytes();
        markDelivered();
        return buffer;
      };
      callback(blob);
    });
    const waiting: (() => void)[] = [];
    class GatedImage {
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      width = imageWidth;
      height = imageHeight;
      private _src = "";
      set src(value: string) {
        this._src = value;
        waiting.push(() => this.onload?.());
      }
      get src(): string {
        return this._src;
      }
    }
    vi.stubGlobal("Image", GatedImage);
    return {
      release: () => {
        for (const fire of waiting.splice(0)) fire();
        return delivered;
      },
    };
  }

  vi.spyOn(HTMLCanvasElement.prototype, "toBlob").mockImplementation((callback, type) => {
    callback(new Blob([bytes], { type: type ?? "image/png" }));
  });

  if (mode === "fail") {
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
    vi.stubGlobal("Image", FailingImage);
    return;
  }

  if (mode === "controlled") {
    const images: ControlledImage[] = [];
    class ControlledImage {
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      width = imageWidth;
      height = imageHeight;
      src = "";

      constructor() {
        images.push(this);
      }
    }
    vi.stubGlobal("Image", ControlledImage);
    let completions = options.encodeCompletions;
    if (completions === undefined) {
      const recorded: Promise<unknown>[] = [];
      completions = recorded;
      const encode = encoding.encodeImage;
      vi.spyOn(encoding, "encodeImage").mockImplementation((blob) => {
        const completion = encode(blob);
        recorded.push(completion);
        return completion;
      });
    }
    const tracked = completions;
    const baseEncodeIndex = tracked.length;
    return {
      count: () => images.length,
      async resolve(index = 0): Promise<void> {
        const image = images[index];
        if (!image) throw new Error(`No controlled image at ${index}`);
        image.onload?.();
        await tracked[baseEncodeIndex + index];
        await Promise.resolve();
        await Promise.resolve();
      },
      async reject(index = 0): Promise<void> {
        const image = images[index];
        if (!image) throw new Error(`No controlled image at ${index}`);
        image.onerror?.();
        await tracked[baseEncodeIndex + index]?.catch((error: unknown) => {
          if (!(error instanceof Error) || error.message !== "image decode failed") throw error;
        });
        await Promise.resolve();
        await Promise.resolve();
      },
    };
  }

  class SettleImage {
    onload: (() => void) | null = null;
    onerror: (() => void) | null = null;
    naturalWidth = imageWidth;
    naturalHeight = imageHeight;
    width = imageWidth;
    height = imageHeight;
    private _src = "";
    set src(value: string) {
      this._src = value;
      Promise.resolve().then(() => this.onload?.());
    }
    get src(): string {
      return this._src;
    }
  }
  vi.stubGlobal("Image", SettleImage);
}

/** Hold the browser decode boundary while the real attachment pipeline runs. */
export function installControlledImageEncoding(): ControlledImageDecode {
  return installImageDecode({ mode: "controlled" });
}
