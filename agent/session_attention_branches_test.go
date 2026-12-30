package agent

import (
	"errors"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestValidateDelegateAttentionResolutions(t *testing.T) {
	t.Parallel()
	fold := attentionfold.New()
	fold.Content["attn_1"] = llm.User("hello")
	fold.Order = append(fold.Order, "attn_1")

	// Valid: pending attention consumed.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 0); err != nil {
		t.Fatalf("valid consume: %v", err)
	}
	// Valid: pending attention discarded.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Discarded, 0); err != nil {
		t.Fatalf("valid discard: %v", err)
	}
	// Invalid disposition.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, "invalid", 0); err == nil {
		t.Fatal("invalid disposition should error")
	}
	// Empty ID.
	if err := validateDelegateAttentionResolutions(fold, []string{""}, attentionfold.Consumed, 0); err == nil {
		t.Fatal("empty ID should error")
	}
	// Non-pending attention.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_missing"}, attentionfold.Consumed, 0); err == nil {
		t.Fatal("non-pending attention should error")
	}
	// Resume generation with non-consumed disposition.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Discarded, 1); err == nil {
		t.Fatal("resume generation with discarded should error")
	}
	// Resume generation with multiple IDs.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1", "attn_2"}, attentionfold.Consumed, 1); err == nil {
		t.Fatal("resume generation with multiple IDs should error")
	}
	// Resume generation with valid single consumed.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 1); err != nil {
		t.Fatalf("valid resume generation: %v", err)
	}
}

func TestValidateDelegateAttentionResolutions_ConflictingResolution(t *testing.T) {
	t.Parallel()
	fold := attentionfold.New()
	fold.Content["attn_1"] = llm.User("hello")
	fold.Order = append(fold.Order, "attn_1")
	fold.Resolutions["attn_1"] = attentionfold.Consumed
	fold.ResumeGenerations["attn_1"] = 0

	// Same resolution + generation -> no error (idempotent).
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 0); err != nil {
		t.Fatalf("idempotent resolution: %v", err)
	}
	// Different disposition -> conflict.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Discarded, 0); err == nil {
		t.Fatal("conflicting resolution should error")
	}
	// Different generation -> conflict.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 1); err == nil {
		t.Fatal("conflicting generation should error")
	}
}

func TestValidateDelegateAttentionResolutions_ResumeGenerationConflict(t *testing.T) {
	t.Parallel()
	fold := attentionfold.New()
	fold.Content["attn_1"] = llm.User("hello")
	fold.Content["attn_2"] = llm.User("world")
	fold.Order = append(fold.Order, "attn_1", "attn_2")
	fold.Resolutions["attn_2"] = attentionfold.Consumed
	fold.ResumeGenerations["attn_2"] = 5

	// attn_1 with resume generation 5 conflicts with attn_2 which already has gen 5.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 5); err == nil {
		t.Fatal("resume generation already claimed by another attention should error")
	}
}

func TestValidateDelegateAttentionResolutions_ReopenSupersedesSourceClaim(t *testing.T) {
	fold := attentionfold.New()
	fold.Content["attn_1"] = llm.User("hello")
	fold.Order = append(fold.Order, "attn_1")
	fold.Resolutions["attn_2"] = attentionfold.Consumed
	fold.ResumeGenerations["attn_2"] = 5

	// The row re-delivered under attn_2's reopen identity may claim the same
	// generation: the source's claim belongs to a start that never committed,
	// so the retry of that generation presents the re-delivered row.
	reopened := conversation.ReopenID("attn_2", 5)
	fold.Content[reopened] = llm.User("hello")
	fold.Order = append(fold.Order, reopened)
	if err := validateDelegateAttentionResolutions(fold, []string{reopened}, attentionfold.Consumed, 5); err != nil {
		t.Fatalf("reopened row claiming its source's generation: %v", err)
	}
	// A claim superseded by its own reopen row binds nothing: the re-delivered
	// row reaches its presentation through the ordinary pending path, so any
	// other pending row may take the generation over.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 5); err != nil {
		t.Fatalf("second row claiming a superseded claim's generation: %v", err)
	}
	// A live claim still refuses every other claimant: no reopen row exists
	// to supersede it, so the generation is not free.
	fold.Resolutions["attn_3"] = attentionfold.Consumed
	fold.ResumeGenerations["attn_3"] = 5
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 5); err == nil {
		t.Fatal("resume generation already claimed by a live attention should error")
	}
}

func TestValidateDelegateAttentionResolutions_ChainedReopenSupersedesAncestorClaims(t *testing.T) {
	fold := attentionfold.New()
	fold.Content["attn_1"] = llm.User("hello")
	fold.Order = append(fold.Order, "attn_1")
	reopened := conversation.ReopenID("attn_2", 5)
	grandchild := conversation.ReopenID(reopened, 5)
	// Every reopen appends its row before the next start can consume it, so
	// each ancestor's superseding row is in the fold the chain leaves.
	fold.Content[reopened] = llm.User("hello")
	fold.Order = append(fold.Order, reopened)
	fold.Content[grandchild] = llm.User("hello")
	fold.Order = append(fold.Order, grandchild)
	// Both ancestors' consume markers claim generation 5: the first start
	// failed unjournaled, and so did the retry that consumed its reopen.
	fold.Resolutions["attn_2"] = attentionfold.Consumed
	fold.ResumeGenerations["attn_2"] = 5
	fold.Resolutions[reopened] = attentionfold.Consumed
	fold.ResumeGenerations[reopened] = 5

	// The twice-re-delivered row may claim the generation every ancestor pins.
	if err := validateDelegateAttentionResolutions(fold, []string{grandchild}, attentionfold.Consumed, 5); err != nil {
		t.Fatalf("chained reopen claiming its ancestors' generation: %v", err)
	}
	// Every ancestor claim is superseded by its own reopen row, so the
	// generation is free for any pending row, not only the chain's next link.
	if err := validateDelegateAttentionResolutions(fold, []string{"attn_1"}, attentionfold.Consumed, 5); err != nil {
		t.Fatalf("an id outside the chain claiming a fully superseded generation: %v", err)
	}
}

// History resumed from the transcript must match the resident view the
// reopen's drop keeps: a consumed attention row superseded by its own reopen
// never reached a request — every reopen fires only after a start that
// failed before presenting — and the reopened row carries the same content
// to the next presentation, so a history that replays the source alongside
// the copy shows the same report twice in every later request. The source's
// turn is skipped exactly while its reopen row exists in the fold; the
// transcript keeps both rows, because the fold, not the history, is the
// delivery ledger.
func TestResumeHistorySkipsSupersededDelegateAttentionTurns(t *testing.T) {
	t.Parallel()
	row := func(id, text string) transcript.Entry {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
		turn.AttentionID = id
		return transcript.Entry{Turn: turn}
	}
	marker := func(id string, generation uint64) transcript.Entry {
		turn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
		turn.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: id, Disposition: "consumed", ResumeGeneration: generation}
		return transcript.Entry{Turn: turn}
	}
	attentionIDs := func(turns []schema.Turn) map[string]int {
		counts := map[string]int{}
		for _, turn := range turns {
			if turn.AttentionID != "" {
				counts[turn.AttentionID]++
			}
		}
		return counts
	}

	// The transcript a busy-settled presentation leaves: the report consumed
	// for a start that never presented, and the reopen's fresh row carrying
	// the same content.
	reopened := "attn_report/reopened/2"
	history := ResumeHistory([]transcript.Entry{
		row("attn_report", "the report content"),
		marker("attn_report", 2),
		row(reopened, "the report content"),
	})
	counts := attentionIDs(history)
	if counts["attn_report"] != 0 || counts[reopened] != 1 {
		t.Fatalf("resumed history attention ids = %v, want the superseded source gone and its reopened copy alone", counts)
	}

	// A consumed row no reopen has superseded keeps its turn: the resident
	// view keeps it too, and its generation still owes the presentation.
	history = ResumeHistory([]transcript.Entry{
		row("attn_owed", "still owed"),
		marker("attn_owed", 2),
	})
	if counts = attentionIDs(history); counts["attn_owed"] != 1 {
		t.Fatalf("resumed history attention ids = %v, want the unsuperseded consumed row kept", counts)
	}

	// A chained reopen supersedes every ancestor: each consumed link's own
	// reopen row exists, so only the deepest re-delivery stays.
	grandchild := conversation.ReopenID(reopened, 2)
	history = ResumeHistory([]transcript.Entry{
		row("attn_report", "the report content"),
		marker("attn_report", 2),
		row(reopened, "the report content"),
		marker(reopened, 2),
		row(grandchild, "the report content"),
	})
	counts = attentionIDs(history)
	if counts["attn_report"] != 0 || counts[reopened] != 0 || counts[grandchild] != 1 {
		t.Fatalf("resumed history attention ids = %v, want only the chained reopen's deepest row", counts)
	}

	// A conflicting resolution invalidates the ledger. Keep both rows
	// rather than suppressing a report based on a partial fold.
	history = ResumeHistory([]transcript.Entry{
		row("attn_report", "report"),
		marker("attn_report", 2),
		row(reopened, "report"),
		marker("attn_report", 3),
	})
	if counts = attentionIDs(history); counts["attn_report"] != 1 || counts[reopened] != 1 {
		t.Fatalf("unverified history attention ids = %v, want both reports", counts)
	}

	history = ResumeHistory([]transcript.Entry{
		row("attn_report", "report"),
		marker("attn_report", 0),
		row("attn_report/reopened/0", "report"),
	})
	if counts = attentionIDs(history); counts["attn_report"] != 1 {
		t.Fatalf("a resolution without a resume claim dropped the source: %v", counts)
	}
}

// The coordinate mappers must count the same turns the history build keeps:
// a superseded attention row that the drop removes shifts every later
// position left, so a reopen marker or a fork boundary after it maps one
// turn too far right unless the index applies the drop's skip rule too.
func TestHistoryIndexCountsSupersededAttentionRowsAsSkipped(t *testing.T) {
	t.Parallel()
	row := func(id, text string) transcript.Entry {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
		turn.AttentionID = id
		return transcript.Entry{Turn: turn}
	}
	marker := func(id string, generation uint64) transcript.Entry {
		turn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
		turn.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: id, Disposition: "consumed", ResumeGeneration: generation}
		return transcript.Entry{Turn: turn}
	}
	reopenMarker := func(turnID string) transcript.Entry {
		turn := schema.NewTurn(schema.TurnReopen, llm.System("x"))
		turn.TurnID = turnID
		return transcript.Entry{Turn: turn}
	}
	// The superseded row sits before the reopen marker, so the marker's
	// attempt start and any later fork boundary both shift past it.
	reopened := conversation.ReopenID("attn_report", 2)
	entries := []transcript.Entry{
		{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("first"))},
		row("attn_report", "the report content"),
		marker("attn_report", 2),
		row(reopened, "the report content"),
		reopenMarker("t_attempt"),
		{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("after"))},
	}
	all := transcript.EntriesOf(entries)
	resumed := conversation.Resume(all, verifiedAttention(all))
	if got := resumed.Divergence(5); got != 3 {
		t.Fatalf("resumed divergence = %d, want 3 with the superseded source skipped", got)
	}
	if got := resumed.PublicOrdinals(); !slices.Equal(got, []int{0, -1, 2, 3}) {
		t.Fatalf("public ordinals = %v, want hidden resolution and the superseded source's slot preserved", got)
	}
}

func TestDelegateAttentionResolutionTurn(t *testing.T) {
	t.Parallel()
	turn := delegateAttentionResolutionTurn("attn_1", attentionfold.Consumed)
	if turn.Kind != schema.TurnAttentionResolution {
		t.Fatalf("kind = %q, want %q", turn.Kind, schema.TurnAttentionResolution)
	}
	if turn.AttentionResolution == nil || turn.AttentionResolution.AttentionID != "attn_1" || turn.AttentionResolution.Disposition != "consumed" {
		t.Fatalf("resolution = %+v", turn.AttentionResolution)
	}
	if turn.AttentionResolution.ResumeGeneration != 0 {
		t.Errorf("resume generation = %d, want 0", turn.AttentionResolution.ResumeGeneration)
	}
}

func TestDelegateAttentionResolutionTurnForGeneration(t *testing.T) {
	t.Parallel()
	turn := delegateAttentionResolutionTurnForGeneration("attn_1", attentionfold.Consumed, 42)
	if turn.AttentionResolution == nil || turn.AttentionResolution.ResumeGeneration != 42 {
		t.Fatalf("resume generation = %d, want 42", turn.AttentionResolution.ResumeGeneration)
	}
}

func TestAttentionTransparentRecentCutoff(t *testing.T) {
	t.Parallel()
	// preserveRecent <= 0 -> returns full length.
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
	}
	cutoff, ok := attentionTransparentRecentCutoff(history, 0)
	if !ok || cutoff != 1 {
		t.Fatalf("cutoff=%d ok=%v, want 1 true for preserveRecent<=0", cutoff, ok)
	}
	// Empty history with preserveRecent > 0.
	cutoff, ok = attentionTransparentRecentCutoff(nil, 5)
	if ok || cutoff != 0 {
		t.Fatalf("cutoff=%d ok=%v, want 0 false for empty history", cutoff, ok)
	}
	// History with resolution turns interspersed.
	resTurn := delegateAttentionResolutionTurn("attn_1", attentionfold.Consumed)
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		resTurn,
		schema.NewTurn(schema.TurnAssistant, llm.User("second")),
	}
	// preserveRecent=1: find the cutoff before the last 1 visible turn.
	// History: [user(0), res(1), assistant(2)]. Walking backward, assistant
	// is the 1st visible turn. The function returns the index of the first
	// visible turn (2), so the cutoff is at 2 (everything before it is
	// transparent to resolution filtering).
	cutoff, ok = attentionTransparentRecentCutoff(history, 1)
	if !ok {
		t.Fatalf("expected ok=true, got cutoff=%d", cutoff)
	}
	if cutoff != 2 {
		t.Errorf("cutoff = %d, want 2", cutoff)
	}
	// preserveRecent=2: need both visible turns. The 2nd visible turn is
	// at index 0. Walking from i-1=-1 finds nothing, so returns (0, false).
	cutoff, ok = attentionTransparentRecentCutoff(history, 2)
	if ok || cutoff != 0 {
		t.Fatalf("cutoff=%d ok=%v, want 0 false for preserveRecent=2 (nothing before index 0)", cutoff, ok)
	}
}

// Each invalid input is refused before the transcript is opened.
func TestAppendColdDelegateAttentionMessageDurablyWithOpen_InvalidInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sessionID, attentionID string
		message                      llm.Message
	}{
		{"no session ID", "", "attn_1", llm.User("hi")},
		{"no attention ID", "s1", "", llm.User("hi")},
		{"non-user role", "s1", "attn_1", llm.System("hi")},
		{"no content", "s1", "attn_1", llm.Message{Role: llm.RoleUser}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opened := false
			open := func(string, string) (*transcript.Writer, []transcript.Entry, error) {
				opened = true
				return nil, nil, errors.New("opened")
			}
			if _, err := appendColdDelegateAttentionMessageDurablyWithOpen("path", tc.sessionID, tc.attentionID, tc.message, testTime, open); err == nil || opened {
				t.Fatalf("append = %v, opened the transcript = %t; want a refusal before opening", err, opened)
			}
		})
	}
	if _, err := appendColdDelegateAttentionMessageDurablyWithOpen("path", "s1", "attn_1", llm.User("hi"), testTime, nil); err == nil {
		t.Fatal("nil opener should error")
	}
}

var testTime = time.Unix(1000, 0).UTC()
