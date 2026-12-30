import { act, fireEvent, render, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef, useState } from "react";
import { describe, expect, it, vi } from "vitest";
import "../testing/editorGeometry";
import { selectEditorText } from "../testing/editor";
import { SkillEditor, type SkillEditorHandle, type SkillEditorProps, type SkillEditorValue } from "./SkillEditor";

function mount(initial: SkillEditorValue, extra: Partial<SkillEditorProps> = {}) {
  const ref = createRef<SkillEditorHandle>();
  const changed = vi.fn();
  let current = initial;
  function Controlled() {
    const [value, setValue] = useState(initial);
    return (
      <SkillEditor
        ref={ref}
        value={value}
        aria-label="Message"
        {...extra}
        onChange={(next, cursor) => {
          current = next;
          changed(next, cursor);
          setValue(next);
        }}
      />
    );
  }
  const result = render(<Controlled />);
  const editor = result.getByRole("textbox");
  return { ...result, editor, ref, changed, value: () => current };
}

function paste(editor: HTMLElement, text: string, html = "") {
  const clipboardData = {
    getData: (type: string) => (type === "text/plain" ? text : type === "text/html" ? html : ""),
    types: ["text/plain", "text/html"],
    files: [],
    items: [],
  };
  fireEvent.paste(editor, { clipboardData });
}

interface ClipboardFlavors {
  plain?: string;
  html?: string;
  uriList?: string;
  files?: File[];
  items?: DataTransferItem[];
}

function pasteClipboard(editor: HTMLElement, flavors: ClipboardFlavors) {
  const textByType: Record<string, string | undefined> = {
    "text/plain": flavors.plain,
    "text/html": flavors.html,
    "text/uri-list": flavors.uriList,
  };
  const clipboardData = {
    getData: (type: string) => textByType[type] ?? "",
    types: [],
    ...(flavors.files ? { files: flavors.files } : {}),
    ...(flavors.items ? { items: flavors.items } : {}),
  };
  fireEvent.paste(editor, { clipboardData });
}

function fileItem(file: File): DataTransferItem {
  return { kind: "file", type: file.type, getAsFile: () => file } as unknown as DataTransferItem;
}

function key(editor: HTMLElement, key: string, extra: Record<string, unknown> = {}) {
  fireEvent.keyDown(editor, { key, ...extra });
}

describe("file mention atoms", () => {
  it("inserts an indivisible chip that serializes to the mention text", () => {
    const result = mount({ text: "", skillNames: [] });
    act(() => result.ref.current?.insertFile(0, 0, "@docs/a.md"));
    const chip = result.editor.querySelector('[data-testid="composer-file-chip"]');
    expect(chip?.textContent).toBe("@docs/a.md");
    expect(chip?.getAttribute("contenteditable")).toBe("false");
    expect(result.value().text).toBe("@docs/a.md ");
    expect(result.value().mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 0 }]);
  });

  it("omits the separator when the following text already bounds the mention", () => {
    const comma = mount({ text: "@docs/a.md, please", skillNames: [] });
    act(() => comma.ref.current?.insertFile(0, 10, "@docs/a.md"));
    expect(comma.value().text).toBe("@docs/a.md, please");
    comma.unmount();
    const end = mount({ text: "@docs/a.md.", skillNames: [] });
    act(() => end.ref.current?.insertFile(0, 10, "@docs/a.md"));
    expect(end.value().text).toBe("@docs/a.md.");
  });

  it("separates a file chip from text typed against its label", () => {
    const suffixJoined = mount({ text: "@docs/a.mdx rest", skillNames: [] });
    act(() => suffixJoined.ref.current?.insertFile(0, 10, "@docs/a.md"));
    expect(suffixJoined.value().text).toBe("@docs/a.md x rest");
    expect(suffixJoined.value().mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 0 }]);
    suffixJoined.unmount();
    const prefixJoined = mount({ text: "x@docs/a.md rest", skillNames: [] });
    act(() => prefixJoined.ref.current?.insertFile(1, 11, "@docs/a.md"));
    expect(prefixJoined.value().text).toBe("x @docs/a.md rest");
  });

  it("gives a quoted mention the splice's trailing space, or none before punctuation", () => {
    const joined = mount({ text: '@"my file.txt"x rest', skillNames: [] });
    act(() => joined.ref.current?.insertFile(0, 14, '@"my file.txt"'));
    expect(joined.value().text).toBe('@"my file.txt" x rest');
    joined.unmount();
    const bounded = mount({ text: '@"my file.txt", rest', skillNames: [] });
    act(() => bounded.ref.current?.insertFile(0, 14, '@"my file.txt"'));
    expect(bounded.value().text).toBe('@"my file.txt", rest');
  });

  it("does not separate a chip an earlier unclosed quoted query precedes", () => {
    // An earlier typed @"query the user abandoned must not drive a separator
    // into the chip on every edit: the chip's own span is the whole mention.
    const result = mount({
      text: 'see @"oops x and @docs/a.md ok',
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 17 }],
    });
    expect(result.value().text).toBe('see @"oops x and @docs/a.md ok');
    expect(result.editor.querySelectorAll("[data-file-name]")).toHaveLength(1);
  });

  it("removes a file chip whole with Backspace and restores it with undo", () => {
    const result = mount({ text: "", skillNames: [] });
    act(() => result.ref.current?.insertFile(0, 0, "@docs/a.md"));
    act(() => result.ref.current?.setSelection(10));
    key(result.editor, "Backspace");
    expect(result.value().text).toBe(" ");
    expect(result.value().mentions ?? []).toEqual([]);
    key(result.editor, "z", { ctrlKey: true });
    expect(result.value().text).toBe("@docs/a.md ");
    expect(result.value().mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 0 }]);
  });

  it("keeps a pick byte-identical to the splice when punctuation already bounds it", () => {
    // The pick's surroundings are judged by the splice's own suffix rule, so
    // punctuation that bounds the label - including a closer the prose opened
    // before the mention - stays exactly as the plain splice wrote it, even
    // when more text follows the closer. Only text that would extend the
    // label gains a separator.
    const joined = mount({ text: "(@old)—then compare", skillNames: [] });
    act(() => joined.ref.current?.insertFile(1, 5, "@docs/a.md"));
    expect(joined.value().text).toBe("(@docs/a.md)—then compare");
    expect(joined.value().mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 1 }]);
    joined.unmount();
    const bounded = mount({ text: "(@old) more", skillNames: [] });
    act(() => bounded.ref.current?.insertFile(1, 5, "@docs/a.md"));
    expect(bounded.value().text).toBe("(@docs/a.md) more");
    bounded.unmount();
    // An enclosing single quote bounds the same way: the splice replaces the
    // quoted query and leaves the apostrophes exactly as typed.
    const quoted = mount({ text: "See '@\"README\"'—then compare", skillNames: [] });
    act(() => quoted.ref.current?.insertFile(5, 14, "@README.md"));
    expect(quoted.value().text).toBe("See '@README.md'—then compare");
    quoted.unmount();
    // A fresh pick answers the splice's own suffix rule for ALL bounding
    // punctuation: an ellipsis that already follows the query stays exactly
    // as the plain splice wrote it, with no separator.
    const ellipsis = mount({ text: 'Check @"README"...then rerun', skillNames: [] });
    act(() => ellipsis.ref.current?.insertFile(6, 15, "@README.md"));
    expect(ellipsis.value().text).toBe("Check @README.md...then rerun");
    ellipsis.unmount();
    // A pick of a file that already has a pill elsewhere must still be a
    // fresh pick: its ellipsis keeps the splice's spacing even though a
    // same-name pill already sits later in the document.
    const sameName = mount({
      text: "yy ...then zz @docs/a.md rest",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 14 }],
    });
    act(() => sameName.ref.current?.insertFile(0, 3, "@docs/a.md"));
    expect(sameName.value().text).toBe("@docs/a.md...then zz @docs/a.md rest");
  });

  it("keeps a committed ellipsis spacing through edits inside its suffix", async () => {
    // The pick earned the `...then` spacing at commit; editing the word the
    // suffix already contains is extending-to-extending, not a new
    // extension, so the separator stays out of the user's text.
    const user = userEvent.setup();
    const committed = mount({
      text: "@README.md...then compare",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@README.md", offset: 0 }],
    });
    selectEditorText(committed.editor, 13, 17);
    await user.keyboard("ran");
    expect(committed.value().text).toBe("@README.md...ran compare");
  });

  it("restores a pill whose label a closer bounds even with prose after it", () => {
    // No separator means reload must still recreate the chip from persisted
    // identity: the completeness rule, not extra bytes, keeps the pill whole.
    const restored = mount({
      text: "(@docs/a.md)—then compare",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 1 }],
    });
    expect(restored.editor.querySelectorAll("[data-file-name]")).toHaveLength(1);
  });

  it("separates a typed extension but keeps a sentence-ending period adjacent", async () => {
    // Typing `.bak` at the label's end would let the prompt read
    // `@README.md.bak` as one path the picker never offered, so the integrity
    // rule separates it. A period that ends the sentence bounds the mention
    // by the parser's own trailing rule and stays beside the label.
    const user = userEvent.setup();
    const picked = mount({
      text: "@README.md ",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@README.md", offset: 0 }],
    });
    selectEditorText(picked.editor, 10);
    await user.keyboard(".bak");
    expect(picked.value().text).toBe("@README.md .bak ");
    picked.unmount();

    const sentence = mount({
      text: "@README.md ",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@README.md", offset: 0 }],
    });
    selectEditorText(sentence.editor, 10);
    await user.keyboard(". Then");
    expect(sentence.value().text).toBe("@README.md. Then ");
  });

  it("separates text typed against an existing pill and keeps its identity", async () => {
    const user = userEvent.setup();
    const result = mount({
      text: "@docs/a.md rest",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }],
    });
    selectEditorText(result.editor, 10);
    await user.keyboard("x");
    expect(result.value().text).toBe("@docs/a.md x rest");
    expect(result.value().mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 0 }]);
  });

  it("keeps the caret on the typed side of a leading separator", async () => {
    const user = userEvent.setup();
    const result = mount({
      text: "@docs/a.md rest",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }],
    });
    selectEditorText(result.editor, 0);
    await user.keyboard("go");
    expect(result.value().text).toBe("go @docs/a.md rest");
    expect(result.value().mentions).toEqual([{ kind: "file", name: "@docs/a.md", offset: 3 }]);
  });

  it("keeps a typed word whole before a skill chip too", async () => {
    const user = userEvent.setup();
    const result = mount({
      text: "/inspect rest",
      skillNames: ["inspect"],
      mentions: [{ kind: "skill" as const, name: "inspect", offset: 0 }],
    });
    selectEditorText(result.editor, 0);
    await user.keyboard("go");
    expect(result.value().text).toBe("go /inspect rest");
  });

  it("keeps a typed word whole after a pill", async () => {
    const user = userEvent.setup();
    const result = mount({
      text: "@docs/a.md rest",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 0 }],
    });
    selectEditorText(result.editor, 10);
    await user.keyboard("xy");
    expect(result.value().text).toBe("@docs/a.md xy rest");
  });

  it("restores a recorded file mention as a chip and typed prose as prose", () => {
    const recorded = mount({
      text: "see @docs/a.md ok",
      skillNames: [],
      mentions: [{ kind: "file" as const, name: "@docs/a.md", offset: 4 }],
    });
    expect(recorded.editor.querySelectorAll("[data-file-name]")).toHaveLength(1);
    recorded.unmount();
    const typed = mount({ text: "see @docs/a.md ok", skillNames: [] });
    expect(typed.editor.querySelectorAll("[data-file-name]")).toHaveLength(0);
  });
});

describe("SkillEditor real ProseMirror view", () => {
  it("keeps same-spelling command and skill atoms distinct through paste, remount and undo", () => {
    const result = mount({ text: "Use /same and /sa", skillNames: ["same"] });
    act(() => result.ref.current?.insertCommand(14, 17, "same"));
    expect(result.value().commandNames).toEqual(["same"]);
    expect(result.value().skillNames).toEqual(["same"]);
    paste(result.editor, "/same");
    expect(result.editor.querySelectorAll("[data-command-name]")).toHaveLength(1);
    expect(result.editor.querySelectorAll("[data-skill-name]")).toHaveLength(1);
    const saved = JSON.parse(JSON.stringify(result.value()));
    result.unmount();
    const restored = mount(saved);
    expect(restored.editor.querySelectorAll("[data-command-name]")).toHaveLength(1);
    expect(restored.editor.querySelectorAll("[data-skill-name]")).toHaveLength(1);
    act(() => restored.ref.current?.setSelection(19));
    key(restored.editor, "Backspace");
    expect(restored.value().commandNames ?? []).toEqual([]);
    expect(restored.value().skillNames).toEqual(["same"]);
    key(restored.editor, "z", { ctrlKey: true });
    expect(restored.value().commandNames).toEqual(["same"]);
  });

  it("keeps pasted same-spelling prose inert after the last command is deleted and the draft remounts", () => {
    const result = mount({
      text: "/same and /same and /same",
      skillNames: ["same"],
      commandNames: ["same"],
      mentions: [
        { kind: "skill", name: "same", offset: 0 },
        { kind: "command", name: "same", offset: 10 },
      ],
    });
    act(() => result.ref.current?.setSelection(10, 15));
    key(result.editor, "Delete");
    expect(result.value().text).toBe("/same and  and /same");
    const saved = JSON.parse(JSON.stringify(result.value()));
    result.unmount();
    const restored = mount(saved);
    expect(restored.editor.querySelectorAll("[data-skill-name]")).toHaveLength(1);
    expect(restored.editor.querySelectorAll("[data-command-name]")).toHaveLength(0);
  });

  it("replaces a completion range with an inline atom and preserves controlled-echo cursor/focus", () => {
    const result = mount(
      { text: "Use /rev now", skillNames: [] },
      { skillDetails: () => "Review code; source: project" },
    );
    act(() => {
      result.ref.current?.focus();
      result.ref.current?.insertSkill(4, 8, "team:review");
    });
    expect(result.value()).toEqual({ text: "Use /team:review now", skillNames: ["team:review"] });
    expect(result.ref.current?.getCursor()).toBe("Use /team:review".length);
    expect(document.activeElement).toBe(result.editor);
    const atom = result.editor.querySelector('[data-skill-name="team:review"]');
    expect(atom?.textContent).toBe("/team:review");
    expect(atom?.getAttribute("contenteditable")).toBe("false");
    expect(atom?.getAttribute("title")).toBe("Review code; source: project");
    expect(atom?.getAttribute("aria-label")).toContain("Review code; source: project");
  });

  it.each(["Backspace", "Delete"])(
    "%s removes one adjacent atom in one keypress and undo/redo restores metadata",
    (direction) => {
      const result = mount({ text: "a /review b", skillNames: ["review"] });
      act(() => result.ref.current?.setSelection(direction === "Backspace" ? 9 : 2));
      key(result.editor, direction);
      expect(result.value()).toEqual({ text: "a  b", skillNames: [] });
      key(result.editor, "z", { ctrlKey: true });
      expect(result.value()).toEqual({ text: "a /review b", skillNames: ["review"] });
      key(result.editor, "z", { ctrlKey: true, shiftKey: true });
      expect(result.value()).toEqual({ text: "a  b", skillNames: [] });
    },
  );

  it.each(["", "suffix", " suffix", "\nsuffix"])(
    "inserts the completion separator in one undoable transaction before %j",
    (suffix) => {
      const result = mount({ text: `Run /rev${suffix}`, skillNames: [] });
      act(() => result.ref.current?.insertSkill(4, 8, "review"));
      const separator = /^\s/.test(suffix) ? "" : " ";
      expect(result.value()).toEqual({ text: `Run /review${separator}${suffix}`, skillNames: ["review"] });
      expect(result.ref.current?.getCursor()).toBe(`Run /review${separator}`.length);
      key(result.editor, "z", { ctrlKey: true });
      expect(result.value()).toEqual({ text: `Run /rev${suffix}`, skillNames: [] });
      key(result.editor, "z", { ctrlKey: true, shiftKey: true });
      expect(result.value()).toEqual({ text: `Run /review${separator}${suffix}`, skillNames: ["review"] });
    },
  );

  it("replaces a selection including skills with plain text, and undo restores all mentions", () => {
    const result = mount({ text: "/review and /review", skillNames: ["review"] });
    act(() => result.ref.current?.setSelection(0, 7));
    paste(result.editor, "first");
    expect(result.value()).toEqual({ text: "first and /review", skillNames: ["review"] });
    act(() => result.ref.current?.setSelection(0, result.value().text.length));
    paste(result.editor, "replacement");
    expect(result.value()).toEqual({ text: "replacement", skillNames: [] });
    key(result.editor, "z", { ctrlKey: true });
    expect(result.value()).toEqual({ text: "first and /review", skillNames: ["review"] });
  });

  it("pastes literal multiline text, rejects rich formatting, and never activates copied slash text", () => {
    const result = mount({ text: "", skillNames: [] });
    paste(
      result.editor,
      "one\ntwo\n/review",
      '<b>one</b><script>alert(1)</script><span data-skill-name="review">/review</span>',
    );
    expect(result.value()).toEqual({ text: "one\ntwo\n/review", skillNames: [] });
    expect(result.editor.querySelector("b,script,[data-skill-name]")).toBeNull();
    key(result.editor, "Enter", { shiftKey: true });
    expect(result.value().text).toBe("one\ntwo\n/review\n");
  });

  it("preserves newlines when the browser mutates a text node while typing", async () => {
    const result = mount({ text: "first\nsecond", skillNames: [] });
    await act(async () => {
      const text = result.editor.firstChild;
      if (!(text instanceof Text)) throw new Error("Expected a real editor text node");
      text.appendData("!");
    });
    await waitFor(() => expect(result.value()).toEqual({ text: "first\nsecond!", skillNames: [] }));
  });

  it("keeps pasted duplicate slash text plain through controlled echoes and deduplicates only actual atoms", () => {
    const result = mount({ text: "/review and ", skillNames: ["review"] });
    act(() => result.ref.current?.setSelection(result.value().text.length));
    paste(result.editor, "/review");
    expect(result.value()).toEqual({
      text: "/review and /review",
      skillNames: ["review"],
      mentions: [{ kind: "skill", name: "review", offset: 0 }],
    });
    expect(result.editor.querySelectorAll("[data-skill-name]")).toHaveLength(1);
    act(() => result.ref.current?.setSelection(0, 7));
    key(result.editor, "Delete");
    expect(result.value()).toEqual({ text: " and /review", skillNames: [] });
  });

  it("maps selection around emoji, newlines and indivisible atoms", () => {
    const result = mount({ text: "😀\n/review\nlast", skillNames: ["review"] });
    act(() => result.ref.current?.setSelection(10));
    expect(result.ref.current?.getCursor()).toBe(10);
    act(() => result.ref.current?.setSelection(5, 8));
    paste(result.editor, "replacement");
    expect(result.value()).toEqual({ text: "😀\nreplacement\nlast", skillNames: [] });
  });

  it("runs React keyboard/paste callbacks before editor defaults, including mixed image/text paste", () => {
    let allow = false;
    const onKeyDown = vi.fn((event) => {
      if (!allow) event.preventDefault();
    });
    const onPaste = vi.fn((event) => {
      if (!allow) event.preventDefault();
    });
    const result = mount({ text: "", skillNames: [] }, { onKeyDown, onPaste });
    key(result.editor, "Enter");
    paste(result.editor, "blocked");
    expect(result.value().text).toBe("");
    allow = true;
    key(result.editor, "Enter");
    fireEvent.paste(result.editor, {
      clipboardData: {
        getData: (type: string) => (type === "text/plain" ? "caption" : ""),
        types: ["text/plain", "Files"],
        files: [new File(["image"], "image.png", { type: "image/png" })],
        items: [],
      },
    });
    expect(onKeyDown).toHaveBeenCalledTimes(2);
    expect(onPaste).toHaveBeenCalledTimes(2);
    expect(onPaste.mock.calls[1]?.[0].clipboardData.files).toHaveLength(1);
    expect(result.value().text).toBe("\ncaption");
  });

  it("does not separate a completed skill from punctuation that already bounds it", () => {
    const result = mount({ text: "/rev, please", skillNames: [] });
    act(() => result.ref.current?.insertSkill(0, 4, "review"));
    // The comma already bounds the reference, so no separator is needed; adding
    // one would put whitespace in the request the user never typed.
    expect(result.value()).toEqual({ text: "/review, please", skillNames: ["review"] });
  });

  it("does not separate a completed skill from sentence punctuation", () => {
    const result = mount({ text: "/rev. more", skillNames: [] });
    act(() => result.ref.current?.insertSkill(0, 4, "review"));
    // A dot followed by a non-token character already bounds the reference, so
    // the parser reads `/review. more` as complete and no space is needed.
    expect(result.value()).toEqual({ text: "/review. more", skillNames: ["review"] });
  });

  it("separates a completed skill from text that would join its reference", () => {
    const result = mount({ text: "/revplease", skillNames: [] });
    act(() => result.ref.current?.insertSkill(0, 4, "review"));
    expect(result.value()).toEqual({ text: "/review please", skillNames: ["review"] });
  });

  it("reports a non-collapsed selection's lower offset, as the textarea's selectionStart did", () => {
    const result = mount({ text: "keep SELECTED tail", skillNames: [] });
    act(() => result.ref.current?.setSelection(5, 13));
    expect(result.ref.current?.getSelection()).toEqual({ start: 5, end: 13 });
    // `getCursor` is the anchor attachment marker stripping uses, and the field
    // it replaced reported the selection's start - not its focus end.
    expect(result.ref.current?.getCursor()).toBe(5);
  });

  it("does not submit Enter or insert a newline while composing", () => {
    const onKeyDown = vi.fn();
    const result = mount({ text: "", skillNames: [] }, { onKeyDown });
    fireEvent.compositionStart(result.editor);
    key(result.editor, "Enter", { isComposing: true, keyCode: 229 });
    expect(onKeyDown).not.toHaveBeenCalled();
    expect(result.value().text).toBe("");
    fireEvent.compositionEnd(result.editor);
  });

  it.each(["skill", "command"] as const)("refuses %s atom completion during IME without changing prose", (kind) => {
    const result = mount({ text: "Use /rev", skillNames: [] });
    fireEvent.compositionStart(result.editor);
    let inserted = true;
    act(() => {
      inserted =
        kind === "skill"
          ? result.ref.current!.insertSkill(4, 8, "review")
          : result.ref.current!.insertCommand(4, 8, "review");
    });
    expect(inserted).toBe(false);
    expect(result.value()).toEqual({ text: "Use /rev", skillNames: [] });
    expect(result.editor.querySelector("[contenteditable='false']")).toBeNull();
    fireEvent.compositionEnd(result.editor);
  });

  it("reconciles external replacement and resets history so cleared submissions cannot reappear", () => {
    const ref = createRef<SkillEditorHandle>();
    const changed = vi.fn();
    const result = render(
      <SkillEditor ref={ref} value={{ text: "/rev", skillNames: [] }} onChange={changed} aria-label="Message" />,
    );
    const editor = result.getByRole("textbox");
    act(() => ref.current?.insertSkill(0, 4, "review"));
    const echo = { text: "/review ", skillNames: ["review"] };
    result.rerender(<SkillEditor ref={ref} value={echo} onChange={changed} aria-label="Message" />);
    expect(ref.current?.getCursor()).toBe(8);
    key(editor, "z", { ctrlKey: true });
    expect(changed.mock.lastCall?.[0]).toEqual({ text: "/rev", skillNames: [] });
    result.rerender(
      <SkillEditor ref={ref} value={{ text: "", skillNames: [] }} onChange={changed} aria-label="Message" />,
    );
    changed.mockClear();
    key(editor, "z", { ctrlKey: true });
    expect(editor.textContent).toBe("");
    expect(changed).not.toHaveBeenCalled();
    result.rerender(
      <SkillEditor
        ref={ref}
        value={{ text: "/reviewer /review", skillNames: ["review", "invisible"] }}
        onChange={changed}
        aria-label="Message"
      />,
    );
    expect(editor.querySelectorAll("[data-skill-name]")).toHaveLength(1);
  });

  it("serializes native clipboard selection with names and preserves metadata on undo after cut", () => {
    const result = mount({ text: "Use /review\nnow", skillNames: ["review"] });
    act(() => {
      result.ref.current?.focus();
      result.ref.current?.setSelection(0, result.value().text.length);
    });
    const setData = vi.fn();
    const clipboardData = { clearData: vi.fn(), setData };
    fireEvent.copy(result.editor, { clipboardData });
    expect(setData).toHaveBeenCalledWith("text/plain", "Use /review\nnow");
    fireEvent.cut(result.editor, { clipboardData });
    expect(result.value()).toEqual({ text: "", skillNames: [] });
    key(result.editor, "z", { ctrlKey: true });
    expect(result.value()).toEqual({ text: "Use /review\nnow", skillNames: ["review"] });
  });

  it("forwards accessible attributes, placeholder, focus/blur, and updates detail callbacks", () => {
    const ref = createRef<SkillEditorHandle>();
    const onFocus = vi.fn();
    const onBlur = vi.fn();
    const props = {
      value: { text: "/review", skillNames: ["review"] },
      onChange: vi.fn(),
      onFocus,
      onBlur,
      "aria-label": "Message",
      "aria-controls": "skills",
      "aria-activedescendant": "review-option",
      placeholder: "Write",
      minLines: 3,
    };
    const result = render(<SkillEditor ref={ref} {...props} skillDetails={() => "Old"} />);
    const editor = result.getByRole("textbox");
    expect(editor.getAttribute("aria-multiline")).toBe("true");
    expect(editor.getAttribute("aria-controls")).toBe("skills");
    expect(editor.getAttribute("aria-activedescendant")).toBe("review-option");
    expect(editor.getAttribute("data-placeholder")).toBe("Write");
    act(() => ref.current?.focus());
    fireEvent.blur(editor);
    expect(onFocus).toHaveBeenCalled();
    expect(onBlur).toHaveBeenCalled();
    result.rerender(<SkillEditor ref={ref} {...props} skillDetails={() => "New"} />);
    expect(editor.querySelector("[data-skill-name]")?.getAttribute("title")).toBe("New");
  });

  it("keeps an unchanged adopted value an echo so typing does not rebuild the document", () => {
    // The adoption is part of the value the editor renders (the document holds
    // those marks), so a value that still names the same markers is the SAME
    // value. If it compared as a change, every keystroke's echo would re-apply
    // the caller's value as a non-echo replace and rebuild the document - which
    // ends the undo history the marks depend on.
    const initial = { text: "[image 1] tail", skillNames: [], adoptedImageMarkers: [1] };
    const result = mount(initial);
    expect(result.editor.textContent).toBe("[image 1] tail");
    act(() => result.ref.current?.setSelection(result.editor.textContent?.length ?? 0));
    paste(result.editor, "!");
    expect(result.value()).toEqual({
      text: "[image 1] tail!",
      skillNames: [],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    });
    // The mark survived the ordinary edit and its echo, and one undo still
    // reaches back to the document this case opened.
    key(result.editor, "z", { ctrlKey: true });
    expect(result.editor.textContent).toBe("[image 1] tail");
  });

  it("applies a value whose adoption changed even when its text did not", () => {
    // The other half of comparing the adoption: a caller that RETIRES the
    // record (a replaced draft) sends the same text with no markers. If the
    // comparison ignored the field, that value would read as an echo and the
    // document would keep a mark nothing stands behind.
    const ref = createRef<SkillEditorHandle>();
    const changed = vi.fn();
    const withAdoption = { text: "[image 1] tail", skillNames: [], adoptedImageMarkers: [1] };
    const result = render(<SkillEditor ref={ref} value={withAdoption} onChange={changed} aria-label="Message" />);
    const editor = result.getByRole("textbox");
    expect(editor.textContent).toBe("[image 1] tail");
    result.rerender(
      <SkillEditor
        ref={ref}
        value={{ text: "[image 1] tail", skillNames: [] }}
        onChange={changed}
        aria-label="Message"
      />,
    );
    // Same text on screen, and the document no longer marks it: an ordinary
    // edit reports an adoption that still names nothing.
    expect(editor.textContent).toBe("[image 1] tail");
    act(() => ref.current?.setSelection(0));
    paste(editor, ">");
    expect(changed.mock.lastCall?.[0]).toEqual({ text: ">[image 1] tail", skillNames: [] });
  });

  // The repair deletes exactly the adopted atoms a record names. A typed
  // literal that spells the same marker stays prose, and the command chip
  // between the two keeps its identity, because each deletion is one atom
  // position rather than a text splice.
  it("repairs only adopted atoms, preserving a typed literal and the chip between them, in one undo", () => {
    const text = "[image 1] /inspect [image 1]";
    const result = mount({
      text,
      skillNames: [],
      commandNames: ["inspect"],
      mentions: [{ kind: "command", name: "inspect", offset: text.indexOf("/inspect") }],
      adoptedImageMarkers: [1],
      adoptedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    });
    // Only the recorded occurrence is an atom; the identical typed spelling
    // beside it stays plain text.
    expect(result.editor.querySelectorAll("[data-attachment-marker]")).toHaveLength(1);
    expect(result.editor.querySelectorAll("[data-command-name]")).toHaveLength(1);

    let removed = 0;
    act(() => {
      removed = result.ref.current?.removeStagedAnchors() ?? 0;
    });
    // ONE adopted occurrence, never the typed literal beside it.
    expect(removed).toBe(1);
    expect(result.value().text).toBe(" /inspect [image 1]");
    expect(result.value().commandNames).toEqual(["inspect"]);
    // Nothing adopted is serialized as no adoption at all.
    expect(result.value().adoptedImageRanges ?? []).toEqual([]);
    expect(result.editor.querySelectorAll("[data-command-name]")).toHaveLength(1);

    // One undo restores the whole repair in a single step.
    key(result.editor, "z", { ctrlKey: true });
    expect(result.value().text).toBe("[image 1] /inspect [image 1]");
    expect(result.value().adoptedImageMarkers).toEqual([1]);
  });

  it("replaceTextRange inserts plain text in one undoable step while preserving skill/command atoms and image marks", () => {
    const text = "[image 1] /review @ma /audit [image 2]";
    const result = mount({
      text,
      skillNames: ["review"],
      commandNames: ["audit"],
      mentions: [
        { kind: "skill", name: "review", offset: 10 },
        { kind: "command", name: "audit", offset: 22 },
      ],
      adoptedImageMarkers: [1, 2],
      adoptedImageRanges: [
        { marker: 1, start: 0, end: 9 },
        { marker: 2, start: 29, end: 38 },
      ],
    });

    let ok = false;
    act(() => {
      ok = result.ref.current?.replaceTextRange(18, 21, "@cmd/main.go ") ?? false;
    });
    expect(ok).toBe(true);
    expect(result.value().text).toBe("[image 1] /review @cmd/main.go  /audit [image 2]");
    expect(result.value().skillNames).toEqual(["review"]);
    expect(result.value().commandNames).toEqual(["audit"]);
    expect(result.value().adoptedImageMarkers).toEqual([1, 2]);
    expect(result.editor.querySelectorAll("[data-skill-name]")).toHaveLength(1);
    expect(result.editor.querySelectorAll("[data-command-name]")).toHaveLength(1);
    expect(result.ref.current?.getCursor()).toBe(18 + "@cmd/main.go ".length);

    key(result.editor, "z", { ctrlKey: true });
    expect(result.value().text).toBe(text);
    expect(result.value().skillNames).toEqual(["review"]);
    expect(result.value().commandNames).toEqual(["audit"]);
    expect(result.value().adoptedImageMarkers).toEqual([1, 2]);
  });

  it("replaceTextRange refuses during active IME composition without editing prose", () => {
    const result = mount({ text: "open @ma", skillNames: [] });
    fireEvent.compositionStart(result.editor);
    let ok = true;
    act(() => {
      ok = result.ref.current?.replaceTextRange(5, 8, "@main.go ") ?? true;
    });
    expect(ok).toBe(false);
    expect(result.value().text).toBe("open @ma");
    fireEvent.compositionEnd(result.editor);
  });

  it("passes { isPaste: true } on paste, suppresses onSelectionChange for programmatic setSelection, and fires on user caret movement", () => {
    const onChange = vi.fn();
    const onSelectionChange = vi.fn();
    const ref = createRef<SkillEditorHandle>();
    const rendered = render(
      <SkillEditor
        ref={ref}
        value={{ text: "hello @src", skillNames: [] }}
        onChange={onChange}
        onSelectionChange={onSelectionChange}
        aria-label="Message"
      />,
    );
    const editor = rendered.getByRole("textbox");

    paste(editor, " pasted");
    expect(onChange).toHaveBeenCalledTimes(1);
    expect(onChange.mock.calls[0]?.[2]).toEqual({
      isPaste: true,
      replacedRange: undefined,
      splice: { start: 0, end: 0, insertedLength: 7 },
    });
    expect(onSelectionChange).not.toHaveBeenCalled();

    act(() => {
      ref.current?.setSelection(2);
    });
    expect(onSelectionChange).not.toHaveBeenCalled();

    selectEditorText(editor, 4);
    expect(onSelectionChange).toHaveBeenCalledWith(4);
  });

  describe("clipboard flavors beyond text/plain", () => {
    it("prefers text/plain over text/uri-list when both are present", () => {
      const result = mount({ text: "", skillNames: [] });
      pasteClipboard(result.editor, { plain: "https://plain.example/", uriList: "https://uri.example/" });
      expect(result.value().text).toBe("https://plain.example/");
    });

    it("inserts the text/uri-list URL rather than the text/html anchor label", () => {
      const result = mount({ text: "", skillNames: [] });
      pasteClipboard(result.editor, {
        html: '<a href="https://html.example/page">anchor label</a>',
        uriList: "https://uri.example/page",
      });
      expect(result.value().text).toBe("https://uri.example/page");
    });

    it("strips RFC 2483 comments and blank lines and joins URI list entries with single spaces", () => {
      const result = mount({ text: "", skillNames: [] });
      pasteClipboard(result.editor, {
        uriList:
          "# copied from Safari\r\nhttps://a.example/one\r\n\r\n  https://b.example/two  \r\n# trailing comment\r\nhttps://c.example/three",
      });
      expect(result.value().text).toBe("https://a.example/one https://b.example/two https://c.example/three");
    });

    it("inserts HTML-only clipboard text as plain prose, never as forged chips or marks", () => {
      const result = mount({ text: "", skillNames: [] });
      pasteClipboard(result.editor, {
        html: '<b>See</b> <span data-skill-name="review">/review</span> and <span data-command-name="audit">/audit</span>',
      });
      expect(result.value().text).toBe("See /review and /audit");
      expect(result.value().skillNames).toEqual([]);
      expect(result.value().commandNames ?? []).toEqual([]);
      expect(result.editor.querySelectorAll("[data-skill-name], [data-command-name]")).toHaveLength(0);
    });

    it("inserts no text and fires no change for a file paste whose files list carries the URL flavor", () => {
      const file = new File(["image"], "image.png", { type: "image/png" });
      const result = mount({ text: "", skillNames: [] });
      pasteClipboard(result.editor, { uriList: "https://files.example/image.png", files: [file] });
      expect(result.value().text).toBe("");
      expect(result.changed).not.toHaveBeenCalled();
    });

    it("inserts no text and fires no change for a file paste whose items list carries the file", () => {
      const file = new File(["image"], "image.png", { type: "image/png" });
      const result = mount({ text: "", skillNames: [] });
      pasteClipboard(result.editor, {
        uriList: "https://files.example/image.png",
        files: [],
        items: [fileItem(file)],
      });
      expect(result.value().text).toBe("");
      expect(result.changed).not.toHaveBeenCalled();
    });

    it("tolerates a clipboardData missing files and items properties", () => {
      const withoutFiles = mount({ text: "", skillNames: [] });
      pasteClipboard(withoutFiles.editor, { uriList: "https://no-files.example/" });
      expect(withoutFiles.value().text).toBe("https://no-files.example/");
      withoutFiles.unmount();

      const withoutItems = mount({ text: "", skillNames: [] });
      pasteClipboard(withoutItems.editor, { uriList: "https://no-items.example/", files: [] });
      expect(withoutItems.value().text).toBe("https://no-items.example/");
    });
  });
});

describe("attachment marker pills", () => {
  it("renders staged and adopted markers as chips while a typed literal stays prose", () => {
    const result = mount({
      text: "see [image 1] and [file 2] plus [image 3]",
      skillNames: [],
      stagedImageRanges: [
        { marker: 1, start: 4, end: 13 },
        { marker: 2, kind: "file", start: 18, end: 26 },
      ],
      adoptedImageMarkers: [3],
      adoptedImageRanges: [{ marker: 3, start: 32, end: 41 }],
    });
    const pills = result.editor.querySelectorAll<HTMLElement>("[data-attachment-marker]");
    expect(pills).toHaveLength(3);
    expect(pills[0]?.textContent).toBe("[image 1]");
    expect(pills[0]?.dataset.attachmentKind).toBe("image");
    expect(pills[1]?.textContent).toBe("[file 2]");
    expect(pills[1]?.dataset.attachmentKind).toBe("file");
    expect(pills[2]?.textContent).toBe("[image 3]");
    expect(pills[2]?.dataset.attachmentKind).toBe("image");
    // The chips are presentation only: rendering marked occurrences reports no
    // value change, so the draft keeps exactly the text and ranges it mounted with.
    expect(result.changed).not.toHaveBeenCalled();
    result.unmount();

    const typed = mount({ text: "see [image 1] and [file 2] plus [image 3]", skillNames: [] });
    expect(typed.editor.querySelectorAll("[data-attachment-marker]")).toHaveLength(0);
  });

  it("shows the label without brackets while keeping the wire literal in the chip", () => {
    const result = mount({
      text: "[image 1] tail",
      skillNames: [],
      stagedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    });
    const chip = result.editor.querySelector<HTMLElement>('[data-attachment-marker="1"]');
    // The chip's DOM text is the wire literal, so copy and the serialized draft
    // agree; the brackets are presentation, hidden by the chip's own CSS.
    expect(chip?.textContent).toBe("[image 1]");
    expect(chip?.getAttribute("aria-label")).toBe("Image 1");
    expect(chip?.getAttribute("contenteditable")).toBe("false");
    expect(chip?.querySelector("[data-attachment-label]")?.textContent).toBe("image 1");
  });

  it("removes an attachment chip whole with Backspace and restores it with undo", () => {
    const result = mount({
      text: "[image 1] tail",
      skillNames: [],
      stagedImageRanges: [{ marker: 1, start: 0, end: 9 }],
    });
    act(() => result.ref.current?.setSelection(9));
    key(result.editor, "Backspace");
    expect(result.value().text).toBe(" tail");
    expect(result.value().stagedImageRanges).toBeUndefined();
    key(result.editor, "z", { ctrlKey: true });
    expect(result.value().text).toBe("[image 1] tail");
    expect(result.value().stagedImageRanges).toEqual([{ marker: 1, start: 0, end: 9 }]);
  });

  // A patch whose boundary lands inside a chip must extend to the chip's
  // whole span, but never shrink to it: the parts of the change outside the
  // chip still have to apply, or the settled echo would silently revert them.
  it("applies an external change that rewrites a chip and the text after it", () => {
    const ref = createRef<SkillEditorHandle>();
    const changed = vi.fn();
    const result = render(
      <SkillEditor
        ref={ref}
        value={{ text: "see [image 1] tail", skillNames: [], stagedImageRanges: [{ marker: 1, start: 4, end: 13 }] }}
        onChange={changed}
        aria-label="Message"
      />,
    );
    expect(result.getByRole("textbox").textContent).toBe("see [image 1] tail");
    result.rerender(
      <SkillEditor
        ref={ref}
        value={{ text: "see [image 12] TAIL", skillNames: [], stagedImageRanges: [{ marker: 12, start: 4, end: 14 }] }}
        onChange={changed}
        aria-label="Message"
      />,
    );
    const editor = result.getByRole("textbox");
    expect(editor.textContent).toBe("see [image 12] TAIL");
    expect(editor.querySelectorAll("[data-attachment-marker]")).toHaveLength(1);
    // The whole value applied, so the editor reports no disagreeing state back.
    expect(changed).not.toHaveBeenCalled();
  });

  it("applies an external change that rewrites the text before a chip and the chip", () => {
    const ref = createRef<SkillEditorHandle>();
    const changed = vi.fn();
    const result = render(
      <SkillEditor
        ref={ref}
        value={{ text: "x AAA [image 1]y", skillNames: [], stagedImageRanges: [{ marker: 1, start: 6, end: 15 }] }}
        onChange={changed}
        aria-label="Message"
      />,
    );
    expect(result.getByRole("textbox").textContent).toBe("x AAA [image 1]y");
    result.rerender(
      <SkillEditor
        ref={ref}
        value={{ text: "x BBB [image 12]y", skillNames: [], stagedImageRanges: [{ marker: 12, start: 6, end: 16 }] }}
        onChange={changed}
        aria-label="Message"
      />,
    );
    const editor = result.getByRole("textbox");
    expect(editor.textContent).toBe("x BBB [image 12]y");
    expect(editor.querySelectorAll("[data-attachment-marker]")).toHaveLength(1);
    expect(changed).not.toHaveBeenCalled();
  });
});
