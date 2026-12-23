package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// A provider's per-item usage attribution is large, and only the ATIF export
// reads it, so a session records it exactly when the session itself exports.
func TestUsageAttributionIsRecordedOnlyByAnExportingSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		export bool
	}{
		{name: "no export"},
		{name: "ATIF export", export: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var rawUsages []map[string]any
			withUsage := func(calls llm.ToolCallData) sessionStep {
				return func(context.Context, llm.Request) (llm.Response, error) {
					raw := map[string]any{
						"input_tokens": float64(7),
						"attribution":  map[string]any{"items": map[string]any{"item-1": float64(7)}},
					}
					mu.Lock()
					defer mu.Unlock()
					rawUsages = append(rawUsages, raw)
					resp := agenttest.ToolCallResponse(calls)
					resp.Usage = llm.Usage{InputTokens: 7, TotalTokens: 7, Raw: raw}
					return resp, nil
				}
			}
			// The root's first call delegates; every other call, the
			// delegate's included, answers.
			cfgSessionID := identifier.MustNewSessionID()
			adapter := newSessionScriptAdapter("openai").script(cfgSessionID, withUsage(llm.ToolCallData{
				ID: "delegate_call", Name: "delegate", Type: "function",
				Arguments: []byte(`{"prompt":"look around"}`),
			}))
			adapter.otherwise = withUsage(communicateCall("c1", "done"))
			client := llm.NewClient()
			client.Register(adapter)
			stateDir := t.TempDir()
			cfg := SessionConfig{
				MaxSubagentDepth: 1,
				StateDir:         stateDir,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			cfg.spawn.sessionID = cfgSessionID
			exportPath := filepath.Join(t.TempDir(), "trajectory.json")
			if tc.export {
				cfg.ExportATIFPath = exportPath
			}
			sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
				execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(sess.Close)
			if _, err := sess.ProcessInput(tripwireCtx(t), "delegate a look around", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if _, err := sess.DrainJobTree(tripwireCtx(t)); err != nil {
				t.Fatalf("DrainJobTree: %v", err)
			}
			sess.Close()

			paths, err := filepath.Glob(filepath.Join(stateDir, "sessions", "*.transcript.jsonl"))
			if err != nil || len(paths) != 2 {
				t.Fatalf("transcripts = %v (err %v), want the root's and the delegate's", paths, err)
			}
			for _, path := range paths {
				isRoot := path == schema.SessionTranscriptPath(stateDir, sess.ID())
				raws := assistantRawUsages(t, path)
				if len(raws) == 0 {
					t.Fatalf("root=%v: no recorded raw usage", isRoot)
				}
				for _, raw := range raws {
					if _, ok := raw["input_tokens"]; !ok {
						t.Errorf("root=%v: raw usage lost its other fields: %v", isRoot, raw)
					}
					if _, ok := raw["attribution"]; ok != (isRoot && tc.export) {
						t.Errorf("root=%v: attribution recorded = %v, want %v", isRoot, ok, isRoot && tc.export)
					}
				}
			}
			for _, raw := range rawUsages {
				if _, ok := raw["attribution"]; !ok {
					t.Error("recording mutated the provider response's raw usage")
				}
			}
			if !tc.export {
				return
			}
			data, err := os.ReadFile(exportPath)
			if err != nil {
				t.Fatalf("read export: %v", err)
			}
			var trajectory struct {
				Steps []struct {
					Metrics *struct {
						Extra struct {
							RawUsage map[string]any `json:"raw_usage"`
						} `json:"extra"`
					} `json:"metrics"`
				} `json:"steps"`
			}
			if err := json.Unmarshal(data, &trajectory); err != nil {
				t.Fatalf("decode export: %v", err)
			}
			exported := 0
			for _, step := range trajectory.Steps {
				if step.Metrics != nil && step.Metrics.Extra.RawUsage["attribution"] != nil {
					exported++
				}
			}
			if exported == 0 {
				t.Error("export carries no usage attribution")
			}
		})
	}
}

// assistantRawUsages returns the raw usage of each assistant entry that has any.
func assistantRawUsages(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var raws []map[string]any
	for _, line := range bytes.Split(data, []byte("\n")) {
		var entry transcript.Entry
		if len(line) == 0 || json.Unmarshal(line, &entry) != nil {
			continue
		}
		if entry.Turn.Kind == schema.TurnAssistant && len(entry.Turn.Usage.Raw) > 0 {
			raws = append(raws, entry.Turn.Usage.Raw)
		}
	}
	return raws
}
