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
