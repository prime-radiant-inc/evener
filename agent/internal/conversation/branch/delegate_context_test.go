package branch_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// A parent that compacted before forking hands the child an original, a
// compaction marker, and the copy the fold re-appended after it. The child
// records all three, as it must: its own resume anchors on the last marker and
// keeps only the copy. But the inherited turn is one turn, so the child's
// public view must show it once — the copy stays a copy, naming its original in
// the child's own entry coordinates rather than losing the relation and taking
// a public position of its own.
func TestDelegateContextKeepsFoldCopyRelation(t *testing.T) {
	t.Parallel()
	const text = "one message, folded before the fork"
	original := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	marker := schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]"))
	// The copy names its original's index in the parent's entries: the
	// model-switch record above shifts it to 1, while the child records the
	// original at 0.
	ordinal := uint64(1)
	copied := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	copied.OriginalOrdinal = &ordinal

	// A model-switch record before the original is dropped from the inherited
	// conversation, so the original's child position (0) differs from its parent
	// ordinal (1): carrying the parent index over unchanged cannot pass, and an
	// ordinal naming the marker instead would show up here too.
	switchTurn := schema.NewTurn(schema.TurnModelSwitch, llm.System("model-marker"))
	inherited := branch.DelegateConversationEntries(branch.CompletedDelegateContext(transcripttest.Entries([]schema.Turn{switchTurn, original, marker, copied})))
	if len(inherited) != 3 {
		t.Fatalf("child inherited %d records, want the original, the marker and its copy", len(inherited))
	}
	wantOriginal := -1
	copyAt := -1
	for i := range inherited {
		turn := inherited[i].Turn
		if turn.OriginalOrdinal != nil {
			copyAt = i
			continue
		}
		if wantOriginal < 0 && strings.Contains(turn.Message.Text(), text) {
			wantOriginal = i
		}
	}
	if wantOriginal < 0 {
		t.Fatal("the child did not inherit the original")
	}
	if copyAt < 0 {
		t.Fatal("the inherited copy lost its original_ordinal: the child renders the turn twice")
	}
	if wantOriginal != 0 {
		t.Fatal("the fixture did not shift the original off ordinal 0, so it cannot tell a remapped ordinal from the parent's")
	}
	if got := int(*inherited[copyAt].Turn.OriginalOrdinal); got != wantOriginal {
		t.Fatalf("the copy names entry %d, want %d: the inherited original's own position in the child", got, wantOriginal)
	}

	public := transcriptview.PublicTranscriptEntries(inherited)
	if len(public) != 2 {
		t.Fatalf("child's public view holds %d entries, want 2 (the original and the marker; the copy repeats the original)", len(public))
	}
	seen := 0
	for _, entry := range public {
		seen += strings.Count(entry.Turn.Message.Text(), text)
	}
	if seen != 1 {
		t.Fatalf("child's public view shows the inherited fold pair %d times, want exactly 1", seen)
	}

	// The retained record is what the child's own resume reads, and it must
	// still supply the turn: dropping the copy would leave the anchor window
	// with nothing to present after the marker.
	resumed := agent.ResumeHistory(inherited)
	found := 0
	for _, turn := range resumed {
		found += strings.Count(turn.Message.Text(), text)
	}
	if found != 1 {
		t.Fatalf("child's resumed history carries the inherited turn %d times, want exactly 1", found)
	}
}

// A forked delegate inherits the same conversation, cut at the same round,
// whether or not its parent's transcript holds transcript-only entries.
func TestDelegateContextSkipsTranscriptOnlyEntries(t *testing.T) {
	complete := schematest.TurnsWithOrphanedCall()[:3] // user, call, its result
	open := schematest.TurnsWithOrphanedCall()[:4]     // ... and a call with no result yet
	for name, plainTurns := range map[string][]schema.Turn{"complete": complete, "open round": open} {
		t.Run(name, func(t *testing.T) {
			want := branch.DelegateConversationEntries(branch.CompletedDelegateContext(transcripttest.Entries(plainTurns)))
			got := branch.DelegateConversationEntries(branch.CompletedDelegateContext(transcripttest.Entries(schematest.InterleaveTranscriptOnly(plainTurns))))
			if len(got) != len(want) {
				t.Fatalf("inherited %d entries, want %d", len(got), len(want))
			}
			for i := range got {
				if !reflect.DeepEqual(got[i].Turn, want[i].Turn) {
					t.Fatalf("entry %d = %+v, want %+v", i, got[i].Turn, want[i].Turn)
				}
			}
		})
	}
}

// A forked delegate inherits the parent's quiet rounds as conversation. The
// assistant entry keeps its quiet flags so the child's projection hides the
// companion prose and mutes the bare-text quiet park, while the model still
// sees that text in the inherited message.
func TestDelegateContextPreservesQuietCompanionAndQuietYield(t *testing.T) {
	t.Parallel()
	const (
		companionProse = "COMPANION PROSE SENTINEL"
		bareProse      = "BARE QUIET PARK SENTINEL"
		commentary     = "QUIET COMMENTARY SENTINEL"
		note           = "Waiting on CI"
	)
	yes := true
	quietState, err := json.Marshal(schema.CommunicateToolState{
		Accepted: &yes, EndTurn: &yes, Quiet: &yes,
		QuietNote: note, QuietCommentary: commentary,
	})
	if err != nil {
		t.Fatal(err)
	}
	author := &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "parent-session"}}
	ts := time.Unix(1_790_000_000, 0).UTC()
	parent := []schema.Turn{
		{Format: schema.TurnFormatIdentity, TurnID: "turn_quiet", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Authorship: author.Clone(), Message: llm.User("start"), Timestamp: ts},
		{Format: schema.TurnFormatIdentity, TurnID: "turn_quiet", RoundID: "r1", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnAssistant, Authorship: author.Clone(), QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: companionProse},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_quiet", Name: "communicate", Arguments: json.RawMessage(`{"content":"Waiting","next":"log_quietly_and_end_turn"}`)}},
			},
		}},
		{Format: schema.TurnFormatIdentity, TurnID: "turn_quiet", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnToolResults, Authorship: author.Clone(), Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{
				Kind:       llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{ToolCallID: "call_quiet", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`, ToolState: quietState},
			}},
		}},
		{Format: schema.TurnFormatIdentity, TurnID: "turn_park", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Authorship: author.Clone(), Message: llm.User("next"), Timestamp: ts.Add(3 * time.Second)},
		{Format: schema.TurnFormatIdentity, TurnID: "turn_park", RoundID: "r1", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnAssistant, Authorship: author.Clone(), QuietYield: true, Timestamp: ts.Add(4 * time.Second), Message: llm.Assistant(bareProse)},
	}

	inherited := branch.DelegateConversationEntries(branch.CompletedDelegateContext(transcripttest.Entries(parent)))
	if len(inherited) != len(parent) {
		t.Fatalf("inherited %d entries, want %d completed rounds", len(inherited), len(parent))
	}
	companionTurn := inherited[1].Turn
	parkTurn := inherited[4].Turn
	if !companionTurn.QuietCompanion {
		t.Fatalf("inherited quiet companion turn lost QuietCompanion: %+v", companionTurn)
	}
	if !parkTurn.QuietYield {
		t.Fatalf("inherited bare-text quiet park lost QuietYield: %+v", parkTurn)
	}
	if got := forkContextMessageText(companionTurn.Message); !strings.Contains(got, companionProse) {
		t.Fatalf("inherited quiet companion message text %q does not carry the prose for model context", got)
	}
	if got := forkContextMessageText(parkTurn.Message); !strings.Contains(got, bareProse) {
		t.Fatalf("inherited quiet park message text %q does not carry the prose for model context", got)
	}

	reg := apptranscript.NewToolCallRegistry()
	var items []appwire.ThreadItem
	for i, entry := range inherited {
		partItems, _ := apptranscript.ProjectEntryParts("parent-session", i, entry.Turn, reg, nil, nil)
		items = append(items, partItems...)
	}
	var quiets []appwire.ThreadItem
	for _, item := range items {
		if item.Type == "agentMessage" && (strings.Contains(item.Text, companionProse) || strings.Contains(item.Text, bareProse)) {
			t.Fatalf("inherited quiet prose rendered as a chat bubble: %+v", item)
		}
		if item.EventKind == appwire.ThreadItemEventKindQuietYield {
			quiets = append(quiets, item)
		}
	}
	if len(quiets) != 2 {
		t.Fatalf("quiet items=%+v, want the companion notice and the bare-text park", quiets)
	}
	var companionNotice, parkNotice *appwire.ThreadItem
	for i := range quiets {
		switch quiets[i].CallID {
		case "call_quiet":
			companionNotice = &quiets[i]
		case "":
			parkNotice = &quiets[i]
		}
	}
	if companionNotice == nil || companionNotice.Text != note {
		t.Fatalf("companion notice=%+v, want quiet yield carrying note %q", companionNotice, note)
	}
	var payload struct {
		Commentary string `json:"commentary"`
	}
	if err := json.Unmarshal(companionNotice.Raw, &payload); err != nil {
		t.Fatalf("decode companion notice raw %s: %v", companionNotice.Raw, err)
	}
	if payload.Commentary != commentary {
		t.Fatalf("companion notice commentary=%q, want stamped %q", payload.Commentary, commentary)
	}
	if parkNotice == nil || parkNotice.Text != bareProse {
		t.Fatalf("park notice=%+v, want muted quiet yield carrying %q", parkNotice, bareProse)
	}
}

func forkContextMessageText(message llm.Message) string {
	var texts []string
	for _, part := range message.Content {
		if part.Kind == llm.ContentText {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// Decode the public record, so this test can demonstrate missing metadata before
// the schema has an authorship field.
func assertTranscriptAuthor(t *testing.T, value any, author map[string]any, inherited bool) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"author": author, "inherited": inherited}
	if !reflect.DeepEqual(got["authorship"], want) {
		t.Errorf("authorship = %#v, want %#v", got["authorship"], want)
	}
}

func TestTranscriptAuthorshipForkCopies(t *testing.T) {
	t.Parallel()
	// Legacy records supply no author evidence, even when they look human.
	input := schema.NewTurn(schema.TurnUserInput, llm.User("legacy-human-shaped-input"))
	answer := schema.NewTurn(schema.TurnAssistant, llm.Assistant("legacy-answer"))
	original := []transcript.Entry{{Turn: input}, {Turn: answer}}
	copied := branch.DelegateConversationEntries(branch.CompletedDelegateContext(original))
	if len(copied) != 2 {
		t.Fatalf("copied = %d", len(copied))
	}
	for _, e := range copied {
		assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "unknown"}, true)
	}
	b, _ := json.Marshal(original[0].Turn)
	var source map[string]any
	_ = json.Unmarshal(b, &source)
	if _, ok := source["authorship"]; ok {
		t.Fatal("copy mutated source")
	}
}

func displayEntry(t *testing.T, callID string, display htmlapps.Display) transcript.Entry {
	t.Helper()
	state, err := json.Marshal(display)
	if err != nil {
		t.Fatal(err)
	}
	msg := llm.ToolResultNamed(callID, "display_html", "", false)
	msg.Content[0].ToolResult.ToolState = state
	return transcript.Entry{Turn: schema.NewTurn(schema.TurnToolResults, msg)}
}

// RecordDelegateContext records the inherited conversation as the child's
// prelude in order, stamps each recorded entry with the exact seed-line range,
// and pins the displays it carries without seeding drafts.
func TestRecordDelegateContextSeedsPrefixAndPinsDisplays(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parentID, childID := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	src := filepath.Join(t.TempDir(), "display.html")
	raw := []byte("<p>inherited display</p>")
	if err := os.WriteFile(src, raw, 0600); err != nil {
		t.Fatal(err)
	}
	display, err := htmlapps.Publish(t.Context(), stateDir, parentID, "call-publish", "a/b.html", func(string) (*os.File, error) {
		return os.Open(src)
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := []transcript.Entry{
		{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("inherited-user-sentinel"))},
		{Turn: schema.NewTurn(schema.TurnAssistant, llm.Assistant("inherited-assistant-sentinel"))},
		displayEntry(t, "call-publish", display),
	}
	path := schema.SessionTranscriptPath(stateDir, childID)
	tw, err := transcript.NewWriter(path, transcript.Header{
		SessionID: childID, ParentSessionID: parentID, ProfileID: "openai", Model: "gpt-5.2",
		WorkingDir: t.TempDir(), CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := branch.RecordDelegateContext(tw, stateDir, parentID, childID, entries); err != nil {
		_ = tw.Close()
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	data, err := transcriptview.ReadTranscriptFull(t.Context(), path, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Entries) != len(entries) {
		t.Fatalf("recorded %d inherited entries, want %d", len(data.Entries), len(entries))
	}
	for i, entry := range data.Entries {
		if entry.Turn.TurnID != appwire.SystemPreludeTurnID {
			t.Fatalf("recorded entry %d turn id = %q, want the prelude", i, entry.Turn.TurnID)
		}
		if i == 0 && entry.Turn.TurnKind != schema.TurnSpanPrelude {
			t.Fatalf("first recorded entry kind = %q, want prelude", entry.Turn.TurnKind)
		}
		stored := entries[i].Turn.Stored
		if stored == nil {
			t.Fatalf("inherited entry %d carries no seed-line range", i)
		}
		if i > 0 && stored.Offset <= entries[i-1].Turn.Stored.Offset {
			t.Fatalf("seed-line range %d at %d does not follow entry %d at %d", i, stored.Offset, i-1, entries[i-1].Turn.Stored.Offset)
		}
		decoded, err := transcriptview.ReadTranscriptEntryAt(t.Context(), path, stateDir, stored.Offset, stored.Length)
		if err != nil {
			t.Fatalf("read seed line %d: %v", i, err)
		}
		if decoded.Seq != data.Entries[i].Seq || decoded.Turn.Kind != entries[i].Turn.Kind || !reflect.DeepEqual(decoded.Turn.Message, entries[i].Turn.Message) {
			t.Fatalf("seed line %d = seq %d %s %+v, want entry seq %d %s %+v",
				i, decoded.Seq, decoded.Turn.Kind, decoded.Turn.Message, data.Entries[i].Seq, entries[i].Turn.Kind, entries[i].Turn.Message)
		}
	}
	pinned, b, err := htmlapps.ReadRecorded(t.Context(), stateDir, childID, display.DisplayID)
	if err != nil || pinned != display || !bytes.Equal(b, raw) {
		t.Fatalf("child display pin = %+v %q %v, want %+v %q", pinned, b, err, display, raw)
	}
	if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(stateDir, childID), "apps")); !os.IsNotExist(err) {
		t.Fatalf("inherited display seeded an editable draft: %v", err)
	}
}

// A nil context is a no-op even without a transcript writer. An empty non-nil
// context is still a fork-context delegate prelude: it requires a writable
// child transcript and records no entries.
func TestRecordDelegateContextNilAndEmptyContext(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parentID, childID := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	if err := branch.RecordDelegateContext(nil, stateDir, parentID, childID, nil); err != nil {
		t.Fatalf("nil inherited context = %v, want no-op", err)
	}
	if err := branch.RecordDelegateContext(nil, stateDir, parentID, childID, []transcript.Entry{}); err == nil {
		t.Fatal("empty inherited context accepted a missing transcript writer")
	}
	path := schema.SessionTranscriptPath(stateDir, childID)
	tw, err := transcript.NewWriter(path, transcript.Header{
		SessionID: childID, ParentSessionID: parentID, ProfileID: "openai", Model: "gpt-5.2",
		WorkingDir: t.TempDir(), CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := branch.RecordDelegateContext(tw, stateDir, parentID, childID, []transcript.Entry{}); err != nil {
		_ = tw.Close()
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := transcriptview.ReadTranscriptFull(t.Context(), path, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Entries) != 0 {
		t.Fatalf("empty inherited context recorded %d entries", len(data.Entries))
	}
}

func unencodableInheritedEntry() transcript.Entry {
	return transcript.Entry{Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: "bad-call", Name: "delegate", Arguments: json.RawMessage("{invalid")},
		}},
	})}
}

// A record failure returns its wrapped cause, leaves unrecorded entries
// unstamped, closes the writer, and never reaches display pinning. A display
// pin failure closes the writer after the seed lines were recorded.
func TestRecordDelegateContextClosesWriterOnFailure(t *testing.T) {
	t.Parallel()
	t.Run("record failure", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parentID, childID := identifier.MustNewSessionID(), identifier.MustNewSessionID()
		src := filepath.Join(t.TempDir(), "display.html")
		if err := os.WriteFile(src, []byte("<p>display</p>"), 0600); err != nil {
			t.Fatal(err)
		}
		display, err := htmlapps.Publish(t.Context(), stateDir, parentID, "call-publish", "a/b.html", func(string) (*os.File, error) {
			return os.Open(src)
		})
		if err != nil {
			t.Fatal(err)
		}
		entries := []transcript.Entry{displayEntry(t, "call-publish", display), unencodableInheritedEntry()}
		path := schema.SessionTranscriptPath(stateDir, childID)
		tw, err := transcript.NewWriter(path, transcript.Header{
			SessionID: childID, ParentSessionID: parentID, ProfileID: "openai", Model: "gpt-5.2",
			WorkingDir: t.TempDir(), CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		err = branch.RecordDelegateContext(tw, stateDir, parentID, childID, entries)
		if !errors.Is(err, transcript.ErrUnencodable) {
			_ = tw.Close()
			t.Fatalf("record failure = %v, want %v", err, transcript.ErrUnencodable)
		}
		if !tw.Closed() {
			t.Fatal("writer stayed open after a record failure")
		}
		if entries[0].Turn.Stored == nil {
			t.Fatal("entry recorded before the failure lost its seed-line range")
		}
		if entries[1].Turn.Stored != nil {
			t.Fatal("unrecorded entry gained a seed-line range")
		}
		if _, _, err := htmlapps.ReadRecorded(t.Context(), stateDir, childID, display.DisplayID); err == nil {
			t.Fatal("display was pinned after the prefix record failed")
		}
	})
	t.Run("pin failure", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parentID, childID := identifier.MustNewSessionID(), identifier.MustNewSessionID()
		entries := []transcript.Entry{displayEntry(t, "call-publish", htmlapps.Display{Version: 1, Path: "a/b.html"})}
		path := schema.SessionTranscriptPath(stateDir, childID)
		tw, err := transcript.NewWriter(path, transcript.Header{
			SessionID: childID, ParentSessionID: parentID, ProfileID: "openai", Model: "gpt-5.2",
			WorkingDir: t.TempDir(), CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		err = branch.RecordDelegateContext(tw, stateDir, parentID, childID, entries)
		if !errors.Is(err, htmlapps.ErrInvalid) {
			_ = tw.Close()
			t.Fatalf("pin failure = %v, want %v", err, htmlapps.ErrInvalid)
		}
		if !tw.Closed() {
			t.Fatal("writer stayed open after a display pin failure")
		}
		if entries[0].Turn.Stored == nil {
			t.Fatal("recorded entry lost its seed-line range on a display pin failure")
		}
	})
}
