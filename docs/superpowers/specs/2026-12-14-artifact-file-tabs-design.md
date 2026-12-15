# Fit inline artifacts and open them beside chat

Read an ordinary artifact by scrolling the conversation. Open it beside chat to keep working with the agent while using the app.

## Approaches

A diagram-style overlay gives the app more room but covers chat. The custom split keeps chat visible but can make the app narrower and needs its own return controls. Jesse chose the [file opener](../../../cmd/evener-hub/frontend/src/panes/doc/openDoc.ts) pattern: use the real workspace tab, divider, close button and mobile Back.

## Inline

- Put the filename and the standard Open icon in the disclosure header. Leave clicks inside the app to the app.
- Fit the available width. Grow and shrink with the content after load, interaction and reflow. Cap the height at two screen heights so a very long app can scroll without taking over the transcript. Keep a usable initial size for viewport-based apps. Preserve author layout rather than shrinking text to fit a fixed-width design.
- Keep the [viewer boundary](../../product/html-viewer.md#interactive-preview). After the browser check succeeds, the viewer accepts only a finite, bounded height hint from its own child. Coalesce updates and stop resize loops. Keep the source fallback. No app reports, hub calls, inspector, native changes or new settings.

## Open beside

- On desktop, open the exact published version in a standard resizable tab. While it is there, the inline header focuses that tab. Reopening it never starts a second copy. A newer version cannot replace it.
- Keep one live frame across tab switches, recycled rows and mobile navigation. The phone unmounts chat when it shows a file, so the frame must outlive the row. Use the existing state-preserving move where supported. Keep the documented fallback for browsers that cannot move a live frame.
- Closing the tab or using Back on mobile returns the app inline. Preserve the reader’s current place, including scrolling they did while the tab was open. Return keyboard focus to the opener when appropriate. Clear releases the old owner’s app. A page reload may restart the pinned version; never substitute a same-named file.

## Proof and scope

Exercise real apps at 1440×900, 1280×720 and 390×844. Check growth, shrinkage, the cap, viewport sizing, typing beside the app, the divider, state through close and Back, distinct revisions, Clear, retry and source fallback. Keep changes within 325 new handwritten production lines, excluding tests, docs and exact moves. Stop before expanding scope.
