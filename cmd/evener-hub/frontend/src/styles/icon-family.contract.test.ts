// @vitest-environment node
import { readdirSync, readFileSync } from "node:fs";
import { dirname, join, relative } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, test } from "vitest";

// One icon family, one weight.
//
// Every icon in the hub web UI draws from the icon family (see
// widgets/internal/iconStroke.ts): a 24-unit grid whose stroke is stated in
// RENDERED pixels and exempt from the box's own scaling, so a 12px glyph and a
// 24px glyph paint the same line. The defect this contract prevents is the one
// that made the app read as seven icon sets - a glyph drawn locally at 1.2,
// another at 1.75, a third at 2.5, each plausible alone, none matching.
//
// The rule is about how a glyph is DECLARED, so this reads source text rather
// than a rendered svg: it must hold for glyphs no test happens to render.
const SRC_ROOT = dirname(dirname(fileURLToPath(import.meta.url))); // src/styles/.. = src

function walkFiles(dir: string, isMatch: (name: string) => boolean, found: string[] = []): string[] {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) walkFiles(full, isMatch, found);
    else if (entry.isFile() && isMatch(entry.name)) found.push(full);
  }
  return found;
}

const SOURCE_PATHS = walkFiles(
  SRC_ROOT,
  (name) => (name.endsWith(".ts") || name.endsWith(".tsx")) && !name.includes(".test."),
);

// Marks whose stroke weight is part of their own drawing, not a glyph from the
// family: the app mark's SVG data URI, the meter's ring, and the dev gallery's
// stand-in picture and demo clip.
const NOT_ICONS = new Set([
  "notifications/favicon.ts",
  "widgets/meter/index.tsx",
  "dev/gallery-sections/zoomablemedia.tsx",
  "dev/gallery-sections/promptcard.tsx",
]);

const ICON_STROKE_SPELLINGS = new Set(["{ICON_STROKE}", "ICON_STROKE"]);

// Both a JSX attribute (`strokeWidth={...}`) and a props object
// (`strokeWidth: ...`), plus the SVG attribute spelling a data-URI mark
// carries (`stroke-width='4'`), declare a weight.
const STROKE_WIDTH_DECLARATION = /(?:strokeWidth|stroke-width)\s*[:=]\s*(\{[^}]*\}|"[^"]*"|'[^']*'|[^\s,/>]+)/g;

function strokeWidthDeclarations(source: string): string[] {
  return [...source.matchAll(STROKE_WIDTH_DECLARATION)].flatMap((match) => {
    const declaration = match[1];
    return declaration === undefined ? [] : [declaration];
  });
}

test("every rendered icon declares the family's one stroke weight", () => {
  const offenders: string[] = [];
  for (const absPath of SOURCE_PATHS) {
    const rel = relative(SRC_ROOT, absPath);
    if (NOT_ICONS.has(rel)) continue;
    for (const declaration of strokeWidthDeclarations(readFileSync(absPath, "utf8"))) {
      if (!ICON_STROKE_SPELLINGS.has(declaration)) offenders.push(`${rel}: strokeWidth=${declaration}`);
    }
  }
  expect(offenders).toEqual([]);
});

// A glyph from the family also carries the family's exemption, or it thins as
// the box shrinks.
test("every file that draws a family glyph opts into the non-scaling stroke", () => {
  const offenders: string[] = [];
  for (const absPath of SOURCE_PATHS) {
    const source = readFileSync(absPath, "utf8");
    if (!source.includes('from "lucide-react"')) continue;
    if (!source.includes("ICON_STROKE")) offenders.push(`${relative(SRC_ROOT, absPath)}: no ICON_STROKE`);
    if (!source.includes("nonScalingStroke")) offenders.push(`${relative(SRC_ROOT, absPath)}: no nonScalingStroke`);
  }
  expect(offenders).toEqual([]);
});

// The exemption list can only cover files that still declare a weight, so a
// later change cannot leave a stale entry hiding the next local glyph.
test("the not-an-icon allowlist still names files that declare a stroke weight", () => {
  const byRel = new Map(SOURCE_PATHS.map((absPath) => [relative(SRC_ROOT, absPath), absPath]));
  for (const rel of NOT_ICONS) {
    const absPath = byRel.get(rel);
    expect(absPath, `${rel} is allowlisted but does not exist`).toBeTruthy();
    expect(strokeWidthDeclarations(readFileSync(absPath as string, "utf8")).length, rel).toBeGreaterThan(0);
  }
});
