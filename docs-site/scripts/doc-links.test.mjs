import test from "node:test";
import assert from "node:assert/strict";
import { mkdtemp, mkdir, writeFile, rm, symlink } from "node:fs/promises";
import { basename, dirname, join } from "node:path";
import os from "node:os";
import { checkDocLinks } from "./check.mjs";

async function fixture(t, files) {
  const root = await mkdtemp(join(process.env.EVENER_SCRATCH_DIR || os.tmpdir(), "doc-links-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  for (const [file, text] of Object.entries(files)) {
    await mkdir(dirname(join(root, file)), { recursive: true });
    await writeFile(join(root, file), text);
  }
  return root;
}

// problems returns what the check reports, without its wording.
async function problems(root) {
  try {
    await checkDocLinks({ root });
  } catch (error) {
    if (!error.problems) throw error;
    return error.problems.map(({ file, kind, url }) => ({ file, kind, url }));
  }
  return [];
}

const accepted = {
  "a resolving page link, fragment, anchor, image, and source line": {
    "README.md": "# Readme\n\n[guide](docs/page.md#install)\n[legacy](docs/page.md#legacy)\n",
    "docs/page.md": "# Page\n\n## Install\n\n<a id=\"legacy\"></a>\n\n[back](../README.md)\n[src](../src/a.go#L2)\n![shot](assets/shot.png)\n",
    "src/a.go": "package a\nfunc A() {}\n",
    "docs/assets/shot.png": "not a real png",
  },
  "a percent-encoded filename": {
    "docs/page.md": "# Page\n\n[two](two%20words.md)\n",
    "docs/two words.md": "# Two\n",
  },
  "links inside code fences and inline code": {
    "docs/page.md": "# Page\n\n```md\n[not a link](missing.md)\n```\n\n`[also not](missing.md)`\n",
  },
  "a link inside an HTML comment": { "docs/page.md": '# Page\n\n<!-- <a href="missing.md">missing</a> -->\n' },
  "an HTML entity in an attribute": {
    "docs/page.md": '# Page\n\n<a href="existing&#46;md">ok</a>\n',
    "docs/existing.md": "# Existing\n",
  },
  "a dated design record, which is not a current reference": {
    "docs/design/2026-01-01-plan.md": "# Plan\n\n[old](missing.md)\n",
    "docs/superpowers/plans/2026-01-01-plan.md": "# Plan\n\n[old](missing.md)\n",
  },
};
for (const [name, files] of Object.entries(accepted)) {
  test(`accepts ${name}`, async (t) => assert.deepEqual(await problems(await fixture(t, files)), []));
}

// Each row is one Markdown body, the file it is in (docs/page.md unless named),
// and the exact problems it must produce.
const rejected = [
  { name: "a same-page fragment with no matching heading", body: "[bad](#missing)", want: [["missing-fragment", "#missing"]] },
  { name: "a fragment missing from another page", body: "[gone](other.md#absent)", want: [["missing-fragment", "other.md#absent"]] },
  { name: "a missing file", body: "[gone](missing.md)", want: [["missing-target", "missing.md"]] },
  { name: "a missing file behind a link title", body: '[bad](missing.md "title")', want: [["missing-target", "missing.md"]] },
  { name: "a missing file behind a reference-style link", body: "[bad][ref]\n\n[ref]: missing.md", want: [["missing-target", "missing.md"]] },
  { name: "a single-quoted HTML anchor", body: "<a href='missing.md'>x</a>", want: [["missing-target", "missing.md"]] },
  { name: "an unquoted HTML image source", body: "<img src=missing.png>", want: [["missing-target", "missing.png"]] },
  {
    name: "a reversed source range and a line past the end",
    body: "[rev](../src/a.go#L2-L1)\n[far](../src/a.go#L3)\n[last](../src/a.go#L2)",
    want: [["line-range", "../src/a.go#L2-L1"], ["line-range", "../src/a.go#L3"]],
  },
  { name: "a path with a malformed percent escape", body: "[bad](bad%zz.md)", want: [["undecodable-path", "bad%zz.md"]] },
  {
    name: "a fragment with a malformed percent escape",
    body: "[same](#bad%zz)\n[other](other.md#bad%zz)",
    want: [["undecodable-fragment", "#bad%zz"], ["undecodable-fragment", "other.md#bad%zz"]],
  },
  { name: "a fragment on a directory", body: "[dir](../src#part)", want: [["fragment-on-directory-target", "../src#part"]] },
  // Files outside docs, and those the archive rule must not skip.
  ...["cmd/example/README.md", "docs/design/mobile/ios-build-distribution.md", "docs/design/README.md", "tools/prompt-eval/README.md"].map((file) => (
    { name: `a missing file in ${file}`, file, body: "[gone](missing.md)", want: [["missing-target", "missing.md"]] }
  )),
];
for (const { name, file = "docs/page.md", body, want } of rejected) {
  test(`rejects ${name}`, async (t) => {
    const root = await fixture(t, {
      "docs/other.md": "# Other\n",
      "src/a.go": "package a\nfunc A() {}\n",
      [file]: `# Page\n\n${body}\n`,
    });
    assert.deepEqual(await problems(root), want.map(([kind, url]) => ({ file, kind, url })));
  });
}

async function outsideFile(t, text) {
  const outside = await mkdtemp(join(os.tmpdir(), "outside-"));
  t.after(() => rm(outside, { recursive: true, force: true }));
  await writeFile(join(outside, "outside.md"), text);
  return join(outside, "outside.md");
}

test("rejects a path that climbs out of the repository after normalizing", async (t) => {
  const outside = await outsideFile(t, "# Outside\n");
  const url = `../docs/../../${basename(dirname(outside))}/outside.md`;
  const root = await fixture(t, { "docs/page.md": `# Page\n\n[bad](${url})\n` });
  assert.deepEqual(await problems(root), [{ file: "docs/page.md", kind: "target-outside-repository", url }]);
});

test("rejects a link whose target is a symlink out of the repository", async (t) => {
  const root = await fixture(t, { "docs/page.md": "# Page\n\n[bad](escape.md)\n" });
  await symlink(await outsideFile(t, "# Secret\n"), join(root, "docs/escape.md"));
  assert.deepEqual(await problems(root), [{ file: "docs/page.md", kind: "target-outside-repository", url: "escape.md" }]);
});

test("refuses to read a source file that resolves outside the repository", async (t) => {
  const root = await fixture(t, { "docs/page.md": "# Page\n" });
  await symlink(await outsideFile(t, "# Outside\n\n[gone](missing.md)\n"), join(root, "README.md"));
  // The external file's broken link must never be reported: the file itself is
  // outside the repository and is skipped rather than parsed.
  assert.deepEqual(await problems(root), []);
});
