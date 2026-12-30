package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

const rangeUserSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func TestTranscriptRangeConfiguredLimitFailsCompletely(t *testing.T) {
	t.Parallel()
	root := transcripttest.NewBucket(t)
	transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: rangeUserSessionID},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("a", 7000))),
		schema.NewTurn(schema.TurnUserInput, llm.User("u4362-registry-12ed")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("b", 7000))),
	)
	for _, limit := range []schema.ToolOutputLimit{{MaxChars: 2000}, {MaxChars: transcriptToolMaxChars, MaxLines: 5}} {
		t.Run(fmt.Sprintf("chars%d-lines%d", limit.MaxChars, limit.MaxLines), func(t *testing.T) {
			r := tool.NewRegistry()
			registered := readTranscriptTool(&toolDeps{stateDir: root, sessionID: rangeUserSessionID})
			registered.Limit = limit
			if err := r.Register(registered); err != nil {
				t.Fatal(err)
			}
			res := r.ExecuteCall(context.Background(), nil, llm.ToolCallData{ID: "range-read", Name: "read_transcript", Arguments: json.RawMessage(`{"range":"0-2"}`)})
			if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) || res.Truncated {
				t.Fatalf("limit %+v returned partial success: isError=%v err=%v truncated=%v", limit, res.IsError, res.Err, res.Truncated)
			}
		})
	}
}
