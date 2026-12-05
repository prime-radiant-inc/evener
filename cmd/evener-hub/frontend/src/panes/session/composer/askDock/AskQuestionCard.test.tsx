import type { AskQuestionRef } from "@evener/appwire-client";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { expect, test, vi } from "vitest";
import { readModuleCss } from "../../../../styles/cssBlock";
import { AskQuestionCard } from "./AskQuestionCard";
import type { AskAnswerState } from "./askDockStore";

// A stylesheet assertion must never match its own commentary (testing.md:
// "A stylesheet assertion that matches its own comment") - strip comments
// before any toContain/match against the CSS text.
function cardCss(): string {
  return readModuleCss(import.meta.url, "askquestioncard.module.css");
}

function optionCss(): string {
  return readModuleCss(import.meta.url, "../../askoptioncopy.module.css");
}

function question(overrides: Partial<AskQuestionRef> = {}): AskQuestionRef {
  return {
    key: "call_1:0",
    callId: "call_1",
    header: "Deploy?",
    question: "Should I deploy this to production now?",
    options: [
      { label: "Yes", description: "Ship it", recommended: true },
      { label: "No", description: "Wait" },
    ],
    multiSelect: false,
    ...overrides,
  };
}

function recommendedMarkers(): Element[] {
  return [...document.querySelectorAll('[data-slot="recommended"]')];
}

const UNTOUCHED: AskAnswerState = { resolution: null, note: "" };

// Controlled harness: AskQuestionCard is a pure controlled component (no
// state of its own besides focus-management refs), so tests drive it the
// way a real parent (AskDock) would - own the answer state, re-render on
// every callback.
function Harness({ q, initial = UNTOUCHED }: { q: AskQuestionRef; initial?: AskAnswerState }) {
  const [answer, setAnswer] = useState<AskAnswerState>(initial);
  return (
    <AskQuestionCard
      disabled={false}
      question={q}
      answer={answer}
      onResolutionChange={(resolution) => setAnswer((prev) => ({ ...prev, resolution }))}
      onNoteChange={(note) => setAnswer((prev) => ({ ...prev, note }))}
    />
  );
}

test("renders the question header and text", () => {
  render(<Harness q={question()} />);
  expect(screen.getByText("Deploy?")).toBeTruthy();
  expect(screen.getByText("Should I deploy this to production now?")).toBeTruthy();
});

// The question body is model-authored markdown, so it renders through the
// shared Markdown widget rather than as literal source. The option rows
// stay plain text: option labels are answer values the reply echoes back
// verbatim.
test("renders the question text as markdown", () => {
  render(<Harness q={question({ question: "Deploy `agent/deploy.go:81` now?" })} />);
  const code = screen.getByText("agent/deploy.go:81");
  expect(code.tagName).toBe("CODE");
});

// The question text base is semibold (the neutral-frame question display),
// so the Markdown widget's own semibold strong would render bold spans
// indistinguishable from that base. The card opts the question's strong
// spans into the bold weight through the widget's documented host seam;
// jsdom computes no cascade, so the stylesheet pin carries the contract.
test("bold emphasis in the question out-weighs the semibold base", () => {
  render(<Harness q={question({ question: "Deploy to **staging** first?" })} />);
  expect(screen.getByText("staging").tagName).toBe("STRONG");

  const css = cardCss();
  const rule = css.match(/\.questionText\s*\{([^}]*)\}/);
  expect(rule, "askquestioncard.module.css must declare a .questionText rule").not.toBeNull();
  expect(rule![1]).toContain("--markdown-strong-weight: var(--font-weight-bold)");
});

// The why line is model-authored prose too (the question's one-line
// context), so it takes the same markdown pipeline as the question body.
test("renders the why line as markdown", () => {
  render(<Harness q={question({ why: "Changes `agent/deploy.go:81` behavior" })} />);
  expect(screen.getByText("agent/deploy.go:81").tagName).toBe("CODE");
});

test("renders each option's label and detail, tagging only the recommended one", () => {
  render(<Harness q={question()} />);
  expect(screen.getByText("Yes")).toBeTruthy();
  expect(screen.getByText("Ship it")).toBeTruthy();
  expect(screen.getByText("No")).toBeTruthy();
  const markers = recommendedMarkers();
  expect(markers).toHaveLength(1);
  expect(markers[0]?.closest("label")).toBe(screen.getByRole("radio", { name: "Yes" }).closest("label"));
});

// The option's identity and its explanation form separate lines in one copy
// stack. Long labels still wrap in full; layoutguard owns the real geometry.
test("option labels and details form separate lines in a wrapping copy stack", () => {
  const label = `${"A valid option label that remains available to the user ".repeat(19)}A valid option label that remains available to the user`;
  const detail = "The detail remains separate from the label.";
  render(<Harness q={question({ options: [{ label, description: detail }] })} />);

  const labelEl = screen.getByText(label);
  const detailEl = screen.getByText(detail);
  const labelLine = labelEl.parentElement;
  const copy = labelLine?.parentElement;
  expect(copy?.contains(labelLine)).toBe(true);
  expect(detailEl.parentElement).toBe(copy);

  const css = optionCss();
  const rule = css.match(/\.optionName\s*\{([^}]*)\}/);
  expect(rule, "askquestioncard.module.css must declare an .optionName rule").not.toBeNull();
  expect(rule![1]).toMatch(/font-weight:\s*var\(--font-weight-semibold\)/);
});

// Recommended gets its own visual treatment (ask-dialog UX rework): an
// accent-colored suffix directly after the bold label, replacing the old
// far-right uppercase tag.
test("the recommended option carries an accent suffix right after its bold label", () => {
  render(<Harness q={question()} />);

  const yesLabel = screen.getByText("Yes");
  const [marker] = recommendedMarkers();
  // Same option row, immediately after the label.
  expect(marker?.parentElement).toBe(yesLabel.parentElement);
  expect(yesLabel.nextElementSibling).toBe(marker);

  const css = optionCss();
  const rule = css.match(/\.optionRecommended\s*\{([^}]*)\}/);
  expect(rule, "askquestioncard.module.css must declare an .optionRecommended rule").not.toBeNull();
  // Canonical design-system §2: semantic text uses the AA ink companion,
  // not the bare hue. Keep the exact suffix/label pairing above unchanged.
  expect(rule?.[1]).toMatch(/color:\s*var\(--accent-ink\)/);
});

test("the free-answer field keeps the app face, an AA placeholder and the shared focus ring", () => {
  const css = cardCss();
  const field = css.match(/\.textInput\s*\{([^}]*)\}/);
  expect(field?.[1]).toMatch(/font-family:\s*var\(--font-sans\)/);
  const placeholder = css.match(/\.textInput::placeholder\s*\{([^}]*)\}/);
  expect(placeholder?.[1]).toMatch(/color:\s*var\(--ink-low\)/);
  const focus = css.match(/\.textInput:focus-visible\s*\{([^}]*)\}/);
  expect(focus?.[1]).toMatch(/outline:\s*var\(--focus-ring\)/);
});

test("the recommended option renders first regardless of input order", () => {
  const q = question({
    options: [
      { label: "No", description: "Wait" },
      { label: "Yes", description: "Ship it", recommended: true },
    ],
  });
  render(<Harness q={q} />);
  const labels = screen
    .getAllByRole("radio")
    .map((el) => el.getAttribute("aria-label") ?? el.closest("label")?.textContent);
  // Regular options render before the "Something else…" alternative either
  // way; the recommended one specifically must be first among THEM.
  expect(labels[0]).toContain("Yes");
});

test("renders the why explanation verbatim when present", () => {
  render(<Harness q={question({ why: "affects the release" })} />);
  expect(screen.getByText("affects the release")).toBeTruthy();
});

// The skip and if_unanswered-fallback pills are gone (ask-dialog UX rework):
// a recommended default is pre-selected and "Something else…" covers every
// other escape, so neither control is offered even when the question carries
// if_unanswered.
test("no skip or fallback controls are offered, even when if_unanswered is present", () => {
  render(<Harness q={question({ ifUnanswered: "assume yes" })} />);
  expect(screen.queryByRole("button", { name: /skip/i })).toBeNull();
  expect(screen.queryByRole("button", { name: /do that/i })).toBeNull();
});

// "let evener decide" is gone (ask-dialog UX rework): the recommended option
// is selected by default instead of asking the reader to defer explicitly.
test("no let-evener-decide alternative is offered", () => {
  render(<Harness q={question()} />);
  expect(screen.queryByRole("radio", { name: /let evener decide/i })).toBeNull();
  expect(screen.queryByPlaceholderText(/leaning/i)).toBeNull();
});

test("clicking a regular option (single-select) resolves to that option alone", async () => {
  const user = userEvent.setup();
  const onResolutionChange = vi.fn();
  render(
    <AskQuestionCard
      disabled={false}
      question={question()}
      answer={UNTOUCHED}
      onResolutionChange={onResolutionChange}
      onNoteChange={() => {}}
    />,
  );
  await user.click(screen.getByRole("radio", { name: /yes/i }));
  expect(onResolutionChange).toHaveBeenCalledWith({ kind: "option", labels: ["Yes"] });
});

test("a multi_select question renders checkboxes; checking two accumulates both labels", async () => {
  const user = userEvent.setup();
  const q = question({ multiSelect: true });
  render(<Harness q={q} />);
  await user.click(screen.getByRole("checkbox", { name: /yes/i }));
  await user.click(screen.getByRole("checkbox", { name: /no/i }));
  expect(screen.getByRole("checkbox", { name: /yes/i })).toHaveProperty("checked", true);
  expect(screen.getByRole("checkbox", { name: /no/i })).toHaveProperty("checked", true);
});

test("unchecking one multi_select box removes just that label", async () => {
  const user = userEvent.setup();
  const q = question({ multiSelect: true });
  render(<Harness q={q} initial={{ resolution: { kind: "option", labels: ["Yes", "No"] }, note: "" }} />);
  await user.click(screen.getByRole("checkbox", { name: /yes/i }));
  expect(screen.getByRole("checkbox", { name: /yes/i })).toHaveProperty("checked", false);
  expect(screen.getByRole("checkbox", { name: /no/i })).toHaveProperty("checked", true);
});

test("unchecking the last multi_select box clears the resolution entirely", async () => {
  const user = userEvent.setup();
  const q = question({ multiSelect: true });
  render(<Harness q={q} initial={{ resolution: { kind: "option", labels: ["Yes"] }, note: "" }} />);
  await user.click(screen.getByRole("checkbox", { name: /yes/i }));
  expect(screen.getByRole("checkbox", { name: /yes/i })).toHaveProperty("checked", false);
  expect(screen.getByRole("checkbox", { name: /no/i })).toHaveProperty("checked", false);
});

// "Something else…" reuses the per-question note field as its answer input
// (ask-dialog UX rework): one text field per question, always - selecting
// the alternative turns THAT field into the free-text answer instead of
// adding a second input.
test("activating Something else turns the note field into the answer input and focuses it", async () => {
  const user = userEvent.setup();
  render(<Harness q={question()} />);
  await user.click(screen.getByRole("radio", { name: /something else/i }));

  const input = screen.getByPlaceholderText(/type your answer/i);
  expect(document.activeElement).toBe(input);
  expect(screen.queryByPlaceholderText(/note \(optional\)/i)).toBeNull();
  // AskDock's batch-level keydown handler reads this attribute to give a
  // bare Enter the primary action - it must travel with the field's
  // answer-input mode, not stay on a note field.
  expect(input.getAttribute("data-ask-free-input")).toBe("true");
});

test("while Something else is active, the shared text field edits the free resolution, not the note", async () => {
  const user = userEvent.setup();
  const onResolutionChange = vi.fn();
  const onNoteChange = vi.fn();
  render(
    <AskQuestionCard
      disabled={false}
      question={question()}
      answer={{ resolution: { kind: "free", text: "" }, note: "" }}
      onResolutionChange={onResolutionChange}
      onNoteChange={onNoteChange}
    />,
  );
  await user.type(screen.getByPlaceholderText(/type your answer/i), "x");
  expect(onResolutionChange).toHaveBeenCalledWith({ kind: "free", text: "x" });
  expect(onNoteChange).not.toHaveBeenCalled();
});

test("typing in the free-text field composes a free resolution", async () => {
  const user = userEvent.setup();
  render(<Harness q={question()} initial={{ resolution: { kind: "free", text: "" }, note: "" }} />);
  await user.type(screen.getByPlaceholderText(/type your answer/i), "hi");
  expect(screen.getByPlaceholderText(/type your answer/i)).toHaveProperty("value", "hi");
});

test("clicking the already-active Something else alternative again reverts the field to a note", async () => {
  const user = userEvent.setup();
  render(<Harness q={question()} initial={{ resolution: { kind: "free", text: "hello" }, note: "" }} />);
  await user.click(screen.getByRole("radio", { name: /something else/i }));
  expect(screen.queryByPlaceholderText(/type your answer/i)).toBeNull();
  const note = screen.getByPlaceholderText(/note \(optional\)/i);
  expect(note.getAttribute("data-ask-free-input")).toBeNull();
});

test("picking a regular option after free-text was active clears the free resolution (mutual exclusion)", async () => {
  const user = userEvent.setup();
  render(<Harness q={question()} initial={{ resolution: { kind: "free", text: "x" }, note: "" }} />);
  await user.click(screen.getByRole("radio", { name: /yes/i }));
  expect(screen.queryByPlaceholderText(/type your answer/i)).toBeNull();
  expect(screen.getByRole("radio", { name: /yes/i })).toHaveProperty("checked", true);
});

test("the note field is visible with no disclosure toggle and calls onNoteChange", async () => {
  const user = userEvent.setup();
  const onNoteChange = vi.fn();
  render(
    <AskQuestionCard
      disabled={false}
      question={question()}
      answer={UNTOUCHED}
      onResolutionChange={() => {}}
      onNoteChange={onNoteChange}
    />,
  );
  const note = screen.getByPlaceholderText(/note/i);
  expect(note.getAttribute("data-ask-free-input")).toBeNull();
  await user.type(note, "x");
  expect(onNoteChange).toHaveBeenCalled();
});

test("the free-mode field's aria-labelledby resolves to its own alternative label, not a colliding regular option", async () => {
  const user = userEvent.setup();
  render(<Harness q={question()} />);
  const freeRadio = screen.getByRole("radio", { name: /something else/i });
  await user.click(freeRadio);
  const freeInput = screen.getByPlaceholderText(/type your answer/i);
  const labelledBy = freeInput.getAttribute("aria-labelledby") ?? "";
  const ids = labelledBy.split(" ").filter(Boolean);
  expect(ids.length).toBeGreaterThan(0);
  for (const id of ids) {
    expect(document.getElementById(id)).not.toBeNull();
  }
  // Resolves to the free alternative's OWN label, not "Yes"/"No".
  const labelEl = document.getElementById(ids[0] ?? "");
  expect(labelEl?.closest("label")).toBe(freeRadio.closest("label"));
});

test("options render inside a group whose role reflects single vs multi select", () => {
  const { unmount } = render(<Harness q={question()} />);
  expect(screen.getByRole("radiogroup")).toBeTruthy();
  unmount();
  render(<Harness q={question({ multiSelect: true })} />);
  expect(screen.getByRole("group")).toBeTruthy();
});

// AskDock's focus queries derive from one marker rather than a type list:
// every answer control carries data-ask-control, so the first-control and
// first-enabled-control selectors cannot drift apart.
test("marks every answer control with data-ask-control", () => {
  render(<Harness q={question({ multiSelect: true })} />);
  for (const control of screen.getAllByRole("checkbox")) {
    expect(control.hasAttribute("data-ask-control")).toBe(true);
  }
  expect(screen.getByRole("radio", { name: /something else/i }).hasAttribute("data-ask-control")).toBe(true);
  expect(screen.getByPlaceholderText(/note/i).hasAttribute("data-ask-control")).toBe(true);
});

// Touch target (UX fix, real-phone measurement): an option WITH a detail
// line stands ~46-68px tall (label + wrapped detail), but an option with no
// detail collapsed to ~21px - just the label's own line height, well under
// the platform's 44px tap floor. padding gives every option row a
// consistent comfortable size at desktop regardless of whether it has a
// detail; the (any-pointer: coarse) block (same pattern as askdock.module.css's
// own .tab rule) grows short rows the rest of the way to --tap-min on touch.
test("every option row gets comfortable padding, and reaches the tap floor on a coarse pointer", () => {
  const css = readModuleCss(import.meta.url, "askquestioncard.module.css");
  const desktopRule = css.match(/\.optionRow\s*\{([^}]*)\}/);
  expect(desktopRule, "askquestioncard.module.css must declare a base .optionRow rule").not.toBeNull();
  expect(desktopRule![1]).toMatch(/padding:/);

  const coarse = css.match(/@media \(any-pointer: coarse\) \{([\s\S]*?)\n\}/);
  expect(coarse, "askquestioncard.module.css must have a (any-pointer: coarse) media block").not.toBeNull();
  const rule = coarse![1]!.match(/\.optionRow\s*\{([^}]*)\}/);
  expect(rule, "the coarse-pointer block must override .optionRow").not.toBeNull();
  expect(rule![1]).toContain("min-height: var(--tap-min)");
});

// The dock is a virtualized transcript row (Session.tsx), so scrolling away
// unmounts this card and scrolling back REMOUNTS it. With an already-active
// free answer, a mount is not the "kind changed to free" transition the
// focus effect exists for - refocusing the answer input would steal focus
// from wherever the reader moved it (roborev PR #854).
test("mounting with an already-active free answer does not steal focus to the answer input", () => {
  render(<Harness q={question()} initial={{ resolution: { kind: "free", text: "draft" }, note: "" }} />);

  const input = screen.getByPlaceholderText(/type your answer/i);
  expect(input).toBeTruthy();
  expect(document.activeElement).not.toBe(input);
});
