# iPhone Duo support

The paired hub supplies the workspace on both iPhone Duo displays. The cover
shows one pane at a time. On the inner display the Board stays beside the
conversation when both fit at the selected text size. Collapsing the Board gives
the reader the full width. The draft and conversation stay open across folds
and rotations.

The native edge rail — the twin of the Home Screen `EdgeGutterRail` — anchors
conversation and workspace actions at the
bottom of the reserved side gutter on the cover and in inner landscape; inner
portrait keeps actions above the reader. Attach, Send, and the composer menu
stay with the text field in every pose. See
[Cross-platform shell navigation](../../web-ui/design-system.md#13-cross-platform-shell-navigation-and-chrome)
for the complete slot order, drawer/Overview behavior, and Back + Search
pairing shared across the native edge toolbar and Home Screen `EdgeGutterRail`.

At larger text sizes, the inner portrait display can show Sessions as a drawer
instead of a split Board. When iOS reserves no side edge, both the native app
and the Home Screen render the normal inline drawer header rather than a side
action strip.

## Home Screen and Safari

A hub added to the Home Screen rotates on both displays and opts into iOS's
`black-translucent` standalone status bar (`index.html`), keeping
`manifest.webmanifest` on `display: "standalone"` so Android and desktop PWAs
stay unchanged. In inner landscape, WebKit gives the workspace the full screen
height (`safe-area-inset-top: 0px`) with no unused top band above the header; in
inner portrait, the standalone mobile shell sizes to `100dvh` so the composer
stays flush with the bottom edge while the header and Board extend seamlessly
behind the top-right status cluster via `env(safe-area-inset-top)` and
`useKeyboardInset` measures against the rendered mobile shell height. The
installed workspace subtracts the horizontal safe-area insets before choosing
its layout. When iOS leaves one side wide enough for touch controls, the shared
bottom-anchored `EdgeGutterRail` moves workspace actions into that edge (see
[Cross-platform shell navigation](../../web-ui/design-system.md#13-cross-platform-shell-navigation-and-chrome)
for per-surface slot order across Welcome, conversations, workspace pages, the
Sessions drawer, split landscape Board, and Overview). With no available edge,
the actions stay above the reader. Back follows the current pane's own
navigation, including Settings sections. Overview belongs to conversations.

Safari supplies its own browser controls and viewport. Workspace actions stay
in the web header in a browser tab.

## Saved hubs

Hubs opens the iPhone’s saved connections sheet from either display. Done
returns to the same workspace. Selecting a different hub opens its workspace
with its own WebKit profile. Settings stays inside the selected hub.

## Verification

The iOS qualification journey pairs a hub and checks that a web conversation
and its draft survive a cold launch. On Duo, check the Sessions controls on the
cover and in both inner orientations, and reopen Hubs from each layout.
