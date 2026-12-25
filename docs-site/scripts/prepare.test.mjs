import test from "node:test";
import assert from "node:assert/strict";
import {
  mkdtemp,
  mkdir,
  writeFile,
  readFile,
  readdir,
  rm,
} from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { unified } from "unified";
import parse from "remark-parse";
import gfm from "remark-gfm";
import { visit } from "unist-util-visit";
import { prepare } from "./prepare.mjs";
import { checkBuilt } from "./check-built.mjs";

async function fixture(
  t,
  body = "[next](nested/two%20words.md#repeat-1)\n\n[code](../src/a.go#L1)\n\n[private](hidden.md#secret)\n\n[web](https://example.org/x)\n\n```md\n[not a link](missing.md)\n```",
) {
  const root = await mkdtemp(
    path.join(process.env.EVENER_SCRATCH_DIR || os.tmpdir(), "publication-"),
  );
  t.after(() => rm(root, { recursive: true, force: true }));
  for (const [file, text] of Object.entries({
    "docs/start.md": "# Start\n\n" + body,
    "docs/nested/two words.md": "# Two\n\n## Repeat\n\n## Repeat\n",
    "docs/hidden.md": "# Secret\n",
    "src/a.go": "package a\n",
  })) {
    await mkdir(path.dirname(path.join(root, file)), { recursive: true });
    await writeFile(path.join(root, file), text);
  }
  const manifest = {
    pages: [
      {
        source: "docs/start.md",
        path: "index.md",
        title: "Start",
        group: "Start",
      },
      {
        source: "docs/nested/two words.md",
        path: "reference/two.md",
        title: "Two",
        group: "Reference",
      },
    ],
    assets: [],
  };
  return { root, manifest, out: path.join(root, "output") };
}

async function markdownTree(file, ...plugins) {
  return unified().use(parse).use(plugins).parse(await readFile(file, "utf8"));
}
function linksIn(tree) {
  const links = [];
  visit(tree, "link", (node) => {
    links.push(node.url);
  });
  return links;
}

test("publishes only manifest members, rewrites nested links and emits complete exports", async (t) => {
  const f = await fixture(t);
  await prepare(f);
  for (const [file, want] of [
    ["index.md", "/reference/two.html#repeat-1"],
    [
      "public/markdown/index.md",
      "https://evener.org/markdown/reference/two.md#repeat-1",
    ],
  ]) {
    const tree = await markdownTree(path.join(f.out, file));
    const code = [];
    visit(tree, "code", (n) => {
      code.push(n.value);
    });
    assert.deepEqual(linksIn(tree), [
      want,
      "https://github.com/prime-radiant-inc/evener/blob/main/src/a.go#L1",
      "https://github.com/prime-radiant-inc/evener/blob/main/docs/hidden.md#secret",
      "https://example.org/x",
    ]);
    assert.deepEqual(code, ["[not a link](missing.md)"]);
  }
  assert.deepEqual((await readdir(f.out)).sort(), [
    "index.md",
    "public",
    "reference",
  ]);
  const index = await markdownTree(path.join(f.out, "public/llms.txt"));
  assert.deepEqual(linksIn(index), [
    "https://evener.org/markdown/index.md",
    "https://evener.org/markdown/reference/two.md",
  ]);
});
const refused = {
  "a missing page": { body: "[bad](missing.md)" },
  "a missing fragment": { body: "[bad](nested/two%20words.md#absent)" },
  "a missing fragment of an unpublished page": { body: "[bad](hidden.md#absent)" },
  "a link out of the repository": { body: "[bad](../../outside.md)" },
  "source lines past the end of the file": { body: "[code](../src/a.go#L2-L4)" },
  "a component": { body: "<Widget />" },
  "a component inside supported HTML": { body: "<details>\n<Widget />\n</details>" },
  "a reference image that is not a selected asset": {
    body: "![image][pic]\n\n[pic]: pic.svg",
    setup: (f) => writeFile(path.join(f.root, "docs/pic.svg"), "<svg/>"),
  },
  "two pages at one route": { setup: (f) => (f.manifest.pages[1].path = "index.md") },
  "a route out of the output": { setup: (f) => (f.manifest.pages[1].path = "../escape.md") },
};
for (const [name, { body, setup }] of Object.entries(refused))
  test(`rejects ${name}`, async (t) => {
    const f = await fixture(t, body);
    await setup?.(f);
    await assert.rejects(prepare(f));
  });
test("supports reference links, images through explicit asset selection, and same-page fragments", async (t) => {
  const f = await fixture(t, "[ref][x]\n\n[x]: #start\n\n![image](pic.svg)");
  await writeFile(
    path.join(f.root, "docs/pic.svg"),
    '<svg xmlns="http://www.w3.org/2000/svg"/>',
  );
  await assert.rejects(prepare(f));
  f.manifest.assets = ["docs/pic.svg"];
  await prepare(f);
  assert.match(await readFile(path.join(f.out, "index.md"), "utf8"), /!\[image\]\(\/assets\/docs\/pic\.svg\)/);
  assert.match(await readFile(path.join(f.out, "public/markdown/index.md"), "utf8"), /!\[image\]\(https:\/\/evener\.org\/assets\/docs\/pic\.svg\)/);
  assert.equal(
    await readFile(path.join(f.out, "public/assets/docs/pic.svg"), "utf8"),
    '<svg xmlns="http://www.w3.org/2000/svg"/>',
  );
});
test("preserves tables and removes stale generated members on regeneration", async (t) => {
  const f = await fixture(t, "| a | b |\n| - | - |\n| 1 | 2 |");
  await prepare(f);
  const tree = await markdownTree(path.join(f.out, "public/markdown/index.md"), gfm);
  assert.equal(
    tree.children.find((n) => n.type === "table").children.length,
    2,
  );
  f.manifest.pages.pop();
  await prepare(f);
  assert.deepEqual((await readdir(f.out)).sort(), ["index.md", "public"]);
});
test("retains Mermaid language and source in complete Markdown exports", async (t) => {
  const diagram = "flowchart TD\n  Session[Session] --> Turn[Turn]";
  const f = await fixture(t, "```mermaid\n" + diagram + "\n```");
  await prepare(f);
  for (const file of ["index.md", "public/markdown/index.md"]) {
    const tree = await markdownTree(path.join(f.out, file));
    const code = tree.children.find((node) => node.type === "code");
    assert.equal(code.lang, "mermaid");
    assert.equal(code.value, diagram);
  }
});

test("resolves entity-encoded HTML ids to percent-encoded source and rendered fragments", async (t) => {
  const source = await readFile(
    new URL("../fixtures/anchors/source.md", import.meta.url),
    "utf8",
  );
  const rendered = await readFile(
    new URL("../fixtures/anchors/rendered.html", import.meta.url),
    "utf8",
  );
  const f = await fixture(t, "");
  await writeFile(path.join(f.root, "docs/start.md"), source);
  await prepare(f);

  for (const [file, expected] of [
    ["index.md", "/index.html#a%26b"],
    [
      "public/markdown/index.md",
      "https://evener.org/markdown/index.md#a%26b",
    ],
  ]) {
    const tree = await markdownTree(path.join(f.out, file));
    assert.deepEqual(linksIn(tree), [expected]);
  }

  const built = path.join(f.root, "rendered");
  await mkdir(path.join(built, "markdown"), { recursive: true });
  await writeFile(path.join(built, "markdown/index.md"), source);
  await writeFile(path.join(built, "llms.txt"), "# Index\n");
  await writeFile(path.join(built, "index.html"), rendered);
  await checkBuilt(built, { pages: [{ path: "index.md" }] });

  await writeFile(
    path.join(f.root, "docs/start.md"),
    source.replace("#a%26b", "#a%26c"),
  );
  await assert.rejects(prepare(f));
  await writeFile(
    path.join(built, "index.html"),
    rendered.replace("#a%26b", "#a%26c"),
  );
  await assert.rejects(checkBuilt(built, { pages: [{ path: "index.md" }] }));
});
test("publishes named files at their own routes and describes each page from its opening paragraph", async (t) => {
  const { root, manifest, out } = await fixture(t);
  await writeFile(path.join(root, "setup.sh"), "echo hi\n");
  await writeFile(
    path.join(root, "docs/described.md"),
    `# Described\n\nOpening \`code\` with a [link](described.md). ${"More words follow here. ".repeat(20)}\n\nSecond paragraph.\n`,
  );
  manifest.files = [{ source: "setup.sh", path: "setup.sh" }];
  manifest.pages.push({ source: "docs/described.md", path: "described.md", title: "Described", group: "Start" });
  await prepare({ root, manifest, out });
  assert.equal(await readFile(path.join(out, "public/setup.sh"), "utf8"), "echo hi\n");
  const staged = await readFile(path.join(out, "described.md"), "utf8");
  const description = JSON.parse(staged.match(/^---\ndescription: (.*)\n---\n/)[1]);
  assert.match(description, /^Opening code with a link\. /);
  assert.ok(description.length <= 160);
  assert.ok(description.endsWith("."));
  assert.doesNotMatch(await readFile(path.join(out, "public/markdown/described.md"), "utf8"), /^---/);
  manifest.files = [{ source: "../setup.sh", path: "setup.sh" }];
  await assert.rejects(prepare({ root, manifest, out }));
});
