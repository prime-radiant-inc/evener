package attentionfold

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestFoldDelegateDeliveryCommits(t *testing.T) {
	t.Parallel()
	// Empty commits -> no-op.
	fold := New()
	turn := schema.NewTurn(schema.TurnToolResults, llm.Message{})
	if err := foldDelegateDeliveryCommits(&fold, turn); err != nil {
		t.Fatalf("empty commits: %v", err)
	}
	// Commits on a non-tool-results turn -> error.
	fold2 := New()
	badTurn := schema.NewTurn(schema.TurnAssistant, llm.Message{})
	badTurn.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "c1", DeliveryID: "d1"}}
	if err := foldDelegateDeliveryCommits(&fold2, badTurn); err == nil {
		t.Fatal("commits on non-tool-results turn should error")
	}
	// Commit with empty identity -> error.
	fold3 := New()
	toolTurn := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1"}},
	}})
	toolTurn.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "", DeliveryID: "d1"}}
	if err := foldDelegateDeliveryCommits(&fold3, toolTurn); err == nil {
		t.Fatal("empty tool call ID should error")
	}
	// Commit referencing absent tool call -> error.
	fold4 := New()
	toolTurn2 := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1"}},
	}})
	toolTurn2.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "c_absent", DeliveryID: "d1"}}
	if err := foldDelegateDeliveryCommits(&fold4, toolTurn2); err == nil {
		t.Fatal("absent tool call reference should error")
	}
	// Valid commit is recorded.
	fold5 := New()
	toolTurn3 := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1"}},
	}})
	toolTurn3.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "c1", DeliveryID: "d1"}}
	if err := foldDelegateDeliveryCommits(&fold5, toolTurn3); err != nil {
		t.Fatalf("valid commit: %v", err)
	}
	if fold5.DeliveryCommits["d1"] != "c1" {
		t.Fatalf("delivery commit not recorded: %+v", fold5.DeliveryCommits)
	}
	// One tool call may commit several deliveries in its own turn: a
	// delegate_send wait carries earlier results ahead of its own (#3906).
	fold6 := New()
	toolTurn4 := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1"}},
	}})
	toolTurn4.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{
		{ToolCallID: "c1", DeliveryID: "d1"},
		{ToolCallID: "c1", DeliveryID: "d2"},
	}
	if err := foldDelegateDeliveryCommits(&fold6, toolTurn4); err != nil {
		t.Fatalf("several deliveries on one tool call in its turn: %v", err)
	}
	if fold6.DeliveryCommits["d1"] != "c1" || fold6.DeliveryCommits["d2"] != "c1" {
		t.Fatalf("deliveries not recorded: %+v", fold6.DeliveryCommits)
	}
	// A later turn committing another delivery to an earlier turn's tool
	// call -> error.
	later := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1"}},
	}})
	later.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "c1", DeliveryID: "d3"}}
	if err := foldDelegateDeliveryCommits(&fold6, later); err == nil {
		t.Fatal("a later turn's delivery on an earlier turn's tool call should error")
	}
	// Conflicting tool call for same delivery -> error.
	fold7 := New()
	toolTurn5 := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1"}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2"}},
	}})
	toolTurn5.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{
		{ToolCallID: "c1", DeliveryID: "d1"},
		{ToolCallID: "c2", DeliveryID: "d1"},
	}
	if err := foldDelegateDeliveryCommits(&fold7, toolTurn5); err == nil {
		t.Fatal("conflicting tool calls for same delivery should error")
	}
}

func TestFoldDelegateAttention_InvalidResolutionTurn(t *testing.T) {
	t.Parallel()
	// Attention resolution turn with no resolution -> error.
	invalid := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid}}); err == nil {
		t.Fatal("resolution turn with nil resolution should error")
	}
	// Resolution turn with attentionID set -> error (invalid shape).
	invalid2 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	invalid2.AttentionID = "attn_1"
	invalid2.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_1", Disposition: "consumed"}
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid2}}); err == nil {
		t.Fatal("resolution turn with attentionID set should error")
	}
	// Resolution turn with empty resolution attentionID -> error.
	invalid3 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	invalid3.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "", Disposition: "consumed"}
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid3}}); err == nil {
		t.Fatal("resolution with empty attentionID should error")
	}
	// Invalid disposition -> error.
	invalid4 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	invalid4.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_1", Disposition: "unknown"}
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid4}}); err == nil {
		t.Fatal("invalid disposition should error")
	}
	// Discarded with resume generation -> error.
	invalid5 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	invalid5.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_1", Disposition: "discarded", ResumeGeneration: 3}
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid5}}); err == nil {
		t.Fatal("discarded with resume generation should error")
	}
	// Resolution before append -> error.
	invalid6 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	invalid6.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_missing", Disposition: "consumed"}
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid6}}); err == nil {
		t.Fatal("resolution before append should error")
	}
}

func TestFoldDelegateAttention_ResumeGenerationConflict(t *testing.T) {
	t.Parallel()
	// Two attentions consumed with the same resume generation -> error.
	attn1 := schema.NewTurn(schema.TurnSteering, llm.User("hello"))
	attn1.AttentionID = "attn_1"
	res1 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	res1.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_1", Disposition: "consumed", ResumeGeneration: 5}
	attn2 := schema.NewTurn(schema.TurnSteering, llm.User("world"))
	attn2.AttentionID = "attn_2"
	res2 := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	res2.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_2", Disposition: "consumed", ResumeGeneration: 5}
	if _, err := FromEntries([]transcript.Entry{
		{Turn: attn1}, {Turn: res1}, {Turn: attn2}, {Turn: res2},
	}); err == nil {
		t.Fatal("two attentions with same resume generation should error")
	}
}

// The write side agrees with the validator about which claims still bind:
// replaying a transcript whose superseded claim is followed by another row's
// takeover of the same generation folds cleanly when — and only when — the
// reopen row that supersedes the claim precedes the takeover marker.
func TestFoldDelegateAttention_SupersededClaimReleasesGeneration(t *testing.T) {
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
	// The busy start's reopen row precedes the second row's takeover marker,
	// the order every live drive appends in.
	reopened := conversation.ReopenID("attn_x", 5)
	waived := []transcript.Entry{
		row("attn_x", "the report"),
		marker("attn_x", 5),
		row(reopened, "the report"),
		row("attn_z", "the second row"),
		marker("attn_z", 5),
	}
	if _, err := FromEntries(waived); err != nil {
		t.Fatalf("folding a superseded claim's takeover: %v", err)
	}
	// Without the reopen row the claim is live and the takeover refuses.
	live := []transcript.Entry{
		row("attn_x", "the report"),
		marker("attn_x", 5),
		row("attn_z", "the second row"),
		marker("attn_z", 5),
	}
	if _, err := FromEntries(live); err == nil {
		t.Fatal("a live claim's generation should refuse a second claimant")
	}
}

func TestFoldDelegateAttention_ConflictingContent(t *testing.T) {
	t.Parallel()
	// Two steering turns with same attentionID but different content -> error.
	attn1 := schema.NewTurn(schema.TurnSteering, llm.User("hello"))
	attn1.AttentionID = "attn_1"
	attn2 := schema.NewTurn(schema.TurnSteering, llm.User("different"))
	attn2.AttentionID = "attn_1"
	if _, err := FromEntries([]transcript.Entry{
		{Turn: attn1}, {Turn: attn2},
	}); err == nil {
		t.Fatal("conflicting content for same attentionID should error")
	}
}

func TestFoldDelegateAttention_NotASteeringTurn(t *testing.T) {
	t.Parallel()
	// AttentionID on a non-steering turn -> error.
	bad := schema.NewTurn(schema.TurnAssistant, llm.User("hello"))
	bad.AttentionID = "attn_1"
	if _, err := FromEntries([]transcript.Entry{{Turn: bad}}); err == nil {
		t.Fatal("attentionID on non-steering turn should error")
	}
	// AttentionID on a steering turn with a resolution set -> error.
	bad2 := schema.NewTurn(schema.TurnSteering, llm.User("hello"))
	bad2.AttentionID = "attn_1"
	bad2.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "attn_1", Disposition: "consumed"}
	if _, err := FromEntries([]transcript.Entry{{Turn: bad2}}); err == nil {
		t.Fatal("steering turn with resolution set should error")
	}
}

func TestFoldDelegateAttention_IdempotentResolution(t *testing.T) {
	t.Parallel()
	attn := schema.NewTurn(schema.TurnSteering, llm.User("hello"))
	attn.AttentionID = "attn_1"
	res := resolutionTurn("attn_1", Consumed, 0)
	// Repeating the same resolution is idempotent (no error).
	fold, err := FromEntries([]transcript.Entry{
		{Turn: attn}, {Turn: res}, {Turn: res},
	})
	if err != nil {
		t.Fatalf("idempotent resolution: %v", err)
	}
	if fold.Resolutions["attn_1"] != Consumed {
		t.Fatalf("resolution = %q, want consumed", fold.Resolutions["attn_1"])
	}
}

func TestReadPendingDelegateAttention_MissingFile(t *testing.T) {
	t.Parallel()
	// Non-existent file returns empty fold (not an error).
	ids, err := Reader(ReadCheckpointed).Pending(schema.SessionTranscriptPath(t.TempDir(), "session123"), "session123")
	if err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("ids = %v, want empty", ids)
	}
}

// TestNewDelegateAttentionFoldAndPendingIDs covers New
// and the PendingIDs method.
func TestNewDelegateAttentionFoldAndPendingIDs(t *testing.T) {
	t.Parallel()
	fold := New()
	if fold.Content == nil || fold.Turns == nil || fold.Resolutions == nil || fold.ResumeGenerations == nil || fold.DeliveryCommits == nil {
		t.Fatal("New did not initialize all maps")
	}
	// No items -> no pending.
	if got := fold.PendingIDs(); len(got) != 0 {
		t.Fatalf("empty fold PendingIDs = %v, want empty", got)
	}
	// Add two attention items.
	fold.Content["attn_1"] = llm.User("hello")
	fold.Content["attn_2"] = llm.User("world")
	fold.Order = append(fold.Order, "attn_1", "attn_2")
	// Both pending.
	got := fold.PendingIDs()
	if len(got) != 2 || got[0] != "attn_1" || got[1] != "attn_2" {
		t.Fatalf("PendingIDs = %v, want [attn_1 attn_2]", got)
	}
	// Resolve attn_1 -> only attn_2 pending.
	fold.Resolutions["attn_1"] = Consumed
	got = fold.PendingIDs()
	if len(got) != 1 || got[0] != "attn_2" {
		t.Fatalf("after resolve: PendingIDs = %v, want [attn_2]", got)
	}
	// Resolve both -> none pending.
	fold.Resolutions["attn_2"] = Discarded
	got = fold.PendingIDs()
	if len(got) != 0 {
		t.Fatalf("all resolved: PendingIDs = %v, want empty", got)
	}
}

// TestFoldDelegateAttentionResolutionBeforeAppend covers the error path where
// a resolution appears before the attention was appended.
func TestFoldDelegateAttentionResolutionBeforeAppend(t *testing.T) {
	t.Parallel()
	resolutionTurn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("resolved"))
	resolutionTurn.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: "attn_missing",
		Disposition: string(Consumed),
	}
	_, err := FromEntries([]transcript.Entry{{Turn: resolutionTurn}})
	if err == nil {
		t.Fatal("resolution before append should error")
	}
}

// TestFoldDelegateAttentionInvalidResolutionTurn covers the error path where
// a resolution turn has an attention ID set or wrong kind.
func TestFoldDelegateAttentionInvalidResolutionTurn(t *testing.T) {
	t.Parallel()
	// Resolution turn with attention ID set (should not be set on resolution turns).
	resolutionTurn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("resolved"))
	resolutionTurn.AttentionID = "attn_1"
	resolutionTurn.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: "attn_1",
		Disposition: string(Consumed),
	}
	_, err := FromEntries([]transcript.Entry{{Turn: resolutionTurn}})
	if err == nil {
		t.Fatal("resolution with attention ID should error")
	}

	// Resolution turn with wrong kind.
	badTurn := schema.NewTurn(schema.TurnSteering, llm.System("x"))
	badTurn.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: "attn_1",
		Disposition: string(Consumed),
	}
	_, err = FromEntries([]transcript.Entry{{Turn: badTurn}})
	if err == nil {
		t.Fatal("resolution with wrong kind should error")
	}
}

// TestFoldDelegateAttentionResolutionTurnNoResolution covers the error path
// where a TurnAttentionResolution has no resolution info.
func TestFoldDelegateAttentionResolutionTurnNoResolution(t *testing.T) {
	t.Parallel()
	turn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("no resolution"))
	_, err := FromEntries([]transcript.Entry{{Turn: turn}})
	if err == nil {
		t.Fatal("attention resolution turn with no resolution should error")
	}
}

// TestFoldDelegateAttentionInvalidDisposition covers the error path where a
// resolution has an invalid disposition string.
func TestFoldDelegateAttentionInvalidDisposition(t *testing.T) {
	t.Parallel()
	// First add the attention.
	attentionTurn := schema.NewTurn(schema.TurnSteering, llm.User("hello"))
	attentionTurn.AttentionID = "attn_1"
	// Then resolve with invalid disposition.
	resolutionTurn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("resolved"))
	resolutionTurn.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: "attn_1",
		Disposition: "bogus",
	}
	_, err := FromEntries([]transcript.Entry{
		{Turn: attentionTurn},
		{Turn: resolutionTurn},
	})
	if err == nil {
		t.Fatal("invalid disposition should error")
	}
}

// TestFoldDelegateAttentionDiscardedWithResumeGeneration covers the error path
// where a discarded resolution carries a non-zero resume generation.
func TestFoldDelegateAttentionDiscardedWithResumeGeneration(t *testing.T) {
	t.Parallel()
	attentionTurn := schema.NewTurn(schema.TurnSteering, llm.User("hello"))
	attentionTurn.AttentionID = "attn_1"
	resolutionTurn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("resolved"))
	resolutionTurn.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID:      "attn_1",
		Disposition:      string(Discarded),
		ResumeGeneration: 5,
	}
	_, err := FromEntries([]transcript.Entry{
		{Turn: attentionTurn},
		{Turn: resolutionTurn},
	})
	if err == nil {
		t.Fatal("discarded with resume generation should error")
	}
}

// TestFoldDelegateAttentionEmpty is a sanity test for the happy path with no
// entries.
func TestFoldDelegateAttentionEmpty(t *testing.T) {
	t.Parallel()
	fold, err := FromEntries(nil)
	if err != nil {
		t.Fatalf("empty fold: %v", err)
	}
	if got := fold.PendingIDs(); len(got) != 0 {
		t.Fatalf("empty fold PendingIDs = %v", got)
	}
}
func TestAttentionFoldIgnoresTranscriptOnlyEntries(t *testing.T) {
	attention := schema.NewTurn(schema.TurnSteering, llm.User("delegate reported"))
	attention.AttentionID = "delegate:d1"
	plain := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("go")),
		attention,
		resolutionTurn("delegate:d1", Consumed, 0),
	}
	want, err := FromEntries(transcripttest.Entries(plain))
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Order) == 0 {
		t.Fatal("the fixture folds no attention")
	}
	got, err := FromEntries(transcripttest.Entries(schematest.InterleaveTranscriptOnly(plain)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fold = %+v, want %+v", got, want)
	}
}
