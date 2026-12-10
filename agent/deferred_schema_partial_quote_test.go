package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestDeferredSchemaPartialInboxQuoteCannotStandInForLostNotice(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	const begin, quote = "ordinary-entry-start:", "ordinary-quotation:"
	var sess *Session
	var encodedItem string
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		sess.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
		pending := sess.SteeringQueueSnapshot()
		if len(pending) != 1 {
			t.Fatalf("queued %d notices, want 1", len(pending))
		}
		items := schemaItemsInText(pending[0].Text, name)
		if len(items) != 1 {
			t.Fatalf("queued %d definitions, want 1", len(items))
		}
		encoded, err := json.Marshal(string(items[0]))
		if err != nil {
			t.Fatal(err)
		}
		encodedItem = string(encoded[1 : len(encoded)-1])
		ordinary := begin + strings.Repeat("x", len(encoded)+1024) + quote + string(items[0])
		if err := sess.Steer(ordinary); err != nil {
			t.Fatal(err)
		}
		sess.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
			"communicate": {MaxChars: utf8.RuneCountInString(encodedItem) + 256, Strategy: schema.TruncTail},
		})
		return agenttest.ToolCallResponse(communicateCall("inbox", "ok"))
	}, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(useSkillCall("skill", "reading-transcripts"))
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	sess = newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	for _, input := range []string{"end turn", "load skill"} {
		if _, err := sess.ProcessInput(tripwireCtx(t), input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	inbox := requestToolResult(reqs[1], "inbox")
	if json.Valid([]byte(inbox)) || strings.Contains(inbox, begin) || strings.Count(inbox, encodedItem) != 1 || !strings.Contains(inbox, quote+encodedItem) {
		t.Fatal("fixture must drop the genuine notice and retain the complete item only in the tail of the ordinary quote")
	}
	if got := len(requestNoticeSchemas(reqs[2], name)) - len(requestNoticeSchemas(reqs[0], name)); got != 1 {
		t.Fatalf("automatic definitions after only an ordinary quotation remained: got %d, want 1", got)
	}
}
