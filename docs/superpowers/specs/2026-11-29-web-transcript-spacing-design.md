# A tighter web transcript

The same conversation should take less scrolling on a phone and a desktop. This applies to the web transcript wherever it is rendered, including in the iPhone web view. Leave the composer, navigation, panels and native controls alone.

## Approach

Tighten the space **between** transcript blocks. Keep the text size, prose line height, reading width, padding inside filled message bubbles and content unchanged. Editing only the tool rows would leave messages and turn boundaries untouched. Changing the app-wide spacing scale would shrink unrelated controls.

Use the **first pass** for user and agent messages: change the four transcript spacing steps from **4/8/16/24 to 2/4/8/16 CSS px**. Use 2 inside an item, 4 between related items, 8 at a group boundary and 16 before a new exchange. These are gaps, not row heights. A speaker change must remain easier to spot than the next tool call.

Use the **tighter** version for tools and thoughts. Make the “x actions” hairline a little snugger still: keep it even for one action, remove the extra space between its open header and its members, and let a fine-pointer header use 2px of vertical padding per edge. On touch, the hairline keeps its own 44px target. Today a 4px body margin, an 8px group margin and an 8px tool inset stack below the header. The row itself should own the space its content and controls need.

Follow Apple's [Layout](https://developer.apple.com/design/human-interface-guidelines/layout) and [Accessibility](https://developer.apple.com/design/human-interface-guidelines/accessibility) guidance. Group related items and let larger text wrap. On narrow screens and coarse pointers, reserve room in the layout for each independent disclosure or Open control's 44px touch target. A whole-row trigger can fill its row; it cannot extend across a neighboring row or steal the separate Open button's taps. Inline prose links remain inline. Keyboard focus must stay visible.

## Acceptance

- Measure **from one action divider's center to the next** across a repeat with one collapsed Thought and one two-line tool call. At 3× the screenshot represents a 466 × 678 CSS px viewport with a 350px transcript column; the interval is about 166 CSS px. At the same wrap and default text size target **132–136 CSS px** (at least 30px reclaimed); three independently hittable 44px rows set the floor. Content that needs more space, such as an expanded tool or larger text, grows naturally. No individual control has to shrink by 30px.
- Measure the same mixed conversation before and after on phone and fine-pointer desktop. User messages, agent replies, continuations and turn boundaries must take less space even without tool calls. Also check a wide coarse-pointer viewport for the touch floor and both sides of the 700px speaker-gutter breakpoint for alignment.
- Exercise a one-action group, adjacent calls, a wrapped failed call, its evidence and the next thought. Tap the top and bottom of neighboring triggers, including Open on the last wrapped line. Verify that only the intended control fires, keyboard focus remains visible, failure evidence stays reachable and expansion makes room for the body.
- Check small and enlarged text, compact and comfortable phone density, and light and dark themes. Rows must grow without clipping or horizontal page scroll. Keep the user's disclosure choices and reading anchor when a row is remeasured. There is no stored-data change or migration.
- Keep the design-system guide and rendered type specimen in step with the new values; verify the height of the sample bars in both themes. Preserve the existing tap-target, column-alignment and transcript-end-clearance browser checks.
