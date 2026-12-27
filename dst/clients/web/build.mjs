// Bundles the real web client.   node build.mjs [--root <evener checkout>] [--out <dir>]

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { appwireAliases, bundle, options, toolRoot } from "../lib/bundle.mjs";
import { writeBundle } from "../lib/dist.mjs";

const since = Date.now();

const here = path.dirname(fileURLToPath(import.meta.url));
const { root, outDir, minify } = options(here, "DST_WEB_DIST");
const frontend = path.join(root, "cmd/evener-hub/frontend");
const modules = path.join(toolRoot, "cmd/evener-hub/frontend/node_modules");

// Class names keep the module they come from, so the DOM layout can tell a scroll port from a plain box.
const ports = new Set();
function cssClasses(file) {
  const base = path.basename(file, ".module.css");
  const css = fs.readFileSync(file, "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
  for (const [, selector] of css.matchAll(/([^{}]*)\{[^{}]*overflow(?:-y)?:\s*(?:auto|scroll)[^{}]*\}/g))
    for (const [, name] of selector.matchAll(/\.([\w-]+)\s*(?:,|$)/g)) ports.add(`${base}__${name}`);
  const names = new Set(Array.from(css.matchAll(/\.(-?[_a-zA-Z][\w-]*)/g), (m) => m[1]));
  return Object.fromEntries([...names].map((n) => [n, `${base}__${n}`]));
}

// Presentation-only packages whose output no test reads and whose weight would dominate every page load.
const STUBS = {
  mermaid: "export default { initialize() {}, render: async () => ({ svg: '' }), parse: async () => true };",
  "@glass-sdk/liquid-glass": "export {};",
};

const resources = {
  name: "dst-resources",
  resolveId(id) {
    return Object.hasOwn(STUBS, id) ? `\0stub:${id}` : null;
  },
  load(id) {
    if (id.startsWith("\0stub:")) return { code: STUBS[id.slice(6)], moduleType: "js" };
    const file = id.split("?", 1)[0];
    if (file.endsWith(".module.css")) return { code: `export default ${JSON.stringify(cssClasses(file))};`, moduleType: "js" };
    if (file.endsWith(".css")) return { code: "export {};", moduleType: "js" };
    if (/\.(svg|png|woff2?|wav|mp3|ogg)$/.test(file)) return { code: `export default ${JSON.stringify(`/webassets/${path.basename(file)}`)};`, moduleType: "js" };
    return null;
  },
};

const page = path.join(frontend, "index.html");
const { code, free, files } = await bundle({
  name: "web",
  entry: path.join(here, "src/app.ts"),
  cwd: here,
  plugins: [resources],
  resolve: {
    modules: [modules],
    alias: { "@app": path.join(frontend, "src"), ...appwireAliases(root), "@noble/hashes/sha2.js": path.join(modules, "@noble/hashes/esm/sha2.js") },
  },
  define: { "import.meta.env.DEV": "false", "import.meta.env.PROD": "true", "import.meta.env.MODE": '"production"' },
  minify,
  outDir,
  own: [fileURLToPath(import.meta.url), page],
});
const index = fs.readFileSync(page, "utf8").replace(/<!--[\s\S]*?-->/g, "");
const part = (tag) => new RegExp(`<${tag}>([\\s\\S]*?)</${tag}>`).exec(index)[1];
const html = { head: part("head").trim(), body: part("body").replace(/<script[\s\S]*?<\/script>/g, "").trim() };
writeBundle(outDir, code, { root, free, ports: [...ports].sort(), html }, files, since);
