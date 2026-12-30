# HTML preview reference

Who can publish a `display_html` preview, what the file must be, why publishing fails, and what a preview may do. [HTML previews](https://evener.org/docs/html-previews.html) is the short guide for people.

## Who can publish

The session must be interactive, tied to a project, and a root session on the host that owns it. Unattended CLI runs, delegates, and sessions using a custom `--state-dir` cannot publish.

## The file

One self-contained UTF-8 `.html` file, at most 1 MiB, under `$EVENER_APPS_DIR` (`sessions/<session-id>/apps/`), named by a relative path with no symlinks. Inline scripts, data, and assets; sibling files and URLs do not load. A successful call confirms the save and not that the page ran.

## Failure reasons

| Reason | What to do |
| --- | --- |
| `invalid_input` | Pass only `path`: a relative `.html` path to a regular UTF-8 file with no symlinks. |
| `denied_access` | Use a source the session's policy can read. |
| `unavailable_owner` | Publish from a project-bound session on its owning host. |
| `source_disappeared` | Write the file in the apps directory first. |
| `source_changed` | Retry after edits finish. |
| `oversized_content` | Cut the file to 1 MiB or less. |
| `storage_failure` | Check Git and disk storage on the host, then retry. |

## What a preview can do

The web viewer runs the published page automatically when it loads, including on a return visit. The `iframe` uses `sandbox="allow-scripts"`: an opaque origin with no access to the hub page or its cookies and no referrer. Inline scripts, inline styles, and `data:` media work. The iPhone app does not run previews; the call shows like other tool results.

Content Security Policy blocks ordinary web requests, external resources, forms, workers, objects, and nested frame URLs. The viewer sends a deny-all `Connection-Allowlist` without waiting for a report. Browsers that do not enforce it may allow a script to send page contents or user input over WebRTC. Keep secrets out of previews.

The source endpoint, `GET /api/html-displays/{qualifiedSessionRef}/{displayID}`, requires authentication and returns `text/plain`.

## Versions

Each call saves a permanent snapshot, so editing the draft does not change earlier previews. Interactive forks keep previews and get editable copies of the drafts. One-shot CLI forks (`--resume-with`) and `fork_context` delegates keep previews read-only, without drafts. Clear closes the earlier session's preview tabs. Archiving keeps previews. Deleting a session releases them, and unused data is removed at a later hub startup after a two-week grace period.
