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
// It reads source text rather than a rendered svg, so the rule holds for
// glyphs no test happens to render. Three ways a stray weight used to get in,
// and one per test: a declared weight other than ICON_STROKE; an icon element
// that declares no weight at all and inherits the library's default; and a
// stylesheet that paints a stroke of its own.
const SRC_ROOT = dirname(dirname(fileURLToPath(import.meta.url))); // src/styles/.. = src

function walkFiles(dir: string, isMatch: (name: string) => boolean, found: string[] = []): string[] {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) walkFiles(full, isMatch, found);
    else if (entry.isFile() && isMatch(entry.name)) found.push(full);
  }
  return found;
}

function sourcePaths(): string[] {
  return walkFiles(SRC_ROOT, (name) => (name.endsWith(".ts") || name.endsWith(".tsx")) && !name.includes(".test."));
}

function stylePaths(): string[] {
  return walkFiles(SRC_ROOT, (name) => name.endsWith(".css"));
}

// Marks whose stroke weight is part of their own drawing, not a glyph from the
// family: the app mark's SVG data URI, the meter's ring, the cadence ticks,
// and the dev gallery's stand-in picture and demo clip.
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

// The names a file draws with, taken from its value imports. A type-only
// import draws nothing, and `type LucideIcon` is an annotated entry rather
// than a component, so neither appears.
function lucideNames(source: string): Set<string> {
  const names = new Set<string>();
  for (const statement of source.matchAll(/import\s*\{([^}]*)\}\s*from\s*"lucide-react"/g)) {
    for (const entry of (statement[1] ?? "").split(",")) {
      const trimmed = entry.trim();
      if (trimmed === "" || trimmed.startsWith("type ")) continue;
      const local = trimmed.split(/\s+as\s+/).pop();
      if (local !== undefined) names.add(local);
    }
  }
  return names;
}

// Each element opened by an imported icon, up to its own closing angle
// bracket. Bracket depth skips the `=>` and `<` an attribute expression may
// contain; an element that spreads a props object is resolved by the caller.
function iconElements(source: string, names: Set<string>): string[] {
  const elements: string[] = [];
  for (const match of source.matchAll(/<([A-Z][A-Za-z0-9]*)/g)) {
    const name = match[1];
    if (name === undefined || !names.has(name)) continue;
    const open = (match.index ?? 0) + match[0].length;
    let depth = 0;
    let end = open;
    for (; end < source.length; end += 1) {
      const char = source[end];
      if (char === "{") depth += 1;
      else if (char === "}") depth -= 1;
      else if (char === ">" && depth === 0) break;
    }
    elements.push(source.slice(open, end));
  }
  return elements;
}

// The body of a module-level object literal, so a spread such as
// `{...RAIL_ICON}` can be judged by the props it actually carries.
function objectBody(source: string, name: string): string {
  const opening = new RegExp(`const ${name}\\s*=\\s*\\{`).exec(source);
  if (opening === null) return "";
  const open = (opening.index ?? 0) + opening[0].length;
  let depth = 1;
  let end = open;
  for (; end < source.length && depth > 0; end += 1) {
    if (source[end] === "{") depth += 1;
    else if (source[end] === "}") depth -= 1;
  }
  return source.slice(open, end);
}

function carriesWeight(props: string): boolean {
  return /strokeWidth=\{ICON_STROKE\}|\bstrokeWidth:\s*ICON_STROKE\b/.test(props);
}

function carriesExemption(props: string): boolean {
  return /\bnonScalingStroke\b/.test(props);
}

test("every rendered icon declares the family's one stroke weight", () => {
  const offenders: string[] = [];
  for (const absPath of sourcePaths()) {
    const rel = relative(SRC_ROOT, absPath);
    if (NOT_ICONS.has(rel)) continue;
    for (const declaration of strokeWidthDeclarations(readFileSync(absPath, "utf8"))) {
      if (!ICON_STROKE_SPELLINGS.has(declaration)) offenders.push(`${rel}: strokeWidth=${declaration}`);
    }
  }
  expect(offenders).toEqual([]);
});

// A glyph from the family also opts into the family's exemption, or it thins
// as the box shrinks. Spreading a props object counts when that object carries
// the weight and the exemption.
test("every icon element carries the weight and the non-scaling stroke", () => {
  const offenders: string[] = [];
  for (const absPath of sourcePaths()) {
    const source = readFileSync(absPath, "utf8");
    const names = lucideNames(source);
    if (names.size === 0) continue;
    const rel = relative(SRC_ROOT, absPath);
    for (const props of iconElements(source, names)) {
      const spreads = [...props.matchAll(/\{\.\.\.([A-Za-z_$][\w$]*)\}/g)].flatMap((match) => {
        const spread = match[1];
        return spread === undefined ? [] : [objectBody(source, spread)];
      });
      const spreadWeight = spreads.some(carriesWeight);
      const spreadExemption = spreads.some(carriesExemption);
      if (!carriesWeight(props) && !spreadWeight) offenders.push(`${rel}: icon element without ICON_STROKE`);
      if (!carriesExemption(props) && !spreadExemption) {
        offenders.push(`${rel}: icon element without nonScalingStroke`);
      }
    }
  }
  expect(offenders).toEqual([]);
});

// The weight is stated on the element, never in a stylesheet: a `stroke-width`
// rule here would paint at CSS pixels and escape every check above.
test("no stylesheet states a stroke width", () => {
  const offenders: string[] = [];
  for (const absPath of stylePaths()) {
    if (strokeWidthDeclarations(readFileSync(absPath, "utf8")).length > 0) {
      offenders.push(relative(SRC_ROOT, absPath));
    }
  }
  expect(offenders).toEqual([]);
});

// The exemption list can only cover files that still declare a weight, so a
// later change cannot leave a stale entry hiding the next local glyph.
test("the not-an-icon allowlist still names files that declare a stroke weight", () => {
  const byRel = new Map(sourcePaths().map((absPath) => [relative(SRC_ROOT, absPath), absPath]));
  for (const rel of NOT_ICONS) {
    const absPath = byRel.get(rel);
    expect(absPath, `${rel} is allowlisted but does not exist`).toBeTruthy();
    expect(strokeWidthDeclarations(readFileSync(absPath as string, "utf8")).length, rel).toBeGreaterThan(0);
  }
});
