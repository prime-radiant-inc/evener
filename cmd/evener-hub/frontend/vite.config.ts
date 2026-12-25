import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import react from "@vitejs/plugin-react";
import { runnerImport, searchForWorkspaceRoot } from "vite";
import { configDefaults, defineConfig, type Plugin } from "vitest/config";
import { defaultMaxWorkers } from "./scripts/defaultMaxWorkers.mjs";
import { glassWorker } from "./scripts/glassWorker.mjs";
import { stallWatchdog } from "./scripts/stallWatchdog.mjs";

// The dev server proxies every hub-owned route to a locally running evener-hub.
// Cookies are port-agnostic on localhost, so the /auth/<token> capability flow
// works through the proxy unchanged.
const __dirname = path.dirname(fileURLToPath(import.meta.url));

// The AppWire TypeScript package lives at the repo root (appwire-client/typescript),
// outside this app's source tree. Every resolver has to be told about it
// separately - tsconfig paths for tsc, the alias below for Vite/Vitest, and
// server.fs.allow for the dev server and the browser guards, which serve it
// over /@fs/ and 403 anything outside the allow list.
const appwirePackageDir = path.join(__dirname, "..", "..", "..", "appwire-client", "typescript");

// dist/PLACEHOLDER is tracked in git so a fresh checkout's dist/ directory is
// never empty even before the frontend has been built once: cmd/evener-hub
// embeds it via `//go:embed all:frontend/dist`, which fails outright against
// an empty directory. build.emptyOutDir wipes dist/ - including
// PLACEHOLDER - before every real build, which then shows up in `git status`
// as a tracked file deleted. Kata 88nn: three agents saw that diff and each
// reached for `git checkout -- <file>` to undo it, a command this fleet
// otherwise forbids for good reason. Restoring the file HERE, as part of the
// build itself, means every invocation path (`make build-web`, `npm run
// build`, or `vite build` run directly during frontend dev) leaves the
// tracked file's content byte-identical afterward instead of missing. Vite
// also calls closeBundle when a dev or test server closes, so the plugin
// applies to builds only: a vitest run must write nothing into the checkout.
function restoreDistPlaceholder(): Plugin {
  return {
    name: "restore-dist-placeholder",
    apply: "build",
    closeBundle() {
      const outDir = path.join(__dirname, "dist");
      fs.mkdirSync(outDir, { recursive: true });
      fs.writeFileSync(path.join(outDir, "PLACEHOLDER"), "run make build-web\n");
    },
  };
}

// The chunks above Vite's 500 kB heuristic are vendor distribution files that
// Rollup copies whole: @mermaid-js/parser's prebuilt 629.66 kB core and elkjs's
// 1,502.08 kB layout engine (pulled by mermaid 12.3.0). Neither has a useful
// source-level split, and the app reaches them only through the dynamic
// `import("mermaid")` in src/widgets/mermaid/security.ts, so a reader pays for
// them only when a diagram is rendered. This plugin proves that stays true: a
// build fails if any chunk over 500 kB is reachable from an entry through
// STATIC imports, which is the condition that would make its size warning
// matter. A dynamic import is the boundary that makes everything below it
// lazy, so a diagram chunk may statically import the parser without putting it
// on the eager path.
const LAZY_CHUNK_BYTES = 500_000;

function largeChunksStayLazy(): Plugin {
  return {
    name: "large-chunks-stay-lazy",
    apply: "build",
    generateBundle(_options, bundle) {
      const eager = new Set<string>();
      const pending = Object.values(bundle).filter((output) => output.type === "chunk" && output.isEntry);
      while (pending.length > 0) {
        const chunk = pending.pop();
        if (chunk === undefined || eager.has(chunk.fileName)) continue;
        eager.add(chunk.fileName);
        for (const imported of chunk.imports) {
          const next = bundle[imported];
          if (next?.type === "chunk") pending.push(next);
        }
      }
      for (const output of Object.values(bundle)) {
        if (output.type !== "chunk") continue;
        if (output.code.length > LAZY_CHUNK_BYTES && eager.has(output.fileName)) {
          this.error(
            `chunk ${output.fileName} is ${(output.code.length / 1000).toFixed(2)} kB and is reachable from an entry through static imports; split it or load it behind a dynamic import`,
          );
        }
      }
    },
  };
}

// Config loading precedes resolve.alias, so a static package import cannot
// resolve here. Vite imports by package name with its source alias before it
// evaluates the plain config object that browser/editorial configs merge.
const { module: hubOriginModule } = await runnerImport("@evener/appwire-client/hubOrigin", {
  resolve: { alias: { "@evener/appwire-client/hubOrigin": path.join(appwirePackageDir, "hubOrigin.ts") } },
});
const { parseHubOrigin } = hubOriginModule as typeof import("@evener/appwire-client/hubOrigin");
if (Object.hasOwn(process.env, "EVENER_HUB_ADDR"))
  throw new Error("EVENER_HUB_ADDR has been removed; set EVENER_HUB_URL to an HTTP(S) origin.");
const hub = parseHubOrigin(process.env.EVENER_HUB_URL ?? "http://127.0.0.1:9180");

// A test file that reports nothing for its phase's own deadline plus this grace
// fails the run (scripts/stallWatchdog.mjs). An import has no deadline of its
// own, so the grace is its whole allowance, sized at roughly five times the
// slowest import observed under heavy CPU contention.
const STALL_GRACE_MS = 120_000;

export default defineConfig({
  plugins: [
    react(),
    glassWorker(__dirname),
    restoreDistPlaceholder(),
    largeChunksStayLazy(),
    stallWatchdog({ graceMs: STALL_GRACE_MS }),
  ],
  // Keep the dep-optimizer cache inside this checkout by default. Vite defaults
  // it to node_modules/.vite, and fleet worktrees symlink node_modules to ONE
  // shared install (docs/developing-evener/conventions/agent-fleets.md), so
  // that default's dep-cache temp dir is shared by every lane and every
  // concurrent Vite process - which races (issue #1586). path.join(__dirname,
  // ...) is lexical and never follows the symlink. make test-web starts only
  // vitest's Vite, and make test-web-browser, which runs guards side by side,
  // gives each guard its own cache (browserguard.vite.config.mjs).
  //
  // EVENER_FRONTEND_VITE_CACHE_DIR moves the cache to a writable root the
  // caller owns: the web gate (cmd/evener-dev/webchecks.go) points it at each
  // check's private scratch directory, so a read-only checkout - which cannot
  // hold .vite-cache and fails the optimizer with EACCES - still runs its
  // vitest suite (issue #4193). An empty value falls back to the checkout, the
  // same truthiness BROWSER_GUARD_VITE_CACHE_DIR uses below.
  cacheDir: process.env.EVENER_FRONTEND_VITE_CACHE_DIR || path.join(__dirname, ".vite-cache"),
  build: {
    assetsDir: "webassets",
    outDir: "dist",
    emptyOutDir: true,
    // Vite's 500 kB warning is a heuristic for eager chunks. The two lazy
    // vendor chunks measured above are 629.66 kB (@mermaid-js/parser) and
    // 1,502.08 kB (elkjs); largeChunksStayLazy proves every chunk over 500 kB
    // stays off the entry's static import graph, so the limit sits just past
    // the measured maximum.
    chunkSizeWarningLimit: 1600,
  },
  // These mirror tsconfig.json's paths - tsconfig paths are invisible to Vite,
  // so the alias is what the bundler, the dev server, Vitest and the five
  // browser guards all resolve through. The targets are the package's
  // TypeScript sources, never dist/: dist/ is gitignored and never built in a
  // dev or test flow. An alias key also matches `<key>/<subpath>`, so the
  // specific entries have to come first or the root entry swallows them.
  resolve: {
    alias: {
      "@evener/appwire-client/palette": path.join(appwirePackageDir, "palette.ts"),
      "@evener/appwire-client/docContent": path.join(appwirePackageDir, "docContent.ts"),
      "@evener/appwire-client/hubOrigin": path.join(appwirePackageDir, "hubOrigin.ts"),
      "@evener/appwire-client/pairing": path.join(appwirePackageDir, "pairing.ts"),
      "@evener/appwire-client/state/navigation": path.join(appwirePackageDir, "state", "navigation", "index.ts"),
      "@evener/appwire-client/state/credentials": path.join(appwirePackageDir, "state", "credentials", "index.ts"),
      "@evener/appwire-client/state/extensions": path.join(appwirePackageDir, "state", "extensions", "index.ts"),
      "@evener/appwire-client/state/mutation": path.join(appwirePackageDir, "state", "mutation", "index.ts"),
      "@evener/appwire-client/state/connection": path.join(appwirePackageDir, "state", "connection", "index.ts"),
      "@evener/appwire-client/testing": path.join(appwirePackageDir, "testing"),
      "@evener/appwire-client": path.join(appwirePackageDir, "index.ts"),
      // Resolution runs from the importer, and the package's test files sit
      // above a repo root with no node_modules, so their bare imports find
      // nothing. tsconfig.json's paths name the same dependencies for the same
      // reason. Only the ones those files actually import are listed: a new
      // one fails loudly here rather than resolving to a second copy.
      "@testing-library/react": path.join(__dirname, "node_modules", "@testing-library", "react"),
      react: path.join(__dirname, "node_modules", "react"),
      // The package has its own node_modules once `npm ci --prefix
      // appwire-client/typescript` has run for `make test-api-package`, and
      // typescript is one of its devDependencies - so locally this alias looks
      // redundant and CI's web job, which installs only this app, fails
      // without it. scripts/package-test-files.mjs now holds every bare
      // specifier in the package's test graph against the keys of this block.
      typescript: path.join(__dirname, "node_modules", "typescript"),
      // The keybinding suites inject tinykeys' real parseKeybinding through
      // the package's KeybindingParser port; the package itself never names
      // tinykeys, so this alias serves only its tests.
      tinykeys: path.join(__dirname, "node_modules", "tinykeys"),
      tweetnacl: path.join(__dirname, "node_modules", "tweetnacl"),
      // The package's ANSI parser; the package has no install of its own in the web job.
      anser: path.join(__dirname, "node_modules", "anser"),
      // The package's pure-JS SHA-256 fallback for plain-HTTP hubs.
      "@noble/hashes/sha2.js": path.join(__dirname, "node_modules", "@noble", "hashes", "esm", "sha2.js"),
    },
  },
  server: {
    host: "127.0.0.1",
    // Jesse reaches dev servers from remote machines as magic-kingdom (the
    // tailscale hostname). Vite blocks non-localhost Host headers by default,
    // so remote dev serving opts in with a comma-separated host allowlist;
    // unset keeps Vite's default protection unchanged.
    allowedHosts: process.env.EVENER_DEV_ALLOWED_HOSTS?.split(",").map((h) => h.trim()),
    fs: {
      // Agent worktrees keep cmd/evener-hub/frontend/node_modules as a symlink
      // to one shared install (see docs/developing-evener/conventions/agent-fleets.md), whose
      // realpath sits outside the worktree entirely. global.css's @font-face
      // src ("../../node_modules/...") gets rewritten to that realpath as a
      // /@fs/ request when Vite transforms the CSS, and Vite's fs.allow
      // denies any /@fs/ path outside its allow list - so every font 404s
      // and every browser-guard case fails with "a web font this page
      // requested failed to load" (kata 4s8g). server.fs.allow replaces
      // Vite's computed default rather than extending it, so
      // searchForWorkspaceRoot reproduces that default explicitly; the
      // second entry is the one addition, the shared install's real path.
      // In a normal (non-symlinked) checkout this resolves to the same
      // directory already covered by the first entry, so it's a no-op there.
      // The hub's recorded wire fixtures (cmd/evener-hub/testdata) are the
      // last entry: the package's testing/hubWireFixtures.ts loads
      // authwire/responses.json through a `?raw` import, and Vitest's jsdom
      // suites transform that import through this server, which denies any
      // file outside the allow list. The daemon's recorded notification frames
      // (agent/testdata/notificationwire), its system events and steers
      // (agent/testdata/systemeventwire), its tool calls
      // (agent/testdata/toolwire), its subagent calls
      // (agent/testdata/subagentwire) and its automatic memory refreshes
      // (agent/testdata/memorycontextwire) reach the same suites the same way,
      // through the package's testing/*WireFixtures.ts loaders. The outline
      // parity rows the daemon writes to testdata/outlineparity let the
      // transcript suites assert on real stripped rows too.
      allow: [
        searchForWorkspaceRoot(__dirname),
        fs.realpathSync(path.join(__dirname, "node_modules")),
        appwirePackageDir,
        path.join(__dirname, "..", "testdata"),
        path.join(__dirname, "..", "..", "..", "agent", "testdata", "notificationwire"),
        path.join(__dirname, "..", "..", "..", "agent", "testdata", "systemeventwire"),
        path.join(__dirname, "..", "..", "..", "agent", "testdata", "summaryfailurewire"),
        path.join(__dirname, "..", "..", "..", "agent", "testdata", "toolwire"),
        path.join(__dirname, "..", "..", "..", "agent", "testdata", "subagentwire"),
        path.join(__dirname, "..", "..", "..", "agent", "testdata", "memorycontextwire"),
        path.join(__dirname, "..", "..", "..", "testdata", "outlineparity"),
      ],
    },
    proxy: {
      // changeOrigin + an explicit Origin header: the hub's same-origin
      // guard (internal/httpguard) only admits its own host as Origin, so
      // the browser's dev-server origin must be rewritten on the proxied
      // WebSocket upgrade or /rpc never connects in dev.
      "/rpc": { target: hub, ws: true, changeOrigin: true, headers: { Origin: hub } },
      "/api": hub,
      "/auth": hub,
      "/doc": hub,
      "/s": { target: hub, bypass: (req) => (req.url?.includes("/images/") ? undefined : req.url) },
    },
  },
  test: {
    environment: "jsdom",
    // Vitest collects relative to its root - this config's directory - so the
    // package's own test files, now at appwire-client/typescript/, fall
    // outside the default glob and would silently stop running. The first
    // entry restates that default; the second is the addition. They run here,
    // not under the package's own gate, because they import `vitest`, `react`
    // and `@testing-library/react` bare and load their .jsonl fixtures through
    // Vite's `?raw`: this app's install already provides all of that, while
    // giving the package its own dev dependencies would change what
    // `npm ci --prefix appwire-client/typescript` fetches for the
    // qualification gate, which needs only typescript, tinykeys and ws.
    include: [
      "**/*.{test,spec}.?(c|m)[jt]s?(x)",
      "../../../appwire-client/typescript/**/*.{test,spec}.?(c|m)[jt]s?(x)",
    ],
    // The top-level scripts/*.test.mjs files are node:test suites that `npm test`
    // runs with `node --test`. Vitest finds no suite in them, but loading one
    // still starts its node:test run, and the worker teardown that follows skips
    // its after hooks, so a bare `vitest run` leaked the processes they start.
    exclude: [...configDefaults.exclude, "scripts/*.test.mjs", "e2e/**"],
    // Node 26's experimental Web Storage global shadows jsdom's working
    // localStorage unless it is disabled in each Vitest worker.
    execArgv: ["--no-experimental-webstorage"],
    // vmThreads keeps each file's module registry and jsdom isolated in its own
    // VM context but reuses the worker, so jsdom itself (~450ms to load) loads
    // once per worker instead of once per file: the threads pool spent more CPU
    // re-loading jsdom than running tests (113s -> 41s wall at 8 workers). The
    // global is then the jsdom window itself, so a test cannot replace its
    // non-configurable members (location) or assign getter-only ones
    // (localStorage: use installLocalStorage), and `instanceof` fails for
    // objects built in the runner's realm, such as vi.mock's wrapper errors.
    pool: "vmThreads",
    // VM contexts grow a worker's memory file after file, and the default
    // recycle point is 1/maxWorkers of SYSTEM memory - effectively never on a
    // big host, and the whole machine on a small one. Recycling at 512MB held
    // the suite to ~3GB peak RSS at 4 workers (8.3GB unbounded; 2GB on the
    // threads pool) with no measurable wall-time cost.
    vmMemoryLimit: "512MB",
    // Frontend stores, pane registrations, and module mocks are deliberately
    // module-scoped. Keep each file's module registry and jsdom isolated: a
    // worker-count change otherwise changes file-to-worker assignment and can
    // hand a test another file's singleton or mock before its first hook runs.
    // Per-file teardown still matters for timers, clients, and listeners that
    // can outlive that file's environment.
    isolate: true,
    // Vitest 4 moved threads.maxThreads/minThreads to this top-level,
    // single-value option (poolOptions.threads.* is deprecated - a
    // `test.poolOptions` warning fires if used). Direct Vitest invocations
    // (`npx vitest run`) size from the host's spare capacity the same way the
    // canonical npm test command does (scripts/defaultMaxWorkers.mjs and
    // scripts/lib/load-aware-workers.sh): up to four workers on an idle host
    // and backing off as load rises, so a loaded host is not oversubscribed.
    // Never fewer than two, whatever the entry point: with one worker vitest
    // shares a single VM context across every file (see src/testSetup.ts), so
    // a one-CPU container must still get two.
    maxWorkers: defaultMaxWorkers(),
    setupFiles: ["./src/testSetup.ts"],
    // Vitest skips stylesheets. ProseMirror reads its editor's computed
    // white-space and warns when it collapses, so that one is loaded.
    css: { include: [/skilleditor\.module\.css/] },
    // A handful of shell suites must import the real pane modules from inside
    // beforeAll rather than statically: those modules transitively pull in
    // stores/prefs, whose createStore initializer reads localStorage at module
    // scope, so the in-memory storage stub has to be installed first. That
    // puts Vite's transform of the whole dockview/session/welcome graph
    // (measured at ~4.1s idle) inside a hook, where the default 10s ceiling is
    // a coin flip on a loaded machine - it fired repeatedly with a dozen
    // concurrent vitest processes. The work is real and awaitable, so the
    // ceiling is the wrong lever to leave at its default; it stays a tripwire
    // for a genuine hang, just one sized for the transform it has to cover.
    hookTimeout: 60_000,
    coverage: {
      provider: "v8",
      // The package sits outside this app's root, and v8 coverage drops such
      // files silently without this - which would take ~45 well-tested source
      // files out of the denominator and move the `web` floor for a reason
      // that has nothing to do with how well anything is tested. It brings in
      // the package files a test LOADS; the include glob's other job, putting
      // a file no test touches in the denominator at 0%, does not reach past
      // the root either way, so scripts/package-coverage.mjs asserts after the
      // run that every compiled package module is present.
      allowExternal: true,
      // Vitest reports only the files a test actually loaded, so a subsystem
      // with no test at all scores as ABSENT rather than as zero - the same
      // false green the Go side guards with its gap map. Naming the whole
      // source tree here puts every file in the denominator, so an untested
      // pane shows up as the 0% it is. (Vitest 4 removed `coverage.all`; an
      // explicit `include` is now the only lever for this.)
      include: ["src/**/*.{ts,tsx}", `${appwirePackageDir}/**/*.{ts,tsx}`],
      exclude: [
        "src/**/*.test.{ts,tsx}",
        "src/**/*.d.ts",
        `${appwirePackageDir}/**/*.test.{ts,tsx}`,
        // Fixtures, harnesses, the setup file and its guards exist to feed
        // tests, and scoring them measures the test rig rather than the app.
        // They are named by the conventions they follow, so a new helper is
        // left out without an entry here.
        `${appwirePackageDir}/fixtures/**`,
        `${appwirePackageDir}/testing/**`,
        `${appwirePackageDir}/state/mutation/testing.ts`,
        `${appwirePackageDir}/**/*TestUtils.ts`,
        "src/**/testing/**",
        "src/**/*TestUtils.{ts,tsx}",
        "src/**/*.testFixture.ts",
        "src/**/*.testSupport.ts",
        "src/test[A-Z]*.ts",
        // The one-line reload seam every test spies on, so no test can execute
        // it.
        "src/shell/pageReload.ts",
        // A benchmark is not run by `vitest run`, so counting it only ever
        // reports 0% for code no test was ever meant to execute.
        "src/**/*.bench.ts",
        `${appwirePackageDir}/**/*.bench.ts`,
        // The dev harness, gallery, and their standalone entry points back
        // the layout/overflow/spawn guard pages, not shipped runtime - the
        // same carve-out scripts/coverage/fuzzcov-ignore.txt grants dev-only tooling.
        "src/dev/**",
      ],
      reportsDirectory: "coverage",
      // json-summary is what scripts/coverage/coverage-floor.sh's web and
      // client rows read;
      // text-summary keeps the terminal readable; html is for reading a miss.
      reporter: ["text-summary", "json-summary", "html"],
      // Report even on failure so the html report is there to read beside a
      // red test. coverage-floor.sh prints no percentage for a failed suite.
      reportOnFailure: true,
    },
  },
});
