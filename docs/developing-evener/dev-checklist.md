# Manual checks on a connected development hub

Use your own authenticated development hub with existing session history.
Keep this check out of the [isolated scenario sweep](../../test/scenarios/README.md).
The sweep uses disposable state. Here the purpose is to confirm that real
projects, remote hosts and older sessions remain reachable.

## index-sidebar-lists-projects

Start in a hub with live sessions and at least two projects. If available,
include a pinned session and a project on an attached host. Record any of
these states that the hub does not have. Keep private names, paths, prompts
and connection links out of shared evidence.

1. Open Sessions and choose **All**. Compare the live groups with the
   current hub roster. A session can also have a pinned or project entry.
   Count each session once within a group. Local process counts cannot
   account for remote hosts or the selected filter.
2. Select a status, type part of a title, then clear the text. The status
   stays selected. **All** restores pins and projects. If you change
   project grouping, check that a host heading names each host once.
3. Compare compact and three-line rows. Check a long intent next to a
   remote host, age and project. A section already labeled Working or
   Needs you supplies that status. Keep a failure distinguishable.
4. Open a session. Check the route, title and selected row. Open Overview,
   switch to Agents and close Overview. Scroll the transcript and the
   sidebar independently. Verify that opening evidence leaves the header
   and composer in place.
5. Use the Sessions magnifier to find text in the focused transcript.
   Dismiss it and check focus. Open the same reader with Cmd/Ctrl+F to
   step through local results. Confirm Back returns to the expected view.
6. Scroll to the final session menu. Open the floating plus in the lower
   right. Confirm the New session form appears. Return without starting
   a session. Restore your earlier preferences and selection.

On a touch layout, open a conversation and close the drawer. Search from
the conversation header or free side edge. Try `/find` in the composer
without a keyboard. On a phone, Overview fills the screen. In a Home
Screen drawer with a [free side edge](../web-ui/design-system.md#shell-navigation),
open New session from that edge.

Use the
[Harbor review checklist](../web-ui/design-system.md#review-before-shipping)
for themes, text sizes, pointer types and reduced motion. Investigate a
missing project, a session that opens the wrong reader, stale counts after
refresh or any control that cannot be reached by scrolling.
