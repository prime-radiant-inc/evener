# HTML previews

An agent can build a single-page HTML app, such as an interactive diagram, calculator or UI prototype, and show it running inside the web transcript. Use this when you'd rather click through a result than read about it.

## Ask for a preview

```text
Build an interactive HTML preview of this state machine that I can click through.
```

The agent writes the file and calls `display_html`, and the preview appears in the conversation.

## Requirements

- The session must be interactive, tied to a project, and a root session on the host that owns it. Unattended CLI runs, delegates and sessions using a custom `--state-dir` cannot publish previews.
- The file is a regular UTF-8 `.html` file, named by a clean relative path (no symlinks), up to 1 MiB. Drafts live under `sessions/<session-id>/apps/`.
- The bundled [`building-html-apps`](skills.md#bundled-skills) skill, in the first message's skill picker, guides the agent.
- In [Code Mode](code-mode.md), the agent can generate files in `run_code` and publish them with a direct `display_html` call, so each version gets its own transcript entry.

## View inline or open in a document tab

- **Inline:** the preview renders at reading width and grows to fit, up to two screen heights; taller apps scroll inside.
- **Beside the conversation:** use the **Open beside** button on the preview's header to open that version in a document tab (full screen on a phone, with **Back**). Choosing it again focuses the same tab, and newer versions never replace it. Close the tab to return the app inline. You can drag the tab into its own window.
- **iPhone app:** previews don't run there; `display_html` appears like other tool results.

If the host disconnects, an open transcript retries when it reconnects or when you reopen the preview.

## Versions, forks, and cleanup

Each `display_html` call saves a permanent copy (a snapshot), so editing the draft later never changes earlier previews.

- **Forks:** interactive forks, including **Aside: fork to side thread**, keep every preview and get editable copies of the drafts. One-shot CLI forks (`--resume-with`) and delegates created with `fork_context` keep the previews read-only, without drafts.
- **Clear:** closes the earlier session's preview tabs.
- **Archive and delete:** archiving keeps every preview. Deleting a session releases them; unused data is removed at a later hub startup, after a two-week grace period.

## What a preview can and cannot do

Previews are isolated by default:

- The app runs in an `iframe` with `sandbox="allow-scripts"`: an opaque origin with no cookies, no access to the hub page, no referrer and no channel to the app.
- A Content Security Policy and `Connection-Allowlist` block network connections, external resources, forms, workers, objects and nested frame URLs. Inline scripts, inline styles and local `data:` media work.
- The source endpoint, `GET /api/html-displays/{qualifiedSessionRef}/{displayID}`, requires authentication and returns `text/plain` with `nosniff`, no caching and no referrer.

This stops ordinary network traffic from the page's scripts. It does not replace real network isolation for HTML you don't trust. See [security](security.md).

### You see source instead of the app

Before running a page, the viewer tests that your browser enforces `Connection-Allowlist`. If it doesn't, you get the HTML source and the reason.
