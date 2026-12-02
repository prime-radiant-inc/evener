import assert from "node:assert/strict";
import { createRequire } from "node:module";
import net from "node:net";
import { lstat, mkdir, mkdtemp, opendir, readFile, realpath, rm, stat, symlink, writeFile } from "node:fs/promises";
import path from "node:path";
import test, { after } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createPrivateEditorialPreviewFixture } from "./editorial-preview-private-fixture.mjs";

const sourceFrontend = fileURLToPath(new URL("../", import.meta.url));
const fixture = await createPrivateEditorialPreviewFixture(sourceFrontend);
after(fixture.cleanup);
const frontend = `${fixture.frontend}${path.sep}`;
const appwirePackage = `${fixture.appwirePackage}${path.sep}`;
const { configFile } = fixture;
const fixtureRequire = createRequire(path.join(frontend, "package.json"));
const { createServer, resolveConfig } = await import(pathToFileURL(fixtureRequire.resolve("vite")));
let completedIsolationCases = 0;

function findAvailablePort(excludedPorts = []) {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.unref();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address();
      server.close((error) => {
        if (error) reject(error);
        else if (excludedPorts.includes(port)) findAvailablePort(excludedPorts).then(resolve, reject);
        else resolve(port);
      });
    });
  });
}

async function dependencySymlinks(root) {
  const links = [];
  async function walk(directory) {
    const entries = await opendir(directory);
    for await (const entry of entries) {
      const entryPath = path.join(directory, entry.name);
      if (entry.isDirectory()) await walk(entryPath);
      else if (entry.isSymbolicLink()) links.push(entryPath);
    }
  }
  await walk(root);
  return links;
}

test("private editorial fixture canonicalizes a symlinked temporary parent", async () => {
  const scratch = await mkdtemp(path.join(fixture.root, "symlinked-temp-parent-"));
  const realTemp = path.join(scratch, "real-temp");
  const aliasTemp = path.join(scratch, "alias-temp");
  await mkdir(realTemp);
  await symlink(realTemp, aliasTemp);
  const originalTMPDIR = process.env.TMPDIR;
  let nestedFixture;
  try {
    process.env.TMPDIR = aliasTemp;
    nestedFixture = await createPrivateEditorialPreviewFixture(sourceFrontend);
    assert.equal(nestedFixture.root, await realpath(nestedFixture.root));
    assert.equal(nestedFixture.frontend, await realpath(nestedFixture.frontend));
  } finally {
    if (originalTMPDIR === undefined) delete process.env.TMPDIR;
    else process.env.TMPDIR = originalTMPDIR;
    await nestedFixture?.cleanup();
    await rm(scratch, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
  }
});

test("private editorial fixture owns lock-matching source, packages, and fonts", async () => {
  const privateNodeModules = path.join(frontend, "node_modules");
  assert.equal((await lstat(privateNodeModules)).isSymbolicLink(), false);
  assert.deepEqual(await readFile(path.join(frontend, "package-lock.json")), await readFile(path.join(sourceFrontend, "package-lock.json")));

  for (const relative of [
    "vite/package.json",
    "@ibm/plex-sans/fonts/complete/woff2/IBMPlexSans-Text.woff2",
  ]) {
    const source = path.join(fixture.sourceNodeModules, relative);
    const copy = path.join(privateNodeModules, relative);
    assert.deepEqual(await readFile(copy), await readFile(source), relative);
    const [sourceStat, copyStat] = await Promise.all([stat(source), stat(copy)]);
    assert.notDeepEqual([copyStat.dev, copyStat.ino], [sourceStat.dev, sourceStat.ino], relative);
  }
  const sourceConfig = path.join(sourceFrontend, "scripts/editorial-preview.vite.config.mjs");
  assert.deepEqual(await readFile(configFile), await readFile(sourceConfig));
  const [sourceConfigStat, configStat] = await Promise.all([stat(sourceConfig), stat(configFile)]);
  assert.notDeepEqual([configStat.dev, configStat.ino], [sourceConfigStat.dev, sourceConfigStat.ino]);

  for (const link of await dependencySymlinks(privateNodeModules)) {
    assert(path.relative(privateNodeModules, link).split(path.sep).includes(".bin"), link);
    const target = await realpath(link);
    const relativeTarget = path.relative(privateNodeModules, target);
    assert(relativeTarget === "" || (!relativeTarget.startsWith(`..${path.sep}`) && relativeTarget !== ".." && !path.isAbsolute(relativeTarget)), `${link} -> ${target}`);
  }

  const privateFont = path.join(privateNodeModules, "@ibm/plex-sans/fonts/complete/woff2/IBMPlexSans-Text.woff2");
  const sourceFont = path.join(fixture.sourceNodeModules, "@ibm/plex-sans/fonts/complete/woff2/IBMPlexSans-Text.woff2");
  const [privateBytes, sourceBytes] = await Promise.all([readFile(privateFont), readFile(sourceFont)]);
  await writeFile(privateFont, Buffer.concat([privateBytes, Buffer.from("private-write-proof")]));
  assert.deepEqual(await readFile(sourceFont), sourceBytes);
  await writeFile(privateFont, privateBytes);
});

test("production editorial config still refuses a shared writable install", async () => {
  await assert.rejects(
    resolveConfig({ root: fixture.sharedFrontend, configFile: fixture.sharedConfigFile, configLoader: "runner", logLevel: "silent" }, "serve"),
    { message: "Editorial preview requires its own npm ci, not a shared writable install" },
  );
});

test("editorial preview removes RESOLVED inherited proxy and restricts filesystem", async () => {
  const config = await resolveConfig({ root: frontend, configFile, configLoader: "runner" }, "serve");
  assert.equal(config.server.proxy, undefined);
  assert.equal(config.server.host, "0.0.0.0");
  assert(Array.isArray(config.server.allowedHosts));
  assert(config.server.allowedHosts.includes("m5"));
  // Vite getAdditionalAllowedHosts appends the bind host during resolution.
  assert(config.server.allowedHosts.every((host) => host === "m5" || host === "0.0.0.0"));
  // The AppWire package is the one path outside the checkout the preview has
  // to serve; everything else stays denied, which the sentinel test below proves.
  assert.deepEqual(config.server.fs.allow, [frontend, appwirePackage]);
  assert.equal(config.server.fs.strict, true);
  assert.equal(config.cacheDir, path.join(frontend, ".vite-cache"));
  completedIsolationCases += 1;
});

test("normal app-route reloads remain fixture-backed; backend and outside files denied", async () => {
  const phase = (message) => {
    if (process.env.EDITORIAL_ISOLATION_TRACE) console.error(`[editorial-isolation] ${message}`);
  };
  phase("scratch:start");
  const scratch = await mkdtemp(path.join(fixture.root, "editorial-isolation-"));
  const sentinel = path.join(scratch, "not-served.txt");
  await writeFile(sentinel, "private sentinel — never serve");
  phase("port:start");
  const requestedPort = await findAvailablePort([9180]);
  phase("create:start");
  // This HTTP routing test never executes modules. Do not admit background
  // dependency writes that can outlive server.close(); browser tests retain
  // the real preview optimizer.
  const server = await createServer({
    root: frontend,
    configFile,
    configLoader: "runner",
    cacheDir: path.join(scratch, "vite-cache"),
    plugins: [{
      name: "editorial-http-routing-only",
      configResolved(config) {
        // React adds optimizer includes during resolution; clear them here.
        config.optimizeDeps.noDiscovery = true;
        config.optimizeDeps.include = [];
      },
    }],
    server: { port: requestedPort },
    logLevel: "silent",
  });
  phase("create:done");
  try {
    assert.equal(server.environments.client.depsOptimizer, undefined);
    phase("listen:start");
    await server.listen();
    phase("listen:done");
    // findAvailablePort only proves the port was free when it probed: it closes
    // its listener before Vite binds, and Vite's strictPort defaults to false,
    // so anything that takes the port in that gap makes Vite silently listen on
    // a DIFFERENT one. Fetching the reserved port then fails with
    // TypeError: fetch failed (ECONNREFUSED) while the server this test owns is
    // healthy (#3909). Read the address the listener actually bound, and name
    // the route, both ports and the underlying cause if a fetch still fails.
    const address = server.httpServer?.address();
    assert(address && typeof address !== "string", "Vite server.listen() left no TCP listener");
    const port = address.port;
    const origin = `http://127.0.0.1:${port}`;
    const get = async (route, init) => {
      try {
        return await fetch(`${origin}${route}`, init);
      } catch (error) {
        throw new Error(
          `fetch failed for ${route} from ${origin} (requested port ${requestedPort}, listening on ${address.address}:${port}): ${error.message}`,
          { cause: error },
        );
      }
    };
    for (const route of [
      "/",
      "/index.html",
      "/s/local%3Aeditorial-parent",
      "/settings/theme",
      "/new",
      "/accidental-normal-route",
    ]) {
      phase(`fetch:start ${route}`);
      const response = await get(route, { headers: { accept: "text/html", host: `m5:${port}` } });
      assert.equal(response.status, 200, route);
      const html = await response.text();
      assert(html.includes("/src/dev/editorial-preview-entry.tsx"), route);
      assert(!html.includes("/src/main.tsx"), route);
      phase(`fetch:done ${route}`);
    }
    for (const route of ["/rpc", "/api/test", "/auth/test", "/doc/test", "/s/local:editorial-parent/images/test"]) {
      phase(`fetch:start ${route}`);
      assert.equal((await get(route)).status, 403, route);
      phase(`fetch:done ${route}`);
    }
    phase("fetch:start outside");
    const outside = await get(`/@fs${sentinel}`);
    assert.equal(outside.status, 403);
    assert(!(await outside.text()).includes("private sentinel"));
    phase("fetch:done outside");
  } finally {
    // HTML responses start background module pretransforms. Let Vite finish its
    // initial crawl before close cancels crawl-end and awaits those transforms.
    phase("idle:start");
    await server.waitForRequestsIdle();
    phase("idle:done");
    phase("close:start");
    await server.close();
    phase("close:done");
    await rm(scratch, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
    phase("scratch:removed");
  }
  completedIsolationCases += 1;
});

test("all editorial isolation cases complete without shared-install skips", () => {
  assert.equal(completedIsolationCases, 2);
});
