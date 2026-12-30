package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestSession_OpenAIResponsesContinuationOffUsesFullHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	decision := llm.DecideResponsesContinuation(
		llm.ResponsesContinuationOff,
		llm.ResponsesContinuationSupportFor(
			llm.DefaultResponsesContinuationSupportRegistry(),
			llm.ResponsesEndpointFamilyOpenAIPublic,
		),
	)
	if decision.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("default registry decision = %+v, want full_history", decision)
	}

	url, recorded := recordContinuationRequests(t, func(w http.ResponseWriter, _ int, _ []byte) {
		writeContinuationAnswer(t, w, "resp_new", "call_done", "continued with full history")
	})
	client := registryClientAt(t, dir, map[string]registry.Provider{"openai": openaiInstance(url)}, []string{"openai"})
	sess := newResponsesSession(t, client, resolveClientProfile(t, client, "openai/gpt-5.4"), SessionConfig{
		StateDir:                    dir,
		OpenAIResponsesContinuation: "off",
		testOnly:                    testConfig{metaFS: afero.NewMemMapFs()},
	})
	defer sess.Close()

	sess.history = append(sess.history,
		schema.Turn{
			Kind:       schema.TurnUserInput,
			Message:    llm.User("earlier user marker"),
			Timestamp:  time.Now().UTC().Add(-time.Minute),
			ResponseID: "resp_existing_user_field_ignored",
		},
		schema.Turn{
			Kind:       schema.TurnAssistant,
			Message:    llm.Assistant("earlier assistant marker"),
			Timestamp:  time.Now().UTC().Add(-time.Minute),
			ResponseID: "resp_existing_anchor",
		},
	)

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := sess.ProcessInput(ctx, "new user marker", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(got, "continued with full history") {
		t.Fatalf("ProcessInput output = %q, want server text", got)
	}

	sess.Close()
	<-eventsDone

	bodies := recorded()
	if len(bodies) != 1 {
		t.Fatalf("OpenAI Responses request count = %d, want 1", len(bodies))
	}

	req := decodeResponsesRequest(t, bodies[0])
	if _, ok := req["previous_response_id"]; ok {
		t.Fatalf("off mode must not send previous_response_id: %s", string(bodies[0]))
	}
	if gotStore, ok := req["store"].(bool); !ok || gotStore {
		t.Fatalf("off mode request store = %#v, want explicit false", req["store"])
	}

	input := responsesInputItems(t, req)
	for _, marker := range []string{"earlier user marker", "earlier assistant marker", "new user marker"} {
		if !responsesInputContainsText(input, marker) {
			t.Fatalf("full-history request missing %q in input: %#v", marker, input)
		}
	}
}

// TestSession_OpenAIResponsesContinuationRegistryClientV2AnchorCutover drives
// the real registry client and planner over loopback SSE: the first turn
// creates a genuine v3 anchor, and a stored anchor whose only change is the v2
// request-fingerprint prefix then cannot continue the session. The next turn
// resends full history and re-anchors on the new v3 response, and the following
// turn continues from that fresh anchor. The v3 control keeps the created
// anchor and continues immediately, so the prefix alone is what the cut-over
// rejects.
func TestSession_OpenAIResponsesContinuationRegistryClientV2AnchorCutover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		storedPrefixIsV2 bool
	}{
		{"v2 stored prefix resends full history then re-anchors", true},
		{"v3 control continues from the created anchor", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			url, recorded := recordContinuationRequests(t, func(w http.ResponseWriter, n int, _ []byte) {
				writeContinuationAnswer(t, w, fmt.Sprintf("resp_v3_%d", n), fmt.Sprintf("call_done_%d", n), "real openai turn done")
			})
			client := registryClientAt(t, dir, map[string]registry.Provider{"openai": openaiInstance(url)}, []string{"openai"})
			cfg := responsesContinuationConfig(dir)
			cfg.testOnly.metaFS = afero.NewMemMapFs()
			sess := newResponsesSession(t, client, resolveClientProfile(t, client, "openai/gpt-5.4"), cfg)
			defer sess.Close()
			drainEvents(sess)

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "real openai first user marker", nil); err != nil {
				t.Fatalf("first ProcessInput: %v", err)
			}

			anchor := latestAssistantTurn(t, sess)
			if !strings.HasPrefix(anchor.ResponseRequestFingerprint, "cont-req-v3:") || anchor.ResponseID != "resp_v3_1" {
				t.Fatalf("created anchor = %+v, want the real v3 fingerprint and resp_v3_1", anchor)
			}
			if tc.storedPrefixIsV2 {
				sess.mu.Lock()
				for i := range slices.Backward(sess.history) {
					if sess.history[i].Kind == schema.TurnAssistant {
						sess.history[i].ResponseRequestFingerprint = "cont-req-v2:" + strings.TrimPrefix(sess.history[i].ResponseRequestFingerprint, "cont-req-v3:")
						break
					}
				}
				sess.mu.Unlock()
			}

			if _, err := sess.ProcessInput(ctx, "real openai second user marker", nil); err != nil {
				t.Fatalf("second ProcessInput: %v", err)
			}
			if tc.storedPrefixIsV2 {
				if _, err := sess.ProcessInput(ctx, "real openai third user marker", nil); err != nil {
					t.Fatalf("third ProcessInput: %v", err)
				}
			}

			bodies := recorded()
			wantRequests := 2
			if tc.storedPrefixIsV2 {
				wantRequests = 3
			}
			if len(bodies) != wantRequests {
				t.Fatalf("OpenAI Responses request count = %d, want %d", len(bodies), wantRequests)
			}

			second := decodeResponsesRequest(t, bodies[1])
			secondInput := responsesInputItems(t, second)
			if tc.storedPrefixIsV2 {
				if _, ok := second["previous_response_id"]; ok {
					t.Fatalf("v2-prefixed anchor must not send previous_response_id: %s", string(bodies[1]))
				}
				if gotStore, ok := second["store"].(bool); !ok || !gotStore {
					t.Fatalf("fallback-capable full-history request store = %#v, want continuation-owned true: %s", second["store"], string(bodies[1]))
				}
				for _, marker := range []string{"real openai first user marker", "real openai second user marker"} {
					if !responsesInputContainsText(secondInput, marker) {
						t.Fatalf("full-history request missing %q in input: %#v", marker, secondInput)
					}
				}
				third := decodeResponsesRequest(t, bodies[2])
				if third["previous_response_id"] != "resp_v3_2" {
					t.Fatalf("third request previous_response_id = %#v, want resp_v3_2 re-anchored on the fresh response: %s", third["previous_response_id"], string(bodies[2]))
				}
				return
			}
			if second["previous_response_id"] != "resp_v3_1" {
				t.Fatalf("v3 control previous_response_id = %#v, want resp_v3_1: %s", second["previous_response_id"], string(bodies[1]))
			}
			if responsesInputContainsText(secondInput, "real openai first user marker") {
				t.Fatalf("v3 control delta replayed pre-anchor text: %#v", secondInput)
			}
		})
	}
}

func recordContinuationRequests(t *testing.T, respond func(http.ResponseWriter, int, []byte)) (string, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var requestBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		requestBodies = append(requestBodies, append([]byte(nil), body...))
		n := len(requestBodies)
		mu.Unlock()
		respond(w, n, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), requestBodies...)
	}
}

func writeContinuationAnswer(t *testing.T, w http.ResponseWriter, responseID, callID, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	args := mustJSON(t, map[string]any{
		"content": content,
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	})
	writeResponsesFunctionCall(t, w, flusher, responseID, callID, "communicate", args)
}

func responsesInputContainsText(items []any, want string) bool {
	for _, itemAny := range items {
		item, ok := itemAny.(map[string]any)
		if !ok {
			continue
		}
		content, ok := item["content"].([]any)
		if !ok {
			continue
		}
		for _, partAny := range content {
			part, ok := partAny.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok && strings.Contains(text, want) {
				return true
			}
		}
	}
	return false
}
