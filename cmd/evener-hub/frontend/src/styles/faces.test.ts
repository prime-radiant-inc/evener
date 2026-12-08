// @vitest-environment node

// Principle 7 (docs/web-ui/decisions.md): mono is for machine text only.
// These rules style chrome a person reads constantly - the model chip, the
// status row's figures, rail ages, turn footers - and must stay on the sans
// face with tabular figures, never JetBrains Mono (docs/web-ui/typography-
// spacing-critique-2026-09-06.md finding 5 / R5). Read off disk like
// token-contract.test.ts: jsdom evaluates no cascade.
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, test } from "vitest";

const SRC = dirname(dirname(fileURLToPath(import.meta.url)));
const cssCache = new Map<string, string>();

function rule(path: string, selector: string): string {
  const css = cssCache.get(path) ?? readFileSync(join(SRC, path), "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
  cssCache.set(path, css);
  const escaped = selector.replace(/[.[\]]/g, (c) => `\\${c}`);
  const match = new RegExp(`(?:^|\\n)${escaped}\\s*\\{([^}]*)\\}`).exec(css);
  if (!match) throw new Error(`${path}: no rule ${selector}`);
  return match[1]!;
}

test.each([
  ["panes/session/chrome/modelswitch.module.css", ".value"],
  ["panes/session/chrome/statusrow.module.css", ".figure"],
  ["shell/rail/RailRow.module.css", ".time"],
  ["panes/session/transcript/messages/turnseparator.module.css", ".row"],
  ["widgets/timestamp/timestamp.module.css", ".time"],
  ["widgets/propertylist/propertylist.module.css", ".tabular"],
])("%s %s is sans with tabular figures", (path, selector) => {
  const body = rule(path, selector);
  expect(body).not.toMatch(/--font-mono/);
  expect(body).toMatch(/font-variant-numeric:\s*tabular-nums/);
});

test("the status row no longer offers a mono class for figures", () => {
  const css = readFileSync(join(SRC, "panes/session/chrome/statusrow.module.css"), "utf8");
  expect(css).not.toMatch(/(?:^|\n)\.mono\s*\{/);
});

test("the subagent card's folded quote is UI-sized, a step below prose reading size", () => {
  const quote = rule("panes/session/transcript/tools/subagentmodule.module.css", ".quote");
  expect(quote).toMatch(/font-size:\s*var\(--font-size-ui\)/);
  expect(quote).not.toMatch(/--font-size-prose/);
});

test("editorial prose has a distinct serif face and compact body-scaled size", () => {
  const palette = rule("styles/tokens.css", '[data-theme="dark"]');
  expect(palette).toMatch(/--font-prose:\s*"Source Serif 4 Variable", Georgia, "Times New Roman", serif;/);
  expect(palette).toMatch(/--font-mono:\s*"JetBrains Mono Variable"/);
  expect(palette).not.toMatch(/--font-size-prose:/);
  expect(rule("styles/tokens.css", "body")).toMatch(/--font-size-prose:\s*calc\(16px \* var\(--font-scale\)\);/);
});

test("reading surfaces share compact prose leading without tightening editor and UI geometry", () => {
  const palette = rule("styles/tokens.css", '[data-theme="dark"]');
  expect(rule("styles/tokens.css", "body")).toMatch(
    /--line-height-prose:\s*calc\(1\.45 \* var\(--density-scale, 1\)\);/,
  );
  expect(palette).toMatch(/--line-height-body:\s*1\.6;/);
  for (const [path, selector] of [
    ["widgets/markdown/markdown.module.css", ".root"],
    ["panes/session/transcript/streamingtext.module.css", ".root"],
    ["panes/session/transcript/messages/usermessageitem.module.css", ".text"],
    ["panes/session/composer/askDock/askquestioncard.module.css", ".questionText"],
  ] as const) {
    expect(rule(path, selector)).toMatch(/line-height:\s*var\(--line-height-prose\);/);
  }
  expect(rule("widgets/textarea/textarea.module.css", ".textarea")).toMatch(
    /line-height:\s*var\(--line-height-body\);/,
  );
});

test("Markdown reads in serif while code retains its machine face", () => {
  const prose = rule("widgets/markdown/markdown.module.css", ".root");
  // Serif is the default reading face; --markdown-font is the one host hook
  // (the delegate card's sans report bubble) that may override it.
  expect(prose).toMatch(/font-family:\s*var\(--markdown-font, var\(--font-prose\)\);/);
  expect(prose).toMatch(/font-size:\s*var\(--prose-font-size, 1em\);/);
  expect(rule("widgets/markdown/markdown.module.css", ".inlineCode")).toMatch(/font-family:\s*var\(--font-mono\);/);
  expect(rule("widgets/codeblock/codeblock.module.css", ".pre")).toMatch(/font-family:\s*var\(--font-mono\);/);
});
