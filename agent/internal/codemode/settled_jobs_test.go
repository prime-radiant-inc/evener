package codemode

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
)

func TestExtractSettledJob(t *testing.T) {
	t.Parallel()
	terminalState := json.RawMessage(`{"job_id":"job_a","status":"completed"}`)
	foregroundState := json.RawMessage(`{"job_id":"job_s","status":"completed","mode":"foreground"}`)
	cases := []struct {
		name      string
		canonical string
		result    tool.ExecResult
		want      *BridgeSettledJob
	}{
		{name: "job_status terminal", canonical: "job_status", result: tool.ExecResult{ToolState: terminalState}, want: &BridgeSettledJob{JobID: "job_a", Status: "completed"}},
		{name: "job_status failed", canonical: "job_status", result: tool.ExecResult{ToolState: json.RawMessage(`{"job_id":"job_a","status":"failed"}`)}, want: &BridgeSettledJob{JobID: "job_a", Status: "failed"}},
		{name: "job_status running", canonical: "job_status", result: tool.ExecResult{ToolState: json.RawMessage(`{"job_id":"job_a","status":"running"}`)}, want: nil},
		{name: "error result", canonical: "job_status", result: tool.ExecResult{IsError: true, ToolState: terminalState}, want: nil},
		{name: "other canonical tool", canonical: "read_file", result: tool.ExecResult{ToolState: terminalState}, want: nil},
		{name: "malformed state", canonical: "job_status", result: tool.ExecResult{ToolState: json.RawMessage(`{`)}, want: nil},
		{name: "missing job id", canonical: "job_status", result: tool.ExecResult{ToolState: json.RawMessage(`{"status":"completed"}`)}, want: nil},
		{name: "foreground shell terminal", canonical: "shell", result: tool.ExecResult{ToolState: foregroundState}, want: &BridgeSettledJob{JobID: "job_s", Status: "completed"}},
		{name: "background shell terminal", canonical: "shell", result: tool.ExecResult{ToolState: json.RawMessage(`{"job_id":"job_s","status":"completed","mode":"background"}`)}, want: nil},
		{name: "foreground shell running", canonical: "shell", result: tool.ExecResult{ToolState: json.RawMessage(`{"job_id":"job_s","status":"running","mode":"foreground"}`)}, want: nil},
		{name: "shell missing mode", canonical: "shell", result: tool.ExecResult{ToolState: json.RawMessage(`{"job_id":"job_s","status":"completed"}`)}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ExtractSettledJob(tc.canonical, tc.result)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("ExtractSettledJob = %+v, want nil", got)
				}
				return
			}
			if got == nil || *got != *tc.want {
				t.Fatalf("ExtractSettledJob = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRecordMatchedSettledJobs(t *testing.T) {
	t.Parallel()
	t.Run("matches structured reply and preserves existing tool state in observed order", func(t *testing.T) {
		t.Parallel()
		res := tool.ExecResult{ToolState: json.RawMessage(`{"existing":"keep","count":2}`)}
		observed := []BridgeSettledJob{
			{JobID: " job_b ", Status: " completed "},
			{JobID: "job_a", Status: "failed"},
			{JobID: "job_b", Status: "completed"},
			{JobID: "", Status: "completed"},
			{JobID: "job_c", Status: "running"},
		}
		RecordMatchedSettledJobs(&res, `{"b":{"job_id":"job_b","status":"completed"},"a":{"job_id":"job_a","status":"failed"}}`, "", observed)
		assertSettledJobs(t, res, []BridgeSettledJob{
			{JobID: "job_b", Status: "completed"},
			{JobID: "job_a", Status: "failed"},
		})
		state := settledToolState(t, res)
		if state["existing"] != "keep" || state["count"] != float64(2) {
			t.Fatalf("existing tool state = %#v, want preserved keys", state)
		}
	})

	t.Run("strips trailing workspace manifest", func(t *testing.T) {
		t.Parallel()
		const manifest = "\n[workspace manifest]"
		res := tool.ExecResult{}
		RecordMatchedSettledJobs(&res, `{"job_id":"job_a","status":"completed"}`+manifest, manifest, []BridgeSettledJob{
			{JobID: "job_a", Status: "completed"},
		})
		assertSettledJobs(t, res, []BridgeSettledJob{{JobID: "job_a", Status: "completed"}})
	})

	t.Run("unwraps complete non-truncated text envelope and strips breaker hint", func(t *testing.T) {
		t.Parallel()
		envelope, err := json.Marshal(map[string]any{
			"truncated":   false,
			"text":        `{"job_id":"job_a","status":"completed"}` + "\n\nbreaker hint",
			"breakerHint": "breaker hint",
		})
		if err != nil {
			t.Fatal(err)
		}
		res := tool.ExecResult{}
		RecordMatchedSettledJobs(&res, string(envelope), "", []BridgeSettledJob{{JobID: "job_a", Status: "completed"}})
		assertSettledJobs(t, res, []BridgeSettledJob{{JobID: "job_a", Status: "completed"}})
	})

	t.Run("walks nested arrays and maps", func(t *testing.T) {
		t.Parallel()
		res := tool.ExecResult{}
		RecordMatchedSettledJobs(&res, `{"result":[{"x":{"job_id":"job_a","status":"completed"}}]}`, "", []BridgeSettledJob{
			{JobID: "job_a", Status: "completed"},
		})
		assertSettledJobs(t, res, []BridgeSettledJob{{JobID: "job_a", Status: "completed"}})
	})

	t.Run("matches only exact job and status pair", func(t *testing.T) {
		t.Parallel()
		res := tool.ExecResult{}
		observed := []BridgeSettledJob{{JobID: "job_a", Status: "completed"}, {JobID: "job_b", Status: "completed"}}
		RecordMatchedSettledJobs(&res, `{"a":{"job_id":"job_a","status":"running"},"b":{"job_id":"job_b","status":"completed"}}`, "", observed)
		assertSettledJobs(t, res, []BridgeSettledJob{{JobID: "job_b", Status: "completed"}})
	})

	t.Run("matches at walk depth limit and ignores deeper values", func(t *testing.T) {
		t.Parallel()
		observed := []BridgeSettledJob{{JobID: "job_a", Status: "completed"}}
		atLimit := tool.ExecResult{}
		RecordMatchedSettledJobs(&atLimit, nestedJobOutput(32), "", observed)
		assertSettledJobs(t, atLimit, observed)
		tooDeep := tool.ExecResult{ToolState: json.RawMessage(`{"existing":"keep"}`)}
		RecordMatchedSettledJobs(&tooDeep, nestedJobOutput(33), "", observed)
		assertToolStateUnchanged(t, []byte(`{"existing":"keep"}`), tooDeep)
	})

	t.Run("leaves tool state unchanged without an exact match", func(t *testing.T) {
		t.Parallel()
		observed := []BridgeSettledJob{{JobID: "job_a", Status: "completed"}}
		unchanged := []byte(`{"existing":"keep"}`)
		cases := []struct {
			name   string
			output string
		}{
			{name: "prose summary", output: "job job_a completed"},
			{name: "malformed json", output: `{"job_id":"job_a"`},
			{name: "truncated envelope", output: `{"truncated":true,"text":"{\"job_id\":\"job_a\",\"status\":\"completed\"}"}`},
			{name: "cross-job status mismatch", output: `{"job_id":"job_a","status":"running"}`},
			{name: "unmanifested trailing text", output: `{"job_id":"job_a","status":"completed"}` + "\nnot a manifest"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				res := tool.ExecResult{ToolState: append([]byte(nil), unchanged...)}
				RecordMatchedSettledJobs(&res, tc.output, "", observed)
				assertToolStateUnchanged(t, unchanged, res)
			})
		}
	})

	t.Run("ignores invalid observed sets and nil result", func(t *testing.T) {
		t.Parallel()
		res := tool.ExecResult{ToolState: json.RawMessage(`{"existing":"keep"}`)}
		RecordMatchedSettledJobs(&res, `{"job_id":"job_a","status":"completed"}`, "", []BridgeSettledJob{
			{JobID: "job_a", Status: "running"},
			{JobID: "", Status: "completed"},
		})
		assertToolStateUnchanged(t, []byte(`{"existing":"keep"}`), res)
		RecordMatchedSettledJobs(nil, `{"job_id":"job_a","status":"completed"}`, "", []BridgeSettledJob{
			{JobID: "job_a", Status: "completed"},
		})
	})
}

func TestRunCodeSettledJobIDs(t *testing.T) {
	t.Parallel()
	trusted := json.RawMessage(`{"settled_jobs":[{"job_id":" job_b ","status":" completed "},{"job_id":"job_a","status":"failed"},{"job_id":"job_b","status":"completed"},{"job_id":"job_c","status":"running"}],"other":"keep"}`)
	cases := []struct {
		name   string
		result tool.ExecResult
		want   []string
	}{
		{name: "trusted order and deduplication", result: tool.ExecResult{ToolState: trusted}, want: []string{"job_b", "job_a"}},
		{name: "error result", result: tool.ExecResult{IsError: true, ToolState: trusted}, want: nil},
		{name: "truncated result", result: tool.ExecResult{Truncated: true, ToolState: trusted}, want: nil},
		{name: "output without tool state", result: tool.ExecResult{Output: `{"settled_jobs":[{"job_id":"job_a","status":"completed"}]}`}, want: nil},
		{name: "malformed tool state", result: tool.ExecResult{ToolState: json.RawMessage(`{"settled_jobs":`)}, want: nil},
		{name: "empty settled jobs", result: tool.ExecResult{ToolState: json.RawMessage(`{"settled_jobs":[]}`)}, want: nil},
		{name: "wrong shape ignored", result: tool.ExecResult{ToolState: json.RawMessage(`{"job_id":"job_a","status":"completed"}`)}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RunCodeSettledJobIDs(tc.result)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("RunCodeSettledJobIDs = %v, want %v", got, tc.want)
			}
		})
	}
}

func nestedJobOutput(depth int) string {
	output := `{"job_id":"job_a","status":"completed"}`
	for range depth {
		output = `{"nested":` + output + `}`
	}
	return output
}

func settledToolState(t *testing.T, res tool.ExecResult) map[string]any {
	t.Helper()
	if len(res.ToolState) == 0 {
		t.Fatal("ToolState is empty")
	}
	var state map[string]any
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("unmarshal ToolState: %v", err)
	}
	return state
}

func assertSettledJobs(t *testing.T, res tool.ExecResult, want []BridgeSettledJob) {
	t.Helper()
	state := settledToolState(t, res)
	raw, ok := state["settled_jobs"].([]any)
	if !ok {
		t.Fatalf("settled_jobs = %#v, want array", state["settled_jobs"])
	}
	if len(raw) != len(want) {
		t.Fatalf("settled_jobs count = %d, want %d (%#v)", len(raw), len(want), raw)
	}
	for i, entry := range raw {
		obj, ok := entry.(map[string]any)
		if !ok || len(obj) != 2 {
			t.Fatalf("settled_jobs[%d] = %#v, want exact {job_id,status}", i, entry)
		}
		got := BridgeSettledJob{}
		got.JobID, _ = obj["job_id"].(string)
		got.Status, _ = obj["status"].(string)
		if got != want[i] {
			t.Fatalf("settled_jobs[%d] = %+v, want %+v", i, got, want[i])
		}
	}
}

func assertToolStateUnchanged(t *testing.T, wantRaw []byte, res tool.ExecResult) {
	t.Helper()
	var want map[string]any
	if err := json.Unmarshal(wantRaw, &want); err != nil {
		t.Fatalf("unmarshal want ToolState: %v", err)
	}
	got := settledToolState(t, res)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ToolState = %#v, want unchanged %#v", got, want)
	}
}
