import test from "node:test";
import assert from "node:assert/strict";
import { mkdtemp, mkdir, writeFile, rm } from "node:fs/promises";
import path from "node:path";
import os from "node:os";
import { checkBuilt } from "./check-built.mjs";

test("checks rendered pages, fragments, root-based assets and export membership", async (t) => {
  const root = await mkdtemp(
    path.join(process.env.EVENER_SCRATCH_DIR || os.tmpdir(), "built-docs-"),
  );
  t.after(() => rm(root, { recursive: true, force: true }));
  await mkdir(path.join(root, "markdown/docs"), { recursive: true });
  await mkdir(path.join(root, "docs"), { recursive: true });
  await writeFile(path.join(root, "markdown/docs/index.md"), "# X\n");
  await writeFile(path.join(root, "llms.txt"), "# Index");
  await writeFile(path.join(root, "index.html"), "<h1>Evener</h1>");
  const manifest = {
    sitePages: [{ path: "index.md" }],
    pages: [{ path: "docs/index.md" }],
  };
  for (const href of [
    "/absent.html",
    "/docs/index.html#absent",
  ]) {
    await writeFile(path.join(root, "docs/index.html"), `<a href="${href}">x</a>`);
    await assert.rejects(checkBuilt(root, manifest));
  }
  await writeFile(
    path.join(root, "docs/index.html"),
    '<h1 id="ok">X</h1><a href="/docs/index.html#ok">x</a><a href="/index.html">home</a>',
  );
  await checkBuilt(root, manifest);
  // A standalone page is allowed, required once declared, and its links are checked.
  manifest.standalone = ["demo/index.html"];
  await assert.rejects(checkBuilt(root, manifest));
  await mkdir(path.join(root, "demo"));
  await writeFile(path.join(root, "demo/index.html"), '<script src="/demo/absent.js"></script>');
  await assert.rejects(checkBuilt(root, manifest));
  await writeFile(path.join(root, "demo/index.html"), '<script src="/demo/app.js"></script>');
  await writeFile(path.join(root, "demo/app.js"), "");
  await checkBuilt(root, manifest);
  await writeFile(path.join(root, "secret.html"), "<h1>Secret</h1>");
  await assert.rejects(checkBuilt(root, manifest));
});
