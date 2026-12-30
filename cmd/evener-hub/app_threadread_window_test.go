package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
)

func TestSavedThreadReadExactWindowPreservesEmptyCheckpointTurn(t *testing.T) {
	const id = "02wMz5Txv5aIxgf9yVdd0P"
	root := t.TempDir()
	state := filepath.Join(root, "projects", "project-empty-checkpoint-0000000000")
	checkpoint := schema.Turn{
		Format: schema.TurnFormatIdentity, TurnID: "turn_empty", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCheckpoint,
	}
	seedPastJournal(t, state, id, "", schema.SessionMeta{}, checkpoint)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	response, ok, err := pastThreadReadResponse(t.Context(), hubcore.WebConfig{Past: past}, appwire.ThreadReadParams{
		Ref: "local:" + id, IncludeTurns: true, TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn_empty"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("saved session was not found")
	}
	if len(response.Thread.Turns) != 1 {
		t.Fatalf("turns = %+v, want one selected turn shell", response.Thread.Turns)
	}
	if turn := response.Thread.Turns[0]; turn.ID != "turn_empty" || len(turn.Items) != 0 {
		t.Fatalf("selected turn = %+v, want empty turn_empty shell", turn)
	}
}

func TestFlagDaySavedReadDefaultsToBoundedItems(t *testing.T) {
	cfg, seeded := seedBoundedPastThread(t)
	params := appwire.ThreadReadParams{
		Ref: seeded.Ref, IncludeTurns: true,
	}
	response, found := requirePastThreadReadResponse(t, cfg, params)
	if !found {
		t.Fatal("default saved item read did not find seeded thread")
	}

	itemCount := 0
	for _, turn := range response.Thread.Turns {
		itemCount += len(turn.Items)
	}
	if itemCount > appwire.TranscriptItemPageLimit {
		t.Fatalf("default saved read returned %d items, want at most %d", itemCount, appwire.TranscriptItemPageLimit)
	}
	if response.OlderCursor == "" {
		t.Fatal("default saved item read omitted opaque older cursor for truncated history")
	}
	for turnIndex, turn := range response.Thread.Turns {
		for itemIndex, item := range turn.Items {
			if item.Position == nil {
				t.Fatalf("default saved item turn %d item %d has no position", turnIndex, itemIndex)
			}
			if item.TranscriptKey == "" {
				t.Fatalf("default saved item turn %d item %d has no transcript key", turnIndex, itemIndex)
			}
		}
	}
}

// TestPastThreadReadsNameAReservedTurnAcrossItemPages pins the turn identity
// a saved session answers with across the bounded read and continuation.
//
// The turn at stake carries a persisted reserved id (appwire.ClientMutationTurnID,
// kata rk09), which lives outside the entry-index namespace by design.
func TestPastThreadReadsNameAReservedTurnAcrossItemPages(t *testing.T) {
	cfg, ref, reserved := seedPastThreadWithReservedTurnID(t)

	full, ok := requirePastThreadForRead(t, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
	if !ok {
		t.Fatal("past thread not found")
	}
	// Four user+assistant exchanges are four logical turns; the last one
	// carries the reserved id its client-authored user input persisted.
	fullIDs := threadTurnIDs(full.Turns)
	if len(fullIDs) != 4 || fullIDs[3] != reserved {
		t.Fatalf("full read turn IDs = %v, want the persisted %q at the last logical turn", fullIDs, reserved)
	}

	windowed, ok := requirePastThreadReadResponse(t, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 3})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(flattenTestItems(windowed.Thread.Turns)) != 3 || windowed.OlderCursor == "" {
		t.Fatalf("item thread/read = %d items (cursor %q), want 3 items and continuation", len(flattenTestItems(windowed.Thread.Turns)), windowed.OlderCursor)
	}

	page, ok := requirePastThreadTurnsList(t, cfg, appwire.ThreadTurnsListParams{Ref: ref, Cursor: windowed.OlderCursor, ItemLimit: 3})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(flattenTestItems(page.Data)) != 3 {
		t.Fatalf("thread/turns/list = %d items, want 3", len(flattenTestItems(page.Data)))
	}
}

func threadTurnIDs(turns []appwire.Turn) []string {
	ids := make([]string, len(turns))
	for i := range turns {
		ids[i] = turns[i].ID
	}
	return ids
}

// seedPastThreadWithReservedTurnID writes a dormant local session whose fourth
// user input was a client-authored reply, so its turn carries the reserved id
// the daemon persisted for it.
func seedPastThreadWithReservedTurnID(t *testing.T) (hubcore.WebConfig, string, string) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	reserved := appwire.ClientMutationTurnID(2)
	meta := schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: 8,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}
	entries := make([]schema.Turn, 0, 8)
	for i := range 4 {
		user := schema.NewTurn(schema.TurnUserInput, llm.User("in"))
		if i == 3 {
			user.ClientMutationID = "reply-1"
			user.StableTurnID = reserved
		}
		entries = append(entries, user, schema.NewTurn(schema.TurnAssistant, llm.Assistant("out")))
	}
	idx, sessionID, _ := seedPastProjectState(t, "project-reserved", "02wMz5Txv47YP64RR3B9YJ", meta, func(stateDir, sessionID string) {
		seedPastJournal(t, stateDir, sessionID, "", meta, entries...)
	})
	return hubcore.WebConfig{Past: idx}, "local:" + sessionID, reserved
}

// TestPastThreadReadQuarantinesOneUnknownTurnField pins what a daemonless
// read does with a record this binary does not fully understand — the shape
// an older evener-hub sees once a newer evener CLI has added a schema.Turn
// field. transcript.DecodeEntry still rejects the record
// (DisallowUnknownFields), but the transcript index quarantines it: it
// projects as one visible "unreadable entry" item naming why, and the rest of
// the session's history stays readable. A single entry that deterministically
// fails to project is quarantined; the failed-history state is only for
// rebuild and infrastructure failures (the transcript read model's final
// contract decision 6).
func TestPastThreadReadQuarantinesOneUnknownTurnField(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		t.Fatal("past thread not found")
	}
	path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
	appendUnknownTurnField(t, path)

	resp, found := requirePastThreadReadResponse(t, cfg, params)
	if !found {
		t.Fatal("past thread/read did not find the session")
	}
	items := flattenTestItems(resp.Thread.Turns)
	if len(items) < 2 {
		t.Fatalf("past thread/read items = %d, want the saved history before the unreadable entry", len(items))
	}
	last := items[len(items)-1]
	if !strings.Contains(last.Text, "future_field_an_old_binary_lacks") {
		t.Fatalf("last item = %+v, want the unreadable entry naming the unknown field", last)
	}
	if items[len(items)-2].CallID != "call_img" {
		t.Fatalf("item before the unreadable entry = %+v, want the saved screenshot call", items[len(items)-2])
	}

	page, found := requirePastThreadTurnsList(t, cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 1})
	if !found {
		t.Fatal("past thread/turns/list did not find the session")
	}
	if pageItems := flattenTestItems(page.Data); len(pageItems) != 1 || !strings.Contains(pageItems[0].Text, "future_field_an_old_binary_lacks") {
		t.Fatalf("past thread/turns/list items = %+v, want the unreadable entry", pageItems)
	}
}

// appendUnknownTurnField appends one more, otherwise well-formed, transcript
// entry whose nested turn object carries a field no schema.Turn in this
// build declares — the exact shape a transcript written by a newer evener
// binary presents to an older one.
func appendUnknownTurnField(t *testing.T, path string) {
	t.Helper()
	line := `{"kind":"entry","seq":200,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"text","text":"hi"}]},"future_field_an_old_binary_lacks":"x"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // test cleanup; write error already caught below
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
}
