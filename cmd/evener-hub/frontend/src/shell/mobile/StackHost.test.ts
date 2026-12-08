// @vitest-environment node
// The pane slot holds the focused pane at the body's ground level plus the
// pane that slid under it during a push. The focused pane is opaque and
// covers the leaving one, so the slot clips its overflow: a leaving pane
// must never extend the dock panel's scroll range past the visible pane,
// or the user can scroll into its empty space. Read off disk like
// token-contract.test.ts: jsdom evaluates no cascade.
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, test } from "vitest";

const css = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "StackHost.module.css"), "utf8").replace(
  /\/\*[\s\S]*?\*\//g,
  "",
);

test("the pane slot clips the pane stacked under the focused one", () => {
  const match = /(?:^|\n)\.paneSlot\s*\{([^}]*)\}/.exec(css);
  if (match === null) throw new Error("no .paneSlot rule");
  expect(match[1]).toContain("overflow: hidden");
});
