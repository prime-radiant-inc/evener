package agent

import (
	"bytes"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestDeferredSchemaDiskBackedNoticeStillVisible(t *testing.T) {
	t.Parallel()
	const name = "read_transcript"
	adapter := newFakeAdapter("openai")
	sess := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	sess.contextMgr.PreserveRecentTurns = 2
	ctx := tripwireCtx(t)
	for _, input := range []string{"first", "unrelated", "another", "repeat"} {
		if input == "repeat" {
			diskBacked := false
			for _, turn := range residentHistoryCopy(sess) {
				if turn.BodyStub == nil {
					continue
				}
				hydrated, err := sess.hydration.HydrateTurn(ctx, sess.TranscriptPath(), sess.stateDir, turn, true)
				if err != nil {
					t.Fatal(err)
				}
				if len(schemaItemsInText(hydrated.Message.Text(), name)) == 1 {
					diskBacked = true
					break
				}
			}
			if !diskBacked {
				t.Fatal("fixture did not leave the original notice disk-backed between inputs")
			}
		}
		if input == "first" || input == "repeat" {
			adapter.appendSteps(func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(useSkillCall(input, "reading-transcripts"))
			})
		}
		adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 6 {
		t.Fatalf("got %d requests, want 6", len(reqs))
	}
	first := requestNoticeSchemas(reqs[1], name)
	before := requestNoticeSchemas(reqs[4], name)
	if len(first) != 1 || len(before) != 1 || !bytes.Equal(first[0], before[0]) {
		t.Fatal("the complete original definition must still be in the request before reloading the skill")
	}
	after := requestNoticeSchemas(reqs[5], name)
	if len(after) != 1 || !bytes.Equal(after[0], before[0]) {
		t.Errorf("after reloading the skill with its definition still visible: got %d copies, want 1 unchanged", len(after))
	}
}
