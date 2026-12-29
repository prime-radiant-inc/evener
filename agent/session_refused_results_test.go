package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// resultsOf is the place in turns of every entry that holds a result of callID.
func resultsOf(turns []schema.Turn, callID string) (at []int) {
	for i, turn := range turns {
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				at = append(at, i)
			}
		}
	}
	return at
}

// The results of a tool round the disk refused are in history once, in the turn
// that ran the round and ahead of whatever followed it, whenever the disk takes
// entries again.
func TestRefusedResultsAreRecordedOnceBehindTheirCalls(t *testing.T) {
	for name, tc := range map[string]struct{ served, backForNextRound bool }{
		"the disk is back for the next round": {served: true, backForNextRound: true},
		"the disk stopped the session":        {served: true},
		"the disk is back for the next input": {},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			if tc.served {
				serveFailClosedSession(s)
			}
			var full atomic.Bool
			useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: &full})
			s.SetTranscriptRecordedFunc(func(rec transcript.Record) {
				if recordedMessage("c1")(rec.Turn) {
					full.Store(true)
				}
			})
			adapter.script(toolRound(sayCall("c1", "working", schema.CommunicateNextSendAndContinue)))
			adapter.script(func(context.Context) (llm.Response, error) {
				if tc.backForNextRound {
					full.Store(false)
				}
				return agenttest.CommunicateResponse(true, "the answer"), nil
			})
			_, _ = s.ProcessInput(context.Background(), "work", nil)
			if at := resultsOf(transcriptTurnsOf(t, s), "c1"); !tc.backForNextRound && len(at) != 0 {
				t.Fatal("setup: the full disk took the results")
			}
			full.Store(false)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
				t.Fatalf("the next input did not run: %v", err)
			}

			turns := transcriptTurnsOf(t, s)
			at := resultsOf(turns, "c1")
			if len(at) != 1 {
				t.Fatalf("%d entries hold the results, want 1", len(at))
			}
			requireToolOutcomes(t, turns, map[string]bool{"c1": true}, nil)
			for i := at[0] - 1; ; i-- {
				if turns[at[0]].TurnID != turns[i].TurnID {
					t.Fatal("the results are recorded in another turn than their call")
				}
				if turns[i].Kind == schema.TurnAssistant {
					break
				}
				if turns[i].Kind != schema.TurnCommunicate {
					t.Fatalf("a %s entry precedes the results it followed", turns[i].Kind)
				}
			}
		})
	}
}

// A compaction carries the results the disk refused past its markers like any
// recorded ones, whether they were refused before it began or while it ran.
func TestACompactionCarriesRefusedResults(t *testing.T) {
	for name, whileFolding := range map[string]bool{"refused before": false, "refused meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var refuse func()
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			c.Register(&agenttest.ScriptedAdapter{Provider: "summarizer", Responder: func(llm.Request) llm.Response {
				if refuse != nil {
					refuse()
				}
				return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
			}})
			s, err := NewSession(c, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "summarizer/model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var full atomic.Bool
			useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: &full})
			seedNumberedSessionHistory(t, s, 12) // more than a compaction preserves

			refuse = func() {
				refuse = nil
				input := schema.NewTurn(schema.TurnUserInput, llm.User("run it"))
				s.recordTurn(input, input)
				call := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{}`)}},
				}})
				s.recordTurn(call, call)
				results := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", Content: "the output"}},
				}})
				full.Store(true)
				if s.recordToolResults(transcript.DoorBuffered, results, results) == nil {
					t.Error("setup: the full disk took the results")
				}
				full.Store(false)
			}
			if !whileFolding {
				refuse()
			}
			if err := s.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}

			data, err := transcriptview.ReadTranscriptFull(context.Background(), s.TranscriptPath(), "")
			if err != nil {
				t.Fatal(err)
			}
			originals := 0
			for _, entry := range data.Entries {
				if entry.Turn.OriginalOrdinal == nil {
					originals += len(resultsOf([]schema.Turn{entry.Turn}, "c1"))
				}
			}
			if originals != 1 {
				t.Errorf("%d original entries hold the results, want 1", originals)
			}
			resumed := ResumeHistory(data.Entries)
			if at := resultsOf(resumed, "c1"); len(at) != 1 || resumed[at[0]].Message.Content[0].ToolResult.IsError {
				t.Errorf("the history a restart reads holds the results at %v, want them once", at)
			}
			if at := resultsOf(currentHistory(t, s), "c1"); len(at) != 1 {
				t.Errorf("the live history holds the results %d times, want once", len(at))
			}
		})
	}
}
