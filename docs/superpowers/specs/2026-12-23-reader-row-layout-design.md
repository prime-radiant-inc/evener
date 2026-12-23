# Live transcript row updates and layout

The web reader should show fresh output while leaving the browser free for typing and scrolling. The target is under 5% of one core in foreground Safari during representative live activity. Measure it on the deployed build. Compare other browsers and fixed replays separately.

## Why separate the two

In a [live trace](https://github.com/prime-radiant-inc/evener/issues/9238#issuecomment-8003988377), 80 transcript updates produced 640 scans of mounted rows. Even the 16 overlay ends with no body admission, projection work or child/text mutation triggered 128 scans. The same stream outside the viewport still caused 2,193 row rectangle reads in a fixed replay.

On the measured base, `bodyHydrator.ts:574–589,921` invalidates every layered turn on admission. `ConversationBody.tsx:492–543` prepares the reader, then `TranscriptBody.tsx:423–476` observes the same cache and includes its revision in every item's rendering inputs. Model updates also enter the list without a cache change. `TranscriptBody.tsx:527,637–639,827` requests geometry on each render and creates a new list element. `widgets/virtuallist/index.tsx:738,807` validates the mounted window on each commit. These checks protect real placement. Invoking them for content updates makes unrelated messages expensive.

## Contract

Use one pane-prepared transcript for rows, Find and positioning. Fresh content reaches mounted rows in the same presentation. The list owns measurement and scroll geometry. Revisit layout for changes to order, size or reading position. Preserve stream keys through settlement and use current anchors, bodies, callbacks and trailing content. Standalone surfaces still prepare their own view. Retain only bounded or weakly held derivations. No new source of truth, widget API, dependency, timer, server read or visual change.

```mermaid
flowchart LR
  A[History, overlay or body change] --> B[Pane prepares transcript]
  B --> C[Find and row content]
  B -->|Order or position changes| D[Virtual list]
  C -->|Measured size changes| D
  D --> E[Preserve reading line or follow live end]
```

Check actual mounted sessions, including offscreen changes, same-size replacements, regroups, and genuine resizes. Preserve explicit gestures, Find holds, draft focus, pending rows, expansion and eviction. Verify identical final output, stable history and the live end in the same short- and long-turn replays. Keep native acceptance open until measured.
