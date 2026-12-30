# Harbor full-app fixture

This development-only entry renders the **real AppShell, routing, stores, panes,
transcript engine and widgets** against a deterministic `FakeClient` RPC boundary.
It is not a live hub or a provider execution test. Fixture sends and question answers
stay in this browser's in-memory client; reload resets fixture session data. Real
browser-local preferences persist. Never enter credentials in this preview.

## Launch locally

This fixture requires a local dependency install. Its Vite config rejects
a symlinked frontend `node_modules` even when the regular preflight accepts
it. If yours is linked, use a separate checkout with no linked install.
Run the [frontend preflight](../developing-evener/frontend-gates.md#preflight-scripts-and-symlinked-node_modules)
there or run `npm ci` in that checkout’s frontend directory. Never run
`npm ci` through a symlink. From the repository root run

```sh
cd cmd/evener-hub/frontend
./node_modules/.bin/vite --config scripts/editorial-preview.vite.config.mjs --host 127.0.0.1 --port 5197 --strictPort
```

Open `http://127.0.0.1:5197/`. Use the root route. Reloading a fixture route
restores the scripted data. Stop the server when finished. The isolated
configuration removes the inherited proxy and denies hub endpoints.

## Review the running interface

Use a private browser profile. Compare light/dark, M/XL text, 320/390px phones,
wide desktop and a narrow desktop split. Theme/font controls are at
`/settings/theme`; choose them normally, then reload to check persistence.

| Role | Route and concrete tasks | Source coverage |
|---|---|---|
| Phone workflow | `/`; use Sessions drawer/rail to open **Editorial fixture parent**, type a fixture-only message and Send; open **Editorial fixture question**, choose Tool evidence and Send answer; return to parent. | AppShell, StackHost, rail, real Composer and AskDock; scripted reflected mutation receipt + authored reply + navigation invalidation. |
| Tool evidence/failure | `/s/local%3Aeditorial-parent`; distinguish completed/failed/in-progress shell rows. Disclose **Reading long native source evidence**: first disclose action if hidden, then activate the action-line chevron to open native numbered output. Click **Show 60 earlier lines** to expose the long line 31, then scroll the real transcript to inspect its wrapping without losing adjacent controls. | ToolRow's action/body disclosures plus CodeBlock's retained-tail disclosure; real shell and numbered source renderers; long retained source wraps within its code block; disclosure follows the selected display level and explicit reader choice. A nonzero shell exit alone gets no inline failure mark. |
| Collaborators | Parent; compare a settled report, an active child with an earlier report, and a child whose state is unavailable. Expand the row for details. Use independent **Open transcript**, inspect the distinct child content, then Back/parent rail. Also open **Editorial fixture child** directly from rail. | Owning stable diagnostics projections deliberately disagree with old launch receipts. Distinct child/ref snapshots; real read-only Transcript and session navigation. No launch receipt supplies current state. |
| Nested collaborators | At `/s/local%3Aeditorial-parent`, use **Open transcript** on **Inspect the independent child transcript**, then on **Inspect editorial-grandchild independently**. Check grandchild-authored evidence, no composer, and Back to the immediate child. Separately load `/s/local%3Aeditorial-child` and repeat; from grandchild open **Inspect editorial-great-grandchild independently**, then Back to grandchild. Reopen a descendant, open Sessions, and select **Editorial fixture resumed**: the explicit new route must win. | Real trusted-pointer Open/Back/new-route automation; exact target and read-only focus, original parent stays main, immediate parent retained, no intermediate location prefetch or workspace mutation. Six distinct snapshots, truthful immediate-parent and top-level-owner navigation. Inline collaborator reports can legitimately show descendant prose before opening; inspect the transcript's own authored message, not just matching body text. |
| Settings/keyboard | `/settings/theme` and `/settings/credentials`; change preferences/reload, open **Connect provider**, select **Anthropic** and submit empty endpoint to see validation, Escape and verify trigger focus. Do not save credentials or test a provider. In parent, focus Session actions, Enter, Escape; open Overview (About/Tasks tabs). | Real settings sections, provider connection dialog, Menu/Dialog, preference persistence, actual Overview tabs. |

Use [Harbor’s review checklist](design-system.md#review-before-shipping)
to compare the same states on a phone, a narrow split and a wide desktop.
On desktop, check both sides of the 520 px pane threshold for speaker
icons. Expand a step with a long path and make sure the page itself stays
put. Check the final line above the composer with the keyboard open.

## Verification

```sh
npx vitest run src/dev/editorial-preview
node --test scripts/editorial-preview*.test.mjs
```

The HTTP route-isolation test admits no dependency optimizer: it checks fixture
HTML routing and backend/filesystem denial without executing modules. Run
repository `make test-web`, `make test-web-browser` (the Playwright E2E smoke
suite; see [web-testing.md](../developing-evener/web-testing.md)), and frontend
`npm run build` after integration.

## Coverage limits

This validates deterministic frontend interactions, not real provider execution,
live transport, credentials, session daemon persistence or a hands-on usability
panel's endorsement. Only the named fixture session refs/RPCs are supported;
unexpected RPCs reject and are recorded. Spawn catalogs and directory validation
are fixture-backed, but starting a provider session, file/document/image fetching,
credential writes/tests, job-output execution and unrelated settings RPCs are not
simulated. Existing real-component widget/type/surface galleries and the
Playwright E2E smoke suite supplement this full-shell fixture; they do not
substitute for manual review of its tasks.
