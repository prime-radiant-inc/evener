package conversation_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestMain(m *testing.M) {
	sessiontest.Main(m)
}

func newProvenanceSession(t *testing.T, stateDir string, steps ...func(llm.Request) llm.Response) *agent.Session {
	t.Helper()
	adapter := &agenttest.FakeAdapter{Provider: "openai"}
	adapter.SetSteps(steps)
	client := llm.NewClient()
	client.Register(adapter)
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), agenttest.RegisterSessionNamer(client))
	s, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func conversationRequestContains(req llm.Request, sentinel string) bool {
	return slices.ContainsFunc(req.Messages, func(message llm.Message) bool {
		return message.Role == llm.RoleUser && strings.Contains(message.Text(), sentinel)
	})
}

func readPersistedTranscriptEntries(t *testing.T, stateDir, sessionID string) []transcript.Entry {
	t.Helper()
	tw, entries, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, sessionID), sessionID)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	return entries
}

func TestConversationProvenance_PromotionPreservesOutOfOrderInputIdentity(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	requests := 0
	var sess *agent.Session
	var queueID string
	response := func(id string, terminal bool) llm.Response {
		call := agenttest.CommunicateCallArgs(id, map[string]any{"content": "opaque-output-" + id, "next": map[bool]string{true: "send_and_end_turn", false: "send_and_continue"}[terminal]})
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
	}
	sess = newProvenanceSession(t, stateDir,
		func(req llm.Request) llm.Response {
			requests++
			queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "original-queue", Input: []appwire.InputItem{{Type: "text", Text: "opaque-queued-239"}}})
			if err != nil {
				t.Fatal(err)
			}
			queueID = queued.Receipt.QueueEntryIDs[0]
			if _, err = sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "later-steer", Input: []appwire.InputItem{{Type: "text", Text: "opaque-steered-391"}}}); err != nil {
				t.Fatal(err)
			}
			return response("initial-output", false)
		},
		func(req llm.Request) llm.Response {
			requests++
			if conversationRequestContains(req, "opaque-queued-239") || !conversationRequestContains(req, "opaque-steered-391") {
				t.Fatal("provider did not observe out-of-order consumption")
			}
			if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "promotion-control", Index: 0, ExpectedEntryID: queueID}); err != nil {
				t.Fatal(err)
			}
			// The pending replacement must name the entry it consumed. Without
			// that join the client renders the promoted message and its carried
			// queue row side by side until delivery completes.
			_, pendings := sess.ClientMutationProjection()
			var promotion *appwire.PendingMutation
			for index := range pendings {
				if pendings[index].ClientMutationID == "promotion-control" {
					promotion = &pendings[index]
				}
			}
			if promotion == nil {
				t.Fatal("promotion left no pending replacement")
			}
			if !slices.Equal(promotion.QueueEntryIDs, []string{queueID}) {
				t.Fatalf("pending promotion does not name the entry it consumed: %v", promotion.QueueEntryIDs)
			}
			return response("steered-output", false)
		},
		func(req llm.Request) llm.Response {
			requests++
			if !conversationRequestContains(req, "opaque-queued-239") {
				t.Fatal("promoted original input did not reach provider")
			}
			return response("promoted-output", true)
		},
	)
	if _, err := sess.ProcessInput(context.Background(), "opaque-start-251", nil); err != nil {
		t.Fatal(err)
	}
	if requests != 3 {
		t.Fatalf("requests=%d", requests)
	}
	entries := readPersistedTranscriptEntries(t, stateDir, sess.ID())
	var promoted bool
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnSteering && entry.Turn.ClientMutationID == "promotion-control" {
			promoted = true
			if !slices.Equal(entry.Turn.ConversationInputIDs, []string{"client:original-queue"}) {
				t.Fatalf("promotion replaced original input identity: %v", entry.Turn.ConversationInputIDs)
			}
		}
	}
	if !promoted {
		t.Fatal("promotion did not produce a durable steering entry")
	}
}

func TestConversationProvenance_StorageGrowthIsLinear(t *testing.T) {
	t.Parallel()
	var steps []func(llm.Request) llm.Response
	for i := range 64 {
		steps = append(steps, func(llm.Request) llm.Response {
			call := agenttest.CommunicateCallArgs(fmt.Sprintf("growth-output-%d", i), map[string]any{"content": "progress", "next": map[bool]string{true: "send_and_end_turn", false: "send_and_continue"}[i%2 == 1]})
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
		})
	}
	dir := t.TempDir()
	s := newProvenanceSession(t, dir, steps...)
	var halfBytes int
	for i := range 32 {
		if _, err := s.ProcessInput(context.Background(), fmt.Sprintf("independent input %d", i), nil); err != nil {
			t.Fatal(err)
		}
		if i == 15 {
			raw, err := json.Marshal(s.ConversationProvenance().Frontiers)
			if err != nil {
				t.Fatal(err)
			}
			halfBytes = len(raw)
		}
	}
	state := s.ConversationProvenance()
	full, err := json.Marshal(state.Frontiers)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Authoritative || len(state.Frontiers) != 32 || len(full) > halfBytes*3 {
		t.Fatalf("frontier growth is not linear: nodes=%d half=%d full=%d authority=%v", len(state.Frontiers), halfBytes, len(full), state.Authoritative)
	}
	added := 0
	for _, node := range state.Frontiers {
		added += len(node.AddedInputs)
		if len(node.RemovedInputs) != 0 {
			t.Fatal("unchanged progress removed coverage")
		}
	}
	if added != 32 {
		t.Fatalf("input identities duplicated cumulatively: %d", added)
	}
	entries := readPersistedTranscriptEntries(t, dir, s.ID())
	outputs := 0
	nodes := 0
	for _, entry := range entries {
		if entry.Turn.ConversationFrontier != nil {
			nodes++
		}
		if entry.Turn.Kind == schema.TurnCommunicate {
			outputs++
			if entry.Turn.ConversationFrontier != nil {
				t.Fatal("output duplicated canonical frontier")
			}
		}
	}
	if outputs != 64 || nodes != 32 {
		t.Fatalf("actual durable outputs=%d nodes=%d", outputs, nodes)
	}
	t.Logf("32 inputs, 64 provider outputs, 32 canonical delta nodes, 32 total added identities; graph bytes 16 inputs=%d, 32 inputs=%d", halfBytes, len(full))
}
