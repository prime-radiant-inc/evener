# Harbor on iPhone Duo in Safari and the Home Screen web app

Use [Harbor shell navigation](../../web-ui/design-system.md#shell-navigation)
for the browser and [the Swift design guide](../../../ios/design/README.md)
for the native app. The cover shows one pane. On the inner display the
Sessions board can stay beside a conversation when both fit. At larger text
sizes it can become a drawer. Preserve the current reader and draft through
folds and rotations.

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
[Cross-platform shell navigation](../../web-ui/design-system.md#shell-navigation)
for per-surface slot order across Welcome, conversations, workspace pages, the
Sessions drawer, split landscape Board, and Overview). The drawer moves New
session into that edge. The split board keeps the floating button. With no available edge,
the actions stay above the reader. Back follows the current pane's own
navigation, including Settings sections. Overview belongs to conversations.

Safari supplies its own browser controls and viewport. Workspace actions stay
in the web header in a browser tab.

## Verification

Check the cover, inner portrait and inner landscape in both a Safari tab
and a Home Screen launch. Exercise Back, opening and dismissing Sessions,
Overview, Settings, and a draft with the keyboard visible. Confirm every
action stays reachable at the largest text size and that returning from a
file restores the same conversation.
