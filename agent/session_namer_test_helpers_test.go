package agent

import (
	"context"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

func noNamerSleep(context.Context, time.Duration) error { return nil }

const testSessionNamerProvider = "test-session-namer"

// withTestSessionNamer gives a session test an explicit fast-cheap model on a
// dedicated scripted provider so the background naming call cannot consume the
// main provider's response script.
func withTestSessionNamer(client *llm.Client, profile *provider.Profile) *provider.Profile {
	registerTestSessionNamer(client)
	return WithCheapModel(profile, testSessionNamerProvider+"/namer")
}

// The configured cheap model also serves compaction summaries, so it answers a
// summary prompt with a summary: the summarizer rejects anything else and
// falls back to the session model, which would consume the main script.
func registerTestSessionNamer(client *llm.Client) {
	client.Register(&agenttest.ScriptedAdapter{Provider: testSessionNamerProvider, Responder: func(request llm.Request) llm.Response {
		reply := `{"name":"Test Session"}`
		if len(request.Messages) > 0 && strings.Contains(request.Messages[0].Text(), "CONTEXT CHECKPOINT COMPACTION") {
			reply = "## Progress\nTest session summary."
		} else if isGoalProgressEvalRequest(request) {
			if len(request.Messages) > 1 && strings.Contains(request.Messages[1].Text(), "non_mutating_turns: 0") {
				reply = `{"status":"progressing","evidence":"test stub observed mutating progress","next_step":"","impediment_key":""}`
			} else {
				reply = `{"status":"stalled","evidence":"test stub observed no progress","next_step":"complete or block goal","impediment_key":"test_stall"}`
			}
		}
		return llm.Response{
			Provider: testSessionNamerProvider,
			Model:    request.Model,
			Message:  llm.Assistant(reply),
		}
	}})
}

func isGoalProgressEvalRequest(req llm.Request) bool {
	if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil {
		return false
	}
	props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
	_, hasStatus := props["status"]
	_, hasImpediment := props["impediment_key"]
	return hasStatus && hasImpediment
}

// updateSessionTestConfig synchronizes post-construction test seam changes with
// metadata snapshots taken by the asynchronous session namer — and with the
// production reads of the runtime-mutable seams, which take the same session
// mutex around each read (the drives, the settle tails, and the idle-release
// paths hold nothing across their seam reads, so the brief section is
// deadlock-free).
func updateSessionTestConfig(session *Session, update func(*testConfig)) {
	session.mu.Lock()
	defer session.mu.Unlock()
	update(&session.cfg.testOnly)
}

func messagesText(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Text())
		b.WriteByte('\n')
	}
	return b.String()
}
