# Web unit and E2E testing playbook

How to write useful, durable tests for `cmd/evener-hub/frontend` and `appwire-client/typescript` without building brittle test harnesses. For repo-wide determinism, flake triage, and copy-as-oracle rules, see [testing.md](testing.md). For Biome, typecheck, and preflight commands, see [frontend-gates.md](frontend-gates.md).

## The cardinal rule: stop overtesting design tweaks and flakes

Small visual or CSS tweaks do not get automated unit tests or browser harnesses. Spacing, alignment, typography, colors, icon swaps, responsive polish, and breakpoint adjustments belong in visual review against the running app, `/dev/widgets`, or `/dev/surfaces`, not in brittle assertions that break on the next design pass.

Timing flakes get their synchronization bug fixed at the source. Never add a custom guard script, wrapper process, or widened timeout to paper over a race. If a UI flow races, await the real state transition or protocol completion in product code first.

Keep every test proportional to the logic it covers. When adding a branch or edge case, extend an existing test or table instead of writing a 300-line test file for a 15-line UI change.

## Web unit tests (Vitest + jsdom)

Vitest runs in jsdom under `make test-web` (`cmd/evener-hub/frontend`). Use it for fast, deterministic behavioral checks where jsdom is the right tool.

### What to test

- State transitions, reducers, and stores (`src/stores/`, `appwire-client/typescript/state/`).
- AppWire request/notification encoding, decoding, and protocol state machines.
- Keyboard shortcuts, focus handoffs, and composer submit, cancel, queue, steer, and retry state machines.
- Meaningful user interactions on components: clicking controls, submitting forms, toggling states, and asserting the resulting requests or accessible state changes.

### What never to test

- **Reading CSS files as text.** Never load `.module.css` or `.css` files with `fs.readFileSync` and regex-match declarations, selectors, or token names. Text checks over CSS do not prove browser rendering, and they break on every harmless stylesheet refactor.
- **Computed geometry in jsdom.** jsdom evaluates no CSS cascade and reports zero-sized boxes. Do not assert pixel offsets, bounding rects, or layout metrics there.
- **Exact DOM structure or CSS class names.** Do not assert wrapper `<div>` nesting, internal element tags, or module class strings when an accessible role, state attribute, or behavior proves the contract.
- **Human-readable copy.** Never assert on UI phrasing, labels, empty states, or error text (see [Copy Is Not a Test Oracle](testing.md#copy-is-not-a-test-oracle)). Locate controls by role and accessible name, and assert behavior or state transitions instead.
- **Mocked internals.** Do not mock internal stores or sibling helpers just to watch them get called. Keep fakes at the boundary (a fake AppWire client, fake storage, or explicit test clock).

### Running web unit tests locally

Run targeted files directly during development, and verify types explicitly (`vitest` strips types without checking them):

```sh
cd cmd/evener-hub/frontend && npx vitest run src/path/to/file.test.tsx
cd cmd/evener-hub/frontend && npm run typecheck
cd cmd/evener-hub/frontend && npm run lint
```

Run the full frontend unit, typecheck, and Biome gate from the repository root:

```sh
make test-web
```

### Stalled test runs

Vitest bounds a test with its timeout and a hook with `hookTimeout`, but nothing bounds a file's import, and neither deadline can fire in a worker thread blocked in a native call. Such a file reports nothing and the run waits on it in silence. `vite.config.ts` installs a watchdog (`scripts/stallWatchdog.mjs`) on Vitest's main thread for every entry point: a file that reports nothing for four minutes (two minutes past the suite's longest test timeout) fails the run. The report names each stalled file and where it stopped (importing, in a test, or in a hook), lists the other running files and the host's load average, and the run exits 137: a worker blocked in a native call would hold a normal exit until that call returns. The cause is the phase the report names, not the test's assertions:

- **Importing, with little CPU use.** The worker is waiting on the host, usually on filesystem metadata (a stalled process samples in `realpath` and `getattrlist`). Measure metadata calls before changing timeouts or dependencies: `cd cmd/evener-hub/frontend && time node -e 'const fs = require("node:fs"); for (const f of fs.readdirSync("node_modules", { recursive: true })) fs.realpathSync("node_modules/" + f)'` takes under two seconds on a healthy Mac. On a macOS host where those calls are slow, a Linux container that bind-mounts the checkout inherits the delay, and an exact copy of the source on a container volume does not, so run the suite from a volume copy until the host recovers.
- **In a test or hook, under load.** The worker is starved of CPU or memory. Both `npm test` (`make test-web`) and `vite.config.ts`'s default `maxWorkers` size the worker pool from the host's spare capacity at start time ([testing.md](testing.md#frontend-setup-boundary)), backing off from four workers toward the two-worker `vmThreads` floor as load rises. Start-time sizing cannot shrink a run already in flight when heavy local workloads begin mid-suite, so on a loaded host run the targeted files you changed and leave the full suite to a quiet machine or CI.

## Web E2E smoke tests (`@playwright/test`)

Playwright (`cmd/evener-hub/frontend/e2e/`) provides a small, fast smoke suite (~8 to 15 journeys) running real Chromium against a real built `evener hub` (serving the embedded `frontend/dist`), real `evener` daemons, and a deterministic scripted `fakellm` provider launched by `evener-dev dev web-e2e-server`.

Its job is integration confidence: proving that the built SPA, AppWire WebSocket transport, real browser rendering, session persistence, and daemon execution work together with zero runtime errors.

### When to add a Playwright test

Add a Playwright test only for a major end-to-end user workflow that crosses browser, WebSocket, hub, and daemon boundaries and cannot be verified in Vitest or Go alone (for example, starting a session, streaming tool execution, reloading a live session, switching sessions, attaching files, or core desktop/mobile navigation).

### When NOT to add a Playwright test

- Never for a CSS or layout tweak.
- Never for single-component visual polish, hover states, or icon alignment.
- Never for store logic or protocol edge cases that Vitest or Go tests already reach faster.
- Never to reproduce a one-off flake by adding a bespoke fixture page or custom driver script.

### Writing reliable Playwright tests

- **Use web-first locators and auto-waiting assertions.** Prefer `getByRole`, `getByLabel`, `getByPlaceholder`, and `getByTestId` with `await expect(locator).toBeVisible()`.
- **Use opaque sentinel tokens for round-trip plumbing.** Send tokens like `E2E_TOOL_TRIGGER` or `E2E_LIFECYCLE_OPEN_101` and assert the scripted reply token (`E2E_REPLY ...`, `E2E_TOOL_DONE ...`) rather than matching natural-language prose.
- **Hold a scripted reply open to assert its live state.** The scripted model answers in milliseconds, and a reply recorded before its live text is published [reaches the browser only as history](../product/history-content.md#live-message-handoff). Have the script call `HoldFinish` on it, assert against `liveAgentMessages`, then let it settle with `finishHeldReplies`.
- **No sleeps or fixed waits.** Never call `page.waitForTimeout` or spin in polling loops.
- **No raw CDP or custom browser harnesses.** Use standard Playwright APIs and `playwright.config.ts` (`webServer` starts and cleanly tears down `evener-dev dev web-e2e-server`).
- **No meta-tests.** Never write unit tests whose job is testing the E2E suite or its runner.
- **Fail on runtime errors.** Keep `pageerror` and console error assertions active on every journey.

### Running and debugging Playwright locally

Install frontend dependencies and Playwright's pinned Chromium once per machine:

```sh
make web-preflight
(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright install chromium)
```

Build the runtime binaries (with fresh embedded `frontend/dist`) and run the full smoke suite from the repository root:

```sh
make test-web-browser
```

After `make build-runtime`, you can iterate on a single spec or run headed directly from `cmd/evener-hub/frontend`:

```sh
cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright test e2e/session-lifecycle.spec.ts
cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright test --headed
```

Playwright records traces on first retry (`trace: "on-first-retry"` in `playwright.config.ts`). On a failure in CI, download the `playwright-e2e-artifacts-*` upload and open the trace locally:

```sh
cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright show-trace test-results/<test-dir>/trace.zip
```

### Browser coverage boundary

CI runs Chromium only. WebKit and Safari behavior (including iOS Safari browser-chrome height and `dvh`/`vh` divergence) stays manual on-device verification rather than an emulated CI runner.
