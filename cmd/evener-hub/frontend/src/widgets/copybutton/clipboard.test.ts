import { afterEach, describe, expect, test, vi } from "vitest";
import { copyRichText, copyText } from "./clipboard";

const originalClipboard = navigator.clipboard;
const originalClipboardItem = window.ClipboardItem;
const originalExecCommand = document.execCommand;

afterEach(() => {
  Object.defineProperty(navigator, "clipboard", { value: originalClipboard, configurable: true });
  Object.defineProperty(window, "ClipboardItem", { value: originalClipboardItem, configurable: true });
  Object.defineProperty(document, "execCommand", { value: originalExecCommand, configurable: true, writable: true });
  vi.restoreAllMocks();
});

describe("copyText", () => {
  test("uses the async Clipboard API when available", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const ok = await copyText("ABCD-1234");
    expect(writeText).toHaveBeenCalledWith("ABCD-1234");
    expect(ok).toBe(true);
  });

  test("falls back to execCommand when the Clipboard API is unavailable", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    const execCommand = vi.fn().mockReturnValue(true);
    document.execCommand = execCommand;
    const ok = await copyText("ABCD-1234");
    expect(execCommand).toHaveBeenCalledWith("copy");
    expect(ok).toBe(true);
  });

  test("falls back to execCommand when the Clipboard API throws (e.g. non-secure context)", async () => {
    const writeText = vi.fn().mockRejectedValue(new Error("not allowed"));
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const execCommand = vi.fn().mockReturnValue(true);
    document.execCommand = execCommand;
    const ok = await copyText("ABCD-1234");
    expect(execCommand).toHaveBeenCalledWith("copy");
    expect(ok).toBe(true);
  });

  test("reports failure when neither path succeeds", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    document.execCommand = vi.fn().mockReturnValue(false);
    const ok = await copyText("ABCD-1234");
    expect(ok).toBe(false);
  });

  test("the execCommand fallback does not leave a stray textarea in the document", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    document.execCommand = vi.fn().mockReturnValue(true);
    await copyText("ABCD-1234");
    expect(document.querySelector("textarea")).toBeNull();
  });

  test("the execCommand fallback restores focus to the element that had it", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    document.execCommand = vi.fn().mockReturnValue(true);
    const button = document.createElement("button");
    document.body.appendChild(button);
    try {
      button.focus();
      expect(document.activeElement).toBe(button);

      const ok = await copyText("ABCD-1234");

      expect(ok).toBe(true);
      expect(document.activeElement).toBe(button);
    } finally {
      button.remove();
    }
  });

  test("the execCommand fallback uses the document that owns the copy button", async () => {
    const frame = document.createElement("iframe");
    document.body.appendChild(frame);
    try {
      const popout = frame.contentDocument;
      const popoutWindow = frame.contentWindow;
      if (!popout || !popoutWindow) throw new Error("iframe has no contentDocument");
      Object.defineProperty(popoutWindow.navigator, "clipboard", { value: undefined, configurable: true });
      const execCommand = vi.fn().mockImplementation(() => {
        expect(popout.querySelector("textarea")).not.toBeNull();
        return true;
      });
      popout.execCommand = execCommand;
      const button = popout.createElement("button");
      popout.body.appendChild(button);
      button.focus();
      expect(popout.activeElement).toBe(button);

      const ok = await copyText("ABCD-1234", popout);

      expect(ok).toBe(true);
      expect(execCommand).toHaveBeenCalledExactlyOnceWith("copy");
      expect(popout.activeElement).toBe(button);
      expect(document.querySelector("textarea")).toBeNull();
    } finally {
      frame.remove();
    }
  });
});

describe("copyRichText", () => {
  test("uses the async Clipboard API with HTML and plain-text representations", async () => {
    const write = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { write }, configurable: true });
    const written: Array<Record<string, Blob>> = [];
    class FakeClipboardItem {
      data: Record<string, Blob>;
      constructor(data: Record<string, Blob>) {
        this.data = data;
        written.push(data);
      }
    }
    Object.defineProperty(window, "ClipboardItem", { value: FakeClipboardItem, configurable: true });

    const ok = await copyRichText("<strong>hi</strong>", "hi");

    expect(ok).toBe(true);
    expect(write).toHaveBeenCalledOnce();
    const item = written[0];
    expect(Object.keys(item ?? {})).toEqual(["text/html", "text/plain"]);
    expect(item?.["text/html"]?.type).toBe("text/html");
    expect(item?.["text/plain"]?.type).toBe("text/plain");
    expect(await item?.["text/html"]?.text()).toBe("<strong>hi</strong>");
    expect(await item?.["text/plain"]?.text()).toBe("hi");
  });

  test("falls back to a copy event when the Clipboard API is unavailable", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    Object.defineProperty(window, "ClipboardItem", { value: undefined, configurable: true });
    const setData = vi.fn();
    document.execCommand = vi.fn(() => {
      const event = new Event("copy", { cancelable: true }) as Event & {
        clipboardData?: { setData: typeof setData };
      };
      event.clipboardData = { setData };
      document.dispatchEvent(event);
      return true;
    });

    const ok = await copyRichText("<strong>hi</strong>", "hi");

    expect(ok).toBe(true);
    expect(setData).toHaveBeenCalledWith("text/html", "<strong>hi</strong>");
    expect(setData).toHaveBeenCalledWith("text/plain", "hi");
  });

  test("rich fallback uses a temporary textarea and works without an existing selection", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    Object.defineProperty(window, "ClipboardItem", { value: undefined, configurable: true });
    window.getSelection()?.removeAllRanges();
    const setData = vi.fn();
    document.execCommand = vi.fn(() => {
      const textarea = document.querySelector("textarea");
      expect(textarea).not.toBeNull();
      expect(document.activeElement).toBe(textarea);
      const event = new Event("copy", { cancelable: true }) as Event & {
        clipboardData?: { setData: typeof setData };
      };
      event.clipboardData = { setData };
      document.dispatchEvent(event);
      return true;
    });

    const ok = await copyRichText("<strong>hi</strong>", "hi");

    expect(ok).toBe(true);
    expect(setData).toHaveBeenCalledWith("text/html", "<strong>hi</strong>");
    expect(setData).toHaveBeenCalledWith("text/plain", "hi");
    expect(document.querySelector("textarea")).toBeNull();
  });

  test("reports failure when neither the Clipboard API nor the fallback succeeds", async () => {
    Object.defineProperty(navigator, "clipboard", {
      value: { write: vi.fn().mockRejectedValue(new Error("no")) },
      configurable: true,
    });
    Object.defineProperty(window, "ClipboardItem", {
      value: class {},
      configurable: true,
    });
    document.execCommand = vi.fn().mockReturnValue(false);

    const ok = await copyRichText("<strong>hi</strong>", "hi");

    expect(ok).toBe(false);
  });
});
