# Palette Message Search Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The web palette lists every session the hub matched by message text, one row per session with a snippet, and a quoted query matches those words together in order.

**Architecture:** The hub already returns message matches in `SearchResponse.inSessions` (20 sessions, 3 hits each); the web palette never reads that group. The palette gains a "found in messages" group built from it, de-duplicated against the live and past rows. The hub's FTS5 query builder learns one rule: text between double quotes becomes an FTS5 phrase. Wire types stay as they are.

**Tech Stack:** Go (SQLite FTS5, `cmd/evener-hub/internal/hubcore`), React + TypeScript (palette under `cmd/evener-hub/frontend/src/shell/palette`), Vitest.

**Spec:** `docs/superpowers/specs/2026-12-25-palette-message-search-design.md`

## Global Constraints

- Wire types are unchanged: `InSessions` keeps carrying `Hits`, `HitCount`, `TranscriptKey`, `Position`.
- The hub keeps its 20-session cap on each group and 3 hits per session; a row opens its session, never the matching message.
- An unquoted word matches a whole word by prefix; matching inside a word stays unsupported.
- A quoted phrase matches whole words in order, letter case aside, with punctuation allowed between the words.
- No change to the session's Find box or the iPhone search UI.
- Use the palette's existing widgets and classes; no new widget or widget prop.
- Tests assert behavior (roles, `data-section`, `data-kind`, counts, `<mark>`, `window.location`), never UI copy, CSS classes or DOM structure.
- Every commit message ends with this line: `Co-authored-by: Evener 0797392 (lunaroute/glm-5.4) <035Kyge4Mw0TZVKG94rbs6@sfo>`

## Review Focus

1. Punctuation between the phrase's words inside the message still matches (Task 1, message "the search, party was late").
2. A quote left open while typing matches the words typed so far as whole words (Task 1, `ftsQuery` row `"settle dra`).
3. A query of only quote characters searches nothing and fails nowhere (Task 1, the `"""` rows in both tables).
4. A message-match result that arrives without hits still lists its session, without a snippet (Task 2, unit test and the "Quiet helper" row in the UI test).
5. The hub's order (live first, then newest) survives among the message rows (Task 2, UI test row order).

---

### Task 1: Hub matches a quoted query as a phrase

**Files:**
- Modify: `cmd/evener-hub/internal/hubcore/past.go` (`ftsQuery` and its doc comment; `quotedSpans` and `SearchPhrase` beside `SearchTokens`)
- Modify: `cmd/evener-hub/internal/hubcore/message_search.go` (`Match`'s eligibility rule, `hasMessageSearchQuery`)
- Modify: `cmd/evener-hub/app_search.go` (passes the query's phrase to the snippet builder), `cmd/evener-hub/app_search_snippet.go` (anchors a quoted phrase's excerpt on the phrase)
- Test: `cmd/evener-hub/internal/hubcore/past_test.go`, `cmd/evener-hub/internal/hubcore/message_search_test.go`, `cmd/evener-hub/app_search_snippet_test.go`, `cmd/evener-hub/app_search_scope_test.go`

**Interfaces:**
- Consumes: `SearchTokens(q string)` in `past.go`, which returns lowercase letter and digit runs and drops every other character, quotes included.
- Produces: `func ftsQuery(q string) string`, same signature. Its only production caller is `MessageSearch.Match` in `message_search.go`, which passes the raw query.

- [ ] **Step 1: Write the failing query tests**

Add to `past_test.go` (it has no dedicated `ftsQuery` test today; the inline `ftsQuery("!@#$%") == ""` check inside the PastIndex test stays):

```go
func TestFTSQueryTreatsQuotedTextAsAPhrase(t *testing.T) {
	cases := []struct{ query, want string }{
		{"search party", "search* AND party*"},
		{`"search party"`, `"search party"`},
		{`before "search party" after`, `before* AND "search party" AND after*`},
		{`"search, party"`, `"search party"`},
		{`"SETTLE drain"`, `"settle drain"`},
		{`"search party" ""`, `"search party"`},
		{`"settle dra`, `"settle dra"`},
		{`"""`, ""},
	}
	for _, c := range cases {
		if got := ftsQuery(c.query); got != c.want {
			t.Errorf("ftsQuery(%q) = %q, want %q", c.query, got, c.want)
		}
	}
}
```

Add to `message_search_test.go`, after `TestMessageSearchMatchesEveryWordAsAPrefix`, using that file's helpers:

```go
func TestMessageSearchMatchesAQuotedPhrase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions", "s1.transcript.jsonl")
	writeTestTranscript(t, path, "s1",
		schema.NewTurn(schema.TurnUserInput, llm.User("the search party met at noon")),
		schema.NewTurn(schema.TurnUserInput, llm.User("the party was found by search")),
		schema.NewTurn(schema.TurnUserInput, llm.User("research partygoers arrived")),
		schema.NewTurn(schema.TurnUserInput, llm.User("the search partygoers left")),
		schema.NewTurn(schema.TurnUserInput, llm.User("the search, party was late")),
	)
	index := openTestMessageSearch(t)
	index.Refresh(ctx, []MessageSearchSession{{ID: "s1", TranscriptPath: path}})
	cases := []struct {
		query string
		want  int
	}{
		{`"search party"`, 2},  // together and in order: the first and the last message
		{`"SEARCH Party"`, 2},  // letter case aside
		{`"party search"`, 0},  // order matters
		{"search party", 4},    // unquoted: both words somewhere in one message
		{`"search party" met`, 1}, // a phrase mixes with plain words
		{`"""`, 0},             // quotes alone search nothing
	}
	for _, c := range cases {
		matches, err := index.Match(ctx, c.query, 10)
		if err != nil {
			t.Fatalf("Match(%q): %v", c.query, err)
		}
		got := 0
		if match, ok := matches["s1"]; ok {
			got = len(match.Hits)
		}
		if got != c.want {
			t.Errorf("Match(%q) matched %d messages, want %d", c.query, got, c.want)
		}
	}
}
```

- [ ] **Step 2: Run both tests to verify they fail**

Run: `go test ./cmd/evener-hub/internal/hubcore -run 'TestFTSQueryTreatsQuotedTextAsAPhrase|TestMessageSearchMatchesAQuotedPhrase'`
Expected: FAIL; the quoted rows return plain-word matches and the negative row matches one message.

- [ ] **Step 3: Extend `ftsQuery` in `past.go`**

Split the query at each `"`. Text outside quotes contributes one term `tok*` per `SearchTokens` token, as today. Text inside quotes, up to the closing `"` or the end of the query, contributes one term `"` plus its tokens joined by single spaces plus `"`, and nothing when it holds no token. Join the terms with ` AND `. A token never holds a quote, so a phrase cannot be broken out of. Update the doc comment to state that rule.

If the quoted rows still match plain words after this, check what `app_search.go` passes into `Match`; it must be the raw query.

Two more hub pieces make a quoted search whole. The minimum-word rule in `Match` (`message_search.go`) runs before the query reaches FTS5, so it must admit a query with no word of at least two letters or digits when any quoted span holds two or more words (`hasMessageSearchQuery`): `"I/O"` and `"C" "I/O"` are searched, a lone one-letter prefix is not. And a hit's snippet starts at the phrase: `SearchPhrase` (beside `SearchTokens` in `past.go`) reads the first quoted span's words, and `searchSnippet` (`app_search_snippet.go`) anchors the excerpt on their first occurrence and never cuts inside it, so an earlier word that shares a prefix with one of them cannot push the phrase out of the excerpt.

- [ ] **Step 4: Run the hub search tests to verify they pass**

Run: `go test ./cmd/evener-hub/internal/hubcore -run 'TestFTSQuery|TestMessageSearch|TestPastIndex'`
Expected: PASS, including the unchanged `ftsQuery("!@#$%") == ""` check.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/internal/hubcore/past.go cmd/evener-hub/internal/hubcore/past_test.go cmd/evener-hub/internal/hubcore/message_search.go cmd/evener-hub/internal/hubcore/message_search_test.go cmd/evener-hub/app_search.go cmd/evener-hub/app_search_snippet.go cmd/evener-hub/app_search_snippet_test.go cmd/evener-hub/app_search_scope_test.go
git commit -m "feat(hub): match a quoted search as a phrase"
```

---

### Task 2: Palette lists sessions found by message text

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/palette/search.ts`, `cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx`, `cmd/evener-hub/frontend/src/shell/palette/commandpalette.module.css`
- Test: `cmd/evener-hub/frontend/src/shell/palette/search.test.ts`, `cmd/evener-hub/frontend/src/shell/palette/CommandPalette.test.tsx`

**Interfaces:**
- Consumes: `SearchResponse.inSessions` (`SearchResult[]`, each with optional `hits: SearchHit[]`, newest first, each hit with `snippet: SearchSnippetPart[]`); `GroupedSearchRow.result.ref`; `Highlighted`, `highlightParts`, `HighlightPart { text: string; mark: boolean }`.
- Produces in `search.ts`:

```ts
// The hub's message matches that have no live or past row, in the hub's order.
export function messageMatchRows(resp: SearchResponse | undefined, listed: ReadonlySet<string>): SearchResult[]
// The newest hit's snippet for each session the hub matched by message text, by session ref.
export function messageSnippets(resp: SearchResponse | undefined): Map<string, HighlightPart[]>
```

- [ ] **Step 1: Write the failing unit tests**

Add to `search.test.ts`:

```ts
describe("message matches", () => {
	const result = (ref: string): SearchResult => ({ id: ref, ref, title: ref, project: "p", state: "ended", age: "1d" } as SearchResult);

	it("lists message matches that have no live or past row, in hub order", () => {
		const resp = { inSessions: [result("local:m2"), result("local:p1"), result("local:m1")] } as SearchResponse;
		expect(messageMatchRows(resp, new Set(["local:p1"])).map((row) => row.ref)).toEqual(["local:m2", "local:m1"]);
		expect(messageMatchRows(undefined, new Set())).toEqual([]);
	});

	it("takes each session's snippet from its newest hit", () => {
		const part = (text: string, match = false): SearchSnippetPart => ({ text, match });
		const newest = { snippet: [part("ran "), part("search party", true)] } as SearchHit;
		const older = { snippet: [part("older", true)] } as SearchHit;
		const resp = { inSessions: [{ ...result("local:m1"), hits: [newest, older] }, result("local:m2")] } as SearchResponse;
		const snippets = messageSnippets(resp);
		expect(snippets.get("local:m1")).toEqual([{ text: "ran ", mark: false }, { text: "search party", mark: true }]);
		expect(snippets.has("local:m2")).toBe(false);
	});
});
```

- [ ] **Step 2: Write the failing palette test**

Add to `describe("remote search results")` in `CommandPalette.test.tsx`. Open the palette, type and advance timers the way the test next to it does; build results and hits like that test's fixtures (`SearchHit` needs a `position`; the palette reads only `snippet`).

```ts
it("lists sessions found by message text once each, with a snippet", async () => {
	const part = (text: string, match = false): SearchSnippetPart => ({ text, match });
	const hits: SearchHit[] = [{ transcriptKey: "k1", position, snippet: [part("ran "), part("search party", true)] }];
	scriptSearch({
		live: [],
		past: [result("local:p1", "Planner one")],
		inSessions: [result("local:m2", "Quiet helper"), result("local:p1", "Planner one", hits), result("local:m1", "Old notes", hits)],
	});
	// ...open and type "frobnitz"...
	const pastHeader = await paletteSection("past");
	const messagesHeader = await paletteSection("messages");
	expect(pastHeader.compareDocumentPosition(messagesHeader) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
	const rows = paletteRowsOfKind("message");
	expect(rows).toHaveLength(2);
	expect(rows[0].textContent).toContain("Quiet helper");
	expect(rows[1].textContent).toContain("Old notes");
	const listedTwice = screen.getAllByRole("option").filter((row) => row.textContent?.includes("Planner one"));
	expect(listedTwice).toHaveLength(1);
	expect(within(listedTwice[0]).getByText("search party").tagName).toBe("MARK");
	expect(within(rows[1]).getByText("search party").tagName).toBe("MARK");
	// activate rows[1] the way the neighboring test activates a result row
	await waitFor(() => expect(window.location.pathname).toBe(`/s/${encodeURIComponent("local:m1")}`));
});
```

- [ ] **Step 3: Run both files to verify the new tests fail**

Run from `cmd/evener-hub/frontend`: `npx vitest run src/shell/palette`
Expected: FAIL on the missing exports and the missing `messages` section.

- [ ] **Step 4: Implement the two helpers in `search.ts`**

`messageMatchRows` returns `resp.inSessions` results whose `ref` is not in `listed`, in order, and `[]` without a response. `messageSnippets` maps each result's `ref` to `hits[0].snippet` as `{ text: part.text, mark: part.match === true }`, skipping results without hits.

- [ ] **Step 5: Add the message group to `CommandPalette.tsx`**

- `Section` gains `"messages"`.
- `PaletteItem`: the live and past variant gains `snippet?: HighlightPart[]`; add `{ kind: "message"; result: SearchResult; snippet?: HighlightPart[] }`.
- In the search-mode entry build, after `grouped`: `const snippets = messageSnippets(searchResp)`, `const listed = new Set([...grouped.live, ...grouped.past].map((row) => row.result.ref))` plus the open session's ref (`ctx.sessionRef`) when it has an In session row or a Find in session row for the query, `const messageRows = messageMatchRows(searchResp, listed)`. Each live and past push adds `snippet: snippets.get(row.result.ref)`. After the Past rows, when `messageRows` is not empty, push a header `{ section: "messages", label: \`Found in messages · ${messageRows.length}\` }` and then one `{ kind: "message", result, snippet: snippets.get(result.ref) }` per row.
- Activation treats `message` like live and past, opening `/s/${encodeURIComponent(item.result.ref)}`. `paletteItemIdentity` returns `` `message:${ref}` ``. `pickDefaultActiveIndex` keeps an open session's In session rows as the default selection ahead of message rows, which stay the default when no earlier row applies.
- `RowContent`: the default row reads its result from `item.result` for `message` and `item.row.result` otherwise. The default row and the nested past row both render `{snippet && <span className={CLASS.snippet}><Highlighted parts={snippet} hideLead /></span>}`. Title and snippet sit inside `<span className={CLASS.body}>`.
- `commandpalette.module.css`: add beside `.title`:

```css
.body {
	display: flex;
	flex-direction: column;
	flex: 1 1 auto;
	min-width: 0;
}
```

The row is one baseline flex line and both `.title` and `.snippet` take `flex: 1 1 auto`, so without the column the two would split the line in half. A snippet keeps its matched words in view: `.snippet` clamps to two lines instead of composing the one-line `truncate`, and the context before the first matched word (`.snippetLead`, the span `Highlighted` renders for a snippet's first unmarked part under `hideLead`) is hidden under 600 px.

- [ ] **Step 6: Run the palette tests and checks**

Run from `cmd/evener-hub/frontend`: `npx vitest run src/shell/palette`, then `npm run typecheck`, then `npx biome check --write src/shell/palette`. Never run `biome` from the repository root.
Expected: all pass.

- [ ] **Step 7: Commit**

```bash
git add cmd/evener-hub/frontend/src/shell/palette
git commit -m "feat(web): list sessions found by message text in the palette"
```

---

### Task 3: Session scans ignore quote characters

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/palette/search.ts`, `cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx`
- Test: `cmd/evener-hub/frontend/src/shell/palette/search.test.ts`

**Interfaces:**
- Consumes: `findNeedle` from `@evener/appwire-client`, which keeps quote characters.
- Produces in `search.ts`: `export function withoutQuotes(query: string): string` (each quote and the whitespace beside it become one space, so a quote is a word boundary).

- [ ] **Step 1: Write the failing tests**

Add to `search.test.ts`, building the model and config the way the existing `findInSessionMatches` tests do:

```ts
describe("quoted queries", () => {
	it("reads a quoted query as its words when scanning a session", () => {
		expect(withoutQuotes('a "b c" d')).toBe("a b c d");
		expect(highlightParts("the search party met", '"search party"')).toEqual(highlightParts("the search party met", "search party"));
		expect(findInSessionMatches(model, '"search party"', config)).toEqual(findInSessionMatches(model, "search party", config));
		expect(withoutQuotes('"a b"c')).toBe("a b c");
	});
});
```

- [ ] **Step 2: Run to verify it fails**

Run from `cmd/evener-hub/frontend`: `npx vitest run src/shell/palette/search`
Expected: FAIL; `withoutQuotes` is missing and the quoted scan finds nothing.

- [ ] **Step 3: Strip the quotes**

In `search.ts`, `findInSessionMatches` and `highlightParts` build their needle from `findNeedle(withoutQuotes(query))`. `withoutQuotes` makes each quote and the whitespace beside it one space, so text glued to a quote stays its own word. In `CommandPalette.tsx`, the Find eligibility check, the in-session row's activation, both `findInSession` pushes and the Find in session header action use `withoutQuotes(...)`, so a quoted search hands the session's Find box its words, lands on its rows and finds the rows Find can land on.

- [ ] **Step 4: Run to verify it passes**

Run from `cmd/evener-hub/frontend`: `npx vitest run src/shell/palette`, then `npm run typecheck`, then `npx biome check --write src/shell/palette`.
Expected: all pass.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/shell/palette
git commit -m "feat(web): read a quoted palette query as its words in session scans"
```

---

### Task 4: Product docs describe the new behavior

**Files:**
- Modify: `docs/product/browser-data-flows.md`, `docs/appwire-protocol.md`
- `docs/product/subsystems.md` carries the session search contract: add to its S06 entry that session search matches a session by its ID, title or prompt and by its message text, where a message matches when it holds every unquoted word as a whole-word prefix and the text in double quotes as those words together and in order.

- [ ] **Step 1: Describe the palette rows and matching rule in `browser-data-flows.md`**

In the paragraph that starts "**Search has two sources.**", after the sentence ending "for live, past and indexed transcript matches.", add:

> The palette lists the sessions that match by message text once each, after the live and past rows, each with a snippet of its newest matching message; a session already listed by title or prompt keeps that row and shows the snippet there. Words in double quotes match together and in order; each other word matches a whole word by prefix within one message.

- [ ] **Step 2: State the matching rule in the `evener/search` row of `appwire-protocol.md`**

That row is generated: `make generate` renders it from the method's description in `appwire/protocol.go`. In that description, after "with each one's newest hits and snippets.", add: "A message matches a query when it holds every unquoted word as a whole-word prefix and the text in double quotes as those words together and in order." Then run `make generate` from the repository root: it rewrites the row in `appwire-protocol.md` and the same text in the iOS wire catalog. A hand edit to the row fails `lint-generated`.

- [ ] **Step 3: Check the docs**

Run from the repository root: `make docs-check`, then `make lint-generated`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add docs/product/browser-data-flows.md docs/appwire-protocol.md appwire/protocol.go ios/Packages/EvenerKit/Sources/AppWireTypes/Generated/WireCatalog.swift docs/product/subsystems.md
git commit -m "docs: describe quoted phrase search and palette message rows"
```

---

### After the last task

Run from the repository root, one at a time: `make lint-changed`, `go test ./cmd/evener-hub/...`, `make test-web`. Then run `node scripts/ds-audit.mjs` from `cmd/evener-hub/frontend` and confirm the widget counts did not rise.
