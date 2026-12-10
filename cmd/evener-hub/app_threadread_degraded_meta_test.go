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
	"primeradiant.com/evener/internal/testfs"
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
	const savedNote = "Saved: keep this."
	writeReflectedHumanNoteSnapshot(t, entry.StateDir, entry.Row().ID, "degraded-note", savedNote)
	scratchBase := testfs.CanonicalTempDir(t)
	meta.ScratchTempDir = scratchBase
	scratchDir := scratchTreePath(scratchBase, entry.Row().ID, entry.Row().ID)
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatal(err)
	}
	// Re-index the saved revision so the resident row carries the scratch
	// identity it recorded, the way a stopped session's scan sees it.
	if _, err := cfg.Past.Rebuild(); err != nil {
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
	if healthy.Thread.Evener.HumanNote != savedNote {
		t.Fatalf("healthy read HumanNote = %q, want the saved note", healthy.Thread.Evener.HumanNote)
	}
	if healthy.Thread.Evener.ScratchDir != scratchDir {
		t.Fatalf("healthy read ScratchDir = %q, want the retained directory %q", healthy.Thread.Evener.ScratchDir, scratchDir)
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
	if degraded.Thread.Evener.ArtifactsDir != healthy.Thread.Evener.ArtifactsDir || degraded.Thread.Evener.ArtifactsDir == "" {
		t.Fatalf("degraded read ArtifactsDir = %q, want the healthy read's %q", degraded.Thread.Evener.ArtifactsDir, healthy.Thread.Evener.ArtifactsDir)
	}
	if degraded.Thread.Evener.ScratchDir != healthy.Thread.Evener.ScratchDir {
		t.Fatalf("degraded read ScratchDir = %q, want the healthy read's %q", degraded.Thread.Evener.ScratchDir, healthy.Thread.Evener.ScratchDir)
	}
	if degraded.Thread.Evener.HumanNote != healthy.Thread.Evener.HumanNote {
		t.Fatalf("degraded read HumanNote = %q, want the healthy read's %q", degraded.Thread.Evener.HumanNote, healthy.Thread.Evener.HumanNote)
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

// The artifacts root resolves from the indexed session and its state
// directory, not from the metadata file, so a returned list row keeps the
// directory its documents are served from when the metadata cannot be read.
func TestThreadListKeepsTheArtifactsDirWhenTheMetaFileIsUnreadable(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("fixture-question")),
	)
	const savedNote = "Saved: keep this."
	writeReflectedHumanNoteSnapshot(t, entry.StateDir, entry.Row().ID, "degraded-note", savedNote)
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	listRow := func(label string) appwire.Thread {
		t.Helper()
		var resp appwire.ThreadListResponse
		if err := client.Request(ctx, appwire.MethodThreadList, appwire.ThreadListParams{Limit: 10}, &resp); err != nil {
			t.Fatalf("%s thread/list: %v", label, err)
		}
		for _, thread := range resp.Data {
			if thread.ID == entry.Row().ID {
				return thread
			}
		}
		t.Fatalf("%s thread/list did not return the saved session %q", label, entry.Row().ID)
		return appwire.Thread{}
	}
	healthy := listRow("healthy")
	if healthy.Evener.ArtifactsDir == "" {
		t.Fatal("healthy row lost the artifacts dir")
	}
	if healthy.Evener.HumanNote != savedNote {
		t.Fatalf("healthy row HumanNote = %q, want the saved note", healthy.Evener.HumanNote)
	}
	metaPath := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".meta.json")
	if err := os.WriteFile(metaPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	degraded := listRow("degraded")
	if degraded.Evener.ArtifactsDir != healthy.Evener.ArtifactsDir {
		t.Fatalf("degraded row ArtifactsDir = %q, want the healthy row's %q", degraded.Evener.ArtifactsDir, healthy.Evener.ArtifactsDir)
	}
	if degraded.Evener.HumanNote != healthy.Evener.HumanNote {
		t.Fatalf("degraded row HumanNote = %q, want the healthy row's %q", degraded.Evener.HumanNote, healthy.Evener.HumanNote)
	}
}
