package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// promptLayouts covers both request layouts buildModelRequest can produce. Under
// SystemPromptAsUser the prompt is fused into the opening user turn instead of
// getting its own system-role message, so filtering by role alone would not keep
// the system prompt out of conversation checks.
var promptLayouts = []struct {
	name   string
	asUser bool
}{
	{name: "system role message", asUser: false},
	{name: "fused into opening user turn", asUser: true},
}

// writeSystemPromptAppend writes a --system-prompt-append file carrying text and
// returns its path. Prompt assembly silently skips an unreadable append path
// (agent/session_prompts.go), so the caller confirms the sentinel reached the
// request.
func writeSystemPromptAppend(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wire-literal-section.md")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write system prompt append: %v", err)
	}
	return path
}

// headString renders the opening of s for a failure message. The assembled
// system prompt is tens of kilobytes; a failure that dumps it whole buries the
// line that explains it.
func headString(s string, n int) string {
	if len(s) <= n {
		return strconv.Quote(s)
	}
	return strconv.Quote(s[:n]) + "... (" + strconv.Itoa(len(s)) + " bytes)"
}

// TestSystemPromptOccupiesOnlyTheOpeningMessage pins the invariant that
// requestDeliveredText rests on: buildModelRequest (agent/session_model_call.go)
// puts the whole system prompt in Messages[0] and nowhere else, in both request
// layouts. requestDeliveredText skips the first message, not "the system
// prompt"; those coincide only while this holds. If a future assembly path ever
// left message 0 carrying real conversation instead, a delivery matcher would
// silently ignore a genuinely delivered frame — a test passing when it should
// fail, which is the same false green kata zzpw is about. This test is the loud
// tripwire for that, and it uses a sentinel of its own rather than any prompt
// wording, so editing a prompt section cannot break it.
func TestSystemPromptOccupiesOnlyTheOpeningMessage(t *testing.T) {
	const sentinel = "ZZPW-SYSTEM-PROMPT-SENTINEL"
	for _, layout := range promptLayouts {
		t.Run(layout.name, func(t *testing.T) {
			adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return scriptedCommunicate("done") },
			}}
			installRunScriptedProvider(t, adapter)

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), runConfig{
				prompt:             "answer immediately",
				model:              "openai/gpt-test",
				workDir:            t.TempDir(),
				systemPromptAppend: []string{writeSystemPromptAppend(t, sentinel+"\n")},
				systemPromptAsUser: layout.asUser,
				stdout:             &stdout,
				stderr:             &stderr,
			})
			if err != nil {
				t.Fatalf("run: %v\nstderr: %s", err, stderr.String())
			}

			reqs := adapter.Requests()
			if len(reqs) == 0 {
				t.Fatal("scripted provider saw no requests")
			}
			for i, req := range reqs {
				if len(req.Messages) == 0 {
					t.Fatalf("request %d had no messages", i)
				}
				if !strings.Contains(req.Messages[0].Text(), sentinel) {
					t.Fatalf("request %d: system prompt is not in message 0 (role %q); requestDeliveredText skips message 0 to exclude the prompt, so it now excludes the wrong message and lets prompt text back into a delivery match. message 0 opens %s",
						i, req.Messages[0].Role, headString(req.Messages[0].Text(), 200))
				}
				for j, m := range req.Messages[1:] {
					if strings.Contains(m.Text(), sentinel) {
						t.Fatalf("request %d: system prompt also appears in message %d (role %q); requestDeliveredText cannot exclude the prompt by skipping message 0 alone",
							i, j+1, m.Role)
					}
				}
			}
		})
	}
}
