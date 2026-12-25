# Evener website and documentation site (`evener.org`)

Build `evener.org` — the Evener product website and full public guide from canonical repository Markdown. Product pages live in `docs-site/site/` and `.vitepress/theme/components/`; documentation chapters stay in `docs/`, never `.generated/`.

## Build and preview

Use Node 22 or newer. Run from the repository root:

```sh
npm --prefix docs-site ci
npm --prefix cmd/evener-hub/frontend ci
(cd docs-site && npx playwright install chromium)
npm --prefix docs-site run check
npm --prefix docs-site run build
npm --prefix docs-site run preview -- --host 127.0.0.1 --port 4173
```

Open `http://127.0.0.1:4173/`. The Pages artifact is
**`docs-site/.vitepress/dist/`**. It contains HTML for the product pages and `/docs/`,
local-search data, `markdown/` exports, and `llms.txt`.
No hosted search service is used.

`npm --prefix docs-site run dev` builds the demo once, then serves the site with
live reload.

For browser checks after building:

```sh
cd docs-site
npx playwright test
```

The check and build commands also run tests that launch Chromium, so install it
before either command. `DOCS_BROWSER_CHANNEL=chrome npx playwright test` selects
an installed Chrome for the browser suite only; it does not replace that prerequisite.

`npm run test:coverage` runs the script tests and prints a coverage table. It sets
no floor. `web.mjs` and `refresh.mjs` read low there, because the tours that use
them run in the documentation workflow, and code sent into a page is not counted.

The browser suite starts and stops its own preview server. It answers the demo's
question on the home page and full screen, copies a
command, pipes the published installer into `sh`, and checks page widths,
navigation, keyboard focus, local search and the AppWire table.
It also builds an isolated two-page fixture with the production theme and checks
actual Mermaid SVG output on initial load, client navigation and browser back.
Fixture pages never enter the publication manifest or the Pages artifact.

## The demo and its pictures

The demo at `/demo/` is the real browser workspace from
`cmd/evener-hub/frontend`, running against an in-memory hub with a scripted
story. `src/dev/site-demo/` holds the story and `site-demo.html` is its entry.
There is no model and no server behind it, and the page says so.

`scripts/build-demo.mjs` builds it into `.generated/public/demo/`, then opens it
in Chromium and captures `stills/*.png` in both themes. The product pages show
those stills until a visitor starts the demo, so the pictures always match the
interface in the same commit. Neither is committed.

## Publication manifest

`publication.json` is the sole page and asset inventory:

```json
{
  "pages": [
    {
      "source": "docs/index.md",
      "path": "index.md",
      "title": "Documentation",
      "group": "Start"
    }
  ],
  "assets": ["docs/images/example.png"],
  "files": [{ "source": "install.sh", "path": "install.sh" }],
  "standalone": ["demo/index.html"],
  "collapsedGroups": ["Reference"]
}
```

- `source`: canonical Markdown path relative to the repository root.
- `path`: unique staged Markdown path, with one `index.md` homepage.
- `title`: navigation and `llms.txt` label.
- `group`: sidebar section. Manifest order controls groups and pages.
- `files`: repository files served byte for byte at `path`, such as the installer.
- `standalone`: built HTML that is not a VitePress page. The build check requires it.
- `collapsedGroups`: sidebar groups that start closed.
- `assets`: explicit repository-relative files to publish under `assets/`.

Only listed pages enter the renderer and search. Linked source files and
unpublished documents stay in the repository, not the artifact. Do not add
plans, research, screenshots or mockups merely because a chapter links to them.

The manifest publishes the product pages (`sitePages`: `/`, `/surfaces.html`,
`/capabilities.html`, `/install.html`, `/security.html`, `/try.html`) alongside the user guides
and generated AppWire reference under `/docs/` (`pages`, with `docs/index.md` at
`/docs/index.html`). Update the manifest when adding or removing a public chapter
or site page. The builder validates structure and links; authors must keep product
claims current.

## Link and export rules

```mermaid
flowchart LR
  Manifest[Manifest and canonical Markdown] --> Check[Parse and validate]
  Check --> Stage[Selected pages and assets]
  Check --> Exports[Static Markdown and llms.txt]
  Stage --> Build[VitePress HTML and local search]
  Exports --> Artifact[Checked Pages artifact]
  Build --> Artifact
```

The check parses Markdown and validates local targets before staging. Published
page links become root-relative `/docs/` HTML URLs. Markdown exports instead link
to absolute Markdown URLs on `https://evener.org`. Links to existing unpublished
documents and source files resolve to GitHub on `main`; directories use GitHub
tree URLs.

Relative links resolve from the canonical source, not its new site route.
Leading `/` means repository root in source Markdown. Spaces are URL-encoded.
Markdown fragments must match headings or explicit HTML IDs, including duplicate
headings. Code fences remain code. External HTTP, HTTPS, mail and telephone links
are preserved without network checks. Source-code fragments use GitHub `#L1` or `#L1-L3` syntax and must name existing lines.

Use ordinary Markdown and GFM tables. Each page needs one H1. Use Markdown links
and images instead of raw HTML attributes. Unsupported HTML/components fail the
check rather than leaking renderer code into exports. Plain HTML anchors and
small semantic tags are allowed. Exported content is complete, not a summary.

Mermaid fences render as SVG in the browser through Mermaid's strict-security
renderer. The renderer loads only when a page contains a Mermaid fence and runs
again after client-side navigation. Without JavaScript, the code fence remains
readable. Markdown exports retain the original fenced Mermaid source; they do
not contain Vue components or generated SVG.

`check` runs fixture tests, validates sources and regenerates staging and exports.
`build` also runs VitePress and checks actual HTML targets and fragments, asset
URLs, the `/` base, and exact page/export membership. The fixture tests cover
exclusions, nested paths, spaces, duplicate headings, code fences, images,
reference links and broken targets. No copy-length or wording rules masquerade
as comprehension tests.

## Publishing

Tutorial captures remain version 1: 24 CLI/web checkpoints, with native explicitly
deferred. The workflow retains validated sanitized candidates separately from
the Pages artifact. Use the [tutorial review procedure](../docs/developing-evener/tutorial-tours.md#review-and-publication)
to generate a proposed asset patch and inspect every image and selectable transcript.
The review command neither applies that patch nor publishes it.

`.github/workflows/docs.yml` builds and uploads this same checked artifact on PRs,
main pushes and manual dispatch. It explicitly installs Chromium and runs the
diagram, search and navigation browser checks before uploading. Only a main-branch push or main-branch manual
run can deploy. The deploy job alone receives Pages and OIDC write permissions.
Enable GitHub Pages with GitHub Actions separately and configure the `evener.org`
custom domain in GitHub Pages settings (Actions-based Pages deploys take their
custom domain solely from repository Pages settings). The site is served at
`https://evener.org/`.

Generated absolute links (Markdown exports, `llms.txt`, absolute asset URLs)
name `https://evener.org`, matching the apex domain a reader lands on. Changing
the domain means updating GitHub Pages settings and `origin` in
`scripts/prepare.mjs`.

The site tracks `main`. Released binaries can lag the guide. Installation chapter
owners must explain snapshot versus release installation beside those commands.

Vite is overridden to the patched 6.4 series because VitePress 1.6.4's default Vite
5 dependency has known development-server advisories. Keep the lockfile and
browser/build checks current when updating either package. Bind local preview
servers to loopback, not a public interface.
