import { describe, expect, test } from "vitest";
import assert from "./assert.mjs";

function stackedCells(count, paneWidth, longWidth, shortHeight = 18.2) {
  return Array.from({ length: count }, (_, i) => ({
    top: i * 32,
    bottom: (i + 1) * 32 - 2,
    width: i === 0 ? paneWidth - 2 : paneWidth - 26,
    right: paneWidth - 1,
    valueWidth: i === 0 ? longWidth : 96,
    valueHeight: i === 0 ? 36.4 : shortHeight,
    valueRight: paneWidth - 13,
    valueLeft: 13,
    lineHeight: 18.2,
    textLength: i === 0 ? 60 : 12,
  }));
}

function tabularTable(colWidths, paneWidth, ch = 9.5) {
  return {
    ch,
    wrapWidth: paneWidth,
    tableWidth: paneWidth,
    theadWidth: paneWidth,
    colWidths,
    rowCells: colWidths.map((w, i) => ({
      top: 30,
      bottom: 54,
      width: w,
      right: (i + 1) * w,
      valueWidth: w - 16,
      valueHeight: 20,
      valueRight: (i + 1) * w - 8,
      valueLeft: i * w + 8,
      lineHeight: 20,
      textLength: i === 0 ? 60 : 12,
    })),
    paneRight: paneWidth,
  };
}

function reflowedTable(count, paneWidth, longWidth, shortHeight = 18.2, ch = 8.5) {
  return {
    ch,
    wrapWidth: paneWidth,
    tableWidth: paneWidth,
    theadWidth: 1,
    colWidths: Array.from({ length: count }, () => 1),
    rowCells: stackedCells(count, paneWidth, longWidth, shortHeight),
    paneRight: paneWidth,
  };
}

function tokenCell({
  nowrapWidth = 40,
  cellWidth = 120,
  lines = 1,
  right = cellWidth + 8,
  longestRunWidth = nowrapWidth,
}) {
  return {
    token: {
      lines,
      maxRight: right,
      width: nowrapWidth,
      nowrapWidth,
      longestRunWidth,
      cellWidth,
      cellContentWidth: cellWidth - 16,
      cellRight: cellWidth + 8,
    },
    prose: null,
  };
}

function proseCell(width, right = 380) {
  return { token: null, prose: { maxRight: right, width, right } };
}

function tokenTable(cells, paneWidth = 390, scrollWidth = paneWidth) {
  return {
    ch: 9,
    wrapClientWidth: paneWidth,
    wrapScrollWidth: scrollWidth,
    wrapRight: paneWidth,
    tableWidth: paneWidth,
    tableRight: paneWidth,
    colWidths: [],
    cells,
  };
}

const longCells = [
  tokenCell({ nowrapWidth: 700, cellWidth: 250, lines: 4, right: 258 }),
  tokenCell({ nowrapWidth: 25, cellWidth: 40, lines: 1, right: 48 }),
  proseCell(189),
];

const shortCodeCells = [
  tokenCell({ nowrapWidth: 17, cellWidth: 110, right: 118 }),
  tokenCell({ nowrapWidth: 17, cellWidth: 151, right: 159 }),
  tokenCell({ nowrapWidth: 25, cellWidth: 128, right: 136 }),
];

const green390 = {
  width: 390,
  paneWidth: 390,
  plain: reflowedTable(5, 390, 360),
  wide: reflowedTable(8, 390, 360),
  entity: tabularTable([195, 195], 390),
  long: tokenTable(longCells),
  short: tokenTable(shortCodeCells),
  revision: tokenTable([tokenCell({ nowrapWidth: 47, cellWidth: 60, right: 68 })]),
  label: tokenTable([tokenCell({ nowrapWidth: 240, longestRunWidth: 100, cellWidth: 140, lines: 2, right: 148 })]),
  chipWidth: 185,
  chipRight: 193,
  chipCellRight: 195,
};

const green700 = {
  width: 700,
  paneWidth: 700,
  plain: tabularTable([140, 140, 140, 140, 140], 700),
  wide: tabularTable([87.5, 87.5, 87.5, 87.5, 87.5, 87.5, 87.5, 87.5], 700),
  entity: tabularTable([350, 350], 700),
  long: tokenTable(longCells, 700),
  short: tokenTable(shortCodeCells, 700),
  revision: tokenTable([tokenCell({ nowrapWidth: 47, cellWidth: 60, right: 68 })], 700),
  label: tokenTable([tokenCell({ nowrapWidth: 240, longestRunWidth: 100, cellWidth: 140, lines: 2, right: 148 })], 700),
  chipWidth: 276,
  chipRight: 348,
  chipCellRight: 350,
};

describe("markdown-table-column-floor assert", () => {
  test("passes valid list-style reflow on narrow panes and tabular layout on wide panes", () => {
    expect(assert([green390, green700]).pass).toBe(true);
  });

  test("fails when a narrow 8-column table stays tabular instead of stacking cells", () => {
    const crushed = {
      ...green390,
      wide: tabularTable([48.75, 48.75, 48.75, 48.75, 48.75, 48.75, 48.75, 48.75], 390),
    };
    expect(assert([crushed]).pass).toBe(false);
  });

  test("fails when a reflowed long value collapses below the 18ch readable floor", () => {
    const narrowValue = { ...green390, wide: reflowedTable(8, 390, 80) };
    expect(assert([narrowValue]).pass).toBe(false);
  });

  test("fails when a reflowed short metric value wraps onto multiple lines", () => {
    const wrappedMetric = { ...green390, wide: reflowedTable(8, 390, 360, 54) };
    expect(assert([wrappedMetric]).pass).toBe(false);
  });

  test("fails when a wide-pane tabular column collapses below 5ch", () => {
    const starved = { ...green700, plain: tabularTable([30, 120, 30, 120, 400], 700) };
    expect(assert([starved]).pass).toBe(false);
  });

  test("fails hidden zero-width measurements instead of passing vacuously", () => {
    const hidden = { ...green700, plain: tabularTable([0, 0, 0, 0, 0], 700, 0) };
    expect(assert([hidden]).pass).toBe(false);
  });

  test("fails when an entity chip escapes its cell", () => {
    const escaped = { ...green390, chipRight: 260, chipCellRight: 195 };
    expect(assert([escaped]).pass).toBe(false);
  });

  test("fails when a long token widens its table into a sideways-scrolling wrapper", () => {
    const overflowing = { ...green390, long: tokenTable(longCells, 390, 747) };
    expect(assert([overflowing]).pass).toBe(false);
  });

  test("fails when a long token stays on one line past its cell width", () => {
    const unwrapped = {
      ...green390,
      long: tokenTable([tokenCell({ nowrapWidth: 700, cellWidth: 250, lines: 1 }), proseCell(100)], 390, 747),
    };
    expect(assert([unwrapped]).pass).toBe(false);
  });

  test("fails when a short token beside a long one splits although it fits", () => {
    const split = {
      ...green390,
      long: tokenTable([
        tokenCell({ nowrapWidth: 700, cellWidth: 250, lines: 4, right: 258 }),
        tokenCell({ nowrapWidth: 25, cellWidth: 40, lines: 2, right: 48 }),
        proseCell(100),
      ]),
    };
    expect(assert([split]).pass).toBe(false);
  });

  test("fails when a short-code column is narrower than its token", () => {
    const squeezed = {
      ...green390,
      short: tokenTable([
        tokenCell({ nowrapWidth: 17, cellWidth: 110, lines: 1, right: 118 }),
        tokenCell({ nowrapWidth: 25, cellWidth: 12, lines: 3, right: 20 }),
      ]),
    };
    expect(assert([squeezed]).pass).toBe(false);
  });

  test("fails when a prose column beside a long token is starved to one word", () => {
    const starved = {
      ...green390,
      long: tokenTable([tokenCell({ nowrapWidth: 700, cellWidth: 300, lines: 4, right: 308 }), proseCell(45)]),
    };
    expect(assert([starved]).pass).toBe(false);
  });

  test("fails when a multiword label column is narrower than its longest word", () => {
    const splitWords = {
      ...green390,
      label: tokenTable([tokenCell({ nowrapWidth: 240, longestRunWidth: 100, cellWidth: 60, lines: 3, right: 68 })]),
    };
    expect(assert([splitWords]).pass).toBe(false);
  });
});
