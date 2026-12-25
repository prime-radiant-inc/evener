// Bundles a real client into one script that the host evaluates once per page load or app launch.

import path from "node:path";
import fs from "node:fs";
import { fileURLToPath, pathToFileURL } from "node:url";
import { freeNames, PURE } from "./free-names.mjs";

// The bundler and third-party packages come from this checkout; the product source can come from any other one.
export const toolRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../../..");
const frontendModules = path.join(toolRoot, "cmd/evener-hub/frontend/node_modules");

export function options(here, distVariable) {
  const args = new Map();
  for (let i = 2; i < process.argv.length; i += 2) args.set(process.argv[i], process.argv[i + 1]);
  return {
    root: path.resolve(args.get("--root") ?? process.env.EVENER_SRC ?? toolRoot),
    outDir: path.resolve(args.get("--out") ?? process.env[distVariable] ?? path.join(here, "dist")),
    minify: args.get("--minify") === "true",
  };
}

export function appwireAliases(root) {
  const appwire = path.join(root, "appwire-client/typescript");
  return {
    ...Object.fromEntries(["palette", "docContent", "hubOrigin", "pairing"].map((n) => [`@evener/appwire-client/${n}`, path.join(appwire, `${n}.ts`)])),
    ...Object.fromEntries(
      ["navigation", "credentials", "extensions", "mutation", "connection"].map((n) => [`@evener/appwire-client/state/${n}`, path.join(appwire, "state", n, "index.ts")]),
    ),
    "@evener/appwire-client": path.join(appwire, "index.ts"),
  };
}

// Returns the script, the names of the globals it uses and the files it was made of. `own` are those of the build itself.
export async function bundle({ name, entry, cwd, plugins, resolve, define, minify, outDir, own, edit = (code) => code }) {
  if (!fs.existsSync(path.join(frontendModules, "rolldown"))) throw new Error("run `npm ci` in cmd/evener-hub/frontend first");
  const load = (file) => import(pathToFileURL(path.join(frontendModules, "rolldown/dist", file)).href);
  const { rolldown } = await load("index.mjs");
  const { parseAst } = await load("parse-ast-index.mjs");
  const warnings = [];
  const warn = (message) => warnings.push(message);
  const parsed = [];
  const build = await rolldown({
    input: { app: entry },
    cwd,
    platform: "browser",
    plugins: [...plugins, { name: "dst-files", moduleParsed: ({ id }) => void parsed.push(id.split("?", 1)[0]) }],
    resolve,
    transform: { define: { "process.env.NODE_ENV": '"production"', ...define }, jsx: { runtime: "automatic", development: false } },
    onLog: (level, log) => {
      if (level === "warn") warn(log.message);
    },
  });
  const { output } = await build.generate({ format: "iife", name: "__app", codeSplitting: false, sourcemap: false, minify });
  const code = edit(namedKeys(literalFibers(shareNamespaces(output[0].code), warn)), warn);
  const { modules } = output[0];
  const free = freeNames(parseAst(code)).filter((n) => !PURE.has(n));
  const read = [...(await build.watchFiles), ...parsed].filter((file) => path.isAbsolute(file) && fs.existsSync(file));
  const files = [...new Set([...read, ...own, ...["bundle.mjs", "free-names.mjs", "dist.mjs"].map((n) => path.join(import.meta.dirname, n))])].sort();
  if (process.env.DST_DEBUG) fs.writeFileSync(path.join(outDir, "modules.json"), JSON.stringify(Object.entries(modules).map(([k, v]) => [k, v.renderedLength])));
  process.stderr.write(`dst ${name} bundle: ${(code.length / 1e6).toFixed(2)} MB, ${Object.keys(modules).length} modules, ${free.length} platform globals\n`);
  for (const w of warnings.slice(0, 5)) process.stderr.write(`warning: ${w.slice(0, 300)}\n`);
  return { code, free, files };
}

// A constructor evaluated again by every page load gives its objects a new hidden class each time, and property
// access to them stays slow in a process that loads many pages. Object literals share one, so React's fibers, which
// are most of what a render touches, are made as literals with the same fields in the same order.
function literalFibers(code, warn) {
  const plain = /return new FiberNode\(tag, pendingProps, key, mode\);/;
  const made = /function FiberNode\(tag, pendingProps, key, mode\) \{([\s\S]*?)\n\t\t\}/.exec(code);
  if (made === null || !plain.test(code)) {
    warn("React's FiberNode has a new shape; page loads will be slower");
    return code;
  }
  const fields = [];
  for (const statement of made[1].split(";")) {
    const names = Array.from(statement.matchAll(/this\.(\w+) = /g), (m) => m[1]);
    if (names.length === 0) continue;
    const value = /= ([^=]+)$/.exec(statement)[1];
    for (const name of names.reverse()) fields.push(`${name}: ${value}`);
  }
  return code.replace(plain, `return { ${fields.join(", ")} };`);
}

// React keeps its side of an element in properties with a random part in their names, new for each page load, and takes
// them off a deleted element, which makes a slow object of it. With one name each (dom.mjs declares them) all elements
// keep one shape.
function namedKeys(code) {
  for (const [variable, name] of [["internalInstanceKey", "Fiber"], ["internalPropsKey", "Props"], ["internalEventHandlersKey", "Events"], ["internalEventHandlerListenersKey", "Listeners"], ["internalEventHandlesSetKey", "Handles"]]) {
    const property = `.__react${name}$0`;
    code = code.replace(new RegExp(`delete (\\w+)\\[${variable}\\];`), `void 0 !== $1${property} && ($1${property} = void 0);`).replaceAll(`[${variable}]`, property);
  }
  return code;
}

// Every importer of a CommonJS package gets its own copy of that package's namespace object. Nothing can tell the
// copies apart, and making them is a large part of a page load, so importers share one.
function shareNamespaces(code) {
  const at = code.indexOf("var __toESM = ");
  if (at < 0) return code;
  const shared = `var __namespaces = [new Map(), new Map()];
	var __toESM = (mod, isNodeMode) => {
		const known = __namespaces[isNodeMode ? 1 : 0];
		let ns = known.get(mod);
		if (ns === undefined) known.set(mod, ns = __newESM(mod, isNodeMode));
		return ns;
	};
	`;
  const end = code.indexOf("\n\n//#endregion", at);
  return `${code.slice(0, at)}var __newESM = ${code.slice(at + 14, end)}\n\t${shared}${code.slice(end)}`;
}
