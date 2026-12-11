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

func TestDeferredSchemaClippedCommunicateInbox(t *testing.T) {
	t.Run("tail", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncTail, false) })
	t.Run("tail_with_quoted_notice", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncTail, true) })
	t.Run("head", func(t *testing.T) { testClippedSchemaInbox(t, schema.TruncHead, false) })
}

func testClippedSchemaInbox(t *testing.T, strategy schema.TruncationStrategy, withQuote bool) {
	t.Parallel()
	const reader, finder = "read_transcript", "find_session_transcripts"
	var sess *Session
	var first, last, quote string
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			sess.steerToolRoundSchemaDisclosures(toolRoundDisclosures{skillNames: []string{"reading-transcripts"}})
			notices := sess.SteeringQueueSnapshot()
			if len(notices) != 1 {
				t.Fatalf("queued %d notices, want 1", len(notices))
			}
			escapedItem := func(name string) string {
				t.Helper()
				items := schemaItemsInText(notices[0].Text, name)
				if len(items) != 1 {
					t.Fatalf("queued %d items for %s, want 1", len(items), name)
				}
				quoted, err := json.Marshal(string(items[0]))
				if err != nil {
					t.Fatal(err)
				}
				return string(quoted[1 : len(quoted)-1])
			}
			first, last = escapedItem(reader), escapedItem(finder)
			limit := utf8.RuneCountInString(last) + 128
			if strategy == schema.TruncHead {
				limit = utf8.RuneCountInString(first) + 256
			}
			if withQuote {
				// The ordinary entry quotes even the original notice's framing.
				if err := sess.Steer(notices[0].Text); err != nil {
					t.Fatal(err)
				}
				encoded, err := json.Marshal(notices[0].Text)
				if err != nil {
					t.Fatal(err)
				}
				quote = string(encoded[1 : len(encoded)-1])
				limit += utf8.RuneCountInString(quote) + 3 // "," between inbox entries
			}
			sess.reg.OverrideLimits(map[string]schema.ToolOutputLimit{
				"communicate": {MaxChars: limit, Strategy: strategy},
			})
			return agenttest.ToolCallResponse(communicateCall("terminal", "ok"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(useSkillCall("skill", "reading-transcripts"))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
	sess = newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	ctx := tripwireCtx(t)
	for _, input := range []string{"end with a pending notice", "load the skill"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	inbox := requestToolResult(reqs[1], "terminal")
	notice := inbox
	if withQuote {
		var ok bool
		notice, _, ok = strings.Cut(inbox, `","`+quote+`"`)
		if !ok {
			t.Fatal("fixture lost the separately quoted inbox entry")
		}
	}
	keepsReader := strategy == schema.TruncHead
	if json.Valid([]byte(inbox)) || strings.Contains(notice, first) != keepsReader || strings.Contains(notice, last) == keepsReader || !strings.Contains(inbox, "artifact:") {
		t.Fatal("fixture must retain the selected complete item in a clipped result with an artifact pointer")
	}
	wantReader, wantFinder := 1, 0
	if keepsReader {
		wantReader, wantFinder = 0, 1
	}
	// The artifact pointer is already a real reader trigger before the next
	// skill call. A clipped reader is due there; a retained one stays silent.
	if got := len(requestNoticeSchemas(reqs[1], reader)); got != wantReader {
		t.Errorf("automatic reader definitions at the artifact pointer: got %d, want %d", got, wantReader)
	}
	for name, want := range map[string]int{reader: wantReader, finder: wantFinder} {
		if got := len(requestNoticeSchemas(reqs[2], name)) - len(requestNoticeSchemas(reqs[0], name)); got != want {
			t.Errorf("new %s definitions after inbox clipping: got %d, want %d", name, got, want)
		}
	}
}
