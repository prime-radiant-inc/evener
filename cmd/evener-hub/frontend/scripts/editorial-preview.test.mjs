import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { lstat, mkdir, mkdtemp, opendir, readFile, realpath, rm, stat, symlink, writeFile } from "node:fs/promises";
import { createServer as createHttpServer } from "node:http";
import { createRequire } from "node:module";
import path from "node:path";
import test, { after } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { announceWhenServing, findAvailablePort, parseViteReadyAnnouncement } from "./browserGuardProcess.mjs";
import { createPrivateEditorialPreviewFixture } from "./editorial-preview-private-fixture.mjs";

const sourceFrontend = fileURLToPath(new URL("../", import.meta.url));
const fixture = await createPrivateEditorialPreviewFixture(sourceFrontend);
after(fixture.cleanup);
const frontend = `${fixture.frontend}${path.sep}`;
// Every config load here uses the runner loader. Vite's default bundle loader
// writes a bundled copy under node_modules/.vite-temp, which a read-only
// checkout denies (issue #4193); these loads run against the fixture's private
// copy, and the wrapper test below asserts none is created there.
const fixtureViteTemp = path.join(frontend, "node_modules", ".vite-temp");
const appwirePackage = `${fixture.appwirePackage}${path.sep}`;
const { configFile } = fixture;
const fixtureRequire = createRequire(path.join(frontend, "package.json"));
const { createServer, resolveConfig } = await import(pathToFileURL(fixtureRequire.resolve("vite")));
let completedIsolationCases = 0;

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
  assert.deepEqual(
    await readFile(path.join(frontend, "package-lock.json")),
    await readFile(path.join(sourceFrontend, "package-lock.json")),
  );

  for (const relative of ["vite/package.json", "@ibm/plex-sans/fonts/complete/woff2/IBMPlexSans-Text.woff2"]) {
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
    assert(
      relativeTarget === "" ||
        (!relativeTarget.startsWith(`..${path.sep}`) && relativeTarget !== ".." && !path.isAbsolute(relativeTarget)),
      `${link} -> ${target}`,
    );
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
    resolveConfig(
      {
        root: fixture.sharedFrontend,
        configFile: fixture.sharedConfigFile,
        configLoader: "runner",
        logLevel: "silent",
      },
      "serve",
    ),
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
    plugins: [
      {
        name: "editorial-http-routing-only",
        configResolved(config) {
          // React adds optimizer includes during resolution; clear them here.
          config.optimizeDeps.noDiscovery = true;
          config.optimizeDeps.include = [];
        },
      },
    ],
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

test("browserguard wrapper serves a passed fixture config on its announced port", async () => {
  // The editorial-preview runner goes through startBrowserGuard, which spawns
  // the Node wrapper rather than a `vite` binary, so the fixture config must
  // reach the wrapper as an argument (the runner's old spawn-argument rewrite
  // matched a command ending in /vite and never fired - roborev finding).
  // The fixture starts clean: a bundled config from the default loader is what
  // the assertion after the child exits looks for (issue #4193).
  await rm(fixtureViteTemp, { recursive: true, force: true });
  // Record every request the fixture's server receives, so the announcement
  // can be checked against the request the wrapper had to make before writing
  // it. A wrapper that announces straight from the listen callback leaves the
  // record empty at this point.
  const readinessRecord = path.join(fixture.root, "readiness-record.txt");
  const readinessConfig = path.join(frontend, "scripts", "editorial-preview-readiness.vite.config.mjs");
  await writeFile(
    readinessConfig,
    [
      'import { appendFileSync } from "node:fs";',
      'import isolated from "./editorial-preview.vite.config.mjs";',
      "isolated.plugins = [",
      "  ...(isolated.plugins ?? []),",
      "  {",
      '    name: "editorial-readiness-record",',
      "    configureServer(server) {",
      "      server.middlewares.use((request, _response, next) => {",
      "        appendFileSync(process.env.EDITORIAL_READINESS_RECORD, `${request.url}\\n`);",
      "        next();",
      "      });",
      "    },",
      "  },",
      "];",
      "export default isolated;",
      "",
      "",
    ].join("\n"),
  );
  const child = spawn(
    process.execPath,
    ["scripts/browserguard-vite.mjs", "scripts/editorial-preview-readiness.vite.config.mjs"],
    {
      cwd: frontend,
      stdio: ["ignore", "pipe", "pipe"],
      env: { ...process.env, EDITORIAL_READINESS_RECORD: readinessRecord },
    },
  );
  let stdout = "";
  let stderr = "";
  const wrapperStderr = () => (stderr.trim() ? `\nwrapper stderr:\n${stderr.slice(-2000)}` : "");
  child.stderr.on("data", (chunk) => {
    stderr += chunk.toString();
  });
  const exited = new Promise((resolve) => child.once("exit", (code, signal) => resolve({ code, signal })));
  const announced = new Promise((resolve, reject) => {
    child.once("error", reject);
    child.once("exit", (code, signal) =>
      reject(
        new Error(`wrapper exited before readiness (code ${code ?? "unknown"}, signal ${signal ?? "none"}): ${stderr}`),
      ),
    );
    child.stdout.on("data", (chunk) => {
      stdout += chunk.toString();
      const lines = stdout.split(/\r\n|\r|\n/);
      stdout = lines.pop() ?? "";
      for (const line of lines) {
        try {
          const address = parseViteReadyAnnouncement(line);
          if (address) resolve(address);
        } catch (error) {
          reject(error);
        }
      }
    });
  });
  try {
    const { port } = await announced;
    // The wrapper's own readiness request must have reached the fixture's
    // server before it wrote the announcement the test just read.
    assert.deepEqual((await readFile(readinessRecord, "utf8")).split("\n").filter(Boolean), ["/"], readinessRecord);
    // A child that died between its announcement and this fetch closes the
    // announced socket, so the fetch below reports only `fetch failed`. Name
    // the exit and its stderr instead: that is the difference between a port
    // race and a wrapper that never served.
    assert(
      child.exitCode === null && child.signalCode === null,
      `browserguard wrapper exited after announcing its port: ${JSON.stringify({
        code: child.exitCode,
        signal: child.signalCode,
      })}${wrapperStderr()}`,
    );
    const origin = `http://127.0.0.1:${port}`;
    const get = async (route, init) => {
      try {
        return await fetch(`${origin}${route}`, init);
      } catch (error) {
        throw new Error(
          `fetch failed for ${route} from ${origin} after the wrapper announced it ` +
            `(child exit ${JSON.stringify({ code: child.exitCode, signal: child.signalCode })}): ${error.message}${wrapperStderr()}`,
          { cause: error },
        );
      }
    };
    const html = await (await get("/", { headers: { accept: "text/html" } })).text();
    assert(html.includes("/src/dev/editorial-preview-entry.tsx"));
    assert(!html.includes("/src/main.tsx"));
    assert.equal((await get("/rpc")).status, 403);
  } finally {
    child.stdout.removeAllListeners("data");
    child.kill("SIGTERM");
    const timeout = Symbol("timeout");
    let timeoutID;
    const timeoutReached = new Promise((resolve) => {
      timeoutID = setTimeout(resolve, 5000, timeout);
    });
    if ((await Promise.race([exited, timeoutReached])) === timeout) {
      child.kill("SIGKILL");
      await exited;
    }
    clearTimeout(timeoutID);
  }
  assert(child.exitCode !== null || child.signalCode !== null, "browserguard wrapper child did not exit");
  await assert.rejects(
    stat(fixtureViteTemp),
    { code: "ENOENT" },
    "the guard wrapper wrote a bundled config under the fixture's node_modules/.vite-temp",
  );
  const cacheDir = await realpath(path.join(frontend, ".vite-cache"));
  const relativeCache = path.relative(fixture.root, cacheDir);
  assert(
    !relativeCache.startsWith(`..${path.sep}`) && relativeCache !== ".." && !path.isAbsolute(relativeCache),
    cacheDir,
  );
  completedIsolationCases += 1;
});

test("all editorial isolation cases complete without shared-install skips", () => {
  assert.equal(completedIsolationCases, 3);
});

test("the guard announces an origin only after the bound port serves a request", async () => {
  const serving = createHttpServer((_request, response) => response.end("ready"));
  await new Promise((resolve) => serving.listen({ host: "127.0.0.1", port: 0 }, resolve));
  try {
    const announced = [];
    const { port } = await announceWhenServing(serving, (text) => announced.push(text));
    assert.deepEqual(announced, [`Local: http://127.0.0.1:${port}/\n`]);
  } finally {
    serving.closeAllConnections();
    await new Promise((resolve) => serving.close(resolve));
  }
});

test("the guard withholds its announcement when the bound port never answers", async () => {
  const silent = createHttpServer(() => {});
  await new Promise((resolve) => silent.listen({ host: "127.0.0.1", port: 0 }, resolve));
  const announced = [];
  try {
    // The shared readiness wait names its own failure; what matters here is
    // that a bound port which never answers rejects instead of announcing.
    await assert.rejects(
      announceWhenServing(silent, (text) => announced.push(text), { signal: AbortSignal.timeout(250) }),
    );
    assert.deepEqual(announced, []);
  } finally {
    silent.closeAllConnections();
    await new Promise((resolve) => silent.close(resolve));
  }
});

test("browserguard wrapper rejects a config path that escapes the frontend directory", async () => {
  for (const bad of ["../../../etc/evil.config.mjs", "/absolute/path/to/evil.config.mjs"]) {
    const child = spawn(process.execPath, ["scripts/browserguard-vite.mjs", bad], {
      cwd: frontend,
      stdio: ["ignore", "pipe", "pipe"],
    });
    const stderr = await new Promise((resolve) => {
      let buf = "";
      child.stderr.on("data", (chunk) => {
        buf += chunk.toString();
      });
      child.once("exit", () => resolve(buf));
    });
    assert.match(stderr, /resolves outside the frontend directory/, `expected rejection for ${bad}`);
  }
});
