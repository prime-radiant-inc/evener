package transcriptsearch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// findOne runs the search and returns the envelope, failing the test on error.
func findOne(t *testing.T, deps findHost, req Request) Envelope {
	t.Helper()
	env, err := deps.find(context.Background(), req)
	if err != nil {
		t.Fatalf("find %+v: %v", req, err)
	}
	return env
}

// TestFind_MetadataHitOnIDHasNoSnippet pins that a metadata match on the
// session ID alone yields no snippet: the title branch uses the name field (not
// SessionDisplayName, which falls back to the ID) and the prompt branch needs a
// prompt, so an ID-only hit stays context-free rather than mislabelling the ID
// as a title.
func TestFind_MetadataHitOnIDHasNoSnippet(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: id, UpdatedAt: now}, "unrelated body")
	env := findOne(t, findHost{stateDir: dir}, Request{Query: id})
	if len(env.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(env.Matches))
	}
	if snips := env.Matches[0].Snippets; len(snips) != 0 {
		t.Fatalf("id-only metadata hit snippets = %v, want none", snips)
	}
}

// TestFind_MetadataHitHasPromptSnippet pins the ranked-evidence fix for a
// metadata-only match: instead of a context-free record, a prompt/title match
// carries a bounded snippet so two sessions that share a long prompt are told
// apart.
func TestFind_MetadataHitHasPromptSnippet(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:             id,
		Name:           "mux session",
		OriginalPrompt: "summarize the mux provider comparison",
		UpdatedAt:      now,
	}, "unrelated body")

	env := findOne(t, findHost{stateDir: dir}, Request{Query: "mux"})
	if len(env.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(env.Matches))
	}
	snips := env.Matches[0].Snippets
	if len(snips) != 1 {
		t.Fatalf("metadata hit snippets = %v, want one prompt snippet", snips)
	}
	if snips[0].Role != "user" {
		t.Fatalf("metadata snippet role = %q, want user", snips[0].Role)
	}
	if snips[0].Seq != metadataSnippetSeq {
		t.Fatalf("metadata snippet seq = %d, want the sentinel %d (not a turn address)", snips[0].Seq, metadataSnippetSeq)
	}
	if !strings.Contains(snips[0].Snippet, "mux") {
		t.Fatalf("metadata snippet = %q, want the prompt text", snips[0].Snippet)
	}
}

// TestFind_ContentSnippetsRankedByRole pins the per-session snippet ranking: a
// user match outranks an assistant match even when the assistant match sits at
// an earlier sequence, with sequence as the tie-break.
func TestFind_ContentSnippetsRankedByRole(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: id, CreatedAt: now},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("needle spoken by assistant")),
		schema.NewTurn(schema.TurnUserInput, llm.User("needle asked by user")),
	)
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: id, Name: "ranked", UpdatedAt: now})

	env := findOne(t, findHost{stateDir: dir}, Request{Query: "needle"})
	if len(env.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(env.Matches))
	}
	snips := env.Matches[0].Snippets
	if len(snips) != 2 {
		t.Fatalf("snippets = %v, want two matches", snips)
	}
	if snips[0].Role != "user" {
		t.Fatalf("first snippet role = %q, want user ranked ahead of assistant", snips[0].Role)
	}
	if snips[0].Seq <= snips[1].Seq {
		t.Fatalf("snippet order %v is still seq order, not role-ranked", snips)
	}
}

// cancelAfterErrChecks is a context that reports cancellation from its nth
// Err call on, so a test can cancel at a precise point inside a call.
type cancelAfterErrChecks struct {
	context.Context
	remaining int
}

func (c *cancelAfterErrChecks) Err() error {
	if c.remaining > 0 {
		c.remaining--
		return nil
	}
	return context.Canceled
}

// A cancellation that lands while the only candidate's transcript is being
// read fails the call instead of returning the empty result as complete.
func TestFindSessionTranscriptsCancelDuringLastCandidateRead(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID}, "semantic turn")
	deps := findHost{stateDir: dir, sessionID: sessionID}

	// The scan loop's own check passes; the transcript read then sees the cancel.
	ctx := &cancelAfterErrChecks{Context: t.Context(), remaining: 1}
	if _, err := deps.find(ctx, Request{Query: "semantic"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("find error = %v, want context.Canceled", err)
	}
}
