import { expect, test } from "vitest";
import { appendPopout } from "../../../widgets/internal/popoutTestUtils";
import { clampToBounds, messageContentElement, messageContentRanges } from "./selectionQuoteLogic";

// --- messageContentElement ------------------------------------------------

function el(tag: string, attrs: Record<string, string> = {}): HTMLElement {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) node.setAttribute(key, value);
  return node;
}

test("messageContentElement: finds the nearest ancestor marked data-view-anchor-message=true", () => {
  const container = el("div");
  const message = el("div", { "data-view-anchor-message": "true" });
  const paragraph = el("p");
  const text = document.createTextNode("hello");
  paragraph.appendChild(text);
  message.appendChild(paragraph);
  container.appendChild(message);

  expect(messageContentElement(text, container)).toBe(message);
});

test("messageContentElement: returns null when no ancestor up to the container is marked", () => {
  const container = el("div");
  const chrome = el("div", { "data-view-anchor-message": "false" });
  const text = document.createTextNode("chrome text");
  chrome.appendChild(text);
  container.appendChild(chrome);

  expect(messageContentElement(text, container)).toBeNull();
});

test("messageContentElement: returns null for a node outside the container entirely", () => {
  const container = el("div");
  const outside = el("div", { "data-view-anchor-message": "true" });
  const text = document.createTextNode("outside text");
  outside.appendChild(text);
  // outside is never appended to container

  expect(messageContentElement(text, container)).toBeNull();
});

test("messageContentElement: returns null for a null node", () => {
  const container = el("div");
  expect(messageContentElement(null, container)).toBeNull();
});

test("messageContentElement: the container itself never counts, even if marked", () => {
  const container = el("div", { "data-view-anchor-message": "true" });
  expect(messageContentElement(container, container)).toBeNull();
});

test("messageContentRanges: clips a cross-message range to each message wrapper", () => {
  const container = el("div");
  const firstMessage = el("div", { "data-view-anchor-message": "true" });
  const firstParagraph = el("p");
  const firstText = document.createTextNode("first");
  firstParagraph.appendChild(firstText);
  firstMessage.appendChild(firstParagraph);
  const chrome = el("div", { "data-view-anchor-message": "false" });
  chrome.textContent = "CHROME";
  const secondMessage = el("div", { "data-view-anchor-message": "true" });
  const secondParagraph = el("p");
  const secondText = document.createTextNode("second");
  secondParagraph.appendChild(secondText);
  secondMessage.appendChild(secondParagraph);
  container.append(firstMessage, chrome, secondMessage);
  document.body.appendChild(container);
  try {
    const range = document.createRange();
    range.setStart(firstText, 0);
    range.setEnd(secondText, 6);
    const ranges = messageContentRanges(range, container);
    expect(ranges.map((fragment) => fragment.range.toString())).toEqual(["first", "second"]);
    expect(ranges.map((fragment) => fragment.messageRoot)).toEqual([firstMessage, secondMessage]);
  } finally {
    container.remove();
  }
});

test("messageContentRanges: returns the containing message root for a single-row range", () => {
  const container = el("div");
  const message = el("div", { "data-view-anchor-message": "true" });
  const paragraph = el("p");
  const text = document.createTextNode("hello");
  paragraph.appendChild(text);
  message.appendChild(paragraph);
  container.appendChild(message);
  document.body.appendChild(container);
  try {
    const range = document.createRange();
    range.setStart(text, 0);
    range.setEnd(text, 5);
    expect(messageContentRanges(range, container)).toEqual([{ range, messageRoot: message }]);
  } finally {
    container.remove();
  }
});

test("messageContentElement: finds wrappers whose document comes from a popout realm", () => {
  const { frame, doc } = appendPopout();
  try {
    const container = doc.createElement("div");
    const message = doc.createElement("div");
    message.setAttribute("data-view-anchor-message", "true");
    const text = doc.createTextNode("popout");
    message.appendChild(text);
    container.appendChild(message);
    doc.body.appendChild(container);
    expect(messageContentElement(text, container)).toBe(message);
  } finally {
    frame.remove();
  }
});

// --- clampToBounds ---------------------------------------------------------

test("clampToBounds: leaves a position untouched when fully inside the bounds", () => {
  expect(clampToBounds({ x: 50, y: 50 }, { width: 100, height: 30 }, { width: 400, height: 300 })).toEqual({
    x: 50,
    y: 50,
  });
});

test("clampToBounds: pulls a negative position back to the padding floor", () => {
  expect(clampToBounds({ x: -20, y: -20 }, { width: 100, height: 30 }, { width: 400, height: 300 })).toEqual({
    x: 8,
    y: 8,
  });
});

test("clampToBounds: pulls an over-the-edge position back so the element's far edge stays inside bounds", () => {
  // width=100, bounds.width=400, padding=8 -> max x = 400 - 100 - 8 = 292
  expect(clampToBounds({ x: 500, y: 500 }, { width: 100, height: 30 }, { width: 400, height: 300 })).toEqual({
    x: 292,
    y: 262,
  });
});

test("clampToBounds: accepts a custom padding", () => {
  expect(clampToBounds({ x: -100, y: -100 }, { width: 100, height: 30 }, { width: 400, height: 300 }, 0)).toEqual({
    x: 0,
    y: 0,
  });
});

test("clampToBounds: when the element is larger than the bounds, still returns the padding floor rather than a negative", () => {
  expect(clampToBounds({ x: 10, y: 10 }, { width: 500, height: 500 }, { width: 400, height: 300 })).toEqual({
    x: 8,
    y: 8,
  });
});
