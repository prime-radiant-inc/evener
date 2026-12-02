// The markdown table's layout contract across narrow and wide panes:
// - Wide tables (5+ columns) in narrow containers (<= 559px) reflow into
//   list-style record cards: thead is visually hidden, cells in each row stack
//   vertically inside the pane with zero horizontal overflow, long values wrap
//   across a wide readable line (>= 18ch), and short values (like metric cells)
//   fit cleanly on one line without mid-token splitting.
// - Tables that stay tabular (wide containers > 559px, or <= 4 columns at any
//   width) keep fixed-layout equal columns above the 5ch floor, fill the pane,
//   and keep enhanced entity chips inside their own cell.
const REFLOW_MAX_WIDTH = 559;
const MIN_COLUMN_CH = 5;
const MIN_LONG_VALUE_CH = 18;
const LONG_TEXT_CHARS = 30;
const SHORT_TEXT_CHARS = 18;
// A plain-prose column beside a wrapping token must keep a usable share of the
// pane; the ch floor alone would still pass a column squeezed to one word.
const MIN_PROSE_COLUMN_SHARE = 0.2;

// Bounds are two-sided and NaN-safe so hidden/unrendered zero-width boxes fail
// instead of passing vacuously.
function tabularFailures(label, table, paneWidth) {
  const failures = [];
  const narrowest = Math.min(...table.colWidths);
  const narrowestCh = narrowest / table.ch;
  if (!Number.isFinite(table.ch) || table.ch <= 0) {
    failures.push(`${label}: ch calibration is ${table.ch}px - table is hidden or unrendered`);
  } else if (!(narrowestCh >= MIN_COLUMN_CH)) {
    failures.push(
      `${label}: narrowest column is ${narrowest.toFixed(1)}px (${narrowestCh.toFixed(1)}ch) - below the ${MIN_COLUMN_CH}ch floor`,
    );
  }
  if (table.theadWidth <= 1) {
    failures.push(`${label}: thead is ${table.theadWidth.toFixed(1)}px wide - tabular mode must keep headers visible`);
  }
  if (table.tableWidth < paneWidth - 1) {
    failures.push(`${label}: table is ${table.tableWidth.toFixed(1)}px in a ${paneWidth.toFixed(1)}px pane`);
  }
  if (table.tableWidth > paneWidth + 1 || table.wrapWidth > paneWidth + 1) {
    failures.push(
      `${label}: table (${table.tableWidth.toFixed(1)}px) / wrapper (${table.wrapWidth.toFixed(1)}px) widens past its ${paneWidth.toFixed(1)}px pane`,
    );
  }
  if (Math.max(...table.colWidths) > table.tableWidth + 1) {
    failures.push(`${label}: a measured column is wider than its table`);
  }
  return failures;
}

function reflowFailures(label, table, paneWidth) {
  const failures = [];
  if (!Number.isFinite(table.ch) || table.ch <= 0) {
    failures.push(`${label}: ch calibration is ${table.ch}px - table is hidden or unrendered`);
    return failures;
  }
  if (table.theadWidth > 2) {
    failures.push(
      `${label}: thead is ${table.theadWidth.toFixed(1)}px wide - list-style reflow must visually hide thead`,
    );
  }
  if (table.wrapWidth > paneWidth + 1 || table.tableWidth > paneWidth + 1) {
    failures.push(
      `${label}: table (${table.tableWidth.toFixed(1)}px) / wrapper (${table.wrapWidth.toFixed(1)}px) widens past its ${paneWidth.toFixed(1)}px pane`,
    );
  }
  if (!Array.isArray(table.rowCells) || table.rowCells.length < 2) {
    failures.push(`${label}: missing row cells to verify list-style stacking`);
    return failures;
  }
  // Card outer border (2px) + body inset margins (24px = 2 * --space-3).
  const minCellWidth = paneWidth - 28;
  for (let i = 0; i < table.rowCells.length; i += 1) {
    const cell = table.rowCells[i];
    if (cell.width < minCellWidth || cell.width > paneWidth + 1) {
      failures.push(
        `${label} cell ${i}: cell is ${cell.width.toFixed(1)}px wide in a ${paneWidth.toFixed(1)}px pane - reflowed cells must span the record card`,
      );
    }
    if (!(cell.valueWidth > 0) || !Number.isFinite(cell.valueWidth)) {
      failures.push(`${label} cell ${i}: value box is zero-width or hidden`);
    }
    if (cell.valueRight > table.paneRight + 1) {
      failures.push(
        `${label} cell ${i}: value right edge ${cell.valueRight.toFixed(1)}px escapes pane right ${table.paneRight.toFixed(1)}px`,
      );
    }
    if (cell.textLength >= LONG_TEXT_CHARS) {
      const valueCh = cell.valueWidth / table.ch;
      if (!(valueCh >= MIN_LONG_VALUE_CH)) {
        failures.push(
          `${label} cell ${i}: long value is ${cell.valueWidth.toFixed(1)}px (${valueCh.toFixed(1)}ch) - below the ${MIN_LONG_VALUE_CH}ch readable floor`,
        );
      }
    } else if (cell.textLength <= SHORT_TEXT_CHARS && cell.lineHeight > 0) {
      if (cell.valueHeight > cell.lineHeight * 1.8) {
        failures.push(
          `${label} cell ${i}: short value wrapped to ${cell.valueHeight.toFixed(1)}px (line-height ${cell.lineHeight.toFixed(1)}px) - must fit on one line`,
        );
      }
    }
    if (i > 0) {
      const prev = table.rowCells[i - 1];
      if (cell.top < prev.bottom - 1) {
        failures.push(
          `${label} cell ${i}: top ${cell.top.toFixed(1)}px overlaps previous cell bottom ${prev.bottom.toFixed(1)}px - cells are not stacked in list mode`,
        );
      }
    }
  }
  return failures;
}

// Neither table may widen its .tableWrap into a sideways scroll: the wrapper's
// own scrollWidth is the geometry that scrolls, not the table's nominal width.
function tableWrapFailures(label, table) {
  const failures = [];
  if (!Number.isFinite(table.wrapClientWidth) || table.wrapClientWidth <= 0) {
    failures.push(`${label}: wrapper client width is ${table.wrapClientWidth}px - table is hidden or unrendered`);
    return failures;
  }
  if (table.wrapScrollWidth > table.wrapClientWidth + 1) {
    failures.push(
      `${label}: wrapper scrolls sideways (scrollWidth ${table.wrapScrollWidth}px vs clientWidth ${table.wrapClientWidth}px)`,
    );
  }
  if (table.tableRight > table.wrapRight + 1) {
    failures.push(
      `${label}: table right edge ${table.tableRight.toFixed(1)}px escapes wrapper right ${table.wrapRight.toFixed(1)}px`,
    );
  }
  return failures;
}

function tokenEscapeFailures(label, i, token) {
  if (token.maxRight <= token.cellRight + 1) return [];
  return [
    `${label} cell ${i}: token right edge ${token.maxRight.toFixed(1)}px escapes its ${token.cellRight.toFixed(1)}px cell`,
  ];
}

// A token wider than its cell must occupy more than one rendered line and stay
// inside the cell. A token that fits may stay on one line.
function longTokenFailures(label, table) {
  const failures = tableWrapFailures(label, table);
  table.cells.forEach((cell, i) => {
    if (cell.token) {
      const t = cell.token;
      failures.push(...tokenEscapeFailures(label, i, t));
      if (t.nowrapWidth > t.cellWidth - 1 && t.lines < 2) {
        failures.push(
          `${label} cell ${i}: token is ${t.nowrapWidth.toFixed(1)}px wide in a ${t.cellWidth.toFixed(1)}px cell but renders on ${t.lines} line - it must wrap inside the cell`,
        );
      }
      if (t.nowrapWidth <= t.cellWidth - 1 && t.lines > 1) {
        failures.push(
          `${label} cell ${i}: ${t.nowrapWidth.toFixed(1)}px token fits its ${t.cellWidth.toFixed(1)}px cell but renders on ${t.lines} lines - its column collapsed below the content width`,
        );
      }
    }
    if (cell.prose) {
      if (cell.prose.maxRight > cell.prose.right + 1) {
        failures.push(
          `${label} cell ${i}: prose right edge ${cell.prose.maxRight.toFixed(1)}px escapes its ${cell.prose.right.toFixed(1)}px cell`,
        );
      }
      const proseCh = cell.prose.width / table.ch;
      if (!(proseCh >= MIN_COLUMN_CH)) {
        failures.push(
          `${label} cell ${i}: prose column is ${cell.prose.width.toFixed(1)}px (${proseCh.toFixed(1)}ch) - below the ${MIN_COLUMN_CH}ch readable floor`,
        );
      }
      const proseShare = cell.prose.width / table.wrapClientWidth;
      if (!(proseShare >= MIN_PROSE_COLUMN_SHARE)) {
        failures.push(
          `${label} cell ${i}: prose column is ${cell.prose.width.toFixed(1)}px (${(proseShare * 100).toFixed(0)}% of the ${table.wrapClientWidth}px pane) - below the ${(MIN_PROSE_COLUMN_SHARE * 100).toFixed(0)}% share floor`,
        );
      }
    }
  });
  return failures;
}

// Short tokens must stay on one line at their own width: a column that collapsed
// to a one-character floor would split them and render them narrower than their
// content.
function shortCodeFailures(label, table) {
  const failures = tableWrapFailures(label, table);
  table.cells.forEach((cell, i) => {
    if (!cell.token) return;
    const t = cell.token;
    if (t.lines !== 1) {
      failures.push(
        `${label} cell ${i}: short token renders on ${t.lines} lines - its column collapsed below the token's content width`,
      );
    }
    failures.push(...tokenEscapeFailures(label, i, t));
    if (!(t.width >= t.nowrapWidth - 1)) {
      failures.push(
        `${label} cell ${i}: token renders ${t.width.toFixed(1)}px wide but needs ${t.nowrapWidth.toFixed(1)}px - the column is narrower than its content`,
      );
    }
  });
  return failures;
}

// A multiword label must keep a column at least as wide as its longest word, so
// wrapping happens at spaces instead of inside a word.
function wordFloorFailures(label, table) {
  const failures = tableWrapFailures(label, table);
  table.cells.forEach((cell, i) => {
    if (!cell.token) return;
    const t = cell.token;
    failures.push(...tokenEscapeFailures(label, i, t));
    if (!(t.cellContentWidth >= t.longestRunWidth - 1)) {
      failures.push(
        `${label} cell ${i}: column content is ${t.cellContentWidth.toFixed(1)}px but its longest word needs ${t.longestRunWidth.toFixed(1)}px - words split mid-word`,
      );
    }
  });
  return failures;
}

export default function assert(measurements) {
  const failures = [];
  const reasons = [];
  for (const m of measurements) {
    const label = `${m.width}px column`;
    const expectReflow = m.paneWidth <= REFLOW_MAX_WIDTH;
    const checkReflowable = expectReflow ? reflowFailures : tabularFailures;
    failures.push(
      ...checkReflowable(`${label} 5-col table`, m.plain, m.paneWidth),
      ...checkReflowable(`${label} 8-col table`, m.wide, m.paneWidth),
      ...longTokenFailures(`${label} long-token table`, m.long),
      ...shortCodeFailures(`${label} short-code table`, m.short),
      ...shortCodeFailures(`${label} revision table`, m.revision),
      ...wordFloorFailures(`${label} label table`, m.label),
    );
    // 2-column entity table always stays tabular with its chip contained.
    failures.push(...tabularFailures(`${label} entity table`, m.entity, m.paneWidth));
    if (!(m.chipWidth > 0) || !Number.isFinite(m.chipWidth)) {
      failures.push(`${label} entity chip: chip is ${m.chipWidth}px wide - the chip is not rendering`);
    } else if (m.chipRight > m.chipCellRight + 1) {
      failures.push(
        `${label} entity chip: chip's right edge is at ${m.chipRight.toFixed(1)}px, past its cell's ${m.chipCellRight.toFixed(1)}px`,
      );
    }
    const wideSummary = expectReflow
      ? `list-reflow (lead ${m.wide.rowCells[0].valueWidth.toFixed(0)}px, max short height ${Math.max(...m.wide.rowCells.slice(1).map((c) => c.valueHeight)).toFixed(0)}px)`
      : `tabular (colW ${m.wide.colWidths.map((w) => w.toFixed(0)).join("/")})`;
    const tokenLines = m.long.cells.filter((c) => c.token).map((c) => c.token.lines);
    const proseWidth = m.long.cells.find((c) => c.prose)?.prose.width ?? 0;
    const revision = m.revision.cells[0]?.token;
    const labelToken = m.label.cells[0]?.token;
    reasons.push(
      `${label}: 8-col ${wideSummary}, entity chip ${m.chipWidth.toFixed(1)}px inside ${m.chipCellRight.toFixed(1)}px cell, ` +
        `long tokens ${m.long.wrapScrollWidth}/${m.long.wrapClientWidth}px scroll/client on ${tokenLines.join("+")} lines, ` +
        `prose col ${proseWidth.toFixed(0)}px, short-code cols ${m.short.colWidths.map((w) => w.toFixed(0)).join("/")}, ` +
        `revision token ${revision.width.toFixed(0)}px/${revision.nowrapWidth.toFixed(0)}px on ${revision.lines} line, ` +
        `label col ${labelToken.cellContentWidth.toFixed(0)}px for a ${labelToken.longestRunWidth.toFixed(0)}px word`,
    );
  }
  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };
  return { pass: true, reason: reasons.join("; ") };
}
