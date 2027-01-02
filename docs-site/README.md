# Evener website and documentation site (`evener.org`)

Edit the source named in [publication.json](publication.json). The build
replaces `.generated/`. See [Writing and checking Evener documentation](../docs/developing-evener/documentation.md)
to find the guide, skill, or generator that owns a topic.

## Build and preview

Use a current Node 22 or 24 with npm, Git, Make, and Python 3 (`python3`). From the repository
root, check that `docs-site/node_modules` is not a symlink before you run
`npm ci`. A clean install can erase another checkout's dependencies.

```sh
npm --prefix docs-site ci
(cd docs-site && npx playwright install chromium)
make docs-check
npm --prefix docs-site run preview -- --host 127.0.0.1 --port 4173
```

Open `http://127.0.0.1:4173/`. Stop the preview before running Playwright,
which needs ports 4173 and 4174 free. `make docs-check` runs the frontend
preflight for the demo and the site's `build` script, which includes `check`.
The Pages artifact is
**`docs-site/.vitepress/dist/`**. It contains HTML for the product pages and `/docs/`,
local-search data, `markdown/` exports, and `llms.txt`.
No hosted search service is used.

`npm --prefix docs-site run dev` builds the demo once, then serves the site with
live reload. VitePress watches the staged files. Restart the command to
restage edits to canonical Markdown or rebuild the demo.

For browser checks after building:

```sh
cd docs-site
npx playwright test
```

The publisher tests and tutorial tours launch Playwright's Chromium directly.
Keep it installed even if you set `DOCS_BROWSER_CHANNEL=chrome` to use an
installed Chrome for the browser suite or the demo captures.

`npm run test:coverage` runs the script tests and prints a coverage table. It sets
no floor. `web.mjs` and `refresh.mjs` read low there, because the tours that use
them run in the documentation workflow, and code sent into a page is not counted.

The browser suite starts and stops its own preview server. It answers the demo's
question on the home page and full screen, copies a
command, checks that the published installer rejects a relative prefix before
downloading a binary, and checks page widths,
navigation, keyboard focus, local search and the AppWire table.
It also builds an isolated fixture with the production theme and checks
actual Mermaid SVG output on initial load, client navigation, and browser back.
It checks that a broken diagram leaves its source visible and that labels
cannot inject forbidden markup.
Fixture pages never enter the publication manifest or the Pages artifact.

## The demo and its pictures

The demo at `/demo/` is the real browser workspace from
`cmd/evener-hub/frontend`, running against an in-memory hub with a scripted
story. `src/dev/site-demo/` holds the story and `site-demo.html` is its entry.
The hub runs in the browser. Both the home page and the full-screen demo
tell visitors that no model runs.

`scripts/build-demo.mjs` builds it into `.generated/public/demo/`, then opens it
in Chromium and captures `stills/*.png` in both themes and `og-card.png` at
1200 × 630 for link previews. The home page starts with a still.
At 760 CSS pixels or wider, a plain click starts the demo in place. On a
narrower screen the link opens `/try.html`, which loads the same demo in a
full-page layout. The build generates both the stills and the demo bundle.

## Publication manifest

[publication.json](publication.json) separates two kinds of Markdown.
Both use repository-relative `source` paths and unique staged `path` values.
For example, these entries select the product home and the guide home.

```json
{
  "sitePages": [
    { "source": "docs-site/site/index.md", "path": "index.md", "title": "Evener" }
  ],
  "pages": [
    { "source": "docs/index.md", "path": "docs/index.md", "title": "Overview", "group": "Start" }
  ]
}
```

- `sitePages` contains the product pages. The publisher copies these files
  as written. They can embed Vue components from [the theme](.vitepress/theme/components/).
  Edit the [navigation](.vitepress/config.mjs) separately.
- `pages` supplies the guide sidebar, Markdown exports, and `llms.txt`.
  Order entries by task. The first appearance of each `group` sets its
  position. Use the chapter's H1 as its `title` except for the overview
  and groups in `collapsedGroups`, which start closed. Keep all top-level
  chapters in `docs/` listed and keep `docs/internals/` out of the guide.
- `assets` lists repository files to copy under `assets/`, preserving their
  paths. `files` copies each `source` to its specified `path`, including
  the installer at `/install.sh`. The publisher also copies
  [site/public/](site/public/) into the public root when it stages product pages.
- `standalone` lists HTML built outside VitePress, such as `demo/index.html`.
  The output check requires these files and rejects unexpected HTML apart
  from the 404 page.

To publish a new chapter, add its row and link it from a task guide or the
[overview](../docs/index.md). Keep research, plans, and mockups in the
repository. A link to them does not add them to the site.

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

For guide chapters, the publisher checks local targets before staging. Published
page links become root-relative `/docs/` HTML URLs. Markdown exports instead link
to absolute Markdown URLs on `https://evener.org`. Links to existing unpublished
documents and source files resolve to GitHub on `main`; directories use GitHub
tree URLs.

Relative links resolve from the canonical source, not its new site route.
Leading `/` means repository root in source Markdown. Spaces are URL-encoded.
Markdown fragments must match headings or explicit HTML IDs, including duplicate
headings. Code fences remain code. External HTTP, HTTPS, mail and telephone links
are preserved without network checks. Source-code fragments use GitHub `#L1` or `#L1-L3` syntax and must name existing lines.

Use ordinary Markdown and GFM tables. Each guide chapter needs one H1. Use Markdown links
and images instead of raw HTML attributes. Unsupported HTML/components fail the
check rather than leaking renderer code into exports. The allowed tags are `a`, `br`, `details`, `summary`, `kbd`, `sup`, and
`sub`. Only `id`, `title`, and `open` attributes are allowed. Exported content is complete, not a summary.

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

`primeradiant.com/evener` redirects to this site and keeps the subpath. Every
VitePress page, including the 404 page, carries the `go-import` tag from
`.vitepress/config.mjs`, which is how `go get` finds the repository for
`primeradiant.com/evener` and the packages below it.

Generated absolute links (Markdown exports, `llms.txt`, absolute asset URLs)
name `https://evener.org`, matching the apex domain a reader lands on. Changing
the domain also requires updating the publisher in `scripts/prepare.mjs`,
the sitemap, canonical links, and social image in `.vitepress/config.mjs`,
and any absolute URLs in the guide and product pages.

The site tracks `main`. Released binaries can lag the guide. Installation chapter
owners must explain snapshot versus release installation beside those commands.

Vite is overridden to the patched 6.4 series because VitePress 1.6.4's default Vite
5 dependency has known development-server advisories. Keep the lockfile and
browser/build checks current when updating either package. Bind local preview
servers to loopback, not a public interface.
