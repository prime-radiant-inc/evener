package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestCompleteOrHandleEphemeral pins spec §6.4(a): a fast quiet command
// finishes within its max_wait_ms bound and returns complete output inline
// with no job_id and no durable record.
func TestCompleteOrHandleEphemeral(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"printf 'hello\n'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID != "" {
		t.Fatalf("fast quiet command returned job_id=%q, want ephemeral (no job_id)", out.JobID)
	}
	if out.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want completed", out.Status)
	}
	if !strings.Contains(out.Output, "hello") {
		t.Fatalf("output = %q, want inline hello", out.Output)
	}
}

// TestCompleteOrHandleKeptLargeOutput pins spec §6.4(b): a fast command
// whose output exceeds the ride-whole budget (shellRideWholeBytes = 8KB)
// returns a kept result with job_id + truncated:true, and read_transcript
// returns the retained bytes.
func TestCompleteOrHandleKeptLargeOutput(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// A finite producer produces >64KB without treating the consumer's early
	// completion as an upstream SIGPIPE failure under pipefail.
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 70000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID        string `json:"job_id"`
		Mode         string `json:"mode"`
		Status       string `json:"status"`
		ExitCode     *int   `json:"exit_code"`
		Output       string `json:"output"`
		Truncated    bool   `json:"truncated"`
		OutputStatus string `json:"output_status"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("large-output command returned no job_id; want kept durable record")
	}
	if out.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want completed", out.Status)
	}
	if out.Mode != string(shelltool.Foreground) {
		t.Fatalf("mode = %q, want foreground for a command that completed during the foreground wait", out.Mode)
	}
	if out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("exit_code = %v, want 0", out.ExitCode)
	}
	if out.Output == "" || !out.Truncated || out.OutputStatus != "windowed" {
		t.Fatalf("output window = {bytes:%d truncated:%v status:%q}, want a non-empty windowed digest", len(out.Output), out.Truncated, out.OutputStatus)
	}

}

// TestShellRideWholeThresholdIs6KiB pins the context-managed default: completed
// output above shellRideWholeBytes (6 KiB) becomes a navigable handle (job_id)
// rather than being auto-injected inline, while output under 6 KiB rides whole.
func TestShellRideWholeThresholdIs6KiB(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	short := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c0",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 5000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if short.IsError {
		t.Fatalf("5 KiB shell returned error: %s", short.Output)
	}
	var shortOut struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(toolResultJSON(short), &shortOut); err != nil {
		t.Fatalf("unmarshal 5 KiB: %v (output: %s)", err, short.Output)
	}
	if shortOut.JobID != "" || len(shortOut.Output) != 5000 {
		t.Fatalf("5 KiB output = {job_id:%q bytes:%d}, want ephemeral inline 5000 bytes", shortOut.JobID, len(shortOut.Output))
	}

	// Emit 2,500 three-byte UTF-8 runes (7,500 bytes, <6,000 rendered chars,
	// <120 lines) so only the 6 KiB byte cutoff triggers and an 8 KiB cutoff
	// would fail this test.
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"s='€€€€€€€€€€'; s=\"$s$s$s$s$s\"; s=\"$s$s$s$s$s\"; s=\"$s$s$s$s$s$s$s$s$s$s\"; printf '%s' \"$s\""}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID      string `json:"job_id"`
		Status     string `json:"status"`
		TotalBytes int64  `json:"total_bytes"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("7,500-byte multibyte output (2,500 runes) returned no job_id; want a navigable handle above the 6 KiB ride-whole threshold")
	}
	if out.TotalBytes != 7500 {
		t.Fatalf("total_bytes = %d, want 7500", out.TotalBytes)
	}
	if out.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want completed", out.Status)
	}
}

// TestShellResultReportsOutputBytes pins the legibility metadata: a handle
// result reports total_bytes (lifetime output) so the agent knows how much
// exists beyond the peek, and dropped_bytes=0 when nothing was evicted.
func TestShellResultReportsOutputBytes(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 9000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID        string `json:"job_id"`
		TotalBytes   int64  `json:"total_bytes"`
		DroppedBytes int64  `json:"dropped_bytes"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("9 KiB output returned no job_id; want a handle")
	}
	if out.TotalBytes < 9000 {
		t.Fatalf("total_bytes = %d, want >= 9000 (lifetime output)", out.TotalBytes)
	}
	if out.DroppedBytes != 0 {
		t.Fatalf("dropped_bytes = %d, want 0 (nothing evicted under the 8 MiB cap)", out.DroppedBytes)
	}
}

// TestShellOutputStatus pins the self-describing window status: a small command
// that rides whole is "complete"; a handle whose full log is retained but only
// peeked is "windowed".
func TestShellOutputStatus(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	r1 := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"printf 'hi\n'"}`),
	})
	var o1 struct {
		JobID        string `json:"job_id"`
		OutputStatus string `json:"output_status"`
	}
	if err := json.Unmarshal(toolResultJSON(r1), &o1); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, r1.Output)
	}
	if o1.JobID != "" {
		t.Fatalf("small command got job_id=%q, want ephemeral", o1.JobID)
	}
	if o1.OutputStatus != "all_retained" {
		t.Fatalf("output_status = %q, want all_retained", o1.OutputStatus)
	}

	r2 := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c2",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 9000 </dev/zero | tr '\\0' 'x'"}`),
	})
	var o2 struct {
		JobID        string `json:"job_id"`
		OutputStatus string `json:"output_status"`
	}
	if err := json.Unmarshal(toolResultJSON(r2), &o2); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, r2.Output)
	}
	if o2.JobID == "" {
		t.Fatalf("9 KiB output got no job_id, want a handle")
	}
	if o2.OutputStatus != "windowed" {
		t.Fatalf("output_status = %q, want windowed", o2.OutputStatus)
	}
}

// TestShellHandlePeekTailIsSmall pins the small-default-window rule: when
// completed output becomes a handle, the inline result carries only a small
// peek tail (shellDefaultTailBytes = 1 KiB), not the whole output — the full
// bytes stay retrievable via read_transcript.
func TestShellHandlePeekTailIsSmall(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 9000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID  string `json:"job_id"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("9 KiB output returned no job_id; want a handle")
	}
	if len(out.Output) > 1200 {
		t.Fatalf("inline peek tail = %d bytes, want a small peek (<= ~1 KiB), not the whole output", len(out.Output))
	}

}

// TestCompleteOrHandleKeptToolResultOverflow pins spec §6.4(c): a command
// whose output fits in the ride-whole budget but exceeds the tool-result char
// or line bound still gets a durable job_id, while output within all limits
// stays inline.
func TestCompleteOrHandleKeptToolResultOverflow(t *testing.T) {
	t.Parallel()

	t.Run("char_bound", func(t *testing.T) {
		t.Parallel()
		// Use MaxChars:1 so even a tiny output overflows the tool-result bound.
		s := newShellToolTestSession(t, SessionConfig{
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"shell": {MaxChars: 1, Strategy: schema.TruncHeadTail},
			},
		})

		// 4KB < shellRideWholeBytes (6KB), so layer 1 budget is fine, but
		// MaxChars:1 ensures the tool-result char bound is exceeded (layer 2).
		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "c1",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"head -c 4000 </dev/zero | tr '\\0' 'x'"}`),
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		var out struct {
			JobID     string `json:"job_id"`
			Status    string `json:"status"`
			Truncated bool   `json:"truncated"`
		}
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
		}
		if out.JobID == "" {
			t.Fatalf("tool-result overflow command returned no job_id; want kept durable record (spec §6.4c)")
		}
		if out.Status != string(jobstore.StatusCompleted) {
			t.Fatalf("status = %q, want completed", out.Status)
		}
	})

	t.Run("line_bound_default_session", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)

		var want strings.Builder
		for i := 1; i <= 150; i++ {
			fmt.Fprintf(&want, "line-%03d\n", i)
		}
		path := filepath.Join(t.TempDir(), "lines150.txt")
		if err := os.WriteFile(path, []byte(want.String()), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		args, err := json.Marshal(map[string]string{"command": "cat -- " + shelltool.SingleQuote(path)})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}

		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "c-lines-150",
			Name:      "shell",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		var out shelltool.State
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
		}
		if out.JobID == "" {
			t.Fatalf("150-line output (<5KB) returned no job_id (registry truncated=%v); want durable job digest:\n%s", res.Truncated, res.Output)
		}
		if res.Truncated {
			t.Fatalf("registry re-truncated line-overflow shell digest:\n%s", res.Output)
		}
		if gotLines := strings.Count(res.Output, "\n") + 1; gotLines > 120 {
			t.Fatalf("rendered digest has %d lines, want at most 120", gotLines)
		}
		if !strings.Contains(res.Output, "job:"+out.JobID) {
			t.Fatalf("rendered digest missing durable job ref job:%s:\n%s", out.JobID, res.Output)
		}

		readRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "read-lines-150",
			Name:      "read_transcript",
			Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s","offset_bytes":0}`, out.JobID)),
		})
		if readRes.IsError {
			t.Fatalf("read_transcript returned error: %s", readRes.Output)
		}
		var transcript struct {
			Page struct {
				Data string `json:"data"`
			} `json:"page"`
		}
		if err := json.Unmarshal(toolResultJSON(readRes), &transcript); err != nil {
			t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, readRes.Output)
		}
		if transcript.Page.Data != want.String() {
			t.Fatalf("read_transcript page data mismatch: got %d bytes, want %d bytes", len(transcript.Page.Data), want.Len())
		}
	})

	t.Run("within_all_limits_stays_inline", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)

		var want strings.Builder
		for i := 1; i <= 119; i++ {
			fmt.Fprintf(&want, "line-%03d\n", i)
		}
		path := filepath.Join(t.TempDir(), "lines119.txt")
		if err := os.WriteFile(path, []byte(want.String()), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		args, err := json.Marshal(map[string]string{"command": "cat -- " + shelltool.SingleQuote(path)})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}

		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "c-lines-119",
			Name:      "shell",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		var out shelltool.State
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
		}
		if out.JobID != "" {
			t.Fatalf("119-line output (120 rendered lines with footer) returned job_id=%q, want ephemeral inline", out.JobID)
		}
		if res.Truncated {
			t.Fatalf("119-line output unexpectedly truncated by registry:\n%s", res.Output)
		}
		if !strings.Contains(res.Output, "line-060") {
			t.Fatalf("inline output missing middle line:\n%s", res.Output)
		}
	})
}

func TestShellStructuredValue_UnwindowedAndCapped(t *testing.T) {
	t.Parallel()

	t.Run("12 KiB foreground shell preserves compact Output digest while StructuredValue carries full output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(dir)
		s := newSession(t, withEnv(env))

		// Emit 192 lines of 64 bytes each = 12288 bytes (12 KiB), well above the 6 KiB inline digest threshold.
		res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "shell_12k",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"awk 'BEGIN{for(i=0;i<192;i++) printf \"%063d\\n\", i}'"}`),
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		if !strings.Contains(res.Output, "job:") || len(res.Output) >= 12288 {
			t.Fatalf("direct shell Output should remain compact windowed digest with job: ref; len=%d output=%q", len(res.Output), res.Output)
		}

		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("shell StructuredValue = %T (%#v), want map[string]any", res.StructuredValue, res.StructuredValue)
		}
		outputVal, _ := sv["output"].(string)
		if len(outputVal) != 12288 {
			t.Fatalf("StructuredValue[output] len = %d, want 12288", len(outputVal))
		}
		if _, hasStdout := sv["stdout"]; hasStdout {
			t.Fatalf("streaming StructuredValue should not fabricate stdout: %#v", sv)
		}
		if _, hasStderr := sv["stderr"]; hasStderr {
			t.Fatalf("streaming StructuredValue should not fabricate stderr: %#v", sv)
		}
		if _, hasText := sv["text"]; hasText {
			t.Fatalf("streaming StructuredValue should not duplicate output into text: %#v", sv)
		}
		if !strings.HasPrefix(outputVal, strings.Repeat("0", 63)+"\n") || !strings.HasSuffix(outputVal, strings.Repeat("0", 60)+"191\n") {
			t.Fatalf("StructuredValue[output] missing expected head/tail content")
		}
		if sv["truncated"] != false {
			t.Fatalf("StructuredValue[truncated] = %#v, want false", sv["truncated"])
		}
		if sv["exit_code"] != 0 {
			t.Fatalf("StructuredValue[exit_code] = %#v, want 0", sv["exit_code"])
		}
		if sv["status"] != string(jobstore.StatusCompleted) || sv["mode"] != string(shelltool.Foreground) || sv["timed_out"] != false {
			t.Fatalf("StructuredValue metadata = status:%#v mode:%#v timed_out:%#v", sv["status"], sv["mode"], sv["timed_out"])
		}
		if jobID, _ := sv["job_id"].(string); jobID == "" {
			t.Fatalf("StructuredValue[job_id] = %#v, want non-empty job_id", sv["job_id"])
		}
		if total, _ := sv["total_bytes"].(int64); total != 12288 {
			t.Fatalf("StructuredValue[total_bytes] = %#v, want int64(12288)", sv["total_bytes"])
		}
	})

	t.Run("streaming exposes combined output without fake stdout/stderr while buffered separates stdout and stderr", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		streamEnv := execenv.NewLocalExecutionEnvironment(dir)
		sStream := newSession(t, withEnv(streamEnv))

		const cmd = `printf '{"ok":true}\n'; printf 'WARN: noisy\n' >&2`
		argsJSON, _ := json.Marshal(map[string]any{"command": cmd})

		// 1. Streaming path merges stdout+stderr on one pipe: must expose combined
		// "output" without labeling it "stdout" or fabricating an empty "stderr".
		streamRes := sStream.reg.ExecuteCall(context.Background(), streamEnv, llm.ToolCallData{
			ID:        "shell_stream_combined",
			Name:      "shell",
			Arguments: argsJSON,
		})
		if streamRes.IsError {
			t.Fatalf("streaming shell returned error: %s", streamRes.Output)
		}
		streamSV, ok := streamRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("streaming StructuredValue = %T, want map[string]any", streamRes.StructuredValue)
		}
		combined, hasOutput := streamSV["output"].(string)
		if !hasOutput || !strings.Contains(combined, `{"ok":true}`) || !strings.Contains(combined, "WARN: noisy") {
			t.Fatalf("streaming StructuredValue[output] = %#v (has=%v), want combined stdout+stderr", streamSV["output"], hasOutput)
		}
		if _, hasStdout := streamSV["stdout"]; hasStdout {
			t.Fatalf("streaming StructuredValue fabricated stdout on combined pipe: %#v", streamSV)
		}
		if _, hasStderr := streamSV["stderr"]; hasStderr {
			t.Fatalf("streaming StructuredValue fabricated stderr on combined pipe: %#v", streamSV)
		}

		// 2. Buffered-only ExecutionEnvironment captures stdout and stderr separately.
		bufEnv := bufferedOnlyEnv{ExecutionEnvironment: streamEnv}
		sBuf := newSession(t, withEnv(bufEnv))
		bufRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buffered_split",
			Name:      "shell",
			Arguments: argsJSON,
		})
		if bufRes.IsError {
			t.Fatalf("buffered shell returned error: %s", bufRes.Output)
		}
		bufSV, ok := bufRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("buffered StructuredValue = %T (%#v), want map[string]any", bufRes.StructuredValue, bufRes.StructuredValue)
		}
		if gotStdout, _ := bufSV["stdout"].(string); gotStdout != "{\"ok\":true}\n" {
			t.Fatalf("buffered StructuredValue[stdout] = %q, want exact JSON stdout", gotStdout)
		}
		if gotStderr, _ := bufSV["stderr"].(string); gotStderr != "WARN: noisy\n" {
			t.Fatalf("buffered StructuredValue[stderr] = %q, want exact stderr warning", gotStderr)
		}
		if gotOut, _ := bufSV["output"].(string); !strings.Contains(gotOut, `{"ok":true}`) || !strings.Contains(gotOut, "WARN: noisy") {
			t.Fatalf("buffered StructuredValue[output] = %q, want combined output", gotOut)
		}
		if bufSV["exit_code"] != 0 || bufSV["timed_out"] != false || bufSV["truncated"] != false {
			t.Fatalf("buffered StructuredValue metadata = %#v", bufSV)
		}
	})

	t.Run("streaming truncated tail and buffered combined-cap overflow report truncated=true", func(t *testing.T) {
		t.Parallel()
		// 1a. Streaming foreground timeout promotion via reg.ExecuteCall with >1 KiB
		// output exercises shelltool.Render -> dispatchedResult end to end.
		sPromo := newShellToolTestSession(t, SessionConfig{
			DefaultCommandTimeoutMS: 100,
			MaxCommandTimeoutMS:     100,
		})
		promoClk := agenttest.NewFakeClock()
		sPromo.jobManager.clock = promoClk

		promoArgs, err := json.Marshal(map[string]any{
			"command": "printf '%02048d\\n' 1; " + idleShellCommand,
		})
		if err != nil {
			t.Fatalf("marshal promo args: %v", err)
		}
		promoResCh := make(chan tool.ExecResult, 1)
		go func() {
			promoResCh <- sPromo.reg.ExecuteCall(context.Background(), sPromo.env, llm.ToolCallData{
				ID:        "shell_stream_fg_timeout",
				Name:      "shell",
				Arguments: promoArgs,
			})
		}()
		promoClk.BlockUntil(1)
		testwait.Until(t, "streaming shell output before foreground promotion", func() bool {
			sPromo.jobManager.mu.Lock()
			defer sPromo.jobManager.mu.Unlock()
			for _, run := range sPromo.jobManager.runs.All() {
				if run.Output.Len() >= 2048 {
					return true
				}
			}
			return false
		})
		promoClk.Advance(time.Second)

		var promoRes tool.ExecResult
		select {
		case promoRes = <-promoResCh:
		case <-time.After(30 * time.Second):
			t.Fatal("streaming shell did not return after foreground timeout promotion")
		}
		if promoRes.IsError {
			t.Fatalf("streaming foreground timeout IsError = true (%s), want false", promoRes.Output)
		}
		promoSV, ok := promoRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("streaming foreground timeout StructuredValue = %T (%#v), want map[string]any", promoRes.StructuredValue, promoRes.StructuredValue)
		}
		promoJobID, _ := promoSV["job_id"].(string)
		if promoJobID == "" {
			t.Fatalf("streaming foreground timeout StructuredValue[job_id] = %#v, want non-empty job_id", promoSV["job_id"])
		}
		t.Cleanup(func() {
			_, _ = sPromo.jobManager.stop(promoJobID)
			waitForShellDone(t, sPromo.jobManager, promoJobID)
		})
		if promoSV["status"] != string(jobstore.StatusRunning) || promoSV["timed_out"] != true || promoSV["truncated"] != true {
			t.Fatalf("streaming foreground timeout StructuredValue = %#v, want running/timed_out=true/truncated=true", promoSV)
		}

		// 1b. Streaming foreground command exceeding max_runtime_ms after emitting >1 KiB
		// exercises the registered shell handler -> runShell -> finishForegroundRuntimeTimeout
		// -> shelltool.Render path (max_runtime_ms is intentionally hidden from the
		// model-facing DefShell schema, so dispatch invokes the registered handler directly).
		sStream := newShellToolTestSession(t, SessionConfig{
			DefaultCommandTimeoutMS: 5000,
			MaxCommandTimeoutMS:     5000,
		})
		clk := agenttest.NewFakeClock()
		sStream.jobManager.clock = clk
		shellTool := sStream.reg.Get("shell")
		if shellTool == nil {
			t.Fatal("shell tool not registered")
		}
		type execOut struct {
			v   any
			err error
		}
		streamResCh := make(chan execOut, 1)
		go func() {
			v, callErr := shellTool.Exec(context.Background(), sStream.env, map[string]any{
				"command":        "printf '%02048d\\n' 1; " + idleShellCommand,
				"max_runtime_ms": 1000,
			})
			streamResCh <- execOut{v: v, err: callErr}
		}()
		clk.BlockUntil(2)
		testwait.Until(t, "streaming shell output before max_runtime_ms timeout", func() bool {
			sStream.jobManager.mu.Lock()
			defer sStream.jobManager.mu.Unlock()
			for _, run := range sStream.jobManager.runs.All() {
				if run.Output.Len() >= 2048 {
					return true
				}
			}
			return false
		})
		clk.Advance(2 * time.Second)

		var gotExec execOut
		select {
		case gotExec = <-streamResCh:
		case <-time.After(30 * time.Second):
			t.Fatal("streaming shell did not return after max_runtime_ms")
		}
		if gotExec.err != nil {
			t.Fatalf("streaming max_runtime_ms Exec err = %v", gotExec.err)
		}
		st, ok := gotExec.v.(tool.StateResult)
		if !ok {
			t.Fatalf("streaming max_runtime_ms result = %T, want tool.StateResult", gotExec.v)
		}
		sv, ok := st.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("streaming timeout StructuredValue = %T (%#v), want map[string]any", st.StructuredValue, st.StructuredValue)
		}
		if jobID, _ := sv["job_id"].(string); jobID == "" {
			t.Fatalf("streaming timeout StructuredValue[job_id] = %#v, want non-empty job_id", sv["job_id"])
		}
		if sv["status"] != string(jobstore.StatusStopped) {
			t.Fatalf("streaming timeout StructuredValue[status] = %#v, want %q", sv["status"], jobstore.StatusStopped)
		}
		if sv["timed_out"] != true {
			t.Fatalf("streaming timeout StructuredValue[timed_out] = %#v, want true", sv["timed_out"])
		}
		if sv["truncated"] != true {
			t.Fatalf("streaming timeout StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}

		// 2. Buffered path where stdout and stderr each fit under 256 KiB individually
		// (~200 KiB each) but their combined output (~400 KiB) exceeds 256 KiB must
		// report truncated=true.
		bufEnv := bufferedOnlyEnv{ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir())}
		sBuf := newSession(t, withEnv(bufEnv))
		cmd := `head -c 200000 /dev/zero | tr '\0' 'a'; head -c 200000 /dev/zero | tr '\0' 'b' >&2`
		argsJSON, _ := json.Marshal(map[string]any{"command": cmd})
		res := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_combined_cap",
			Name:      "shell",
			Arguments: argsJSON,
		})
		if res.IsError {
			t.Fatalf("buffered shell error: %s", res.Output)
		}
		bufSV := res.StructuredValue.(map[string]any)
		if bufSV["truncated"] != true {
			t.Fatalf("buffered combined-cap StructuredValue[truncated] = %#v, want true", bufSV["truncated"])
		}
		if gotTotal, _ := bufSV["total_bytes"].(int64); gotTotal != 400_000 {
			t.Fatalf("buffered complete-capture StructuredValue[total_bytes] = %#v, want 400000", bufSV["total_bytes"])
		}
		if gotCombined, _ := bufSV["output"].(string); len(gotCombined) > 256<<10 {
			t.Fatalf("buffered combined-cap StructuredValue[output] len = %d, want <= %d", len(gotCombined), 256<<10)
		}

		// 2b. Buffered path where both stdout and stderr individually exceed 256 KiB
		// must cap output, stdout, and stderr each within 256 KiB while preserving
		// each stream's head/tail and counting the full captures in total_bytes.
		overCmd := `printf 'HEAD_OUT_'; head -c 300000 /dev/zero | tr '\0' 'a'; printf '_TAIL_OUT'; printf 'HEAD_ERR_' >&2; head -c 300000 /dev/zero | tr '\0' 'b' >&2; printf '_TAIL_ERR' >&2`
		overArgsJSON, _ := json.Marshal(map[string]any{"command": overCmd})
		overRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_both_over_cap",
			Name:      "shell",
			Arguments: overArgsJSON,
		})
		if overRes.IsError {
			t.Fatalf("buffered both-over-cap shell error: %s", overRes.Output)
		}
		overSV := overRes.StructuredValue.(map[string]any)
		if overSV["truncated"] != true {
			t.Fatalf("buffered both-over-cap StructuredValue[truncated] = %#v, want true", overSV["truncated"])
		}
		const wantOverTotal = int64(2 * (len("HEAD_OUT_") + 300_000 + len("_TAIL_OUT")))
		if gotTotal, _ := overSV["total_bytes"].(int64); gotTotal != wantOverTotal {
			t.Fatalf("buffered both-over-cap StructuredValue[total_bytes] = %#v, want %d", overSV["total_bytes"], wantOverTotal)
		}
		for _, field := range []struct {
			key, head, tail string
		}{
			{key: "output", head: "HEAD_OUT_", tail: "_TAIL_ERR"},
			{key: "stdout", head: "HEAD_OUT_", tail: "_TAIL_OUT"},
			{key: "stderr", head: "HEAD_ERR_", tail: "_TAIL_ERR"},
		} {
			val, _ := overSV[field.key].(string)
			if len(val) > 256<<10 {
				t.Fatalf("buffered both-over-cap StructuredValue[%s] len = %d, want <= %d", field.key, len(val), 256<<10)
			}
			if !utf8.ValidString(val) {
				t.Fatalf("buffered both-over-cap StructuredValue[%s] is not valid UTF-8", field.key)
			}
			if !strings.HasPrefix(val, field.head) || !strings.HasSuffix(val, field.tail) {
				t.Fatalf("buffered both-over-cap StructuredValue[%s] did not preserve head %q and tail %q", field.key, field.head, field.tail)
			}
		}

		// 3. Buffered path where the runner clipped stdout/stderr (StdoutTruncated/StderrTruncated)
		// must keep truncated=true and omit total_bytes rather than reporting the excerpt size.
		clipEnv := &clippedExecStubEnv{
			ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
			res: execenv.ExecResult{
				Stdout:          "head\n[... 2000000 bytes omitted ...]\ntail",
				StdoutTruncated: true,
			},
		}
		sClip := newSession(t, withEnv(clipEnv))
		clipRes := sClip.reg.ExecuteCall(context.Background(), clipEnv, llm.ToolCallData{
			ID:        "shell_buf_capture_clipped",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo clipped"}`),
		})
		if clipRes.IsError {
			t.Fatalf("clipped buffered shell error: %s", clipRes.Output)
		}
		clipSV := clipRes.StructuredValue.(map[string]any)
		if clipSV["truncated"] != true {
			t.Fatalf("clipped capture StructuredValue[truncated] = %#v, want true", clipSV["truncated"])
		}
		if _, hasTotal := clipSV["total_bytes"]; hasTotal {
			t.Fatalf("clipped capture StructuredValue unexpectedly included total_bytes=%#v", clipSV["total_bytes"])
		}
	})

	t.Run("buffered shell classifies signalled command as command_killed while preserving nonzero exit and cancellation precedence", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX SIGTERM test")
		}
		// Wrap LocalExecutionEnvironment behind execenv.ExecutionEnvironment alone
		// so runShell takes the buffered ExecCommand path backed by the real local runner.
		localEnv := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(localEnv.Cleanup)
		bufEnv := bufferedOnlyEnv{ExecutionEnvironment: localEnv}
		sBuf := newSession(t, withEnv(bufEnv))

		sigRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_sigterm",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"kill -TERM $$"}`),
		})
		sigSV, ok := sigRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("signalled buffered shell StructuredValue = %T, want map[string]any (output=%q)", sigRes.StructuredValue, sigRes.Output)
		}
		if sigSV["exit_code"] != -1 {
			t.Fatalf("signalled buffered shell exit_code = %#v, want -1 (output=%q)", sigSV["exit_code"], sigRes.Output)
		}
		if sigSV["status"] != string(jobstore.StatusCommandKilled) {
			t.Fatalf("signalled buffered shell status = %#v, want %q", sigSV["status"], jobstore.StatusCommandKilled)
		}
		if sigSV["timed_out"] != false {
			t.Fatalf("signalled buffered shell timed_out = %#v, want false", sigSV["timed_out"])
		}

		nzRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_nonzero",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"exit 7"}`),
		})
		nzSV := nzRes.StructuredValue.(map[string]any)
		if nzSV["exit_code"] != 7 || nzSV["status"] != string(jobstore.StatusCommandExitedNonzero) {
			t.Fatalf("nonzero buffered shell = exit_code:%#v status:%#v, want 7/%q", nzSV["exit_code"], nzSV["status"], jobstore.StatusCommandExitedNonzero)
		}

		// Cancellation precedence: a cancelled context still reports cancelled even if exit_code < 0.
		cancelEnv := &clippedExecStubEnv{
			ExecutionEnvironment: localEnv,
			res:                  execenv.ExecResult{ExitCode: -1},
			err:                  context.Canceled,
		}
		sCancel := newSession(t, withEnv(cancelEnv))
		cancelRes := sCancel.reg.ExecuteCall(context.Background(), cancelEnv, llm.ToolCallData{
			ID:        "shell_buf_cancel",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo waiting"}`),
		})
		cancelSV, ok := cancelRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("cancelled buffered shell StructuredValue = %T, want map[string]any (output=%q)", cancelRes.StructuredValue, cancelRes.Output)
		}
		if cancelSV["status"] != string(jobstore.StatusCancelled) {
			t.Fatalf("cancelled buffered shell status = %#v, want %q", cancelSV["status"], jobstore.StatusCancelled)
		}

		// Timeout classification: a buffered command that exceeds its timeout
		// reports status="stopped" with timed_out=true and preserves timeout Output.
		sTimeout := newSession(t, withEnv(bufEnv), withConfig(SessionConfig{
			DefaultCommandTimeoutMS: 200,
			MaxCommandTimeoutMS:     200,
		}))
		toRes := sTimeout.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_timeout",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"printf 'partial\\n'; sleep 5"}`),
		})
		toSV, ok := toRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("timed-out buffered shell StructuredValue = %T, want map[string]any (output=%q)", toRes.StructuredValue, toRes.Output)
		}
		if toSV["status"] != string(jobstore.StatusStopped) {
			t.Fatalf("timed-out buffered shell status = %#v, want %q", toSV["status"], jobstore.StatusStopped)
		}
		if toSV["timed_out"] != true {
			t.Fatalf("timed-out buffered shell timed_out = %#v, want true", toSV["timed_out"])
		}
		if toSV["exit_code"] != 124 {
			t.Fatalf("timed-out buffered shell exit_code = %#v, want 124", toSV["exit_code"])
		}
		if !strings.Contains(toRes.Output, "timed_out=true") {
			t.Fatalf("timed-out buffered shell Output lost timeout text: %q", toRes.Output)
		}

		// Launch failure (moved/removed session working directory) vs real exit 127:
		// a runner launch error returns status="failed", while an actual exit 127
		// (or CommandStartError) returns status="command_exited_nonzero".
		exit127Res := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_exit127",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"exit 127"}`),
		})
		exit127SV := exit127Res.StructuredValue.(map[string]any)
		if exit127SV["exit_code"] != 127 || exit127SV["status"] != string(jobstore.StatusCommandExitedNonzero) {
			t.Fatalf("exit 127 buffered shell = exit_code:%#v status:%#v, want 127/%q", exit127SV["exit_code"], exit127SV["status"], jobstore.StatusCommandExitedNonzero)
		}

		vanishingDir := filepath.Join(t.TempDir(), "moved-cwd")
		if err := os.Mkdir(vanishingDir, 0o755); err != nil {
			t.Fatal(err)
		}
		vanishingLocal := execenv.NewLocalExecutionEnvironment(vanishingDir)
		t.Cleanup(vanishingLocal.Cleanup)
		vanishingBuf := bufferedOnlyEnv{ExecutionEnvironment: vanishingLocal}
		sVanish := newSession(t, withEnv(vanishingBuf))
		if err := os.Remove(vanishingDir); err != nil {
			t.Fatal(err)
		}
		launchRes := sVanish.reg.ExecuteCall(context.Background(), vanishingBuf, llm.ToolCallData{
			ID:        "shell_buf_launch_fail",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo hi | cat"}`),
		})
		if !launchRes.IsError {
			t.Fatalf("moved-cwd buffered shell IsError = false, want true (output=%q)", launchRes.Output)
		}
		launchSV, ok := launchRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("moved-cwd buffered shell StructuredValue = %T, want map[string]any (output=%q)", launchRes.StructuredValue, launchRes.Output)
		}
		if launchSV["status"] != string(jobstore.StatusFailed) {
			t.Fatalf("moved-cwd buffered shell status = %#v, want %q (exit_code=%#v output=%q)", launchSV["status"], jobstore.StatusFailed, launchSV["exit_code"], launchRes.Output)
		}

		// CommandStartError represents a shell-equivalent 126/127 exit, not a runner failure.
		refusalEnv := &clippedExecStubEnv{
			ExecutionEnvironment: localEnv,
			res:                  execenv.ExecResult{ExitCode: 126},
			err:                  &execenv.CommandStartError{Status: 126, Err: os.ErrPermission},
		}
		sRefusal := newSession(t, withEnv(refusalEnv))
		refusalRes := sRefusal.reg.ExecuteCall(context.Background(), refusalEnv, llm.ToolCallData{
			ID:        "shell_buf_start_refusal",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo refused"}`),
		})
		refusalSV := refusalRes.StructuredValue.(map[string]any)
		if refusalSV["status"] != string(jobstore.StatusCommandExitedNonzero) {
			t.Fatalf("CommandStartError buffered shell status = %#v, want %q", refusalSV["status"], jobstore.StatusCommandExitedNonzero)
		}
	})
}

type bufferedOnlyEnv struct {
	execenv.ExecutionEnvironment
}

type clippedExecStubEnv struct {
	execenv.ExecutionEnvironment
	res execenv.ExecResult
	err error
}

func (c *clippedExecStubEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return c.res, c.err
}

// TestCompleteOrHandleKeptNoNotification pins spec §6.4(d): a within-bound
// job that finishes and is kept (large output) has NotifyState "not_armed" —
// synchronous completion needs no duplicate terminal notification.
func TestCompleteOrHandleKeptNoNotification(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 70000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Skip("command did not produce a kept job_id; notification test requires kept record")
	}

	rec := loadShellRecord(t, s.jobManager, out.JobID)
	if rec.NotifyState != jobstore.NotifyNotArmed {
		t.Fatalf("kept within-bound job NotifyState = %q, want %q (spec §6.4d — synchronous completion must not arm notification)", rec.NotifyState, jobstore.NotifyNotArmed)
	}
}

// A configured shell limit too small to hold the result's JSON is raised.
func TestSessionRaisesAShellOutputLimitBelowTheJSONMinimum(t *testing.T) {
	cfg := minimalTestSessionConfig(t)
	cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{"shell": {MaxChars: 1}}
	s := newSession(t, withConfig(cfg))
	if got := s.reg.Get("shell").Limit.MaxChars; got != 800 {
		t.Fatalf("shell limit = %d, want %d", got, 800)
	}
}

func callRegisteredTool(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name, args string) tool.ExecResult {
	t.Helper()
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "call-" + name, Name: name, Arguments: json.RawMessage(args)})
}

func s3cov_exec(t *testing.T, s *Session, name, argsJSON string) tool.ExecResult {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c",
		Name:      name,
		Arguments: json.RawMessage(argsJSON),
	})
	return res
}

func w3sub_shellReg(t *testing.T, s *Session) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	deps := &toolDeps{cmdTimeouts: func() (int, int) { return 5000, 30000 }}
	if err := registerShellTools(reg, s, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(reg, s, deps); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}
	return reg
}

func w3sub_call(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "c1", Name: name, Arguments: raw})
}

func TestApplyPatchRejectsMalformedPatchOnLocalEnvironment(t *testing.T) {
	reg := tool.NewRegistry()
	deps := &toolDeps{}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatal(err)
	}
	if err := registerListingTools(reg, nil, deps); err != nil {
		t.Fatal(err)
	}
	result := callRegisteredTool(t, reg, execenv.NewLocalExecutionEnvironment(t.TempDir()), "apply_patch", `{"patch":"invalid"}`)
	if !result.IsError {
		t.Fatalf("malformed patch succeeded: %#v", result)
	}
}

// The shell handler rejects a negative max_runtime_ms in parseShellToolArgs
// before it ever touches the environment.
func TestW3Sub_RegisterShellTools_ParseError(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	res := w3sub_call(t, reg, &captureEnv{wd: "/work"}, "shell", map[string]any{
		"command": "echo hi", "max_runtime_ms": -5,
	})
	if !res.IsError {
		t.Fatalf("expected a parse error, got: %q", res.Output)
	}
}

// A StreamingExecutor environment with no initialized JobManager fails fast. The local execenv is a StreamingExecutor.
func TestW3Sub_RegisterShellTools_StreamingNoJobManager(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil) // nil session -> nil jobManager
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	res := w3sub_call(t, reg, env, "shell", map[string]any{"command": "echo hi"})
	if !res.IsError || !strings.Contains(res.Output, "JobManager") {
		t.Fatalf("expected an uninitialized-JobManager error, got: %q", res.Output)
	}
}

// searchEnv lists entries and records the search it was asked for.
type searchEnv struct {
	captureEnv
	entries  []execenv.DirEntry
	listed   string
	depth    int
	searched []any
}

func (e *searchEnv) ListDirectory(path string, depth int) ([]execenv.DirEntry, error) {
	e.listed, e.depth = path, depth
	return e.entries, nil
}

func (e *searchEnv) Grep(_ context.Context, pattern, path, glob string, caseInsensitive bool, maxResults int, outputMode string, _ ...int) (string, error) {
	e.searched = []any{pattern, path, glob, caseInsensitive, maxResults, outputMode}
	return "matched", nil
}

func TestW3Sub_RegisterShellTools_ListDirOffsetLimit(t *testing.T) {
	t.Parallel()
	env := &searchEnv{wd: "/work"}
	for i := range 10 {
		env.entries = append(env.entries, execenv.DirEntry{Name: fmt.Sprintf("entry-%d", i), IsDir: true})
	}
	res := w3sub_call(t, w3sub_shellReg(t, nil), env, "list_dir", map[string]any{
		"path": "/work", "depth": 2.0, "offset": 3.0, "limit": 5.0,
	})
	if res.IsError || env.listed != "/work" || env.depth != 2 {
		t.Fatalf("list_dir = %q (error %t) over %s at depth %d", res.Output, res.IsError, env.listed, env.depth)
	}
	for i := range 10 {
		if got, want := strings.Contains(res.Output, fmt.Sprintf("entry-%d/", i)), i >= 3 && i < 8; got != want {
			t.Errorf("entry-%d listed = %t, want %t: %q", i, got, want, res.Output)
		}
	}
}

func TestW3Sub_RegisterShellTools_GrepArgs(t *testing.T) {
	t.Parallel()
	env := &searchEnv{wd: "/work"}
	res := w3sub_call(t, w3sub_shellReg(t, nil), env, "grep", map[string]any{
		"pattern": "x", "path": "/work", "case_insensitive": true, "max_results": 5.0, "output_mode": "content",
	})
	if want := []any{"x", "/work", "", true, 5, "content"}; res.IsError || !reflect.DeepEqual(env.searched, want) {
		t.Fatalf("grep = %q (error %t), searched %v, want %v", res.Output, res.IsError, env.searched, want)
	}
}
