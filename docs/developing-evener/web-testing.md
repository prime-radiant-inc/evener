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
- **Browser layout in jsdom.** It has no layout engine. Supply
  dimensions explicitly to test decisions that depend on them.
  Use a browser to verify the actual layout.
- **Exact DOM structure or CSS class names.** Do not assert wrapper `<div>` nesting, internal element tags, or module class strings when an accessible role, state attribute, or behavior proves the contract.
- **Human-readable copy.** Never assert on UI phrasing, labels, empty states, or error text (see [Copy Is Not a Test Oracle](testing.md#copy-is-not-a-test-oracle)). Locate controls by role and accessible name, and assert behavior or state transitions instead.
- **Mocked internals.** Do not mock internal stores or sibling helpers just to watch them get called. Keep fakes at the boundary (a fake AppWire client, fake storage, or explicit test clock).

### Test a transcript reader

Use the real virtualizer, reader, and scroll hook. Supply geometry
at the browser boundary. The [reader fixture](../../cmd/evener-hub/frontend/src/panes/session/transcript/transcriptReadingGeometryTestUtils.ts)
controls measurements in jsdom. With `holdReaderFrames()` active,
`notify()` runs one rendering update.

1. Dispatch pending scroll steps. A handler can enqueue a frame
   for this update.
2. Snapshot the animation callbacks and run those still scheduled.
   One callback can cancel a later callback in the batch.
3. Collect ResizeObserver entries from the resulting geometry.
   A target filter applies only to this delivery.

Frames requested inside a frame or observer wait for the next
update. Calling `release()` after `notify()` advances another
frame. Restore both helpers after the test. Without a frame
holder, jsdom schedules its own animation frames. The fixture
doesn't model layout or the browser's observer loop.

Test the [reading point](../web-ui/README.md#keep-the-entry-in-view)
at a tall entry that shrinks past its old offset. Check which
entry crosses the top and how much of it remains visible, using
the fixture dimensions. Equal virtual and DOM offsets can still
put the wrong message on screen. Cover a closed group, an entry
outside the rendered range, and two panes with the same session.
Interrupt a pending restore with a real scroll input or a jump.
Deliver another measurement and check that the newer choice wins.

For [older pages](../../cmd/evener-hub/frontend/src/widgets/virtuallist/virtuallist.measurementLifetime.test.tsx),
keep the 600-row stress case, including its zero-height rows.
All 380px of content fit in the 500px viewport. Check that the
same DOM node moves down 180px, `scrollTop` stays at zero, and
another unchanged measurement causes no update.

To test offset preservation, start partway through a longer
conversation with room to scroll. Prepend older rows and check
that the same entry keeps its place in the viewport.

In the [opening tests](../../cmd/evener-hub/frontend/src/panes/session/transcript/TranscriptBody.measurementOpening.test.tsx),
hold the first measurements while the saved content loads.
The overflowing page should make no older-page request before
or after placement. Check the restored entry and its offset.
The short page should resume filling without an extra event.

In a browser, stage an image with a draft, read part of a long
reply, then open and close a secondary agent pane. Try a large
width change such as 152px to 352px. Keep the same entry in view
and verify the draft, attachment, focus, and independent scroll
positions. Also check a successful prepend in a long, ended
conversation. Watch for console and rendering errors through the
last size correction. A network response alone proves little.

### Running web unit tests locally

From the repository root, prepare the dependencies and run
focused tests. Vitest strips types, so run the type checker
separately. Keep at least two workers for test isolation.

```sh
make web-preflight
(
cd cmd/evener-hub/frontend || exit 1
npx vitest run src/panes/session/transcript/transcriptReadingGeometryTestUtils.test.ts
npx vitest run src/panes/session/transcript/transcriptAnchors.test.tsx src/widgets/virtuallist/virtuallist.measurementLifetime.test.tsx
npm run typecheck
npm run lint
)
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

After `make build-runtime`, run a single spec or launch the headed browser from the repository root.

```sh
(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright test e2e/session-lifecycle.spec.ts)
(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright test --headed)
```

CI retries once and records a trace on that attempt. Local runs default to zero retries. Download the `playwright-e2e-artifacts-*` artifact from a failed CI run and extract it. Replace the path below with the absolute path to a trace.

```sh
(cd cmd/evener-hub/frontend && ./node_modules/.bin/playwright show-trace /path/to/trace.zip)
```

### Browser coverage boundary

CI runs Chromium only. WebKit and Safari behavior (including iOS Safari browser-chrome height and `dvh`/`vh` divergence) stays manual on-device verification rather than an emulated CI runner.
