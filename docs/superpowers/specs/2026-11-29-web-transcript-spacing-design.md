# A tighter web transcript

The same conversation should take less scrolling on a phone and a desktop. This applies to the web transcript wherever it is rendered, including in the iPhone web view. Leave the composer, navigation, panels and native controls alone.

## Approach

Tighten the space **between** transcript blocks. Keep the text size, prose line height, reading width, bubble interiors and content unchanged. Editing only the tool rows would leave messages and turn boundaries untouched. Changing the app-wide spacing scale would shrink unrelated controls.

Use the existing transcript rhythm: 2 CSS px inside an item, 4 between related items, 8 at a group boundary, 16 before a new exchange. These are spacing steps, not row heights. A speaker change must remain easier to spot than the next tool call. Remove redundant space where a parent and child both separate the same rows: today the open action divider has a 4px body margin, an 8px group margin and an 8px tool inset before the first tool line. Keep the divider even for one action.

Follow Apple's [Layout](https://developer.apple.com/design/human-interface-guidelines/layout) and [Accessibility](https://developer.apple.com/design/human-interface-guidelines/accessibility) guidance. Group related items, allow larger text to wrap, and protect the actual hit area. Keep independent disclosure and Open controls usable on touch: use the product's 44px target for standalone controls in the affected rows, with no target extending into its neighbor. Inline prose links remain inline. Keyboard focus must stay visible.

## Acceptance

- Measure the real renderer before and after on a phone and desktop. At default text size, reclaim at least 16 CSS px per repeated collapsed Thought, open action divider and wrapped tool row at the screenshot's phone width. A mixed transcript with user messages, agent replies, continuations and turn boundaries must also be shorter at both widths.
- Exercise a one-action group, adjacent tool rows, a wrapped failed call, its evidence and the next thought. Open and close them independently; check the edges of adjacent touch targets. Verify keyboard disclosure and focus, failure visibility, and that expansion makes room for the body.
- Check small and enlarged text, compact and comfortable phone density, and light and dark themes. Rows must grow to fit text without clipping or horizontal page scroll. Preserve the user's disclosure choices and reading anchor when a row is remeasured. There is no stored-data change or migration.
