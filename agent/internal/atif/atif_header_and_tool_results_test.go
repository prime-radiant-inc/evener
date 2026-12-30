package atif

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestNormalizeProviderHandleMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		want    ProviderHandleMode
		wantErr bool
	}{
		{name: "empty mode defaults to redacted", mode: "", want: ProviderHandleModeRedacted},
		{name: "raw-local mode accepted", mode: string(ProviderHandleModeRawLocal), want: ProviderHandleModeRawLocal},
		{name: "unknown mode rejected", mode: "bogus", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeProviderHandleMode(tc.mode)
			if tc.wantErr {
				if err == nil {
					t.Errorf("NormalizeProviderHandleMode(%q) error = nil, want error", tc.mode)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("NormalizeProviderHandleMode(%q) = %q, %v; want %q, nil", tc.mode, got, err, tc.want)
			}
		})
	}
}

func TestBuildRootExtra(t *testing.T) {
	for _, tc := range []struct {
		name      string
		header    transcript.Header
		wantEmpty bool
		wantKeys  []string
	}{
		{name: "empty header", wantEmpty: true},
		{
			name: "all header fields",
			header: transcript.Header{
				WorkingDir:       "/w",
				ParentSessionID:  "psid",
				ParentToolCallID: "ptc",
				Depth:            2,
				Task:             "do it",
				SystemPrompt:     "be good",
			},
			wantKeys: []string{"working_dir", "parent_session_id", "parent_tool_call_id", "depth", "task", "system_prompt"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := buildRootExtra(tc.header, "")
			if tc.wantEmpty {
				if len(extra) != 0 {
					t.Errorf("empty header should yield empty extra, got %v", extra)
				}
				return
			}
			for _, k := range tc.wantKeys {
				if _, ok := extra[k]; !ok {
					t.Errorf("extra missing key %q: %v", k, extra)
				}
			}
		})
	}
}

func TestConvertToolResults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		turn     schema.Turn
		wantObs  *Observation
		wantErrs map[string]bool
		wantDurs map[string]int64
	}{
		{
			name: "no results returns nil maps",
			turn: schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant}),
		},
		{
			name: "mixed content keeps result parts and skips others",
			turn: schema.NewTurn(schema.TurnToolResults, llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					toolResultContent("c1", "PASS", 42, false),
					toolResultContent("c2", "boom", 0, true),
					{Kind: llm.ContentText, Text: "ignored"},
					{Kind: llm.ContentToolResult, ToolResult: nil}, // skipped
				},
			}),
			wantObs: &Observation{Results: []ObservationResult{
				{SourceCallID: "c1", Content: "PASS"},
				{SourceCallID: "c2", Content: "boom"},
			}},
			wantErrs: map[string]bool{"c2": true},
			wantDurs: map[string]int64{"c1": 42},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs, errMap, durMap := convertToolResults(tc.turn)
			if !reflect.DeepEqual(obs, tc.wantObs) {
				t.Errorf("observation = %+v, want %+v", obs, tc.wantObs)
			}
			if !reflect.DeepEqual(errMap, tc.wantErrs) {
				t.Errorf("error map = %v, want %v", errMap, tc.wantErrs)
			}
			if !reflect.DeepEqual(durMap, tc.wantDurs) {
				t.Errorf("duration map = %v, want %v", durMap, tc.wantDurs)
			}
		})
	}
}
