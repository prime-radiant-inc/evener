# iPhone Duo support

The paired hub supplies the workspace on both iPhone Duo displays. The cover
shows one pane at a time. On the inner display the Board stays beside the
conversation when both fit at the selected text size. Collapsing the Board gives
the reader the full width. The draft and conversation stay open across folds
and rotations.

The system edge toolbar anchors conversation and workspace actions at the
bottom of the reserved side gutter on the cover and in inner landscape so
controls stay in fixed slots across surfaces. `Sessions` (or `Board` in split
layout) holds the bottom-most slot (`SidebarIcon`) across closed, open drawer,
and Overview states, with `Overview` (`OverviewIcon`) directly above it in
conversation and Overview modes, and `Search` (opening the command palette) or
`Back` stacked above that. Inner portrait keeps the actions above the reader.
Attach, Send, and the composer menu stay with the text field in every pose.
When the system bar is on the side, the Sessions drawer omits its inline header
and uses the side bar for `New session`, `Hubs`, `Settings`, and the
bottom-most `Sessions` toggle, keeping only the pinned compact brand strip and
inline filter above the list. Opening Overview keeps the side bar mounted in
`overview` mode (`Overview` to close, `Sessions` to switch to Sessions).
Closing either surface restores the reader actions, or `Search` and `Sessions`
on Welcome.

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
its layout. When iOS
leaves one side wide enough for touch controls, a shared bottom-anchored
`EdgeGutterRail` moves `Sessions`/`Board` (bottom-most), `Overview`, `Search`
(opening the command palette across Welcome, workspace, and conversation
surfaces), and `Back` into that edge. With no available edge, the actions stay
above the reader. On single-pane layouts with a side gutter, the Sessions drawer
places `New session`, `Settings`, and the bottom-most `Sessions` toggle in the
same gutter, and Overview places `Overview` and `Sessions` there. In inner
landscape split mode, the right gutter owns `Search`, `Overview`, and the
bottom-most `Board` toggle while the docked Board keeps `Settings` in its header
and `New session` aligned with Send in the adjacent composer.

The hosted app and Home Screen also use the available edge for `Back`, `Search`,
and `Sessions` on workspace pages such as New session and Settings. Back follows
the current pane's own navigation, including Settings sections. Overview belongs
to conversations.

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
