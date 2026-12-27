# search-finds-content-across-sessions: find a reply in the web palette

**What this covers** is the path from the search box through
[hub search](../../docs/internals/session-search.md) to the selected
session. Check that a match in a reply survives even when the session
title gives no clue.

## Pre-state

Use a connected web client and two saved root sessions on a test hub.
Record their qualified refs. Choose distinctive words that occur only
in these conversations.

- Session A has `copper heron` in its title and in a saved reply.
- Session B has `copper, heron` in a saved reply. Keep both words out
  of its title, ID, opening prompt, and working directory.

Wait for the hub to index both replies. Focus neither session. Start
from the workspace with no dialog open.

## Steps

1. Press `Cmd+K` on macOS or `Ctrl+K` on Linux. Confirm the palette
   focuses its `combobox`, which controls `#palette-results`.
2. Type `copper heron`. Wait for the debounced `evener/search` reply.
   Inspect the `option` rows under the listbox.
3. Find A once in Live or Past, with a marked snippet. Find B once
   under **Found in messages** with its matching words marked.
4. Use the arrow keys to select B. Check `aria-selected` and press
   Enter. Confirm the route is `/s/` followed by the URL-encoded ref
   for B. Check the displayed conversation.
5. Return to the starting view. Repeat with `"copper heron"`. The comma
   in B still allows a phrase match. Click B and check the same route.
6. Reopen the palette. Press Escape and check that it closes.

## Expected

Both queries find B by message alone. The unquoted query gives A a
single metadata row with a snippet. Fail if an old reply replaces
results for a newer query, a matching session disappears or repeats,
or either action opens the wrong session.

## Cleanup

Close the palette if open. Leave the saved sessions intact.

## Sharp edges

- A leading `/` after the keyboard shortcut selects command mode.
  Pressing Enter can send an unknown command to the focused session.
- The palette waits 150 ms before sending a nonempty query. Rendering
  and indexing can take longer. A model name in session metadata
  alone does not establish a message match.
- The hub caps Past and message matches separately. Choose distinctive
  words to keep both examples within the limits. The command to search
  older messages pages through the open conversation only.
