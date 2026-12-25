// The bundle a client host runs: one file that names on its first line what it was made of. The host makes it anew
// when any of that has changed.

import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { toolRoot } from "./bundle.mjs";

const sum = (file) => createHash("sha256").update(fs.readFileSync(file)).digest("base64url").slice(0, 16);

// Writes the bundle in one step, so whoever reads it at that moment gets the old one or the new one. `since` is when
// the build began: a file changed after that may have been read before, so it counts as changed.
export function writeBundle(outDir, code, meta, files, since) {
  const inputs = files.map((file) => {
    const { size, mtimeMs } = fs.statSync(file);
    return [file, size, mtimeMs, mtimeMs < since ? sum(file) : ""];
  });
  fs.mkdirSync(outDir, { recursive: true });
  const file = path.join(outDir, `app.js.${process.pid}`);
  fs.writeFileSync(file, `//${JSON.stringify({ ...meta, inputs })}\n${code}`);
  fs.renameSync(file, path.join(outDir, "app.js"));
}

function readBundle(dist) {
  let text;
  try {
    text = fs.readFileSync(path.join(dist, "app.js"), "utf8");
  } catch (error) {
    if (error.code === "ENOENT") return null;
    throw error;
  }
  const end = text.indexOf("\n");
  return text.startsWith("//{") ? { meta: JSON.parse(text.slice(2, end)), code: text.slice(end + 1) } : null;
}
const unchanged = ([file, size, changed, was]) => {
  const now = fs.statSync(file, { throwIfNoEntry: false });
  return was !== "" && now?.size === size && (now.mtimeMs === changed || sum(file) === was);
};

// The bundle of the product code in EVENER_SRC, or else in this checkout. `here` is the host's own directory.
export function openBundle(here, dist) {
  const root = path.resolve(process.env.EVENER_SRC || toolRoot);
  const made = () => fs.statSync(path.join(dist, "app.js"), { throwIfNoEntry: false })?.mtimeMs ?? 0;
  const usable = () => {
    if (process.env.DST_REBUILD && made() < performance.timeOrigin) return null;
    const bundle = readBundle(dist);
    return bundle !== null && bundle.meta.root === root && bundle.meta.inputs.every(unchanged) ? bundle : null;
  };
  return usable() ?? alone(dist, () => usable() ?? (execFileSync(process.execPath, [path.join(here, "build.mjs"), "--root", root, "--out", dist], { stdio: ["ignore", 2, 2] }), readBundle(dist)));
}

// Hosts that start together build once: the others wait for the first. The lock of a process that is gone is void.
function alone(dist, work) {
  fs.mkdirSync(dist, { recursive: true });
  const lock = path.join(dist, "lock");
  for (;;) {
    try {
      fs.writeFileSync(lock, String(process.pid), { flag: "wx" });
      break;
    } catch (error) {
      if (error.code !== "EEXIST") throw error;
    }
    if (isGone(lock)) fs.rmSync(lock, { force: true });
    else Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 200);
  }
  try {
    return work();
  } finally {
    fs.rmSync(lock, { force: true });
  }
}
function isGone(lock) {
  try {
    process.kill(Number(fs.readFileSync(lock, "utf8")), 0);
    return false;
  } catch (error) {
    return error.code === "ESRCH";
  }
}
