import test from "node:test";
import assert from "node:assert/strict";
import { readFile, readdir } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

test("every page at the top of docs/ is published, and internals are not", async () => {
  const { pages } = JSON.parse(
    await readFile(path.join(root, "docs-site/publication.json"), "utf8"),
  );
  const published = new Set(pages.map((page) => page.source));
  const topLevel = (await readdir(path.join(root, "docs")))
    .filter((name) => name.endsWith(".md"))
    .map((name) => `docs/${name}`);
  assert.deepEqual(
    topLevel.filter((source) => !published.has(source)),
    [],
    "publish these pages or move them to docs/internals/",
  );
  assert.deepEqual(
    [...published].filter((source) => source.startsWith("docs/internals/")),
    [],
  );
});

test("a guide's heading is its sidebar title", async () => {
  const { pages, collapsedGroups } = JSON.parse(
    await readFile(path.join(root, "docs-site/publication.json"), "utf8"),
  );
  const mismatched = [];
  for (const page of pages) {
    if (collapsedGroups.includes(page.group) || page.source === "docs/index.md") continue;
    const text = await readFile(path.join(root, page.source), "utf8");
    const heading = text.match(/^# (.+)$/m)?.[1];
    if (heading !== page.title) mismatched.push({ source: page.source, title: page.title, heading });
  }
  assert.deepEqual(mismatched, []);
});
