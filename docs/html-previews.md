# HTML previews

An interactive Evener session can author self-contained single-page HTML apps — such as interactive diagrams, data visualizers, calculators, or UI prototypes — and publish immutable snapshots inline in the web transcript using the `display_html` tool.

## Who can author previews

Authoring HTML previews requires an interactive, project-bound root session running on the owning host:

- The session writes editable drafts under `sessions/<session-id>/apps/` and publishes a snapshot by calling `display_html` with one clean, relative `.html` filename (regular UTF-8 file, no symlinks, at most 1 MiB).
- Its first-message skill picker includes the bundled **`building-html-apps`** guide skill (see [Skills](skills.md#bundled-skills)).
- In [Code Mode](code-mode.md), the agent can generate files inside `run_code` and publish them with a direct `display_html` call so each snapshot has its own recorded transcript entry.
- Unattended CLI runs, delegates, and sessions using a custom `--state-dir` cannot author previews.

## View inline or open in a document tab

In the browser workspace:

- **Inline preview:** Each published snapshot renders inline at reading width and sizes to its content height up to two viewport heights (taller apps scroll inside the frame).
- **Document tab:** Select **Open** on the preview header to open that exact snapshot version in a document tab beside the conversation (or full-screen on mobile with **Back**). Re-clicking **Open** focuses the existing tab rather than opening duplicates, and newer revisions never overwrite an open snapshot tab. Closing the tab returns the live app inline at your reading position. You can also drag the tab into a separate window.
- **iPhone client:** Interactive snapshot previews and snapshot-source viewing are browser features; on iPhone, `display_html` appears through the generic tool evidence view.

If the owning host temporarily disconnects, an open web transcript retries a failed preview read when the host reconnects or when you reopen the disclosure.

## Immutable snapshots, forks, and cleanup

Every `display_html` call commits an immutable snapshot into a per-project bare Git store (`html-apps.git` beside the project's sessions directory) keyed by its `snapshot_ref`. Editing the draft file later never alters earlier previews in the transcript.

- **Forks and Asides:** Interactive forks (including **Aside: fork to side thread**) pin every display in the transcript and seed editable drafts for the new session. One-shot CLI forks (`--resume-with`) and delegates created with `fork_context` keep read-only pins without seeding editable drafts.
- **Clear and delete:** Clearing a session closes the previous session's preview tabs. Archiving preserves all pins. Deleting a session releases its pins, and unreachable snapshot objects are pruned on subsequent hub startups after Git's two-week grace period.

## Security boundary

HTML previews are isolated by default without requiring any deployment toggle:

- **Source endpoint:** `GET /api/html-displays/{qualifiedSessionRef}/{displayID}` requires authentication and returns `text/plain` with `X-Content-Type-Options: nosniff`, no caching, and no referrer.
- **Opaque sandboxed frame:** The interactive web viewer embeds the decoded source inside a child `iframe` with `sandbox="allow-scripts"` (opaque origin, no cookies or hub DOM access, no referrer, no app bridge) and a strict Content Security Policy plus `Connection-Allowlist` denying network connections, subresources, forms, workers, objects, and nested frame URLs (inline scripts, inline styles, and local `data:` media are permitted).
- **Pre-render boundary proof:** Before mounting author markup, the viewer verifies that the browser enforces `Connection-Allowlist` in a temporary opaque child frame. If the browser does not enforce that policy, the viewer refuses to execute the markup and displays the literal HTML source with the reason instead.

This boundary prevents ordinary network egress from author scripts, though it is not a full substitute for independent network isolation when viewing untrusted HTML. See [Security](security.md).
