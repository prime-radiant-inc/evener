package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/llm"
)

// A saved session's metadata file can become unreadable while its transcript
// and index stay readable. The roster still offers the session from its
// resident row, so the read must serve the turns from the index and omit only
// the fields and totals the missing metadata carried.
func TestSavedReadServesTurnsWhenTheMetaFileIsUnreadable(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("fixture-question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("fixture-answer")),
	)
	meta, err := schema.LoadSessionMeta(entry.StateDir, entry.Row().ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.VisionModel = "fixture-vision"
	meta.CumulativeUsage = schema.CumulativeUsage{InputTokens: 7, OutputTokens: 5, TotalTokens: 12}
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatal(err)
	}
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	params := appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 1}
	// The intact read proves the seeded metadata reaches the wire, so the
	// second read's assertions below can tell a degraded answer from a
	// fabricated one.
	healthy, err := client.ThreadRead(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if healthy.Thread.Evener.VisionModel != "fixture-vision" {
		t.Fatalf("healthy read VisionModel = %q, want the seeded value", healthy.Thread.Evener.VisionModel)
	}
	if healthy.Thread.Evener.Usage == nil {
		t.Fatal("healthy read dropped the metadata's cumulative usage")
	}
	metaPath := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".meta.json")
	if err := os.WriteFile(metaPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	degraded, err := client.ThreadRead(ctx, params)
	if err != nil {
		t.Fatalf("saved read with an unreadable metadata file must still serve the transcript: %v", err)
	}
	if len(degraded.Thread.Turns) == 0 {
		t.Fatal("degraded read served no turns from the readable index")
	}
	if degraded.Thread.Evener.VisionModel != "" {
		t.Fatalf("degraded read fabricated metadata-derived VisionModel %q", degraded.Thread.Evener.VisionModel)
	}
	if degraded.Thread.Evener.Usage != nil {
		t.Fatalf("degraded read fabricated metadata-derived usage %+v", degraded.Thread.Evener.Usage)
	}
}

// The transcript-target picker answers a saved session from its resident row,
// so an unreadable metadata file must not drop the session's targets.
func TestTranscriptTargetsServeWhenTheMetaFileIsUnreadable(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("fixture-question")),
	)
	sessionID := entry.Row().ID
	metaPath := filepath.Join(entry.StateDir, "sessions", sessionID+".meta.json")
	if err := os.WriteFile(metaPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resp, err := appwiretest.ThreadTranscriptList(ctx, client, appwire.ThreadTranscriptListParams{Ref: "local:" + sessionID})
	if err != nil {
		t.Fatalf("transcript targets with an unreadable metadata file: %v", err)
	}
	wantRef := "local:" + sessionID
	if len(resp.Data) == 0 || resp.Data[0].Ref != wantRef {
		t.Fatalf("transcript targets = %+v, want the saved session's root target %q", resp.Data, wantRef)
	}
}
