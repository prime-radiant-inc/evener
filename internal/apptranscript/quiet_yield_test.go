package apptranscript

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// quietYieldArgs is the call the producer records for a quiet yield.
var quietYieldArgs = json.RawMessage(`{"message":"waiting on CI","next":"log_quietly_and_end_turn"}`)

func quietToolState(t *testing.T, note, commentary string) json.RawMessage {
	t.Helper()
	yes := true
	raw, err := json.Marshal(schema.CommunicateToolState{
		Accepted: &yes, EndTurn: &yes, Quiet: &yes,
		QuietNote: note, QuietCommentary: commentary,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func quietYieldCommentary(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var payload struct {
		Commentary string `json:"commentary"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode quiet_yield raw %s: %v", raw, err)
	}
	return payload.Commentary
}

func writeTranscriptEntries(t *testing.T, entries ...schema.Turn) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	header, err := json.Marshal(transcript.Header{Kind: "header", FormatVersion: transcript.FormatVersion})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(header, '\n')); err != nil {
		t.Fatal(err)
	}
	for i, turn := range entries {
		line, err := json.Marshal(transcript.Entry{Kind: "entry", Seq: i + 1, Turn: turn})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// projectQuietFixture projects entries through one registry, as a sequential
// transcript read does.
func projectQuietFixture(t *testing.T, entries []schema.Turn) []appwire.ThreadItem {
	t.Helper()
	path := writeProjectionFixture(t, transcript.Header{}, entries...)
	reg := NewToolCallRegistry()
	proj, err := ItemTurnProjectionFromFile(path, transcript.DefaultMaxLineBytes, func(turn schema.Turn, id string, idx int) []appwire.ThreadItem {
		items, _ := ProjectEntryParts(id, idx, turn, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	turns := proj.Turns
	if len(turns) != 1 {
		t.Fatalf("turns=%d, want 1", len(turns))
	}
	return turns[0].Items
}

func TestQuietYieldProjectionAndCompanionDemotion(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1_790_000_000, 0).UTC()
	author := &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}
	quietState := quietToolState(t, "", "")

	for _, format := range []int{0, schema.TurnFormatIdentity} {
		name := "legacy"
		if format == schema.TurnFormatIdentity {
			name = "identity"
		}
		t.Run(name+"/clean_yield", func(t *testing.T) {
			t.Parallel()
			turnID := "turn_1"
			// Legacy `{}` exercises the empty-object fallback. Identity entries
			// carry the enum the producer writes.
			args := json.RawMessage(`{}`)
			if format == schema.TurnFormatIdentity {
				args = quietYieldArgs
			}
			entries := []schema.Turn{
				{Format: format, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("wait"), Timestamp: ts},
				{Format: format, TurnID: turnID, RoundID: "r1", Authorship: author.Clone(), Kind: schema.TurnAssistant, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q1", Name: "communicate", Arguments: args}}},
				}},
				{Format: format, TurnID: turnID, RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
					Role:    llm.RoleTool,
					Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_q1", Name: "communicate", ToolState: quietState}}},
				}},
			}
			if format == schema.TurnFormatIdentity {
				entries = append(entries, schema.Turn{Format: format, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}})
			}
			items := projectQuietFixture(t, entries)
			if len(items) != 2 {
				t.Fatalf("items=%+v, want userMessage + quiet_yield", items)
			}
			q := items[1]
			if q.Type != "systemMessage" || q.EventKind != appwire.ThreadItemEventKindQuietYield || q.Status != appwire.TurnStatusCompleted {
				t.Fatalf("quiet item=%+v, want completed systemMessage with EventKind=%q", q, appwire.ThreadItemEventKindQuietYield)
			}
			if q.CallID != "call_q1" || q.RoundID != "r1" || q.Text == "" || q.StartedAt != nil {
				t.Fatalf("quiet item fields=%+v, want CallID=call_q1 RoundID=r1 non-empty Text nil StartedAt", q)
			}
			if q.CompletedAt == nil || *q.CompletedAt != ts.Add(2*time.Second).UnixMilli() {
				t.Fatalf("CompletedAt=%v, want %d", q.CompletedAt, ts.Add(2*time.Second).UnixMilli())
			}
			if len(q.Raw) != 0 {
				t.Fatalf("clean quiet yield Raw=%s, want empty", q.Raw)
			}
			if q.Authorship == nil || q.Authorship.Author.SessionRef != "local:root-session" {
				t.Fatalf("Authorship=%+v, want local:root-session", q.Authorship)
			}
		})

		t.Run(name+"/companion_prose_demoted_keeps_earlier_round_and_siblings", func(t *testing.T) {
			t.Parallel()
			turnID := "turn_1"
			args := json.RawMessage(`{}`)
			if format == schema.TurnFormatIdentity {
				args = quietYieldArgs
			}
			const companion = "companion-prose-1\n\ncompanion-prose-2"
			entries := []schema.Turn{
				{Format: format, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("watch"), Timestamp: ts},
				// Earlier round in the same logical turn: its assistant prose must remain visible.
				{Format: format, TurnID: turnID, RoundID: "r_early", Kind: schema.TurnAssistant, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "earlier-round-sentinel"},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_watch", Name: "job_watch", Arguments: json.RawMessage(`{}`)}},
					},
				}},
				{Format: format, TurnID: turnID, RoundID: "r_early", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
					Role:    llm.RoleTool,
					Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_watch", Name: "job_watch", Content: "armed"}}},
				}},
				// Quiet round in the same logical turn: thinking & sibling tool
				// survive; the producer stamped the prose as the quiet companion.
				{Format: format, TurnID: turnID, RoundID: "r_quiet", Authorship: author.Clone(), Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(3 * time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "quiet-thought-sentinel"}},
						{Kind: llm.ContentText, Text: "  companion-prose-1  "},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_sibling", Name: "job_list", Arguments: json.RawMessage(`{}`)}},
						{Kind: llm.ContentText, Text: "companion-prose-2"},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q2", Name: "communicate", Arguments: args}},
					},
				}},
				{Format: format, TurnID: turnID, RoundID: "r_quiet", Kind: schema.TurnToolResults, Timestamp: ts.Add(4 * time.Second), Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_sibling", Name: "job_list", Content: "none"}},
						{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_q2", Name: "communicate", ToolState: quietToolState(t, "waiting on CI", companion)}},
					},
				}},
			}
			if format == schema.TurnFormatIdentity {
				entries = append(entries, schema.Turn{Format: format, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}})
			}
			items := projectQuietFixture(t, entries)
			var agents []string
			var reasonings []string
			var tools []string
			var quiets []appwire.ThreadItem
			for _, it := range items {
				switch {
				case it.Type == "agentMessage":
					agents = append(agents, it.Text)
				case it.Type == "reasoning":
					reasonings = append(reasonings, it.Text)
				case it.Type == "commandExecution":
					tools = append(tools, it.ToolName)
				case it.Type == "systemMessage" && it.EventKind == appwire.ThreadItemEventKindQuietYield:
					quiets = append(quiets, it)
				}
			}
			if len(agents) != 1 || agents[0] != "earlier-round-sentinel" {
				t.Fatalf("agentMessages=%q, want only earlier-round-sentinel (companion prose suppressed)", agents)
			}
			if len(reasonings) != 1 || reasonings[0] != "quiet-thought-sentinel" {
				t.Fatalf("reasonings=%q, want quiet-thought-sentinel preserved", reasonings)
			}
			if len(tools) != 2 {
				t.Fatalf("tools=%v, want 2 sibling tools preserved", tools)
			}
			if len(quiets) != 1 {
				t.Fatalf("quiets=%d, want 1", len(quiets))
			}
			if got := quietYieldCommentary(t, quiets[0].Raw); got != companion {
				t.Fatalf("commentary=%q, want stamped companion prose", got)
			}
		})
	}

	t.Run("explicit_communicate_update_survives_alongside_quiet_companion", func(t *testing.T) {
		t.Parallel()
		turnID := "turn_update_and_quiet"
		updateState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":false}`)
		items := projectQuietFixture(t, []schema.Turn{
			{Format: schema.TurnFormatIdentity, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
			{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "Working on X"},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_msg", Name: "communicate", Arguments: json.RawMessage(`{"message":"Working on X","next":"send_and_continue"}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_quiet", Name: "communicate", Arguments: quietYieldArgs}},
				},
			}},
			{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCommunicate, Timestamp: ts.Add(2 * time.Second), Communicate: &schema.CommunicateInfo{
				CallID: "call_msg", EndTurn: false, Message: "Working on X",
			}},
			{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(3 * time.Second), Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_msg", Name: "communicate", Content: `{"accepted":true,"end_turn":false}`, ToolState: updateState}},
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_quiet", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`, ToolState: quietToolState(t, "waiting on CI", "Working on X")}},
				},
			}},
			{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
		})
		var msgs, quiets []appwire.ThreadItem
		for _, it := range items {
			if it.Type == "agentMessage" {
				msgs = append(msgs, it)
			}
			if it.EventKind == appwire.ThreadItemEventKindQuietYield {
				quiets = append(quiets, it)
			}
		}
		if len(msgs) != 1 || msgs[0].Text != "Working on X" || msgs[0].CallID != "call_msg" || msgs[0].Observation == nil || msgs[0].Observation.EndTurn {
			t.Fatalf("agentMessages=%+v, want single communicate update Working on X with CallID=call_msg EndTurn=false", msgs)
		}
		if len(quiets) != 1 || quiets[0].CallID != "call_quiet" || quietYieldCommentary(t, quiets[0].Raw) != "Working on X" {
			t.Fatalf("quiets=%+v, want quiet_yield with commentary Working on X", quiets)
		}
	})

	t.Run("healed_communicate_update_survives_alongside_quiet_companion", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			format     int
			authorship *schema.TranscriptAuthorship
		}{
			{name: "legacy", format: 0},
			{name: "inherited", format: schema.TurnFormatIdentity, authorship: &schema.TranscriptAuthorship{Inherited: true, Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				turnID := "turn_healed_and_quiet"
				updateState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":false}`)
				args := json.RawMessage(`{}`)
				if tc.format == schema.TurnFormatIdentity {
					args = quietYieldArgs
				}
				entries := []schema.Turn{
					{Format: tc.format, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Authorship: tc.authorship, Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
					{Format: tc.format, TurnID: turnID, RoundID: "r1", Authorship: tc.authorship, Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							{Kind: llm.ContentText, Text: "Working on X"},
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_healed", Name: "communicate", Arguments: json.RawMessage(`{}`), RawArguments: `{"message":"Working on X","next":"send_and_continue"}`}},
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_quiet", Name: "communicate", Arguments: args}},
						},
					}},
					{Format: tc.format, TurnID: turnID, RoundID: "r1", Authorship: tc.authorship, Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
						Role: llm.RoleTool,
						Content: []llm.ContentPart{
							{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_healed", Name: "communicate", Content: `{"accepted":true,"end_turn":false}`, ToolState: updateState}},
							{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_quiet", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`, ToolState: quietToolState(t, "waiting on CI", "Working on X")}},
						},
					}},
				}
				if tc.format == schema.TurnFormatIdentity {
					entries = append(entries, schema.Turn{Format: tc.format, TurnID: turnID, Authorship: tc.authorship, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}})
				}
				var msgs []appwire.ThreadItem
				for _, it := range projectQuietFixture(t, entries) {
					if it.Type == "agentMessage" {
						msgs = append(msgs, it)
					}
				}
				if len(msgs) != 1 || msgs[0].Text != "Working on X" || msgs[0].CallID != "call_healed" {
					t.Fatalf("agentMessages=%+v, want single healed communicate Working on X", msgs)
				}
			})
		}
	})

	t.Run("companion_prose_stays_suppressed_when_quiet_call_never_settles", func(t *testing.T) {
		t.Parallel()
		t.Run("preval_rejection", func(t *testing.T) {
			t.Parallel()
			turnID := "turn_preval_quiet"
			inheritedAuthor := &schema.TranscriptAuthorship{Inherited: true, Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}
			items := projectQuietFixture(t, []schema.Turn{
				{Format: schema.TurnFormatIdentity, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Authorship: inheritedAuthor.Clone(), Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Companion before preval rejection"},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q_preval", Name: "communicate", Arguments: json.RawMessage(`{"message":"Waiting","next":"log_quietly_and_end_turn","output":{"data":{"answer":1}}}`)}},
					},
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "call_q_preval", Name: "communicate", IsError: true, PrevalOnly: true, Content: "cannot end turn",
					}}},
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
			})
			var msgs, errs []appwire.ThreadItem
			for _, it := range items {
				if it.Type == "agentMessage" {
					msgs = append(msgs, it)
				}
				if it.Type == "commandExecution" && it.PrevalOnly {
					errs = append(errs, it)
				}
			}
			if len(msgs) != 0 {
				t.Fatalf("agentMessages=%+v, want companion prose suppressed after the pre-validation rejection", msgs)
			}
			if len(errs) != 1 || errs[0].CallID != "call_q_preval" || errs[0].Status != appwire.TurnStatusFailed {
				t.Fatalf("errs=%+v, want one failed pre-validation item for call_q_preval", errs)
			}
		})

		t.Run("runtime_rejection", func(t *testing.T) {
			t.Parallel()
			turnID := "turn_runtime_quiet"
			inheritedAuthor := &schema.TranscriptAuthorship{Inherited: true, Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}
			items := projectQuietFixture(t, []schema.Turn{
				{Format: schema.TurnFormatIdentity, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Authorship: inheritedAuthor.Clone(), Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Companion before runtime rejection"},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q_runtime", Name: "communicate", Arguments: quietYieldArgs}},
					},
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "call_q_runtime", Name: "communicate", IsError: true, PrevalOnly: false, Content: "no wake source",
					}}},
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r2", Authorship: inheritedAuthor.Clone(), Kind: schema.TurnAssistant, Timestamp: ts.Add(3 * time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_final", Name: "communicate", Arguments: json.RawMessage(`{"message":"Final answer","next":"send_and_end_turn"}`)}},
					},
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCommunicate, Timestamp: ts.Add(4 * time.Second), Communicate: &schema.CommunicateInfo{
					CallID: "call_final", EndTurn: true, Message: "Final answer",
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
			})
			var msgs, tools []appwire.ThreadItem
			for _, it := range items {
				if it.Type == "agentMessage" {
					msgs = append(msgs, it)
				}
				if it.Type == "commandExecution" {
					tools = append(tools, it)
				}
			}
			if len(msgs) != 1 || msgs[0].Text != "Final answer" || msgs[0].CallID != "call_final" {
				t.Fatalf("agentMessages=%+v, want only the round 2 reply", msgs)
			}
			if len(tools) != 0 {
				t.Fatalf("tool items=%+v, want the runtime rejection kept out of history", tools)
			}
		})

		t.Run("interrupted_completion_without_result", func(t *testing.T) {
			t.Parallel()
			turnID := "turn_interrupted_quiet"
			items := projectQuietFixture(t, []schema.Turn{
				{Format: schema.TurnFormatIdentity, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Authorship: author.Clone(), Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Companion before crash"},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q_crash", Name: "communicate", Arguments: quietYieldArgs}},
					},
				}},
				{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnInterrupted}},
			})
			for _, it := range items {
				if it.Type == "agentMessage" {
					t.Fatalf("agentMessage=%+v, want companion prose suppressed on an interrupted quiet turn", it)
				}
			}
		})
	})

	t.Run("hook_supplied_message_and_companion_prose_stay_visible", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			prose     string
			hookReply string
			wantTexts []string
		}{
			{name: "distinct", prose: "Distinct companion prose", hookReply: "Hook supplied reply", wantTexts: []string{"Distinct companion prose", "Hook supplied reply"}},
			// The hook's reply repeats the assistant prose, so the echo rule
			// renders the text once.
			{name: "matching", prose: "Same hook reply", hookReply: "Same hook reply", wantTexts: []string{"Same hook reply"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				turnID := "turn_hook_supplied"
				deliveredState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
				items := projectQuietFixture(t, []schema.Turn{
					{Format: schema.TurnFormatIdentity, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("go"), Timestamp: ts},
					{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Authorship: author.Clone(), Kind: schema.TurnAssistant, Timestamp: ts.Add(time.Second), Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							{Kind: llm.ContentText, Text: tc.prose},
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q", Name: "communicate", Arguments: json.RawMessage(`{"message":"original","next":"send_and_end_turn"}`)}},
						},
					}},
					{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCommunicate, Timestamp: ts.Add(1500 * time.Millisecond), Communicate: &schema.CommunicateInfo{CallID: "call_q", EndTurn: true, Message: tc.hookReply}},
					{Format: schema.TurnFormatIdentity, TurnID: turnID, RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
						Role:    llm.RoleTool,
						Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_q", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`, ToolState: deliveredState}}},
					}},
					{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
				})
				var got []string
				for _, it := range items {
					if it.Type == "agentMessage" {
						got = append(got, it.Text)
					}
				}
				if len(got) != len(tc.wantTexts) {
					t.Fatalf("agentMessages=%q, want %q", got, tc.wantTexts)
				}
				for i := range got {
					if got[i] != tc.wantTexts[i] {
						t.Fatalf("agentMessages[%d]=%q, want %q (all=%q)", i, got[i], tc.wantTexts[i], got)
					}
				}
			})
		}
	})
}

func TestQuietYieldNoteAndNextEnum(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1_790_000_000, 0).UTC()
	author := &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}

	for _, format := range []int{0, schema.TurnFormatIdentity} {
		name := "legacy"
		if format == schema.TurnFormatIdentity {
			name = "identity"
		}
		t.Run(name+"/note_round_trips_and_empty_note_keeps_fallback", func(t *testing.T) {
			t.Parallel()
			const wantNote = "Waiting on CI job_123"
			for _, tc := range []struct {
				sub      string
				noteJSON string
				wantNote string
			}{
				{sub: "with_note", noteJSON: `,"communicate_quiet_note":"Waiting on CI job_123"`, wantNote: wantNote},
				{sub: "empty_note", noteJSON: ``, wantNote: ""},
			} {
				t.Run(tc.sub, func(t *testing.T) {
					t.Parallel()
					turnID := "turn_note"
					state := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true,"communicate_quiet_commentary":"companion-prose"` + tc.noteJSON + `}`)
					args := json.RawMessage(`{}`)
					if format == schema.TurnFormatIdentity {
						args = quietYieldArgs
					}
					entries := []schema.Turn{
						{Format: format, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("wait"), Timestamp: ts},
						{Format: format, TurnID: turnID, RoundID: "r1", Authorship: author.Clone(), Kind: schema.TurnAssistant, QuietCompanion: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentText, Text: "companion-prose"},
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q", Name: "communicate", Arguments: args}},
							},
						}},
						{Format: format, TurnID: turnID, RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
							Role:    llm.RoleTool,
							Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_q", Name: "communicate", ToolState: state}}},
						}},
					}
					if format == schema.TurnFormatIdentity {
						entries = append(entries, schema.Turn{Format: format, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}})
					}
					var quiets []appwire.ThreadItem
					for _, it := range projectQuietFixture(t, entries) {
						if it.Type == "agentMessage" {
							t.Fatalf("unexpected agentMessage alongside quiet yield: %+v", it)
						}
						if it.EventKind == appwire.ThreadItemEventKindQuietYield {
							quiets = append(quiets, it)
						}
					}
					if len(quiets) != 1 {
						t.Fatalf("quiets=%+v, want 1", quiets)
					}
					if tc.wantNote != "" {
						if quiets[0].Text != tc.wantNote {
							t.Fatalf("Text=%q, want %q", quiets[0].Text, tc.wantNote)
						}
					} else if strings.TrimSpace(quiets[0].Text) == "" {
						t.Fatalf("empty note yielded blank Text: %+v", quiets[0])
					}
					if got := quietYieldCommentary(t, quiets[0].Raw); got != "companion-prose" {
						t.Fatalf("commentary=%q, want companion-prose", got)
					}
				})
			}
		})

		t.Run(name+"/bare_text_quiet_yield_assistant_entry", func(t *testing.T) {
			t.Parallel()
			turnID := "turn_bare_quiet"
			longMultiline := "Waiting on subagent\n" + strings.Repeat("x", 260)
			wantMultilineNote := "Waiting on subagent " + strings.Repeat("x", 260)
			longSingleLine := "Waiting on subagent " + strings.Repeat("y", 260)
			entries := []schema.Turn{
				{Format: format, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("go"), Timestamp: ts},
				{Format: format, TurnID: turnID, RoundID: "r_single", Authorship: author.Clone(), Kind: schema.TurnAssistant, QuietYield: true, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "quiet-thought"}},
						{Kind: llm.ContentText, Text: "Waiting on build"},
					},
				}},
				{Format: format, TurnID: turnID, RoundID: "r_multi", Authorship: author.Clone(), Kind: schema.TurnAssistant, QuietYield: true, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentPart{{Kind: llm.ContentText, Text: longMultiline}},
				}},
				{Format: format, TurnID: turnID, RoundID: "r_long_single", Authorship: author.Clone(), Kind: schema.TurnAssistant, QuietYield: true, Timestamp: ts.Add(3 * time.Second), Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentPart{{Kind: llm.ContentText, Text: longSingleLine}},
				}},
			}
			if format == schema.TurnFormatIdentity {
				entries = append(entries, schema.Turn{Format: format, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}})
			}
			var reasonings, quiets []appwire.ThreadItem
			for _, it := range projectQuietFixture(t, entries) {
				switch {
				case it.Type == "agentMessage":
					t.Fatalf("QuietYield TurnAssistant emitted agentMessage: %+v", it)
				case it.Type == "reasoning":
					reasonings = append(reasonings, it)
				case it.EventKind == appwire.ThreadItemEventKindQuietYield:
					quiets = append(quiets, it)
				}
			}
			if len(reasonings) != 1 || reasonings[0].Text != "quiet-thought" {
				t.Fatalf("reasonings=%+v, want quiet-thought", reasonings)
			}
			if len(quiets) != 3 {
				t.Fatalf("quiets=%+v, want 3", quiets)
			}
			if quiets[0].Text != "Waiting on build" || len(quiets[0].Raw) != 0 || quiets[0].RoundID != "r_single" {
				t.Fatalf("single-line quiet=%+v, want Text=\"Waiting on build\" empty Raw RoundID=r_single", quiets[0])
			}
			if quiets[0].Authorship == nil || quiets[0].Authorship.Author.SessionRef != "local:root-session" {
				t.Fatalf("Authorship=%+v, want local:root-session", quiets[0].Authorship)
			}
			if quiets[1].Text != wantMultilineNote || quiets[1].RoundID != "r_multi" {
				t.Fatalf("long multiline quiet=%+v, want full untruncated Text=%q RoundID=r_multi", quiets[1], wantMultilineNote)
			}
			if got := quietYieldCommentary(t, quiets[1].Raw); got != longMultiline {
				t.Fatalf("long multiline commentary=%q, want full original text", got)
			}
			if quiets[2].Text != longSingleLine || len(quiets[2].Raw) != 0 || quiets[2].RoundID != "r_long_single" {
				t.Fatalf("long single-line quiet=%+v, want full untruncated Text=%q empty Raw RoundID=r_long_single", quiets[2], longSingleLine)
			}
		})
	}
}

// A quiet yield whose call was recorded with empty JSON arguments (a legacy
// communicate({}) or a PreToolUse-rewritten call) still shows the assistant
// authorship: the quiet notice carries no message of its own, so authorship
// comes from the announcing assistant entry, not from the arguments.
func TestQuietYieldKeepsAuthorshipForEmptyCallArguments(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1_790_000_000, 0).UTC()
	author := &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}
	for _, format := range []int{0, schema.TurnFormatIdentity} {
		name := "legacy"
		if format == schema.TurnFormatIdentity {
			name = "identity"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entries := []schema.Turn{
				{Format: format, TurnID: "turn_q", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("wait"), Timestamp: ts},
				{Format: format, TurnID: "turn_q", RoundID: "r1", Authorship: author.Clone(), Kind: schema.TurnAssistant, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_q", Name: "communicate", Arguments: json.RawMessage(`{}`)}},
					},
				}},
				{Format: format, TurnID: "turn_q", RoundID: "r1", Kind: schema.TurnToolResults, Timestamp: ts.Add(2 * time.Second), Message: llm.Message{
					Role:    llm.RoleTool,
					Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_q", Name: "communicate", ToolState: quietToolState(t, "waiting", "")}}},
				}},
			}
			if format == schema.TurnFormatIdentity {
				entries = append(entries, schema.Turn{Format: format, TurnID: "turn_q", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}})
			}
			var quiets []appwire.ThreadItem
			for _, it := range projectQuietFixture(t, entries) {
				if it.EventKind == appwire.ThreadItemEventKindQuietYield {
					quiets = append(quiets, it)
				}
			}
			if len(quiets) != 1 {
				t.Fatalf("quiets=%+v, want 1", quiets)
			}
			if quiets[0].Authorship == nil || quiets[0].Authorship.Author.SessionRef != "local:root-session" {
				t.Fatalf("quiet yield Authorship=%+v, want local:root-session", quiets[0].Authorship)
			}
		})
	}
}

// A communicate delivery that repeats the announcing entry's prose is an
// echo even when that prose carries surrounding whitespace or is followed by
// a whitespace-only text part after the call.
func TestAssistantEchoIgnoresTrailingWhitespace(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1_790_000_000, 0).UTC()
	call := llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
		ID: "call_msg", Name: "communicate", Arguments: json.RawMessage(`{"message":"All done.","next":"send_and_end_turn"}`),
	}}
	for _, tc := range []struct {
		name    string
		content []llm.ContentPart
	}{
		{
			name: "trailing_newline",
			content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "All done.\n"},
				call,
			},
		},
		{
			name: "trailing_whitespace_part",
			content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "All done."},
				call,
				{Kind: llm.ContentText, Text: " \n "},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			items := projectQuietFixture(t, []schema.Turn{
				{Format: schema.TurnFormatIdentity, TurnID: "turn_1", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("go"), Timestamp: ts},
				{Format: schema.TurnFormatIdentity, TurnID: "turn_1", RoundID: "r1", Kind: schema.TurnAssistant, Timestamp: ts.Add(time.Second), Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: tc.content,
				}},
				{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnCommunicate, Timestamp: ts.Add(1500 * time.Millisecond), Communicate: &schema.CommunicateInfo{
					CallID: "call_msg", EndTurn: true, Message: "All done.",
				}},
			})
			shown := 0
			for _, it := range items {
				if it.Type != "agentMessage" {
					continue
				}
				if it.CallID == "call_msg" {
					t.Fatalf("agentMessage=%+v, want the delivery suppressed as an echo", it)
				}
				if strings.TrimSpace(it.Text) == "All done." {
					shown++
				}
			}
			if shown != 1 {
				t.Fatalf("items=%+v, want the prose shown once", items)
			}
		})
	}
}

var quietTestTS = time.Unix(1_790_000_000, 0).UTC()

type quietFormatCase struct {
	name   string
	format int
}

func quietFormats() []quietFormatCase {
	return []quietFormatCase{{name: "legacy"}, {name: "identity", format: schema.TurnFormatIdentity}}
}

func quietAuthor() *schema.TranscriptAuthorship {
	return &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}
}

func quietInheritedAuthor() *schema.TranscriptAuthorship {
	return &schema.TranscriptAuthorship{Inherited: true, Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root-session"}}
}

func quietArgs(format int) json.RawMessage {
	if format == schema.TurnFormatIdentity {
		return quietYieldArgs
	}
	return json.RawMessage(`{}`)
}

func quietUser(format int, turnID string, ts time.Time, text string, span bool) schema.Turn {
	turn := schema.Turn{Format: format, TurnID: turnID, Kind: schema.TurnUserInput, Message: llm.User(text), Timestamp: ts}
	if span {
		turn.TurnKind = schema.TurnSpanExecution
	}
	return turn
}

func quietAssistant(format int, turnID, round string, authorship *schema.TranscriptAuthorship, ts time.Time, parts ...llm.ContentPart) schema.Turn {
	return schema.Turn{
		Format: format, TurnID: turnID, RoundID: round, Authorship: authorship,
		Kind: schema.TurnAssistant, Timestamp: ts,
		Message: llm.Message{Role: llm.RoleAssistant, Content: parts},
	}
}

func quietCompanion(format int, turnID, round string, authorship *schema.TranscriptAuthorship, ts time.Time, parts ...llm.ContentPart) schema.Turn {
	turn := quietAssistant(format, turnID, round, authorship, ts, parts...)
	turn.QuietCompanion = true
	return turn
}

func quietYieldAssistant(format int, turnID, round string, authorship *schema.TranscriptAuthorship, ts time.Time, parts ...llm.ContentPart) schema.Turn {
	turn := quietAssistant(format, turnID, round, authorship, ts, parts...)
	turn.QuietYield = true
	return turn
}

func quietResults(format int, turnID, round string, authorship *schema.TranscriptAuthorship, ts time.Time, results ...*llm.ToolResultData) schema.Turn {
	content := make([]llm.ContentPart, 0, len(results))
	for _, result := range results {
		content = append(content, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: result})
	}
	return schema.Turn{
		Format: format, TurnID: turnID, RoundID: round, Authorship: authorship,
		Kind: schema.TurnToolResults, Timestamp: ts,
		Message: llm.Message{Role: llm.RoleTool, Content: content},
	}
}

func quietCommunicate(turnID string, ts time.Time, callID string, endTurn bool, message string) schema.Turn {
	return schema.Turn{
		Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCommunicate, Timestamp: ts,
		Communicate: &schema.CommunicateInfo{CallID: callID, EndTurn: endTurn, Message: message},
	}
}

func quietCompleted(turnID string, authorship *schema.TranscriptAuthorship) schema.Turn {
	return schema.Turn{
		Format: schema.TurnFormatIdentity, TurnID: turnID, Authorship: authorship,
		Kind:       schema.TurnCompletion,
		Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted},
	}
}

func quietText(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: text}
}

func quietThink(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: text}}
}

func quietCall(id, name string, args json.RawMessage) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: args}}
}

func quietResponse(callID, name, content string, isError, prevalOnly bool, state json.RawMessage) *llm.ToolResultData {
	return &llm.ToolResultData{
		ToolCallID: callID, Name: name, Content: content,
		IsError: isError, PrevalOnly: prevalOnly, ToolState: state,
	}
}

func quietYieldResponse(t *testing.T, callID, content, note, commentary string) *llm.ToolResultData {
	t.Helper()
	return quietResponse(callID, "communicate", content, false, false, quietToolState(t, note, commentary))
}

func itemsOfType(items []appwire.ThreadItem, itemType string) []appwire.ThreadItem {
	var out []appwire.ThreadItem
	for _, it := range items {
		if it.Type == itemType {
			out = append(out, it)
		}
	}
	return out
}

func textsOf(items []appwire.ThreadItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Text
	}
	return out
}

func quietItems(items []appwire.ThreadItem) []appwire.ThreadItem {
	var out []appwire.ThreadItem
	for _, it := range items {
		if it.EventKind == appwire.ThreadItemEventKindQuietYield {
			out = append(out, it)
		}
	}
	return out
}

func requireItemCount(t *testing.T, items []appwire.ThreadItem, want int, what string) {
	t.Helper()
	if len(items) != want {
		t.Fatalf("%s count=%d, want %d: %+v", what, len(items), want, items)
	}
}

type quietRow struct {
	name    string
	entries func(*testing.T) []schema.Turn
	check   func(*testing.T, []appwire.ThreadItem)
}

func TestQuietYieldProjection(t *testing.T) {
	t.Parallel()
	for _, row := range quietRows() {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			row.check(t, projectQuietFixture(t, row.entries(t)))
		})
	}
}

func quietRows() []quietRow {
	var rows []quietRow
	for _, f := range quietFormats() {
		format := f.format
		prefix := f.name + "/"
		rows = append(rows,
			quietRow{
				name: prefix + "clean_yield",
				entries: func(t *testing.T) []schema.Turn {
					const turnID = "turn_1"
					entries := []schema.Turn{
						quietUser(format, turnID, quietTestTS, "wait", true),
						quietAssistant(format, turnID, "r1", quietAuthor(), quietTestTS.Add(time.Second),
							quietCall("call_q1", "communicate", quietArgs(format))),
						quietResults(format, turnID, "r1", nil, quietTestTS.Add(2*time.Second),
							quietYieldResponse(t, "call_q1", "", "", "")),
					}
					if format == schema.TurnFormatIdentity {
						entries = append(entries, quietCompleted(turnID, nil))
					}
					return entries
				},
				check: func(t *testing.T, items []appwire.ThreadItem) {
					requireItemCount(t, items, 2, "items")
					q := items[1]
					if q.Type != "systemMessage" || q.EventKind != appwire.ThreadItemEventKindQuietYield || q.Status != appwire.TurnStatusCompleted {
						t.Fatalf("quiet item=%+v, want completed systemMessage with EventKind=%q", q, appwire.ThreadItemEventKindQuietYield)
					}
					if q.CallID != "call_q1" || q.RoundID != "r1" || q.Text == "" || q.StartedAt != nil {
						t.Fatalf("quiet item fields=%+v, want CallID=call_q1 RoundID=r1 non-empty Text nil StartedAt", q)
					}
					if q.CompletedAt == nil || *q.CompletedAt != quietTestTS.Add(2*time.Second).UnixMilli() {
						t.Fatalf("CompletedAt=%v, want %d", q.CompletedAt, quietTestTS.Add(2*time.Second).UnixMilli())
					}
					if len(q.Raw) != 0 {
						t.Fatalf("clean quiet yield Raw=%s, want empty", q.Raw)
					}
					if q.Authorship == nil || q.Authorship.Author.SessionRef != "local:root-session" {
						t.Fatalf("Authorship=%+v, want local:root-session", q.Authorship)
					}
				},
			},
			quietRow{
				name: prefix + "companion_prose_demoted_keeps_earlier_round_and_siblings",
				entries: func(t *testing.T) []schema.Turn {
					const turnID = "turn_1"
					const companion = "companion-prose-1\n\ncompanion-prose-2"
					entries := []schema.Turn{
						quietUser(format, turnID, quietTestTS, "watch", true),
						quietAssistant(format, turnID, "r_early", nil, quietTestTS.Add(time.Second),
							quietText("earlier-round-sentinel"),
							quietCall("call_watch", "job_watch", json.RawMessage(`{}`))),
						quietResults(format, turnID, "r_early", nil, quietTestTS.Add(2*time.Second),
							quietResponse("call_watch", "job_watch", "armed", false, false, nil)),
						quietCompanion(format, turnID, "r_quiet", quietAuthor(), quietTestTS.Add(3*time.Second),
							quietThink("quiet-thought-sentinel"),
							quietText("  companion-prose-1  "),
							quietCall("call_sibling", "job_list", json.RawMessage(`{}`)),
							quietText("companion-prose-2"),
							quietCall("call_q2", "communicate", quietArgs(format))),
						quietResults(format, turnID, "r_quiet", nil, quietTestTS.Add(4*time.Second),
							quietResponse("call_sibling", "job_list", "none", false, false, nil),
							quietYieldResponse(t, "call_q2", "", "waiting on CI", companion)),
					}
					if format == schema.TurnFormatIdentity {
						entries = append(entries, quietCompleted(turnID, nil))
					}
					return entries
				},
				check: func(t *testing.T, items []appwire.ThreadItem) {
					if agents := textsOf(itemsOfType(items, "agentMessage")); !slices.Equal(agents, []string{"earlier-round-sentinel"}) {
						t.Fatalf("agentMessages=%q, want only earlier-round-sentinel (companion prose suppressed)", agents)
					}
					if reasonings := textsOf(itemsOfType(items, "reasoning")); !slices.Equal(reasonings, []string{"quiet-thought-sentinel"}) {
						t.Fatalf("reasonings=%q, want quiet-thought-sentinel preserved", reasonings)
					}
					if tools := itemsOfType(items, "commandExecution"); len(tools) != 2 {
						t.Fatalf("tools=%+v, want 2 sibling tools preserved", tools)
					}
					quiets := quietItems(items)
					requireItemCount(t, quiets, 1, "quiet_yield")
					if got := quietYieldCommentary(t, quiets[0].Raw); got != "companion-prose-1\n\ncompanion-prose-2" {
						t.Fatalf("commentary=%q, want stamped companion prose", got)
					}
				},
			},
		)

		for _, note := range []struct {
			name     string
			noteJSON string
			wantText string
		}{
			{name: "note_round_trips", noteJSON: `,"communicate_quiet_note":"Waiting on CI job_123"`, wantText: "Waiting on CI job_123"},
			{name: "empty_note_keeps_fallback", noteJSON: ``},
		} {
			note := note
			rows = append(rows, quietRow{
				name: prefix + note.name,
				entries: func(t *testing.T) []schema.Turn {
					const turnID = "turn_note"
					state := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true,"communicate_quiet_commentary":"companion-prose"` + note.noteJSON + `}`)
					entries := []schema.Turn{
						quietUser(format, turnID, quietTestTS, "wait", false),
						quietCompanion(format, turnID, "r1", quietAuthor(), quietTestTS.Add(time.Second),
							quietText("companion-prose"),
							quietCall("call_q", "communicate", quietArgs(format))),
						quietResults(format, turnID, "r1", nil, quietTestTS.Add(2*time.Second),
							quietResponse("call_q", "communicate", "", false, false, state)),
					}
					if format == schema.TurnFormatIdentity {
						entries = append(entries, quietCompleted(turnID, nil))
					}
					return entries
				},
				check: func(t *testing.T, items []appwire.ThreadItem) {
					if msgs := itemsOfType(items, "agentMessage"); len(msgs) != 0 {
						t.Fatalf("unexpected agentMessage alongside quiet yield: %+v", msgs[0])
					}
					quiets := quietItems(items)
					requireItemCount(t, quiets, 1, "quiet_yield")
					if note.wantText == "" {
						if strings.TrimSpace(quiets[0].Text) == "" {
							t.Fatalf("empty note yielded blank Text: %+v", quiets[0])
						}
					} else if quiets[0].Text != note.wantText {
						t.Fatalf("Text=%q, want %q", quiets[0].Text, note.wantText)
					}
					if got := quietYieldCommentary(t, quiets[0].Raw); got != "companion-prose" {
						t.Fatalf("commentary=%q, want companion-prose", got)
					}
				},
			})
		}

		rows = append(rows,
			quietRow{
				name: prefix + "bare_text_quiet_yield_assistant_entry",
				entries: func(t *testing.T) []schema.Turn {
					const turnID = "turn_bare_quiet"
					longMultiline := "Waiting on subagent\n" + strings.Repeat("x", 260)
					longSingleLine := "Waiting on subagent " + strings.Repeat("y", 260)
					entries := []schema.Turn{
						quietUser(format, turnID, quietTestTS, "go", false),
						quietYieldAssistant(format, turnID, "r_single", quietAuthor(), quietTestTS.Add(time.Second),
							quietThink("quiet-thought"), quietText("Waiting on build")),
						quietYieldAssistant(format, turnID, "r_multi", quietAuthor(), quietTestTS.Add(2*time.Second),
							quietText(longMultiline)),
						quietYieldAssistant(format, turnID, "r_long_single", quietAuthor(), quietTestTS.Add(3*time.Second),
							quietText(longSingleLine)),
					}
					if format == schema.TurnFormatIdentity {
						entries = append(entries, quietCompleted(turnID, nil))
					}
					return entries
				},
				check: func(t *testing.T, items []appwire.ThreadItem) {
					longMultiline := "Waiting on subagent\n" + strings.Repeat("x", 260)
					wantMultilineNote := "Waiting on subagent " + strings.Repeat("x", 260)
					longSingleLine := "Waiting on subagent " + strings.Repeat("y", 260)
					if msgs := itemsOfType(items, "agentMessage"); len(msgs) != 0 {
						t.Fatalf("QuietYield TurnAssistant emitted agentMessage: %+v", msgs[0])
					}
					if reasonings := textsOf(itemsOfType(items, "reasoning")); !slices.Equal(reasonings, []string{"quiet-thought"}) {
						t.Fatalf("reasonings=%q, want quiet-thought", reasonings)
					}
					quiets := quietItems(items)
					requireItemCount(t, quiets, 3, "quiet_yield")
					if quiets[0].Text != "Waiting on build" || len(quiets[0].Raw) != 0 || quiets[0].RoundID != "r_single" {
						t.Fatalf("single-line quiet=%+v, want Text=\"Waiting on build\" empty Raw RoundID=r_single", quiets[0])
					}
					if quiets[0].Authorship == nil || quiets[0].Authorship.Author.SessionRef != "local:root-session" {
						t.Fatalf("Authorship=%+v, want local:root-session", quiets[0].Authorship)
					}
					if quiets[1].Text != wantMultilineNote || quiets[1].RoundID != "r_multi" {
						t.Fatalf("long multiline quiet=%+v, want full untruncated Text=%q RoundID=r_multi", quiets[1], wantMultilineNote)
					}
					if got := quietYieldCommentary(t, quiets[1].Raw); got != longMultiline {
						t.Fatalf("long multiline commentary=%q, want full original text", got)
					}
					if quiets[2].Text != longSingleLine || len(quiets[2].Raw) != 0 || quiets[2].RoundID != "r_long_single" {
						t.Fatalf("long single-line quiet=%+v, want full untruncated Text=%q empty Raw RoundID=r_long_single", quiets[2], longSingleLine)
					}
				},
			},
			quietRow{
				name: prefix + "empty_call_arguments_keep_authorship",
				entries: func(t *testing.T) []schema.Turn {
					const turnID = "turn_q"
					entries := []schema.Turn{
						quietUser(format, turnID, quietTestTS, "wait", false),
						quietAssistant(format, turnID, "r1", quietAuthor(), quietTestTS.Add(time.Second),
							quietCall("call_q", "communicate", json.RawMessage(`{}`))),
						quietResults(format, turnID, "r1", nil, quietTestTS.Add(2*time.Second),
							quietYieldResponse(t, "call_q", "", "waiting", "")),
					}
					if format == schema.TurnFormatIdentity {
						entries = append(entries, quietCompleted(turnID, nil))
					}
					return entries
				},
				check: func(t *testing.T, items []appwire.ThreadItem) {
					quiets := quietItems(items)
					requireItemCount(t, quiets, 1, "quiet_yield")
					if quiets[0].Authorship == nil || quiets[0].Authorship.Author.SessionRef != "local:root-session" {
						t.Fatalf("quiet yield Authorship=%+v, want local:root-session", quiets[0].Authorship)
					}
				},
			},
		)
	}

	rows = append(rows,
		quietRow{
			name: "explicit_communicate_update_survives_alongside_quiet_companion",
			entries: func(t *testing.T) []schema.Turn {
				const turnID = "turn_update_and_quiet"
				updateState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":false}`)
				return []schema.Turn{
					quietUser(schema.TurnFormatIdentity, turnID, quietTestTS, "start", true),
					quietCompanion(schema.TurnFormatIdentity, turnID, "r1", nil, quietTestTS.Add(time.Second),
						quietText("Working on X"),
						quietCall("call_msg", "communicate", json.RawMessage(`{"message":"Working on X","next":"send_and_continue"}`)),
						quietCall("call_quiet", "communicate", quietYieldArgs)),
					quietCommunicate(turnID, quietTestTS.Add(2*time.Second), "call_msg", false, "Working on X"),
					quietResults(schema.TurnFormatIdentity, turnID, "r1", nil, quietTestTS.Add(3*time.Second),
						quietResponse("call_msg", "communicate", `{"accepted":true,"end_turn":false}`, false, false, updateState),
						quietYieldResponse(t, "call_quiet", `{"accepted":true,"end_turn":true}`, "waiting on CI", "Working on X")),
					quietCompleted(turnID, nil),
				}
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				msgs := itemsOfType(items, "agentMessage")
				if len(msgs) != 1 || msgs[0].Text != "Working on X" || msgs[0].CallID != "call_msg" || msgs[0].Observation == nil || msgs[0].Observation.EndTurn {
					t.Fatalf("agentMessages=%+v, want single communicate update Working on X with CallID=call_msg EndTurn=false", msgs)
				}
				quiets := quietItems(items)
				if len(quiets) != 1 || quiets[0].CallID != "call_quiet" || quietYieldCommentary(t, quiets[0].Raw) != "Working on X" {
					t.Fatalf("quiets=%+v, want quiet_yield with commentary Working on X", quiets)
				}
			},
		},
	)

	for _, tc := range []struct {
		name       string
		format     int
		authorship *schema.TranscriptAuthorship
	}{
		{name: "legacy"},
		{name: "inherited", format: schema.TurnFormatIdentity, authorship: &schema.TranscriptAuthorship{Inherited: true, Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "root"}}},
	} {
		tc := tc
		rows = append(rows, quietRow{
			name: "healed_communicate_update_survives_alongside_quiet_companion/" + tc.name,
			entries: func(t *testing.T) []schema.Turn {
				const turnID = "turn_healed_and_quiet"
				updateState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":false}`)
				entries := []schema.Turn{
					{Format: tc.format, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Authorship: tc.authorship, Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: quietTestTS},
					quietCompanion(tc.format, turnID, "r1", tc.authorship, quietTestTS.Add(time.Second),
						quietText("Working on X"),
						llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_healed", Name: "communicate", Arguments: json.RawMessage(`{}`), RawArguments: `{"message":"Working on X","next":"send_and_continue"}`}},
						quietCall("call_quiet", "communicate", quietArgs(tc.format))),
					quietResults(tc.format, turnID, "r1", tc.authorship, quietTestTS.Add(2*time.Second),
						quietResponse("call_healed", "communicate", `{"accepted":true,"end_turn":false}`, false, false, updateState),
						quietYieldResponse(t, "call_quiet", `{"accepted":true,"end_turn":true}`, "waiting on CI", "Working on X")),
				}
				if tc.format == schema.TurnFormatIdentity {
					entries = append(entries, quietCompleted(turnID, tc.authorship))
				}
				return entries
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				msgs := itemsOfType(items, "agentMessage")
				if len(msgs) != 1 || msgs[0].Text != "Working on X" || msgs[0].CallID != "call_healed" {
					t.Fatalf("agentMessages=%+v, want single healed communicate Working on X", msgs)
				}
			},
		})
	}

	rows = append(rows,
		quietRow{
			name: "companion_prose_stays_suppressed_when_quiet_call_never_settles/preval_rejection",
			entries: func(t *testing.T) []schema.Turn {
				const turnID = "turn_preval_quiet"
				return []schema.Turn{
					quietUser(schema.TurnFormatIdentity, turnID, quietTestTS, "start", true),
					quietCompanion(schema.TurnFormatIdentity, turnID, "r1", quietInheritedAuthor(), quietTestTS.Add(time.Second),
						quietText("Companion before preval rejection"),
						quietCall("call_q_preval", "communicate", json.RawMessage(`{"message":"Waiting","next":"log_quietly_and_end_turn","output":{"data":{"answer":1}}}`))),
					quietResults(schema.TurnFormatIdentity, turnID, "r1", nil, quietTestTS.Add(2*time.Second),
						quietResponse("call_q_preval", "communicate", "cannot end turn", true, true, nil)),
					quietCompleted(turnID, nil),
				}
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				if msgs := itemsOfType(items, "agentMessage"); len(msgs) != 0 {
					t.Fatalf("agentMessages=%+v, want companion prose suppressed after the pre-validation rejection", msgs)
				}
				var errs []appwire.ThreadItem
				for _, it := range itemsOfType(items, "commandExecution") {
					if it.PrevalOnly {
						errs = append(errs, it)
					}
				}
				if len(errs) != 1 || errs[0].CallID != "call_q_preval" || errs[0].Status != appwire.TurnStatusFailed {
					t.Fatalf("errs=%+v, want one failed pre-validation item for call_q_preval", errs)
				}
			},
		},
		quietRow{
			name: "companion_prose_stays_suppressed_when_quiet_call_never_settles/runtime_rejection",
			entries: func(t *testing.T) []schema.Turn {
				const turnID = "turn_runtime_quiet"
				return []schema.Turn{
					quietUser(schema.TurnFormatIdentity, turnID, quietTestTS, "start", true),
					quietCompanion(schema.TurnFormatIdentity, turnID, "r1", quietInheritedAuthor(), quietTestTS.Add(time.Second),
						quietText("Companion before runtime rejection"),
						quietCall("call_q_runtime", "communicate", quietYieldArgs)),
					quietResults(schema.TurnFormatIdentity, turnID, "r1", nil, quietTestTS.Add(2*time.Second),
						quietResponse("call_q_runtime", "communicate", "no wake source", true, false, nil)),
					quietAssistant(schema.TurnFormatIdentity, turnID, "r2", quietInheritedAuthor(), quietTestTS.Add(3*time.Second),
						quietCall("call_final", "communicate", json.RawMessage(`{"message":"Final answer","next":"send_and_end_turn"}`))),
					quietCommunicate(turnID, quietTestTS.Add(4*time.Second), "call_final", true, "Final answer"),
					quietCompleted(turnID, nil),
				}
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				msgs := itemsOfType(items, "agentMessage")
				if len(msgs) != 1 || msgs[0].Text != "Final answer" || msgs[0].CallID != "call_final" {
					t.Fatalf("agentMessages=%+v, want only the round 2 reply", msgs)
				}
				if tools := itemsOfType(items, "commandExecution"); len(tools) != 0 {
					t.Fatalf("tool items=%+v, want the runtime rejection kept out of history", tools)
				}
			},
		},
		quietRow{
			name: "companion_prose_stays_suppressed_when_quiet_call_never_settles/interrupted_completion_without_result",
			entries: func(t *testing.T) []schema.Turn {
				const turnID = "turn_interrupted_quiet"
				return []schema.Turn{
					quietUser(schema.TurnFormatIdentity, turnID, quietTestTS, "start", false),
					quietCompanion(schema.TurnFormatIdentity, turnID, "r1", quietAuthor(), quietTestTS.Add(time.Second),
						quietText("Companion before crash"),
						quietCall("call_q_crash", "communicate", quietYieldArgs)),
					{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnInterrupted}},
				}
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				if msgs := itemsOfType(items, "agentMessage"); len(msgs) != 0 {
					t.Fatalf("agentMessage=%+v, want companion prose suppressed on an interrupted quiet turn", msgs[0])
				}
			},
		},
	)

	for _, tc := range []struct {
		name      string
		prose     string
		hookReply string
		wantTexts []string
	}{
		{name: "distinct", prose: "Distinct companion prose", hookReply: "Hook supplied reply", wantTexts: []string{"Distinct companion prose", "Hook supplied reply"}},
		{name: "matching", prose: "Same hook reply", hookReply: "Same hook reply", wantTexts: []string{"Same hook reply"}},
	} {
		tc := tc
		rows = append(rows, quietRow{
			name: "hook_supplied_message_and_companion_prose_stay_visible/" + tc.name,
			entries: func(t *testing.T) []schema.Turn {
				const turnID = "turn_hook_supplied"
				deliveredState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
				return []schema.Turn{
					quietUser(schema.TurnFormatIdentity, turnID, quietTestTS, "go", true),
					quietAssistant(schema.TurnFormatIdentity, turnID, "r1", quietAuthor(), quietTestTS.Add(time.Second),
						quietText(tc.prose),
						quietCall("call_q", "communicate", json.RawMessage(`{"message":"original","next":"send_and_end_turn"}`))),
					quietCommunicate(turnID, quietTestTS.Add(1500*time.Millisecond), "call_q", true, tc.hookReply),
					quietResults(schema.TurnFormatIdentity, turnID, "r1", nil, quietTestTS.Add(2*time.Second),
						quietResponse("call_q", "communicate", `{"accepted":true,"end_turn":true}`, false, false, deliveredState)),
					quietCompleted(turnID, nil),
				}
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				got := textsOf(itemsOfType(items, "agentMessage"))
				if len(got) != len(tc.wantTexts) {
					t.Fatalf("agentMessages=%q, want %q", got, tc.wantTexts)
				}
				for i := range got {
					if got[i] != tc.wantTexts[i] {
						t.Fatalf("agentMessages[%d]=%q, want %q (all=%q)", i, got[i], tc.wantTexts[i], got)
					}
				}
			},
		})
	}
	return rows
}
