# evener.org: a site worth the product

## Intent

Someone who runs coding agents should understand Evener within a minute, touch the
real thing within two, and have it working on their own machine soon after. The
documentation should answer a newcomer's next question before a maintainer's.

The site that shipped in #9181 has the right facts and the wrong shape: an
all-caps label over every section, sixteen interchangeable cards, screenshots of a
"Fake Session" with a black redaction bar, an install box you scroll sideways, and
a first-run guide with contributor test commands in the middle of it.

## Decisions

1. **The demo is the product.** `/demo/` is the real browser client (AppShell,
   stores, transcript, composer) built against an in-memory scripted hub. The home
   page opens on it with a session waiting for an answer. It says plainly that the
   work is scripted and no model is running.
2. **One idea per section, prose over cards.** No all-caps labels, no card grids, no
   dot-joined metadata, no arrows glued to link text. Color appears for status only.
3. **The site looks like Evener.** Source Serif 4 for reading, Schibsted Grotesk for
   the interface, JetBrains Mono for literals a reader might copy. Shared palette,
   light and dark.
4. **The name earns one drawing.** An evener is the pivoting crossbar that shares the
   load across a team of draft horses. That is a dictionary fact and is presented
   as one, not as an origin story.
5. **Install is one line, tested.** `evener.org/install.sh` is the repository's
   `install.sh`, copied at build time. Tagged releases are the default because
   several ship on an ordinary day; the snapshot and read-it-first routes stay
   documented.
6. **Setup is four steps.** Install, start, connect a model, give it a task. The
   guides cover the exceptions, and the install page links to them.
7. **Docs separate guides from reference.** Guides come first; protocol, contract
   and runbook pages move under Reference. Contributor-only material moves to
   `docs/developing-evener/`.

## Honesty rules

- No claim without a source in the repository. No testimonials, numbers or logos.
- The iPhone app has no public download, so the site says so.
- Evener is MIT licensed (`LICENSE`), so the site says "free and open source".

## Out of scope

Analytics, a blog, versioned docs, hosted search, and changes to the product itself.

## Approaches considered

- *Restyle the existing pages.* Cheapest, but the shape is the problem.
- *Move to a new framework.* The VitePress publisher already gives checked links,
  Markdown exports, local search and `llms.txt`. Nothing here needs more.
- *Recorded video or screenshots as the hero.* Goes stale and cannot be touched.
