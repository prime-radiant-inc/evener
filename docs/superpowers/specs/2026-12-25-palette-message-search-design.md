# Palette message search

## Intent

A search in the web command palette finds sessions by what was said in them.
Today the palette lists only sessions whose ID, title, original prompt or
working directory match, capped at 20, so text from a reply in an older session
never shows it. The hub already finds sessions by message text and sends them as
the search response's `inSessions` group; only the iPhone app displays that
group.

## Goals

- The palette lists every session the hub returns as a message match, one row
  per session, with a snippet of the newest matching message.
- A session that matches by title or prompt and by message text appears once.
- The session already open in the focused pane gets no message row while its
  In session rows or Find can land on the words: those keep the default
  selection ahead of another session's message row. When neither can, as for
  a quoted phrase that spans punctuation, the hub's row stands in, since its
  snippet is the evidence that the session holds the words.
- A quoted query, `"search party"`, matches messages that hold those words
  together, in that order. An unquoted query, `search party`, matches messages
  that hold both words anywhere in the message, as it does today.

## Non-goals

- Lifting the hub's 20-session cap on either group. A broad single word still
  lists the 20 newest matching sessions; a quoted phrase is how a search is
  narrowed.
- Opening another session at the matching message. A row opens its session.
- Matching inside a word. An unquoted word still matches whole words by
  prefix, so `search` does not find `research`.
- Changing the session's own Find box or the iPhone search.

## Constraints

- The wire types are unchanged: `SearchResponse.InSessions` already carries
  each session's `Hits` with snippet parts, `HitCount`, `TranscriptKey` and
  `Position` (`appwire/types_session.go`).
- Hub work per keystroke stays bounded: at most 20 sessions with 3 hits each.
- Web UI follows the design system and the copy-is-not-a-test-oracle rule.

## Approaches considered

1. **Palette shows the hub's message matches** (chosen). The palette merges the
   `inSessions` rows into its result list. The hub changes only to accept quoted
   phrases. This reuses the contract the iPhone app already renders.
2. **Hub merges message matches into the past group.** One list from the server,
   but it changes the past group's meaning for every client and mixes the two
   search indexes in one query path.
3. **Unlimited results.** Lists every matching session, but a common word such
   as `the` matches 1,891 of 1,896 sessions and reads about 8.5 MB of message
   text on the hub per keystroke.

## Decisions

- Jesse: the hub keeps returning a limited set, the existing 20-session cap.
- Jesse: a quoted query is a phrase; an unquoted query needs each word somewhere
  in the message.
- Rows: title and prompt matches first, newest first, then message-only
  matches, newest first, live sessions ahead of ended ones in each group.
- A row that also matches by message shows its snippet under its title.
- A quoted phrase matches whole words in order, letter case aside. Punctuation
  between the words does not break the phrase, so `search, party` matches
  `"search party"`. Words inside other words do not match the phrase.
- The palette's scan of the focused session ignores quote characters, so the
  same query gives an answer there too.

## Left to the builder

- Where the message snippet sits in a palette row, using existing widgets.
- How the hub's FTS5 query builder turns a quoted span into a phrase.
- Product docs to update in the same change: the session search contract in
  `docs/product/subsystems.md` and the palette search flow in
  `docs/product/browser-data-flows.md`.
