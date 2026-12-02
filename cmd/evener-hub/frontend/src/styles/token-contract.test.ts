import { readdirSync, readFileSync } from "node:fs";
import { dirname, join, relative } from "node:path";
import { fileURLToPath } from "node:url";
import { mix as sharedPaletteMix, type WebPalette, webPalettes } from "@evener/appwire-client/palette";
import { expect, test } from "vitest";
import { blockBody } from "./cssBlock";

// Every stylesheet under src, keyed by a path relative to src/ itself, read
// straight off disk with node:fs (types: src/styles/node-fs-shim.d.ts).
// Vite's own `?raw` import can't do this reliably: under vitest's default
// `test.css: false`, a .css?raw import resolves to an empty string (the
// css-disable transform short-circuits before raw-query handling runs -
// https://github.com/vitest-dev/vitest/issues/10788), and the documented
// fix (`test.css: true`) means editing vite.config.ts, which this task may
// not touch. Reading the files directly sidesteps the whole transform
// pipeline.
const SRC_ROOT = dirname(dirname(fileURLToPath(import.meta.url))); // src/styles/.. = src

function walkCssFiles(dir: string): string[] {
  const found: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) found.push(...walkCssFiles(full));
    else if (entry.isFile() && entry.name.endsWith(".css")) found.push(full);
  }
  return found;
}

const STYLESHEETS: Record<string, string> = {};
for (const absPath of walkCssFiles(SRC_ROOT)) {
  STYLESHEETS[relative(SRC_ROOT, absPath)] = readFileSync(absPath, "utf8");
}

const tokensPath = Object.keys(STYLESHEETS).find((path) => path.endsWith("tokens.css"));
if (!tokensPath) throw new Error("token-contract test: could not locate tokens.css under src");
const TOKENS_CSS = STYLESHEETS[tokensPath]!;

// Every stylesheet except tokens.css itself: component CSS Modules plus the
// single base global.css. tokens.css is where literals are SUPPOSED to
// live, so it's exempt from the "no literal" and "no bare semantic var"
// checks below and is instead the subject of its own dark/light check.
const OTHER_STYLESHEETS = Object.entries(STYLESHEETS).filter(([path]) => path !== tokensPath);

function basenameOf(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

// Guards the file-naming half of the widget convention (one dir per widget:
// index.tsx + <name>.module.css + <name>.test.tsx) that the rest of this
// contract - and every stream after this one - assumes holds.
//
// shell/dockview-theme.css is the one deliberate exception: it restyles a
// third-party library (dockview) via a plain, UNSCOPED class selector
// (.dockview-theme-evener, passed to DockviewReact's own className prop -
// see DockHost.tsx), which a `.module.css` file cannot do (CSS Modules
// hash every class name, and dockview needs to see the literal class it's
// told to apply). The wave-3 plan's Global Constraints name this file
// explicitly as being "on the token-contract allowlist for referencing
// --surface/--edge/--ink vars only" - every OTHER mechanism in this
// contract (no chromatic literal, the attention/alive/danger allowlist)
// still applies to it unchanged, exactly like every other stylesheet; only
// the naming rule gets a named exception, here.
//
// Keyed by the EXACT path (not the basename): a same-named decoy file
// anywhere else in the tree (e.g. widgets/dockview-theme.css) must NOT
// ride along on this one file's exception - see the poison test below.
const NAMING_EXCEPTIONS = new Set(["shell/dockview-theme.css"]);

function isNamingViolation(path: string): boolean {
  const base = basenameOf(path);
  return base !== "global.css" && !base.endsWith(".module.css") && !NAMING_EXCEPTIONS.has(path);
}

test("every non-token stylesheet under src is named global.css, <name>.module.css, or a named exception", () => {
  const offenders = OTHER_STYLESHEETS.map(([path]) => path).filter(isNamingViolation);
  expect(offenders).toEqual([]);
});

test("the dockview-theme.css naming exception is scoped to its exact path, not just its basename", () => {
  expect(isNamingViolation("shell/dockview-theme.css")).toBe(false);
  // A same-named decoy anywhere else still violates the naming rule - the
  // exception must not become "any file called dockview-theme.css".
  expect(isNamingViolation("widgets/dockview-theme.css")).toBe(true);
  expect(isNamingViolation("dev/dockview-theme.css")).toBe(true);
  expect(isNamingViolation("dockview-theme.css")).toBe(true);
});

// --- (a) no chromatic literal outside tokens.css -----------------------
//
// Two independent mechanisms, both feeding chromaticLiteralViolations():
//
// 1. COLOR_LITERAL_RE - hex, rgb()/rgba(), hsl()/hsla(), oklch(), oklab(),
//    lab(), lch(): every literal-color FUNCTION/hex syntax CSS has. Scanned
//    across the ORIGINAL, comment-intact file text, because these forms
//    are distinctive enough not to false-positive on a selector or class
//    name - so a hex code or color function mentioned only in a comment
//    still trips this (accepted, deliberate: not a parser). color-mix() is
//    deliberately NOT in this list - mixing var(--token) values (e.g.
//    `color-mix(in oklab, var(--accent) 40%, transparent)`) is normal
//    token composition, not a new color; any raw hex/rgb/... smuggled
//    into a color-mix() argument is still caught since this regex scans
//    the whole file text, nesting notwithstanding. The hex branch excludes
//    a leading "issue #"/"Issue #" - house style for citing a GitHub issue
//    in a comment (pervasive outside src/styles too) - so a 3-hex-digit
//    issue number (e.g. #196) doesn't false-positive as a hex color; a hex
//    code left in a comment with no such prefix still trips it.
// 2. NAMED_COLOR_RE - the CSS named-color keywords (red, white, black, ...;
//    NOT transparent/currentColor, which aren't chromatic, and NOT CSS-wide
//    keywords like inherit/initial/unset/revert/none/auto). Unlike (1),
//    named colors are ordinary English words that legitimately appear in
//    class names, comments, and font-family lists ("Helvetica" is not a
//    color), so this one is scanned ONLY inside extracted declaration
//    VALUES (property: value pairs), and ONLY after COMMENT_RE strips
//    every /* ... */ block first - a selector like `.red { color:
//    var(--danger); }` is not a violation, and neither is a comment that
//    happens to mention a color name (`/* was red */`). Stripping matters
//    for more than comment text itself: a comment sitting between two
//    declarations (`color: var(--x); /* note */ background: red;`) would
//    otherwise break DECLARATION_VALUE_RE's adjacency requirement and
//    silently hide the declaration after it - see that regex's own
//    comment for why.
const COLOR_LITERAL_RE = /(?<!issue )(?<!Issue )#[0-9a-fA-F]{3,8}\b|\b(?:rgba?|hsla?|oklch|oklab|lab|lch)\(/g;

// CSS Color Module Level 4 named colors (the full "extended color keywords"
// list, including rebeccapurple) - https://www.w3.org/TR/css-color-4/#named-colors,
// cross-checked against MDN's named-color page. transparent is excluded:
// zero alpha, not a hue.
const CSS_NAMED_COLORS = [
  "aliceblue",
  "antiquewhite",
  "aqua",
  "aquamarine",
  "azure",
  "beige",
  "bisque",
  "black",
  "blanchedalmond",
  "blue",
  "blueviolet",
  "brown",
  "burlywood",
  "cadetblue",
  "chartreuse",
  "chocolate",
  "coral",
  "cornflowerblue",
  "cornsilk",
  "crimson",
  "cyan",
  "darkblue",
  "darkcyan",
  "darkgoldenrod",
  "darkgray",
  "darkgreen",
  "darkgrey",
  "darkkhaki",
  "darkmagenta",
  "darkolivegreen",
  "darkorange",
  "darkorchid",
  "darkred",
  "darksalmon",
  "darkseagreen",
  "darkslateblue",
  "darkslategray",
  "darkslategrey",
  "darkturquoise",
  "darkviolet",
  "deeppink",
  "deepskyblue",
  "dimgray",
  "dimgrey",
  "dodgerblue",
  "firebrick",
  "floralwhite",
  "forestgreen",
  "fuchsia",
  "gainsboro",
  "ghostwhite",
  "gold",
  "goldenrod",
  "gray",
  "green",
  "greenyellow",
  "grey",
  "honeydew",
  "hotpink",
  "indianred",
  "indigo",
  "ivory",
  "khaki",
  "lavender",
  "lavenderblush",
  "lawngreen",
  "lemonchiffon",
  "lightblue",
  "lightcoral",
  "lightcyan",
  "lightgoldenrodyellow",
  "lightgray",
  "lightgreen",
  "lightgrey",
  "lightpink",
  "lightsalmon",
  "lightseagreen",
  "lightskyblue",
  "lightslategray",
  "lightslategrey",
  "lightsteelblue",
  "lightyellow",
  "lime",
  "limegreen",
  "linen",
  "magenta",
  "maroon",
  "mediumaquamarine",
  "mediumblue",
  "mediumorchid",
  "mediumpurple",
  "mediumseagreen",
  "mediumslateblue",
  "mediumspringgreen",
  "mediumturquoise",
  "mediumvioletred",
  "midnightblue",
  "mintcream",
  "mistyrose",
  "moccasin",
  "navajowhite",
  "navy",
  "oldlace",
  "olive",
  "olivedrab",
  "orange",
  "orangered",
  "orchid",
  "palegoldenrod",
  "palegreen",
  "paleturquoise",
  "palevioletred",
  "papayawhip",
  "peachpuff",
  "peru",
  "pink",
  "plum",
  "powderblue",
  "purple",
  "rebeccapurple",
  "red",
  "rosybrown",
  "royalblue",
  "saddlebrown",
  "salmon",
  "sandybrown",
  "seagreen",
  "seashell",
  "sienna",
  "silver",
  "skyblue",
  "slateblue",
  "slategray",
  "slategrey",
  "snow",
  "springgreen",
  "steelblue",
  "tan",
  "teal",
  "thistle",
  "tomato",
  "turquoise",
  "violet",
  "wheat",
  "white",
  "whitesmoke",
  "yellow",
  "yellowgreen",
];

// Longest names first: with the trailing lookahead below this ordering
// isn't strictly required (backtracking would find "greenyellow" even if
// "green" is tried first and its lookahead fails), but sorting removes any
// doubt rather than relying on that.
const NAMED_COLOR_ALTERNATION = [...CSS_NAMED_COLORS].sort((a, b) => b.length - a.length).join("|");
// Bounded on both sides so a match is a whole CSS token, not a substring:
// "grayscale(1)" must not match "gray". The end boundary also accepts
// end-of-string ($) because the captured declaration value never includes
// its own terminating `;`/`}` - a value that's *only* "red" has nothing
// after it to satisfy a lookahead that didn't also accept $.
const NAMED_COLOR_RE = new RegExp(`(?:^|[:\\s,(])(${NAMED_COLOR_ALTERNATION})(?=[;\\s,)!]|$)`, "gi");

// Extracts `<value>` from every `<property>: <value>;` (or `<value>}` for a
// last declaration with no trailing semicolon) declaration in a stylesheet.
// Anchored on a `{` or `;` immediately before the property name (mod
// whitespace) so it can only start where a declaration can legally start -
// not, say, on "hover" inside the selector text ".button:hover". The
// terminator is a lookahead, `(?=[;}])`, rather than consumed: an earlier
// version consumed it, which meant that `;` was gone by the time matchAll
// looked for the NEXT declaration's leading anchor, so only the first
// declaration in any block was ever visible - `.foo { a: 1; b: red; }`
// silently dropped `b` even with no comment in sight. The lookahead
// leaves the `;` in the string for the next match to consume as ITS
// leading anchor, so every declaration in a block is found, not just the
// first. Run against comment-stripped text (see chromaticLiteralViolations)
// so a comment between two declarations can't reintroduce the same gap by
// breaking the "immediately preceding, mod whitespace" requirement.
const DECLARATION_VALUE_RE = /[{;]\s*[a-zA-Z-]+\s*:\s*([^;{}]+)(?=[;}])/g;

// Block comments only - CSS has no line comments. Declarations are
// extracted from the stripped text (mechanism 2) so a comment can't hide
// an adjacent declaration or have its own contents mistaken for one;
// mechanism 1 above deliberately keeps scanning the untouched original.
const COMMENT_RE = /\/\*[\s\S]*?\*\//g;

function chromaticLiteralViolations(cssText: string): string[] {
  const violations: string[] = [];
  for (const match of cssText.matchAll(COLOR_LITERAL_RE)) violations.push(match[0]);
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const declaration of withoutComments.matchAll(DECLARATION_VALUE_RE)) {
    const value = declaration[1]!;
    for (const named of value.matchAll(NAMED_COLOR_RE)) violations.push(named[1]!);
  }
  return violations;
}

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} has no chromatic literal outside tokens.css`, () => {
    expect(chromaticLiteralViolations(text)).toEqual([]);
  });
}

// Poison tests: exercise chromaticLiteralViolations() directly against
// hand-written snippets (not real widget files, which shouldn't carry
// intentionally-bad CSS) to prove both what it catches and what it must
// not flag.
test("catches a bare named color in a declaration value", () => {
  expect(chromaticLiteralViolations(".foo { color: red; }")).toEqual(["red"]);
  expect(chromaticLiteralViolations(".foo { background: white; }")).toEqual(["white"]);
  expect(chromaticLiteralViolations(".foo { border-color: black; }")).toEqual(["black"]);
});

test("does not flag transparent or currentColor", () => {
  expect(chromaticLiteralViolations(".foo { outline-color: transparent; color: currentColor; }")).toEqual([]);
});

test("a class literally named .red is not a false positive", () => {
  expect(chromaticLiteralViolations(".red { color: var(--danger); }")).toEqual([]);
});

test("a color name as a substring of a longer token is not a false positive", () => {
  expect(chromaticLiteralViolations(".foo { filter: grayscale(1); }")).toEqual([]);
});

test("a color name mentioned only in a comment is not scanned", () => {
  expect(chromaticLiteralViolations("/* was red before */ .foo { color: var(--danger); }")).toEqual([]);
});

// A prior version of DECLARATION_VALUE_RE consumed its own terminator,
// which meant only the FIRST declaration in any block was ever visible to
// the named-color scan - not a comment-specific bug, a structural one. A
// comment between declarations was one way to notice it (see the case
// below), but a plain second declaration with no comment anywhere
// exhibited the identical gap, so that's asserted directly too.
test("a violation in a non-first declaration is caught, no comment involved", () => {
  expect(chromaticLiteralViolations(".foo { color: var(--ink-hi); background: red; }")).toEqual(["red"]);
  expect(chromaticLiteralViolations(".foo { a: var(--x); b: var(--y); color: white; }")).toEqual(["white"]);
});

test("a comment between two declarations does not hide the one after it", () => {
  expect(chromaticLiteralViolations(".foo { color: var(--ink-hi); /* comment */ background: red; }")).toEqual(["red"]);
});

test("a comment containing a named color does not false-positive once stripped, with otherwise-clean declarations", () => {
  expect(
    chromaticLiteralViolations(".foo { /* was red */ color: var(--danger); background: var(--surface-0); }"),
  ).toEqual([]);
});

test("still catches hex/rgb/hsl/oklch literals alongside named colors", () => {
  expect(chromaticLiteralViolations(".foo { color: #ff0000; }")).toEqual(["#ff0000"]);
  expect(chromaticLiteralViolations(".foo { color: rgb(255, 0, 0); }")).toEqual(["rgb("]);
});

// An "issue #NNN"/"Issue #NNN" reference is house style for citing a GitHub
// issue in a comment (grep any of agent/, cmd/, or this file's own siblings
// for "issue #" - it's pervasive, predating this test). A 3-hex-digit issue
// number (e.g. #196: 1, 9, 6 are all valid hex digits) is otherwise
// indistinguishable from a 3-digit hex color to COLOR_LITERAL_RE, which
// scans comment-intact text on purpose (see that regex's own comment) - so
// without this exception, citing an issue whose number happens to look like
// hex would trip a design-token contract that has nothing to do with the
// citation. The exception is narrow (only the literal "issue #"/"Issue #"
// prefix), so a hex code genuinely left in a comment - the case this
// mechanism exists to catch - still trips it.
test("an issue-number reference that looks like a hex literal is not a false positive", () => {
  expect(chromaticLiteralViolations("/* a real flex item (issue #196) now */")).toEqual([]);
  expect(chromaticLiteralViolations("/* Issue #196: see .actions above */")).toEqual([]);
  // Not issue-prefixed: still a violation, proving the exception didn't
  // broaden into "any #-prefixed hex-looking digits are fine".
  expect(chromaticLiteralViolations("/* #196 alone, no issue prefix */")).toEqual(["#196"]);
});

// --- (b) the three attention-family vars stay on the allowlist ---------
//
// --attention/--alive/--danger exist so exactly one meaning maps to each
// hue across the whole app (a human is needed / agent is working /
// something failed). A widget earns a place on this list only when it has
// a state that genuinely needs one of those hues - a status color, a
// destructive action, the cadence signature - never for decoration.
//
// --accent is deliberately NOT gated: it is interaction chrome by
// definition (the plan's Global Constraints require an accent
// :focus-visible ring on EVERY interactive widget, and accent also carries
// selection and links), so gating it would grow this list with every
// interactive widget forever while protecting nothing - the design thesis
// guards the three ATTENTION-class hues' meanings, not focus chrome.
// The tone families themselves live in styles/tone.module.css (see the path
// exception below): Toast, Banner, and InlineNotice compose a family and
// paint from its --tone-* properties rather than naming the companions
// themselves, so they no longer hold a grant of their own.
const SEMANTIC_USE_ALLOWLIST = [
  "cadence", // signature: state dot + trailing-edge tick tint
  "button", // danger variant
  "chip", // tone prop
  "badge", // tone prop
  "statusdot", // state color
  "meter", // danger/attention fill tone
  "formrow", // error-state left border + message text, the text in --danger-ink
  "failureglyph", // the ✗ that marks a failure - the hue IS the content
  "card", // attention tone: the "a human is needed right now" envelope (ask batch, sandbox approval)
  "toolicon", // tone prop: a state glyph whose hue IS the state (the activity sidebar's agent and job rows)
];

const SEMANTIC_VAR_RE = /var\(\s*--(?:attention|alive|danger)\b/;

// The allowlist is a widget concept: only src/widgets/<name>/<name>.module.css
// is eligible, keyed off the directory (not just the basename) so a
// same-named stylesheet elsewhere (e.g. a dev-tooling file that happens to
// be called button.module.css) can't ride along on a real widget's entry.
const WIDGET_STYLESHEET_RE = /^widgets\/([a-z0-9-]+)\/\1\.module\.css$/;

// shell/rail/RailRow.module.css uses the session status families for
// context-card status text. It is a shell stylesheet, so it cannot match
// WIDGET_STYLESHEET_RE. Exact-path exceptions keep same-named stylesheets
// elsewhere from inheriting permission to use semantic colors.
//
// kata 3h80: panes/session/transcript/tools/subagentmodule.module.css earns
// the same exception for the same structural reason - it lives under
// panes/session/transcript/tools/, not widgets/<name>/, so it can never
// match WIDGET_STYLESHEET_RE either, no matter what SEMANTIC_USE_ALLOWLIST
// contains. Its own failure edge (`.module[data-has-failure="true"]`) is the
// module-level "a child failed" signal parity §12 calls for - the failure
// colour has to come from somewhere, and this is the same deliberate,
// exact-path route RailRow.module.css already established, not a new one.
//
// tasklist-checklist-card: panes/session/transcript/tools/taskcheck.module.css
// earns the same exception for the same structural reason - it lives under
// panes/session/transcript/tools/, not widgets/<name>/, so it can never match
// WIDGET_STYLESHEET_RE either. Its one semantic reach (--alive on the done
// glyph) is the user-approved exception to the transcript card's neutral-
// color house rule (docs/superpowers/specs/2026-07-31-tasklist-renderer-
// design.md): the glyph alone carries subtle semantic colour so a row's
// state reads at a glance; every piece of TEXT on the card stays on the
// ink scale.
//
// task-list-ui task 8: panes/session/chrome/taskspanel.module.css earns the
// same exception for the same structural reason - it lives under
// panes/session/chrome/, not widgets/<name>/, so it can never match
// WIDGET_STYLESHEET_RE either. Its one semantic reach is --alive on the
// latest-update dot of the tasks panel's notes rail (docs/superpowers/
// specs/2026-08-09-task-list-ui-design.md): position already marks the
// latest note, the hue is a glyph-level accent, and all panel text stays
// on the ink scale.
//
// focus-sentence: panes/session/composer/currentwork.module.css earns the same
// exact-path exception because it is pane content, not a widget stylesheet.
// Its --alive ring marks an actually in-progress task, which is precisely the
// semantic "agent working" meaning the token contract reserves for that hue.
//
// hover-card-glow-up: panes/session/transcript/entityref.module.css earns the
// same exception for the same structural reason - it lives under
// panes/session/transcript/, not widgets/<name>/, so it can never match
// WIDGET_STYLESHEET_RE either. Its two semantic reaches are the entity hover
// card's status word: .status[data-state="failed"] in --danger-ink and
// .status[data-state="running"] in --alive-ink. Color-by-meaning on a
// lifecycle status is exactly the hue law's job (failure / agent working),
// the same meaning-per-hue split RailRow.module.css's signal-row family and
// the subagent row's attribute-keyed state colors already established; every
// terminal or neutral state stays on the ink ramp.
const SEMANTIC_PATH_EXCEPTIONS = new Set([
  // The four tone families: the single place each family's -edge/-bg/-ink
  // companions are named. Toast, Banner, and InlineNotice compose a family
  // and paint from its --tone-* properties, so the hue decision stays in one
  // module instead of being restated per consumer.
  "styles/tone.module.css",
  "shell/rail/RailRow.module.css",
  "panes/session/transcript/tools/subagentmodule.module.css",
  "panes/session/composer/currentwork.module.css",
  "panes/session/transcript/tools/taskcheck.module.css",
  "panes/session/chrome/taskspanel.module.css",
  "panes/session/transcript/entityref.module.css",
]);

function reachesSemanticHue(cssText: string): boolean {
  return SEMANTIC_VAR_RE.test(cssText.replace(COMMENT_RE, " "));
}

// A grant whose stylesheet is gone, or no longer reaches for a semantic hue
// outside comments, is a stale permission: it lets the next edit to that file
// add a hue without anyone deciding it should.
function unusedSemanticGrants(paths: Iterable<string>, stylesheets: Record<string, string>): string[] {
  return [...paths].filter((path) => {
    const text = stylesheets[path];
    return text === undefined || !reachesSemanticHue(text);
  });
}

test("every semantic-hue exception and allowlisted widget stylesheet still reaches for a semantic hue", () => {
  const widgetPaths = SEMANTIC_USE_ALLOWLIST.map((name) => `widgets/${name}/${name}.module.css`);
  expect(unusedSemanticGrants([...SEMANTIC_PATH_EXCEPTIONS, ...widgetPaths], STYLESHEETS)).toEqual([]);
});

test("unusedSemanticGrants reports a missing stylesheet and one naming a hue only in a comment", () => {
  const stylesheets = {
    "panes/live.module.css": ".error { color: var(--danger-ink); }",
    "panes/commentOnly.module.css": "/* was var(--danger) */ .error { color: var(--ink-hi); }",
  };
  expect(
    unusedSemanticGrants(
      ["panes/live.module.css", "panes/commentOnly.module.css", "panes/gone.module.css"],
      stylesheets,
    ),
  ).toEqual(["panes/commentOnly.module.css", "panes/gone.module.css"]);
});

test("a semantic hue named only in a comment does not count as reaching for it", () => {
  expect(reachesSemanticHue("/* var(--alive) */ .row { color: var(--ink-mid); }")).toBe(false);
  expect(reachesSemanticHue(".row { color: var(--alive-ink); }")).toBe(true);
});

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} only reaches for --attention/--alive/--danger if allowlisted`, () => {
    if (!reachesSemanticHue(text)) return;
    if (SEMANTIC_PATH_EXCEPTIONS.has(path)) return;
    const widgetMatch = WIDGET_STYLESHEET_RE.exec(path);
    expect(widgetMatch).not.toBeNull();
    expect(SEMANTIC_USE_ALLOWLIST).toContain(widgetMatch![1]);
  });
}

test("the RailRow.module.css semantic-var exception is scoped to its exact path, not just its basename", () => {
  expect(SEMANTIC_PATH_EXCEPTIONS.has("shell/rail/RailRow.module.css")).toBe(true);
  // A same-named decoy anywhere else must still go through the normal
  // widget-allowlist check, exactly like the dockview-theme.css precedent.
  expect(SEMANTIC_PATH_EXCEPTIONS.has("widgets/RailRow.module.css")).toBe(false);
  expect(SEMANTIC_PATH_EXCEPTIONS.has("dev/RailRow.module.css")).toBe(false);
});

test("the currentwork.module.css semantic-var exception is scoped to its exact path", () => {
  expect(SEMANTIC_PATH_EXCEPTIONS.has("panes/session/composer/currentwork.module.css")).toBe(true);
  expect(SEMANTIC_PATH_EXCEPTIONS.has("widgets/currentwork/currentwork.module.css")).toBe(false);
  expect(SEMANTIC_PATH_EXCEPTIONS.has("currentwork.module.css")).toBe(false);
});

test("the taskspanel.module.css semantic-var exception is scoped to its exact path, not just its basename", () => {
  expect(SEMANTIC_PATH_EXCEPTIONS.has("panes/session/chrome/taskspanel.module.css")).toBe(true);
  expect(SEMANTIC_PATH_EXCEPTIONS.has("widgets/taskspanel.module.css")).toBe(false);
});

test("the entityref.module.css semantic-var exception is scoped to its exact path, not just its basename", () => {
  expect(SEMANTIC_PATH_EXCEPTIONS.has("panes/session/transcript/entityref.module.css")).toBe(true);
  // A same-named decoy anywhere else must still go through the normal
  // widget-allowlist check, exactly like the dockview-theme.css precedent.
  expect(SEMANTIC_PATH_EXCEPTIONS.has("widgets/entityref.module.css")).toBe(false);
  expect(SEMANTIC_PATH_EXCEPTIONS.has("entityref.module.css")).toBe(false);
});

// --- (b2) the tooltip's inverted mini-palette belongs to the tooltip ------
//
// --tooltip-* is the one-line label's own near-black palette (§2: "Tooltips
// retain their inverted mini-palette"), not a general floating-layer
// palette. A card, menu, popover or sheet borrowing it silently opts out of
// the design system's surface family - both hovercard.module.css and
// entityref.module.css carried exactly this borrowing before their 2026-09
// glow-up, which is why the law lives here rather than in any one widget's
// own test: it walks every stylesheet under src, so the next floating
// component to reach for --tooltip-* fails CI instead of shipping a
// hand-written per-file negative that only exists after someone notices.
const TOOLTIP_PALETTE_RE = /--tooltip-/;
const TOOLTIP_PALETTE_ALLOWED = new Set(["styles/tokens.css", "widgets/tooltip/tooltip.module.css"]);

function tooltipPaletteViolations(css: string): boolean {
  // Comments stripped first, the same shape requireclass-contract.test.ts's
  // COMMENT_RE removes: the law bans real reachability, and prose explaining
  // the ban is not a borrowing.
  return TOOLTIP_PALETTE_RE.test(css.replace(/\/\*[\s\S]*?\*\//g, " "));
}

test("tooltipPaletteViolations flags a stylesheet that borrows the tooltip palette", () => {
  expect(tooltipPaletteViolations(".card { background: var(--tooltip-bg); }")).toBe(true);
});

test("tooltipPaletteViolations is silent for a stylesheet on the surface family", () => {
  expect(tooltipPaletteViolations(".panel { background: var(--surface-1); }")).toBe(false);
});

test("tooltipPaletteViolations ignores a comment that names the palette it bans", () => {
  // The law targets real reachability, not prose: a stylesheet explaining why
  // it does NOT borrow --tooltip-bg (this very rule's rationale, say) must
  // not fail its own gate. Block comments only - CSS comments are always
  // /* */, the same shape requireclass-contract.test.ts strips.
  expect(tooltipPaletteViolations("/* never use --tooltip-bg here */ .card { color: red; }")).toBe(false);
});

test("the tooltip palette's allowlist is exactly the token definitions and the tooltip itself", () => {
  expect(TOOLTIP_PALETTE_ALLOWED).toEqual(new Set(["styles/tokens.css", "widgets/tooltip/tooltip.module.css"]));
});

for (const [path, text] of OTHER_STYLESHEETS) {
  if (TOOLTIP_PALETTE_ALLOWED.has(path)) continue;
  test(`${path} does not borrow the tooltip's inverted mini-palette`, () => {
    expect(tooltipPaletteViolations(text)).toBe(false);
  });
}

// --- (c) dark and light blocks declare the same color tokens -----------
//
// tokens.css defines one canonical dark block for `:root` plus nested
// `[data-theme="dark"]` wrappers, and one `[data-theme="light"]` block
// (light overrides). A color token declared in only one of the two silently
// breaks the other theme - it either falls back to the wrong hue or resolves
// to nothing.
// The block extraction itself lives in cssBlock.ts (the one shared
// brace-depth walk every off-disk style test uses); this wrapper keeps the
// startPattern-anywhere entry this file's callers rely on.
function extractBlock(css: string, startPattern: RegExp): string {
  const start = css.search(startPattern);
  if (start === -1) {
    throw new Error(`token-contract test: could not find a block matching ${startPattern}`);
  }
  const braceStart = css.indexOf("{", start);
  return blockBody(css, braceStart);
}

const DECLARATION_RE = /(--[a-z0-9-]+)\s*:\s*([^;]+);/gi;
// A declared token counts as a "color token" (subject to dark/light parity)
// when its value is a literal color or a color-mix() of tokens. Every
// non-color token (space/type/radius/motion) is theme-invariant and is
// declared once, only in the dark block, by design.
const COLOR_VALUE_RE = /^(#|rgba?\(|hsla?\(|oklch\(|oklab\(|color-mix\()/i;

function colorTokenNames(block: string): Set<string> {
  const names = new Set<string>();
  for (const match of block.matchAll(DECLARATION_RE)) {
    const name = match[1]!;
    const value = match[2]!.trim();
    if (COLOR_VALUE_RE.test(value)) names.add(name);
  }
  return names;
}

function declaredToken(block: string, name: string): string | undefined {
  const escapedName = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return new RegExp(`${escapedName}\\s*:\\s*([^;]+);`).exec(block)?.[1]?.trim();
}

function declarationInRule(css: string, selector: string, property: string): string | undefined {
  const withoutComments = css.replace(COMMENT_RE, " ");
  const rule = new RegExp(`\\.${selector}\\s*\\{([^{}]*)\\}`).exec(withoutComments)?.[1];
  if (!rule) return undefined;
  return new RegExp(`(?:^|;)\\s*${property}\\s*:\\s*([^;]+)`).exec(rule)?.[1]?.trim();
}

type RGB = [number, number, number];

function parseHexColor(value: string): RGB {
  const match = /^#([0-9a-f]{6})$/i.exec(value);
  if (!match) throw new Error(`token-contract test: expected a six-digit hex color, got ${value}`);
  return [0, 2, 4].map((offset) => Number.parseInt(match[1]!.slice(offset, offset + 2), 16)) as RGB;
}

function channelLuminance(channel: number): number {
  const normalized = channel / 255;
  return normalized <= 0.03928 ? normalized / 12.92 : ((normalized + 0.055) / 1.055) ** 2.4;
}

function relativeLuminance([red, green, blue]: RGB): number {
  return 0.2126 * channelLuminance(red) + 0.7152 * channelLuminance(green) + 0.0722 * channelLuminance(blue);
}

function contrastRatio(foreground: RGB, background: RGB): number {
  const foregroundLuminance = relativeLuminance(foreground);
  const backgroundLuminance = relativeLuminance(background);
  const lighter = Math.max(foregroundLuminance, backgroundLuminance);
  const darker = Math.min(foregroundLuminance, backgroundLuminance);
  return (lighter + 0.05) / (darker + 0.05);
}

const DIFF_TOKEN_NAMES = ["--diff-add-bg", "--diff-del-bg"];
const DIFFBLOCK_STYLESHEET = STYLESHEETS["widgets/diffblock/diffblock.module.css"];

test("DiffBlock uses exactly the dedicated non-semantic background pair", () => {
  expect(DIFFBLOCK_STYLESHEET).toBeDefined();
  if (!DIFFBLOCK_STYLESHEET) return;

  expect(DIFFBLOCK_STYLESHEET.match(SEMANTIC_VAR_RE) ?? []).toEqual([]);
  expect(declarationInRule(DIFFBLOCK_STYLESHEET, "add", "background")).toBe("var(--diff-add-bg)");
  expect(declarationInRule(DIFFBLOCK_STYLESHEET, "del", "background")).toBe("var(--diff-del-bg)");

  const diffTokenNames = [...TOKENS_CSS.matchAll(/(--diff-[a-z0-9-]+)\s*:/gi)].map((match) => match[1]!);
  expect([...new Set(diffTokenNames)].sort()).toEqual([...DIFF_TOKEN_NAMES].sort());
});

test("dedicated diff backgrounds preserve quiet contrast and grayscale separation in both themes", () => {
  const themes = [
    {
      name: "dark",
      block: extractBlock(TOKENS_CSS, /(?:^|\n):root(?:\s*,\s*\[data-theme="dark"\])?\s*\{/),
    },
    {
      name: "light",
      block: extractBlock(TOKENS_CSS, /\[data-theme="light"\][^{]*\{/),
    },
  ];

  for (const theme of themes) {
    const surface = declaredToken(theme.block, "--surface-0");
    const content = declaredToken(theme.block, "--ink-hi");
    const marker = declaredToken(theme.block, "--ink-low");
    const add = declaredToken(theme.block, "--diff-add-bg");
    const del = declaredToken(theme.block, "--diff-del-bg");
    expect(
      [surface, content, marker, add, del],
      `${theme.name} theme declares all DiffBlock contrast tokens`,
    ).not.toContain(undefined);
    if (!surface || !content || !marker || !add || !del) continue;

    const surfaceRgb = parseHexColor(surface);
    const contentRgb = parseHexColor(content);
    const markerRgb = parseHexColor(marker);
    const addRgb = parseHexColor(add);
    const delRgb = parseHexColor(del);

    for (const [kind, background] of [
      ["add", addRgb],
      ["del", delRgb],
    ] as const) {
      const contentRatio = contrastRatio(contentRgb, background);
      const markerRatio = contrastRatio(markerRgb, background);
      const surfaceRatio = contrastRatio(background, surfaceRgb);
      expect(contentRatio, `${theme.name} ${kind} content contrast`).toBeGreaterThanOrEqual(4.5);
      expect(markerRatio, `${theme.name} ${kind} marker contrast`).toBeGreaterThanOrEqual(3);
      expect(surfaceRatio, `${theme.name} ${kind} background contrast`).toBeGreaterThanOrEqual(1.05);
      expect(surfaceRatio, `${theme.name} ${kind} background quietness`).toBeLessThanOrEqual(1.2);
    }

    expect(relativeLuminance(addRgb), `${theme.name} additions are lighter in grayscale`).toBeGreaterThan(
      relativeLuminance(delRgb),
    );
    expect(addRgb[1], `${theme.name} additions retain a green channel`).toBeGreaterThan(addRgb[0]);
    expect(delRgb[0], `${theme.name} deletions retain a red channel`).toBeGreaterThan(delRgb[1]);
  }
});

const METER_STYLESHEET = STYLESHEETS["widgets/meter/meter.module.css"];

const THEME_BLOCKS = [
  {
    name: "dark",
    block: extractBlock(TOKENS_CSS, /(?:^|\n):root(?:\s*,\s*\[data-theme="dark"\])?\s*\{/),
  },
  {
    name: "light",
    block: extractBlock(TOKENS_CSS, /\[data-theme="light"\][^{]*\{/),
  },
] as const;

// The empty meter track must read as a bounded bar, not vanish into its
// ground: --surface-2 is pixel-identical to --surface-1 in both themes, so a
// meter on a surface-1 card/pane showed no extent until the fill painted.
// The track sinks into --field (the same sunken-track token the switch and
// the recommendation card's confidence bar use), pinned here as an exact
// declaration plus a per-theme distinctness floor against both surfaces.
test("Meter track sinks into --field, distinct from both surfaces in both themes", () => {
  expect(METER_STYLESHEET).toBeDefined();
  if (!METER_STYLESHEET) return;
  expect(declarationInRule(METER_STYLESHEET, "track", "background")).toBe("var(--field)");

  for (const theme of THEME_BLOCKS) {
    const field = declaredToken(theme.block, "--field");
    const surface1 = declaredToken(theme.block, "--surface-1");
    const surface2 = declaredToken(theme.block, "--surface-2");
    expect([field, surface1, surface2], `${theme.name} theme declares the meter track contrast tokens`).not.toContain(
      undefined,
    );
    if (!field || !surface1 || !surface2) continue;

    const fieldRgb = parseHexColor(field);
    const surface1Rgb = parseHexColor(surface1);
    const surface2Rgb = parseHexColor(surface2);
    expect(contrastRatio(fieldRgb, surface1Rgb), `${theme.name} track vs surface-1`).toBeGreaterThanOrEqual(1.05);
    expect(contrastRatio(fieldRgb, surface2Rgb), `${theme.name} track vs surface-2`).toBeGreaterThanOrEqual(1.05);
  }
});

test("Meter ringTrack uses --edge, distinct from --field and --surface-1 in both themes", () => {
  expect(METER_STYLESHEET).toBeDefined();
  if (!METER_STYLESHEET) return;
  expect(declarationInRule(METER_STYLESHEET, "ringTrack", "stroke")).toBe("var(--edge)");
  for (const theme of THEME_BLOCKS) {
    const edge = declaredToken(theme.block, "--edge");
    const field = declaredToken(theme.block, "--field");
    const surface1 = declaredToken(theme.block, "--surface-1");
    expect([edge, field, surface1], `${theme.name} theme declares ring track contrast tokens`).not.toContain(undefined);
    if (!edge || !field || !surface1) continue;
    const edgeRgb = parseHexColor(edge);
    expect(contrastRatio(edgeRgb, parseHexColor(field)), `${theme.name} ringTrack vs field`).toBeGreaterThanOrEqual(
      1.15,
    );
    expect(
      contrastRatio(edgeRgb, parseHexColor(surface1)),
      `${theme.name} ringTrack vs surface-1`,
    ).toBeGreaterThanOrEqual(1.15);
  }
});

test("tokens.css dark and light blocks declare the same color token names", () => {
  const darkBlock = extractBlock(TOKENS_CSS, /(?:^|\n):root(?:\s*,\s*\[data-theme="dark"\])?\s*\{/);
  const lightBlock = extractBlock(TOKENS_CSS, /\[data-theme="light"\][^{]*\{/);
  const darkNames = colorTokenNames(darkBlock);
  const lightNames = colorTokenNames(lightBlock);

  const missingFromLight = [...darkNames].filter((name) => !lightNames.has(name)).sort();
  const missingFromDark = [...lightNames].filter((name) => !darkNames.has(name)).sort();
  expect({ missingFromLight, missingFromDark }).toEqual({ missingFromLight: [], missingFromDark: [] });
});

// --- (c2) tokens.css renders the one shared palette ---------------------
//
// @evener/appwire-client/palette is the source. The web's custom properties are checked
// against it from the representation the browser actually reads - tokens.css
// on disk - so a palette change has to land in one place and a one-sided edit
// fails instead of drifting. The phone's own contract
// (mobile-native/src/design/tokens.test.ts) checks its palette against the
// same source in the native gate.

const SHARED_WEB_ROLES = (Object.keys(webPalettes.dark) as (keyof WebPalette)[]).sort();

/** The color a declared token resolves to, with any color-mix evaluated by
 * the shared OKLab mix. */
function resolvedTokenColor(block: string, name: string): string {
  const value = declaredToken(block, name);
  if (!value) throw new Error(`token-contract test: ${name} is not declared`);
  if (value.startsWith("#")) return value.toUpperCase();
  const mix = /^color-mix\(in oklab, var\(--([\w-]+)\) (\d+)%, var\(--([\w-]+)\)\)$/.exec(value);
  if (!mix) throw new Error(`token-contract test: unsupported color value for ${name}: ${value}`);
  const hueRole = mix[1]!;
  const percentage = mix[2]!;
  const baseRole = mix[3]!;
  return sharedPaletteMix(
    resolvedTokenColor(block, `--${hueRole}`),
    resolvedTokenColor(block, `--${baseRole}`),
    Number(percentage) / 100,
  ).toUpperCase();
}

test("tokens.css declares exactly the shared web palette in both themes", () => {
  for (const theme of THEME_BLOCKS) {
    const declared = [...colorTokenNames(theme.block)].map((name) => name.slice(2)).sort();
    expect(declared, `${theme.name} color tokens`).toEqual(SHARED_WEB_ROLES);
  }
});

test("every tokens.css color matches the shared palette", () => {
  for (const theme of THEME_BLOCKS) {
    for (const role of SHARED_WEB_ROLES) {
      expect(resolvedTokenColor(theme.block, `--${role}`), `${theme.name} --${role}`).toBe(
        webPalettes[theme.name][role].toUpperCase(),
      );
    }
  }
});

test("the canonical dark token block directly scopes nested dark wrappers", () => {
  const darkBlock = extractBlock(TOKENS_CSS, /(?:^|\n):root\s*,\s*\[data-theme="dark"\]\s*\{/);
  expect(darkBlock).toContain("color-scheme: dark;");
  // Approved 2026-09-09 editorial-instrument spec replaces the neutral palette;
  // this still pins direct nested-theme scoping, not a second palette block.
  expect(darkBlock).toContain("--surface-1: #1D2025;");
});

// --- (f) the -ink text companions clear AA in both themes ---------------
//
// The bare attention-family hues are glyph/border/wash colors; any use as
// TEXT goes through the -ink companion, which exists precisely because the
// light theme's bare hues measure 2.8–3.9:1. Same computation as the
// DiffBlock contrast test above, with one addition: chips, badges, and
// toasts set -ink text on the hue's own -bg tint (`color-mix(in oklab,
// hue 15%, --surface-1)`), so that tint is a real text ground and is
// checked too — which requires reproducing the oklab mix. The mix is the
// shared implementation in @evener/appwire-client/palette, the same one the phone derives
// its tints with, so the contract reproduces CSS color-mix without a second
// copy of the reference matrices.

function hexColor([red, green, blue]: RGB): string {
  return `#${[red, green, blue].map((channel) => channel.toString(16).padStart(2, "0")).join("")}`;
}

function oklabMix(colorA: RGB, colorB: RGB, fractionOfA: number): RGB {
  return parseHexColor(sharedPaletteMix(hexColor(colorA), hexColor(colorB), fractionOfA));
}

test.each(["dark", "light"])("primary button normal and hover text clear AA in %s", (theme) => {
  const css = STYLESHEETS["widgets/button/button.module.css"];
  if (!css) throw new Error("Missing button stylesheet");
  const block = extractBlock(TOKENS_CSS, new RegExp(`\\[data-theme="${theme}"\\][^{]*\\{`));
  function tokenColor(declaration: string | undefined): RGB {
    const name = /^var\((--[\w-]+)\)$/.exec(declaration ?? "")?.[1];
    const value = name && declaredToken(block, name);
    if (!value) throw new Error(`Unresolved color: ${declaration}`);
    return parseHexColor(value);
  }
  const foreground = tokenColor(declarationInRule(css, "primary", "color"));
  const background = tokenColor(declarationInRule(css, "primary", "background"));
  expect(contrastRatio(foreground, background), `${theme} normal contrast`).toBeGreaterThanOrEqual(4.5);

  // Read the actual enabled hover rule, not a separately chosen test palette.
  const hover = declarationInRule(
    css,
    'primary:hover:not\\(:disabled\\):not\\(\\[aria-disabled="true"\\]\\)',
    "background",
  );
  const mix = /^color-mix\(in oklab, (var\(--[\w-]+\)) (\d+)%, (var\(--[\w-]+\))\)$/.exec(hover ?? "");
  if (!mix) throw new Error(`Unsupported hover color: ${hover}`);
  const hoverBackground = oklabMix(tokenColor(mix[1]), tokenColor(mix[3]), Number(mix[2]) / 100);
  expect(contrastRatio(foreground, hoverBackground), `${theme} hover contrast`).toBeGreaterThanOrEqual(4.5);
  expect(hoverBackground).not.toEqual(background);

  // Pressed is a further step from the same two tokens: still AA, and
  // distinct from both resting and hover.
  const pressed = declarationInRule(
    css,
    'primary:active:not\\(:disabled\\):not\\(\\[aria-disabled="true"\\]\\)',
    "background",
  );
  const pressedMix = /^color-mix\(in oklab, (var\(--[\w-]+\)) (\d+)%, (var\(--[\w-]+\))\)$/.exec(pressed ?? "");
  if (!pressedMix) throw new Error(`Unsupported pressed color: ${pressed}`);
  const pressedBackground = oklabMix(tokenColor(pressedMix[1]), tokenColor(pressedMix[3]), Number(pressedMix[2]) / 100);
  expect(contrastRatio(foreground, pressedBackground), `${theme} pressed contrast`).toBeGreaterThanOrEqual(4.5);
  expect(pressedBackground).not.toEqual(background);
  expect(pressedBackground).not.toEqual(hoverBackground);
});

// --on-accent is the text and glyph role on a solid --accent fill (the
// primary button, the agent's mark). The accent turns from a deep indigo in
// light to a pale one in dark, so the role turns with it; this pins the pair
// itself rather than any one widget's use of it. The fill must also stand
// off the grounds it sits on (3:1, the non-text bar) or the filled action
// would dissolve into the page.
test.each(THEME_BLOCKS)(
  "--on-accent clears 4.5:1 on --accent, and the fill stands off its grounds, in $name",
  (theme) => {
    const accent = parseHexColor(resolvedTokenColor(theme.block, "--accent"));
    const onAccent = parseHexColor(resolvedTokenColor(theme.block, "--on-accent"));
    expect(contrastRatio(onAccent, accent), `${theme.name} --on-accent on --accent`).toBeGreaterThanOrEqual(4.5);
    for (const groundName of ["--surface-0", "--surface-canvas", "--surface-1"]) {
      const ground = parseHexColor(resolvedTokenColor(theme.block, groundName));
      expect(contrastRatio(accent, ground), `${theme.name} --accent on ${groundName}`).toBeGreaterThanOrEqual(3);
    }
  },
);

// --accent-fill / --on-fill is the theme-invariant brand indigo fill with
// white text (user message bubbles on both clients, and filled native actions).
// Unlike --accent/--on-accent, dark mode keeps the deep indigo so white text
// still clears 4.5:1 while the fill stays distinct from both light and dark
// grounds.
test.each(THEME_BLOCKS)(
  "--on-fill clears 4.5:1 on --accent-fill, stays white, and the fill stands off its grounds in $name",
  (theme) => {
    const accentFillHex = resolvedTokenColor(theme.block, "--accent-fill");
    const onFillHex = resolvedTokenColor(theme.block, "--on-fill");
    expect(onFillHex).toBe("#FFFFFF");
    const accentFill = parseHexColor(accentFillHex);
    const onFill = parseHexColor(onFillHex);
    expect(contrastRatio(onFill, accentFill), `${theme.name} --on-fill on --accent-fill`).toBeGreaterThanOrEqual(4.5);
    for (const groundName of ["--surface-0", "--surface-canvas", "--surface-1"]) {
      const ground = parseHexColor(resolvedTokenColor(theme.block, groundName));
      expect(contrastRatio(accentFill, ground), `${theme.name} --accent-fill on ${groundName}`).toBeGreaterThanOrEqual(
        3,
      );
    }
  },
);

test("the four -ink companions clear 4.5:1 on their theme's lightest text grounds", () => {
  const themes = [
    {
      name: "dark",
      block: extractBlock(TOKENS_CSS, /(?:^|\n):root(?:\s*,\s*\[data-theme="dark"\])?\s*\{/),
      grounds: ["--surface-2", "--hover-1"],
    },
    {
      name: "light",
      block: extractBlock(TOKENS_CSS, /\[data-theme="light"\][^{]*\{/),
      grounds: ["--surface-0", "--surface-1"],
    },
  ];
  for (const theme of themes) {
    const surface1 = declaredToken(theme.block, "--surface-1");
    expect(surface1, `${theme.name} declares --surface-1`).toBeDefined();
    for (const family of ["attention", "alive", "danger", "accent"]) {
      const ink = declaredToken(theme.block, `--${family}-ink`);
      expect(ink, `${theme.name} declares --${family}-ink`).toBeDefined();
      const bareHue = declaredToken(theme.block, `--${family}`);
      expect(bareHue, `${theme.name} declares --${family}`).toBeDefined();
      if (!ink || !bareHue || !surface1) continue;
      const grounds: [string, RGB][] = theme.grounds.map((groundName) => {
        const ground = declaredToken(theme.block, groundName);
        expect(ground, `${theme.name} declares ${groundName}`).toBeDefined();
        return [groundName, parseHexColor(ground!)];
      });
      // The hue's own -bg tint (15% oklab mix into --surface-1) is the
      // ground -ink text most often sits on: chip/badge/toast fills.
      grounds.push([`--${family}-bg`, oklabMix(parseHexColor(bareHue), parseHexColor(surface1), 0.15)]);
      for (const [groundName, ground] of grounds) {
        const ratio = contrastRatio(parseHexColor(ink), ground);
        expect(ratio, `${theme.name} --${family}-ink on ${groundName}`).toBeGreaterThanOrEqual(4.5);
      }
    }
  }
});

test("FormRow error text uses the -ink companion, not the bare hue", () => {
  const css = STYLESHEETS["widgets/formrow/formrow.module.css"];
  if (!css) throw new Error("Missing formrow stylesheet");
  expect(declarationInRule(css, "errorText", "color")).toBe("var(--danger-ink)");
});

// --ink-low is documented as placeholder/disabled/timestamp ink, but 96
// text rules set it as `color` (docs/web-ui/typography-spacing-critique-
// 2026-09-06.md finding 7). It therefore has to clear AA on the two grounds
// text actually sits on in each theme, the same bar the -ink companions meet.
// --ink-mid carries demoted body text (the tool row's .demoted summary, kata
// rdry), so it is held to the same bar.
test("--ink-low and --ink-mid clear 4.5:1 on the page and pane surfaces in both themes", () => {
  const themes = [
    { name: "dark", block: extractBlock(TOKENS_CSS, /(?:^|\n):root(?:\s*,\s*\[data-theme="dark"\])?\s*\{/) },
    { name: "light", block: extractBlock(TOKENS_CSS, /\[data-theme="light"\][^{]*\{/) },
  ];
  for (const theme of themes) {
    for (const inkName of ["--ink-low", "--ink-mid"]) {
      const ink = declaredToken(theme.block, inkName);
      expect(ink, `${theme.name} declares ${inkName}`).toBeDefined();
      for (const groundName of ["--surface-0", "--surface-1"]) {
        const ground = declaredToken(theme.block, groundName);
        expect(ground, `${theme.name} declares ${groundName}`).toBeDefined();
        if (!ink || !ground) continue;
        const ratio = contrastRatio(parseHexColor(ink), parseHexColor(ground));
        expect(ratio, `${theme.name} ${inkName} on ${groundName}`).toBeGreaterThanOrEqual(4.5);
      }
    }
  }
});

test("the selection wash is visibly distinct from the page in both themes", () => {
  const themes = [
    { name: "dark", block: extractBlock(TOKENS_CSS, /(?:^|\n):root(?:\s*,\s*\[data-theme="dark"\])?\s*\{/) },
    { name: "light", block: extractBlock(TOKENS_CSS, /\[data-theme="light"\][^{]*\{/) },
  ];
  for (const theme of themes) {
    const accent = declaredToken(theme.block, "--accent");
    const surface1 = declaredToken(theme.block, "--surface-1");
    const surface0 = declaredToken(theme.block, "--surface-0");
    const declared = declaredToken(theme.block, "--selection-bg");
    expect(accent).toBeDefined();
    expect(surface1).toBeDefined();
    expect(surface0).toBeDefined();
    expect(declared).toBeDefined();
    if (!accent || !surface1 || !surface0 || !declared) continue;
    const percentage = /var\(--accent\) (\d+)%, var\(--surface-1\)/.exec(declared);
    expect(percentage, `${theme.name} selection mix`).not.toBeNull();
    if (!percentage) continue;
    const wash = oklabMix(parseHexColor(accent), parseHexColor(surface1), Number(percentage[1]) / 100);
    expect(contrastRatio(wash, parseHexColor(surface0)), `${theme.name} selection vs page`).toBeGreaterThanOrEqual(1.4);
  }
});

// --- (d) z-index values must use the token ladder ----------------------
//
// Every z-index in the app comes from the token ladder (--z-raised, --z-sticky-bar,
// --z-dialog, --z-menu, --z-tooltip, --z-toast) to keep stacking context
// predictable and conflict-free. Raw integers are banned except for 0 (reset)
// and auto (default).

const Z_INDEX_RE = /z-index\s*:\s*([^;}]+)/gi;
const Z_INDEX_VALUE_RE = /^(var\(--z-[a-z0-9-]+\)|0|auto)$/;

function zIndexViolations(cssText: string): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const match of withoutComments.matchAll(Z_INDEX_RE)) {
    const value = match[1]!.trim();
    if (!Z_INDEX_VALUE_RE.test(value)) {
      violations.push(value);
    }
  }
  return violations;
}

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} uses only tokenized z-index values`, () => {
    expect(zIndexViolations(text)).toEqual([]);
  });
}

test("catches a bare z-index integer", () => {
  expect(zIndexViolations(".a { z-index: 1020; }")).toEqual(["1020"]);
  expect(zIndexViolations(".a { z-index: 999; }")).toEqual(["999"]);
});

test("allows var(--z-*) token references", () => {
  expect(zIndexViolations(".a { z-index: var(--z-menu); }")).toEqual([]);
  expect(zIndexViolations(".a { z-index: var(--z-tooltip); }")).toEqual([]);
});

test("allows 0 and auto for z-index", () => {
  expect(zIndexViolations(".a { z-index: 0; }")).toEqual([]);
  expect(zIndexViolations(".a { z-index: auto; }")).toEqual([]);
});

test("does not flag z-index mentioned only in a comment", () => {
  expect(zIndexViolations("/* z-index: 999; */ .a { position: relative; }")).toEqual([]);
});

// --- (e) focus ring must use token, not hand-rolled geometry -----------
//
// THE focus treatment: every :focus-visible ring is `outline: var(--focus-ring)`
// or `var(--focus-ring-danger)` for destructive controls. Hand-rolled rings
// are banned in every form they've been written: outline shorthands carrying
// their own length + line style, the outline longhands, and the retired
// inset-ring box-shadow hack (an inset spread-only shadow in any color, or a
// shadow colored with bare --accent/--danger).
//
// TWO exact-path exceptions, each scoped to its exact path so a same-named
// stylesheet elsewhere cannot ride along on it:
// - shell/palette/commandpalette.module.css keeps a deliberate quiet 2px
//   var(--accent-edge) ring on `.input:focus` — a full-strength --focus-ring
//   on a text input you are actively typing in is louder than the palette
//   wants, and --accent-edge (40% accent) is the sanctioned muted mix.
// - widgets/dropzone/dropzone.module.css draws a 2px DASHED var(--accent)
//   outline as its drag-target affordance — that outline is drop-here
//   signage, not a focus ring, and dashed is what distinguishes it from one.
//   The checker can't tell signage from rings, so the deviation is recorded
//   here where it's visible instead of loosened out of the regex.

const FOCUS_RING_EXCEPTIONS = new Set([
  "shell/palette/commandpalette.module.css",
  "widgets/dropzone/dropzone.module.css",
]);

function focusRingViolations(cssText: string): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");

  // Hand-rolled ring geometry in an outline shorthand: any explicit length
  // plus any line style, in either order ("2px solid", "solid 2px", "2px
  // dashed", "0.125rem solid" — two independent tests so ordering and unit
  // can't dodge the check). var(--focus-ring*) and none carry neither a
  // length nor a style keyword, so they pass untouched.
  const outlineRe = /outline\s*:\s*([^;}]+)/gi;
  const OUTLINE_LENGTH_RE = /\b[\d.]+(px|rem|em)\b/i;
  const OUTLINE_STYLE_RE = /\b(solid|dashed|dotted|double)\b/i;
  for (const match of withoutComments.matchAll(outlineRe)) {
    const value = match[1]!.trim();
    if (OUTLINE_LENGTH_RE.test(value) && OUTLINE_STYLE_RE.test(value)) {
      violations.push(`outline: ${value}`);
    }
  }

  // The outline longhands are how a hand-rolled ring evades the shorthand
  // scan piecemeal; there is no sanctioned use of any of them.
  const outlineLonghandRe = /outline-(width|style|color)\s*:\s*([^;}]+)/gi;
  for (const match of withoutComments.matchAll(outlineLonghandRe)) {
    violations.push(`outline-${match[1]}: ${match[2]!.trim()}`);
  }

  // The retired inset-ring hack, both ways it was ever written: an inset
  // spread-only shadow (any color — `inset 0 0 0 2px <anything>` is a ring
  // by construction), or a shadow colored with the bare interaction hues.
  // The hue test requires the exact token — var(--accent-bg)/-edge mixes in
  // a shadow are legitimate tinting, not a ring.
  const boxShadowRe = /box-shadow\s*:\s*([^;}]+)/gi;
  const INSET_RING_RE = /\binset\s+0\s+0\s+0\s+[\d.]/i;
  const BARE_HUE_RE = /var\(\s*--(accent|danger)\s*\)/i;
  for (const match of withoutComments.matchAll(boxShadowRe)) {
    const value = match[1]!.trim();
    if (INSET_RING_RE.test(value) || BARE_HUE_RE.test(value)) {
      violations.push(`box-shadow: ${value}`);
    }
  }

  return violations;
}

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} uses token focus rings, not hand-rolled geometry`, () => {
    if (FOCUS_RING_EXCEPTIONS.has(path)) return;
    expect(focusRingViolations(text)).toEqual([]);
  });
}

test("the focus-ring exceptions are scoped to their exact paths", () => {
  expect(FOCUS_RING_EXCEPTIONS.has("shell/palette/commandpalette.module.css")).toBe(true);
  expect(FOCUS_RING_EXCEPTIONS.has("widgets/dropzone/dropzone.module.css")).toBe(true);
  // A same-named decoy elsewhere must still go through the normal check.
  expect(FOCUS_RING_EXCEPTIONS.has("widgets/commandpalette.module.css")).toBe(false);
  expect(FOCUS_RING_EXCEPTIONS.has("shell/commandpalette.module.css")).toBe(false);
  expect(FOCUS_RING_EXCEPTIONS.has("panes/spawn/dropzone.module.css")).toBe(false);
  expect(FOCUS_RING_EXCEPTIONS.has("dropzone.module.css")).toBe(false);
});

test("catches a hand-rolled outline ring with px + solid", () => {
  const violations1 = focusRingViolations(".a:focus-visible { outline: 2px solid var(--accent); }");
  expect(violations1.length).toBeGreaterThan(0);
  expect(violations1[0]).toMatch(/^outline:/);
  const violations2 = focusRingViolations(".a:focus-visible { outline: 3px solid red; }");
  expect(violations2.length).toBeGreaterThan(0);
  expect(violations2[0]).toMatch(/^outline:/);
});

test("allows var(--focus-ring) outline", () => {
  expect(focusRingViolations(".a:focus-visible { outline: var(--focus-ring); }")).toEqual([]);
  expect(focusRingViolations(".a:focus-visible { outline: var(--focus-ring-danger); }")).toEqual([]);
});

test("allows outline: none", () => {
  expect(focusRingViolations(".a { outline: none; }")).toEqual([]);
});

test("catches ring geometry regardless of value order, unit, or line style", () => {
  expect(focusRingViolations(".a:focus-visible { outline: solid 2px var(--accent); }").length).toBe(1);
  expect(focusRingViolations(".a:focus-visible { outline: 2px dashed var(--accent); }").length).toBe(1);
  expect(focusRingViolations(".a:focus-visible { outline: 0.125rem solid var(--accent); }").length).toBe(1);
});

test("catches outline longhands outright", () => {
  expect(focusRingViolations(".a { outline-width: 2px; }")).toEqual(["outline-width: 2px"]);
  expect(focusRingViolations(".a { outline-style: solid; }")).toEqual(["outline-style: solid"]);
  expect(focusRingViolations(".a { outline-color: var(--accent); }")).toEqual(["outline-color: var(--accent)"]);
});

test("catches an inset spread-only ring in any color", () => {
  expect(focusRingViolations(".a { box-shadow: inset 0 0 0 2px var(--ink-hi); }").length).toBe(1);
  expect(focusRingViolations(".a { box-shadow: inset 0 0 0 1px var(--edge); }").length).toBe(1);
});

test("allows -bg/-edge hue mixes in a box-shadow (tinting, not a ring)", () => {
  expect(focusRingViolations(".a { box-shadow: 0 4px 16px var(--accent-bg); }")).toEqual([]);
  expect(focusRingViolations(".a { box-shadow: 0 4px 16px var(--danger-edge); }")).toEqual([]);
});

test("catches box-shadow with var(--accent) or var(--danger)", () => {
  const violations1 = focusRingViolations(".a { box-shadow: inset 0 0 0 2px var(--accent); }");
  expect(violations1.length).toBeGreaterThan(0);
  expect(violations1[0]).toMatch(/^box-shadow:/);
  const violations2 = focusRingViolations(".a { box-shadow: inset 0 0 0 2px var(--danger); }");
  expect(violations2.length).toBeGreaterThan(0);
  expect(violations2[0]).toMatch(/^box-shadow:/);
});

test("allows box-shadow with token shadow values", () => {
  expect(focusRingViolations(".a { box-shadow: var(--shadow-overlay); }")).toEqual([]);
  expect(focusRingViolations(".a { box-shadow: var(--shadow-modal); }")).toEqual([]);
});

test("does not flag outline or box-shadow mentioned only in comments", () => {
  expect(focusRingViolations("/* outline: 2px solid red; */ .a { position: relative; }")).toEqual([]);
  expect(focusRingViolations("/* box-shadow: inset 0 0 0 2px var(--accent); */ .a { color: red; }")).toEqual([]);
});

// --- (f) a focus ring must survive scroll-into-view ---------------------
//
// A keyboard scroll-into-view aligns the focused box flush with the
// scrollport edge; the ring paints OUTSIDE that box, so it clips unless the
// scroll margin covers the ring's reach. One global :focus-visible rule in
// global.css owns that margin (issue #5578); it must stay larger than every
// positive outline-offset plus the ring width, with a sub-pixel rounding
// allowance - an exact-reach margin still clipped by a measured 1/64px.
const GLOBAL_CSS = STYLESHEETS["styles/global.css"]!;

function cssPxToken(cssText: string, name: string): number {
  const value = declaredToken(cssText, name);
  const match = value === undefined ? null : /^([\d.]+)px$/.exec(value);
  if (!match) throw new Error(`token-contract: ${name} is not declared in px`);
  return Number(match[1]);
}

const RING_WIDTH_PX = cssPxToken(TOKENS_CSS, "--focus-ring-width");
const RING_SCROLL_MARGIN_PX = cssPxToken(TOKENS_CSS, "--focus-ring-scroll-margin");

function scrollMarginViolations(cssText: string): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const match of withoutComments.matchAll(/\{([^{}]*)\}/g)) {
    const body = match[1]!;
    if (!/outline\s*:\s*var\(--focus-ring(?:-danger)?\)/.test(body)) continue;
    const offset = /outline-offset\s*:\s*(-?[\d.]+)px/.exec(body);
    if (!offset) continue;
    const value = Number(offset[1]);
    // A negative offset draws the ring inside the box, so it cannot clip at
    // the scrollport edge.
    if (value < 0) continue;
    if (value + RING_WIDTH_PX >= RING_SCROLL_MARGIN_PX) violations.push(`outline-offset: ${offset[1]}px`);
  }
  return violations;
}

test("global.css applies the ring scroll margin to every focus-visible element", () => {
  expect(/:focus-visible\s*\{[^}]*scroll-margin:\s*var\(--focus-ring-scroll-margin\)/.test(GLOBAL_CSS)).toBe(true);
});

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} keeps positive ring offsets inside the scroll margin`, () => {
    expect(scrollMarginViolations(text), path).toEqual([]);
  });
}

test("the ring scroll margin exceeds the ring width and every positive offset", () => {
  expect(RING_SCROLL_MARGIN_PX).toBeGreaterThan(RING_WIDTH_PX);
  // The largest positive outline-offset in the tree is 2px; the margin must
  // cover that plus the ring width with room for scroll rounding.
  expect(RING_SCROLL_MARGIN_PX - RING_WIDTH_PX).toBeGreaterThan(2);
});

test("catches a positive offset whose ring would reach the scrollport edge", () => {
  const violations = scrollMarginViolations(".a:focus-visible { outline: var(--focus-ring); outline-offset: 6px; }");
  expect(violations).toEqual(["outline-offset: 6px"]);
});

test("allows negative and covered ring offsets", () => {
  expect(scrollMarginViolations(".a:focus-visible { outline: var(--focus-ring); outline-offset: -2px; }")).toEqual([]);
  expect(
    scrollMarginViolations(".a:focus-visible { outline: var(--focus-ring-danger); outline-offset: 2px; }"),
  ).toEqual([]);
});

test("ignores outlines that are not the focus-ring token", () => {
  expect(scrollMarginViolations(".a { outline: 2px dashed var(--accent); outline-offset: 8px; }")).toEqual([]);
});

// --- (g) every bare var(--token) resolves to a declared property --------
//
// `var(--radius-sm)` shipped in two rules - composer.module.css:65 and
// currentwork.module.css:81 (docs/web-ui/typography-spacing-critique-
// 2026-09-06.md, "Bugs found on the way"): --radius-sm was never a token,
// so the attachment tile rendered square and nothing said a word. CSS
// resolves an undeclared var() to the property's initial value and moves
// on - no error, no warning, and nothing in a screenshot that looks
// obviously wrong.
//
// Only the FALLBACK-LESS form is a violation: `var(--x, 4px)` is a
// deliberate, self-documenting default (streamingtext.module.css uses it
// for the prose hooks), so the scan only matches a var() whose token name
// is followed straight by `)`.
//
// The declared set is the union over EVERY stylesheet, not tokens.css
// alone - modules legitimately declare their own local custom properties
// (--textarea-min-lines in textarea, --sheet-inline-size in sheet) and set
// them on a nested selector or inside a media query. For the same reason
// this is the one mechanism here that also scans tokens.css, which both
// declares and references (--focus-ring composes var(--accent)): a
// dangling reference there breaks a rule exactly the same way.
const CUSTOM_PROPERTY_DECLARATION_RE = /(--[a-zA-Z0-9-]+)\s*:/g;
const BARE_VAR_RE = /var\(\s*(--[a-zA-Z0-9-]+)\s*\)/g;

// Names no stylesheet is required to declare. Three groups, all listed
// because the check cannot tell "nothing declares this" from "nothing
// declares this yet":
//   - JS writes it, as an inline style or a setProperty call, so no
//     stylesheet ever declares it: --keyboard-inset (shell/
//     useKeyboardInset.ts), --rail-width (shell/rail/RailResizeHandle.tsx),
//     --fill (Meter paints its fill width), --menu-inline-pad and
//     --menu-row-inline-pad (Menu sets them on the popup from its variant).
//   - A theming hook a container sets to retint the content it owns:
//     --markdown-ink, --prose-ink. (--prose-font-size left this set when the
//     reading-surface hosts began declaring it; the declarer guardrail test
//     below owns that contract now.)
//   - Declared today only under a media query or an attribute selector
//     (--tap-min, --density-scale, --font-scale). The declaration scan
//     picks those up anyway; they are named here so this check never
//     silently depends on where that one declaration happens to live.
const UNDECLARED_BY_DESIGN = new Set([
  "--keyboard-inset",
  "--rail-width",
  "--docked-composer-action-center", // alignCreateWithComposer publishes it with the rail's layout attribute.
  "--fill",
  "--menu-inline-pad",
  "--menu-row-inline-pad",
  "--markdown-ink",
  "--prose-ink",
  "--tap-min",
  "--density-scale",
  "--font-scale",
]);

const DECLARED_CUSTOM_PROPERTIES = new Set<string>();
// --prose-font-size and --markdown-heading-size declarers, path -> declared
// values, collected by the same comment-stripped walk that builds
// DECLARED_CUSTOM_PROPERTIES: the host-contract guardrail tests below assert
// on these maps instead of re-scanning the tree.
const PROSE_PIN_DECLARERS = new Map<string, string[]>();
const HEADING_RAMP_DECLARERS = new Map<string, string[]>();
const HOST_CONTRACT_DECLARERS: Record<string, Map<string, string[]>> = {
  "--prose-font-size": PROSE_PIN_DECLARERS,
  "--markdown-heading-size": HEADING_RAMP_DECLARERS,
};
for (const [path, text] of Object.entries(STYLESHEETS)) {
  const withoutComments = text.replace(COMMENT_RE, " ");
  for (const match of withoutComments.matchAll(CUSTOM_PROPERTY_DECLARATION_RE)) {
    DECLARED_CUSTOM_PROPERTIES.add(match[1]!);
    const declarers = HOST_CONTRACT_DECLARERS[match[1]!];
    if (declarers === undefined) continue;
    const values = declarers.get(path) ?? [];
    values.push(
      withoutComments
        .slice(match.index + match[0].length)
        .split(/[;}]/)[0]!
        .trim(),
    );
    declarers.set(path, values);
  }
}

function undefinedTokenViolations(
  cssText: string,
  declared: ReadonlySet<string> = DECLARED_CUSTOM_PROPERTIES,
): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const match of withoutComments.matchAll(BARE_VAR_RE)) {
    const name = match[1]!;
    // dockview declares its own --dv-* theme properties inside the library;
    // shell/dockview-theme.css only ever overrides and composes them.
    if (name.startsWith("--dv-")) continue;
    if (UNDECLARED_BY_DESIGN.has(name)) continue;
    if (!declared.has(name)) violations.push(name);
  }
  return violations;
}

for (const [path, text] of Object.entries(STYLESHEETS)) {
  test(`${path} references only declared custom properties`, () => {
    expect(undefinedTokenViolations(text)).toEqual([]);
  });
}

// --prose-font-size is the Markdown widget's reading-step pin (see
// widgets/markdown/markdown.module.css): a surface declares it ONLY to keep
// the shared prose step where the widget's 1em fallback would otherwise
// inherit the host's own size. Three reading surfaces own it today - the agent
// message (.bubble), the user message (.body), and the doc pane (.markdown).
// Every other Markdown host composes with its host by design; a new declaration
// means a new reading surface, and that decision belongs in this list, not in a
// module quietly. The value assertion keeps "who" and "what" in one guard.
test("--prose-font-size is declared only by reading-surface hosts, at the prose step", () => {
  expect([...PROSE_PIN_DECLARERS.keys()].sort()).toEqual([
    "panes/doc/docpane.module.css",
    "panes/session/transcript/messages/agentmessageitem.module.css",
    "panes/session/transcript/messages/usermessageitem.module.css",
  ]);
  for (const values of PROSE_PIN_DECLARERS.values()) {
    expect(values).toEqual(["var(--font-size-prose)"]);
  }
});

// --markdown-heading-size is the Markdown widget's caption-sized-host opt-out
// from the document heading ramp (see widgets/markdown/markdown.module.css):
// a host declares it ONLY when it renders the widget at caption size, and its
// value is h3's own composed step - read from the widget's h3 rule here, so a
// host cannot drift from it in a jsdom-only run. A new declaration means a
// new caption-sized host, and that decision belongs in this list, not in a
// module quietly. Reading surfaces declare nothing, so their ramp is
// untouched - the unset property is the document ramp.
test("--markdown-heading-size is declared only by caption-sized Markdown hosts, at the h3 step", () => {
  expect([...HEADING_RAMP_DECLARERS.keys()].sort()).toEqual([
    "panes/session/chrome/taskspanel.module.css",
    "panes/session/composer/askDock/askquestioncard.module.css",
    "panes/session/transcript/tools/askuser.module.css",
    "widgets/markdown/markdown.module.css",
  ]);
  const markdownCss = (STYLESHEETS["widgets/markdown/markdown.module.css"] ?? "").replace(COMMENT_RE, " ");
  const h3Step = markdownCss.match(/\.root h3\s*\{[^}]*?font-size:\s*([^;]+);/)?.[1]?.trim() ?? "";
  expect(h3Step).not.toBe("");
  for (const [path, values] of HEADING_RAMP_DECLARERS) {
    for (const value of values) {
      expect(value, path).toEqual(h3Step);
    }
  }
});

test("the declared set spans module-local custom properties, not just tokens.css", () => {
  expect(DECLARED_CUSTOM_PROPERTIES.has("--space-4")).toBe(true);
  expect(DECLARED_CUSTOM_PROPERTIES.has("--textarea-min-lines")).toBe(true);
  expect(DECLARED_CUSTOM_PROPERTIES.has("--sheet-inline-size")).toBe(true);
  // The shipped bug's name: referenced twice, declared nowhere, ever.
  expect(DECLARED_CUSTOM_PROPERTIES.has("--radius-sm")).toBe(false);
});

// --dock-clearance is the home-indicator band every dock keeps its content
// clear of. The name-level scan above passes on a declaration with any value,
// including an empty one, so a broken value would silently reduce every dock's
// padding to its bare spacing step; several docks read the token on its own,
// with no step to fall back to. This pins the value itself, and the keyboard
// term in it: the band must yield to the on-screen keyboard rather than pad
// under it.
test("--dock-clearance is the keyboard-yielding home-indicator band", () => {
  const declaration = TOKENS_CSS.match(/--dock-clearance:\s*([^;]+);/)?.[1]
    ?.replace(/\s+/g, " ")
    .trim();
  expect(declaration).toBe("max(0px, env(safe-area-inset-bottom) - var(--keyboard-inset, 0px))");
});

test("catches a fallback-less var() naming an undeclared token", () => {
  const declared = new Set(["--radius-chip"]);
  expect(undefinedTokenViolations(".tile { border-radius: var(--radius-sm); }", declared)).toEqual(["--radius-sm"]);
  expect(undefinedTokenViolations(".a { color: var(--edge-hi); }", declared)).toEqual(["--edge-hi"]);
});

test("allows a var() that carries its own fallback", () => {
  expect(undefinedTokenViolations(".tile { border-radius: var(--radius-sm, 4px); }", new Set())).toEqual([]);
  // A token used as another var()'s fallback is itself fallback-less, so it
  // still has to resolve - that nested reference is the one that renders
  // when the outer name is unset.
  const declared = new Set(["--font-size-body"]);
  expect(undefinedTokenViolations(".a { font-size: var(--prose-size, var(--font-size-body)); }", declared)).toEqual([]);
  expect(undefinedTokenViolations(".a { font-size: var(--prose-size, var(--font-size-gone)); }", declared)).toEqual([
    "--font-size-gone",
  ]);
});

test("allows dockview's own --dv-* properties and the runtime-set names", () => {
  expect(undefinedTokenViolations(".dockview-theme-evener { --dv-tab-bg: var(--dv-foo); }", new Set())).toEqual([]);
  expect(undefinedTokenViolations(".fill { width: var(--fill); }", new Set())).toEqual([]);
  expect(undefinedTokenViolations(".shell { padding-bottom: var(--keyboard-inset); }", new Set())).toEqual([]);
});

test("does not flag a var() named only in a comment", () => {
  const declared = new Set(["--radius-chip"]);
  expect(
    undefinedTokenViolations("/* was var(--radius-sm) */ .tile { border-radius: var(--radius-chip); }", declared),
  ).toEqual([]);
});

// --- (h) type sizes come from the ramp, never from a px literal ---------
//
// The critique counted 18 literal px font-sizes outside tokens.css - 9px,
// 10.5px, 11px x8, 11.5px x2, 12px x2, 13px x2, 16px x2 (docs/web-ui/
// typography-spacing-critique-2026-09-06.md, "Literal (off-ramp) sizes").
// An off-ramp size ignores --font-scale, so the Settings text-size control
// silently does not move that text, and it puts a size on screen the ramp
// never agreed to.
//
// Relative units are not literals in this sense and stay legal: `0.86em`
// on inline code sizes it against whatever line it sits in and rides the
// ramp with that line, as do `%` and `inherit`. Only a px number in the
// value fails - including one hidden inside a calc(), which is how a
// literal would otherwise slip past while still looking tokenized.
const FONT_SIZE_RE = /font-size\s*:\s*([^;}]+)/gi;
const PX_LITERAL_RE = /\b[\d.]+px\b/i;

function literalFontSizeViolations(cssText: string): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const match of withoutComments.matchAll(FONT_SIZE_RE)) {
    const value = match[1]!.trim();
    if (PX_LITERAL_RE.test(value)) violations.push(value);
  }
  return violations;
}

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} sizes type from the ramp, not a px literal`, () => {
    expect(literalFontSizeViolations(text)).toEqual([]);
  });
}

test("catches a literal px font-size", () => {
  expect(literalFontSizeViolations(".a { font-size: 11px; }")).toEqual(["11px"]);
  expect(literalFontSizeViolations(".a { font-size: 10.5px; }")).toEqual(["10.5px"]);
});

test("catches a px literal hidden inside a calc()", () => {
  expect(literalFontSizeViolations(".a { font-size: calc(12px * var(--font-scale)); }")).toEqual([
    "calc(12px * var(--font-scale))",
  ]);
});

test("allows ramp tokens, inherit, and relative units", () => {
  expect(literalFontSizeViolations(".a { font-size: var(--font-size-ui); }")).toEqual([]);
  expect(literalFontSizeViolations(".a { font-size: var(--font-size-caption); }")).toEqual([]);
  expect(literalFontSizeViolations(".a { font-size: 0.86em; }")).toEqual([]);
  expect(literalFontSizeViolations(".a { font-size: 1em; }")).toEqual([]);
  expect(literalFontSizeViolations(".a { font-size: 90%; }")).toEqual([]);
  expect(literalFontSizeViolations(".a { font-size: inherit; }")).toEqual([]);
});

test("does not flag a px font-size mentioned only in a comment", () => {
  expect(literalFontSizeViolations("/* was font-size: 11px */ .a { font-size: var(--font-size-caption); }")).toEqual(
    [],
  );
});

// --- (i) tracking comes from one of the two tracking tokens -------------
//
// The critique found five hand-written tracking values in use at once
// (-0.02em, 0.02em x4, 0.04em x5, 0.05em x2, 0.08em x7) doing two jobs
// between them. The ramp settles it at two tokens, one per job:
// --tracking-display (-0.02em) tightens semibold titles, --tracking-eyebrow
// (0.06em) opens THE uppercase eyebrow. `inherit` and `normal` are the two
// ways to say "no tracking of my own", and stay legal.
const LETTER_SPACING_RE = /letter-spacing\s*:\s*([^;}]+)/gi;
const TRACKING_VALUE_RE = /^(var\(--tracking-(?:display|eyebrow)\)|inherit|normal)$/;

function trackingViolations(cssText: string): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const match of withoutComments.matchAll(LETTER_SPACING_RE)) {
    const value = match[1]!.trim();
    if (!TRACKING_VALUE_RE.test(value)) violations.push(value);
  }
  return violations;
}

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} tracks type with a tracking token`, () => {
    expect(trackingViolations(text)).toEqual([]);
  });
}

test("catches a hand-written tracking value", () => {
  expect(trackingViolations(".a { letter-spacing: 0.04em; }")).toEqual(["0.04em"]);
  expect(trackingViolations(".a { letter-spacing: 0.05em; }")).toEqual(["0.05em"]);
  expect(trackingViolations(".a { letter-spacing: -0.02em; }")).toEqual(["-0.02em"]);
});

test("allows the two tracking tokens and the two opt-outs", () => {
  expect(trackingViolations(".a { letter-spacing: var(--tracking-display); }")).toEqual([]);
  expect(trackingViolations(".a { letter-spacing: var(--tracking-eyebrow); }")).toEqual([]);
  expect(trackingViolations(".a { letter-spacing: inherit; }")).toEqual([]);
  expect(trackingViolations(".a { letter-spacing: normal; }")).toEqual([]);
});

test("does not flag letter-spacing mentioned only in a comment", () => {
  expect(trackingViolations("/* letter-spacing: 0.04em; */ .a { color: var(--ink-mid); }")).toEqual([]);
});

// --- (j) uppercase means the whole eyebrow recipe -----------------------
//
// Uppercase is the app's ONE eyebrow: caption size, --tracking-eyebrow, at
// most two words, never a sentence. The critique found 21 uppercase rules
// disagreeing about all three of size, tracking and ink (docs/web-ui/
// typography-spacing-critique-2026-09-06.md finding 4). Uppercase at body
// size with default tracking is just shouting; uppercase in --ink-low is
// shouting quietly, which is the worst of both.
//
// This supersedes the interim copy of the check that lived in
// rhythm.test.ts while the uppercase sites were being fixed.
//
// The block regex matches innermost brace pairs, so a rule nested inside a
// media query is checked as itself and the wrapper is skipped - the recipe
// is a property of the rule, not of what surrounds it.
const RULE_BLOCK_RE = /\{([^{}]*)\}/g;
const UPPERCASE_RE = /text-transform\s*:\s*uppercase/;
const CAPTION_SIZE_RE = /font-size\s*:\s*var\(--font-size-caption\)/;
const EYEBROW_TRACKING_RE = /letter-spacing\s*:\s*var\(--tracking-eyebrow\)/;
const INK_LOW_TEXT_RE = /color\s*:\s*var\(--ink-low\)/;

function eyebrowRecipeViolations(cssText: string): string[] {
  const violations: string[] = [];
  const withoutComments = cssText.replace(COMMENT_RE, " ");
  for (const block of withoutComments.matchAll(RULE_BLOCK_RE)) {
    const body = block[1]!;
    if (!UPPERCASE_RE.test(body)) continue;
    if (!CAPTION_SIZE_RE.test(body)) violations.push("uppercase without caption size");
    if (!EYEBROW_TRACKING_RE.test(body)) violations.push("uppercase without eyebrow tracking");
    if (INK_LOW_TEXT_RE.test(body)) violations.push("uppercase in --ink-low");
  }
  return violations;
}

for (const [path, text] of OTHER_STYLESHEETS) {
  test(`${path} writes every uppercase rule as a complete eyebrow`, () => {
    expect(eyebrowRecipeViolations(text)).toEqual([]);
  });
}

test("catches an uppercase rule missing a piece of the recipe", () => {
  expect(eyebrowRecipeViolations(".a { text-transform: uppercase; letter-spacing: var(--tracking-eyebrow); }")).toEqual(
    ["uppercase without caption size"],
  );
  expect(eyebrowRecipeViolations(".a { font-size: var(--font-size-caption); text-transform: uppercase; }")).toEqual([
    "uppercase without eyebrow tracking",
  ]);
});

test("catches an uppercase rule set in --ink-low", () => {
  expect(
    eyebrowRecipeViolations(
      ".a { font-size: var(--font-size-caption); text-transform: uppercase; letter-spacing: var(--tracking-eyebrow); color: var(--ink-low); }",
    ),
  ).toEqual(["uppercase in --ink-low"]);
});

test("allows a complete eyebrow", () => {
  expect(
    eyebrowRecipeViolations(
      ".a { font-size: var(--font-size-caption); text-transform: uppercase; letter-spacing: var(--tracking-eyebrow); color: var(--ink-mid); }",
    ),
  ).toEqual([]);
});

test("ignores a rule that is not uppercase at all", () => {
  expect(eyebrowRecipeViolations(".a { text-transform: none; }")).toEqual([]);
  expect(eyebrowRecipeViolations(".a { text-transform: capitalize; font-size: var(--font-size-body); }")).toEqual([]);
  expect(eyebrowRecipeViolations(".a { color: var(--ink-low); font-size: var(--font-size-body); }")).toEqual([]);
});

test("does not flag an uppercase rule quoted only in a comment", () => {
  expect(eyebrowRecipeViolations("/* .old { text-transform: uppercase; } */ .a { color: var(--ink-mid); }")).toEqual(
    [],
  );
});
