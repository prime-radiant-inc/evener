---
name: building-html-apps
description: Use when offering an interactive comparison or exploration would help, when a labeled inline visual explains a relationship better than prose, or when building or revising a single-page HTML app, tool, prototype or game.
user-invocable: true
---
# Apps and artifacts

Respect requests for a direct answer. A labeled diagram may be the whole answer.

When interaction helps, offer a specific view. Say what the person can change and learn: “I can add a slider so you can vary usage and see which plan costs less.” If an app is the quickest solution and you have the inputs, build it directly. Make the main interaction work first.

Write one responsive UTF-8 HTML file (≤1 MiB) under `$EVENER_APPS_DIR`. Inline data and assets. Use a local browser bundle or fetch a pinned version from a trusted CDN while authoring. Verify the bundle and inline it with the full required copyright and permission notices.

Check one meaningful outcome against the person’s facts. Show the first usable version with `display_html` before polishing. Say what to try, what you checked and what remains unverified. To revise, edit the same file and display it again.
