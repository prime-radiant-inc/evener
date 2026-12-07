package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

func encodeMinimalPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestDispatchedResult_StructuredResultPreservesTextAndValue(t *testing.T) {
	t.Parallel()

	t.Run("success preserves exact output, structured value, and private evidence", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		wantVal := map[string]any{
			"items":     []string{"alpha", "beta"},
			"truncated": false,
		}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "structured_probe",
				Description: "Returns a structured result",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReadOnly:      true,
			CodeForbidden: true,
			ReplayPolicy:  ReplaySafe,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output:          "alpha\nbeta",
					Value:           wantVal,
					PrivateEvidence: true,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		// Verify RegisteredTool metadata survives Get and Clone.
		gotTool := reg.Get("structured_probe")
		if gotTool == nil || !gotTool.CodeForbidden || gotTool.ReplayPolicy != ReplaySafe {
			t.Fatalf("Get metadata = %+v, want CodeForbidden=true ReplayPolicy=%q", gotTool, ReplaySafe)
		}
		clonedTool := reg.Clone().Get("structured_probe")
		if clonedTool == nil || !clonedTool.CodeForbidden || clonedTool.ReplayPolicy != ReplaySafe {
			t.Fatalf("Clone metadata = %+v, want CodeForbidden=true ReplayPolicy=%q", clonedTool, ReplaySafe)
		}

		res := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_ok",
			Name:      "structured_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %v (%q)", res.Err, res.Output)
		}
		if res.Output != "alpha\nbeta" {
			t.Fatalf("Output = %q, want %q", res.Output, "alpha\nbeta")
		}
		if !reflect.DeepEqual(res.StructuredValue, wantVal) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, wantVal)
		}
		if !res.PrivateEvidence {
			t.Fatal("PrivateEvidence = false, want true")
		}
		if res.BreakerHint != "" {
			t.Fatalf("BreakerHint = %q, want empty on first call", res.BreakerHint)
		}

		// Side-channel fields must carry json:"-" so JSON serialization omits them.
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal(ExecResult): %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		for _, omitted := range []string{"StructuredValue", "ImageSourcePath", "PrivateEvidence", "BreakerHint"} {
			if _, exists := wire[omitted]; exists {
				t.Errorf("JSON output unexpectedly included %q: %s", omitted, raw)
			}
		}
	})

	t.Run("error with err!=nil preserves both Err and StructuredValue", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		sentinelErr := errors.New("tool_level_err")
		wantVal := map[string]any{"code": 429, "retry": true}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "mcp_err_probe",
				Description: "Returns StructuredResult alongside an error",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReplayPolicy: ReplayNever,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output:          "[MCP Error] rate limited",
					Value:           wantVal,
					IsError:         true,
					PrivateEvidence: true,
				}, sentinelErr
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		res := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_err",
			Name:      "mcp_err_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if !res.IsError {
			t.Fatal("IsError = false, want true")
		}
		if !errors.Is(res.Err, sentinelErr) {
			t.Fatalf("Err = %v, want %v", res.Err, sentinelErr)
		}
		if res.Output != "[MCP Error] rate limited" {
			t.Fatalf("Output = %q, want %q", res.Output, "[MCP Error] rate limited")
		}
		if !reflect.DeepEqual(res.StructuredValue, wantVal) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, wantVal)
		}
		if !res.PrivateEvidence {
			t.Fatal("PrivateEvidence = false, want true")
		}
	})

	t.Run("StructuredResult with IsError=true and nil err marks ExecResult error and keeps value", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		wantVal := map[string]any{"failed": true}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "soft_err_probe",
				Description: "Returns StructuredResult with IsError=true and nil error",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReplayPolicy: ReplayIdempotent,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output:  "soft failure",
					Value:   wantVal,
					IsError: true,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		res := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_soft_err",
			Name:      "soft_err_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if !res.IsError {
			t.Fatal("IsError = false, want true")
		}
		if res.Err != nil {
			t.Fatalf("Err = %v, want nil", res.Err)
		}
		if res.Output != "soft failure" {
			t.Fatalf("Output = %q, want %q", res.Output, "soft failure")
		}
		if !reflect.DeepEqual(res.StructuredValue, wantVal) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, wantVal)
		}
	})

	t.Run("ImageResult propagates ImageSourcePath and TextResult propagates StructuredValue", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		pngBytes := encodeMinimalPNG(t)
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "img_probe",
				Description: "Returns ImageResult with SourcePath",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return ImageResult{
					Text:       "[image: png]",
					Data:       pngBytes,
					MediaType:  "image/png",
					SourcePath: "assets/logo.png",
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register img_probe: %v", err)
		}

		imgRes := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_img",
			Name:      "img_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if imgRes.IsError {
			t.Fatalf("unexpected img error: %s", imgRes.Output)
		}
		if imgRes.ImageSourcePath != "assets/logo.png" {
			t.Fatalf("ImageSourcePath = %q, want %q", imgRes.ImageSourcePath, "assets/logo.png")
		}

		wantTextVal := map[string]any{"path": "a.txt", "offset": 1, "truncated": false}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "text_probe",
				Description: "Returns TextResult with StructuredValue",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return TextResult{
					Output:          "1\thello",
					FullOutput:      "1\thello",
					ReadStartLine:   1,
					ReadEndLine:     1,
					StructuredValue: wantTextVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register text_probe: %v", err)
		}

		textRes := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_txt",
			Name:      "text_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if textRes.Output != "1\thello" || textRes.ReadStartLine != 1 || textRes.ReadEndLine != 1 {
			t.Fatalf("TextResult output/meta = %+v", textRes)
		}
		if !reflect.DeepEqual(textRes.StructuredValue, wantTextVal) {
			t.Fatalf("TextResult StructuredValue = %#v, want %#v", textRes.StructuredValue, wantTextVal)
		}

		wantStateVal := map[string]any{"stdout": "full output", "exit_code": 0}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "state_probe",
				Description: "Returns StateResult with StructuredValue",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StateResult{
					Output:          "compact digest",
					State:           map[string]any{"job_id": "job_1"},
					StructuredValue: wantStateVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register state_probe: %v", err)
		}

		stateRes := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_state",
			Name:      "state_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if stateRes.IsError {
			t.Fatalf("state_probe error: %s", stateRes.Output)
		}
		if stateRes.Output != "compact digest" {
			t.Fatalf("StateResult Output = %q, want %q", stateRes.Output, "compact digest")
		}
		if !reflect.DeepEqual(stateRes.StructuredValue, wantStateVal) {
			t.Fatalf("StateResult StructuredValue = %#v, want %#v", stateRes.StructuredValue, wantStateVal)
		}
		// Ensure StructuredValue stays json:"-" on StateResult.
		rawState, _ := json.Marshal(StateResult{Output: "ok", StructuredValue: wantStateVal})
		if strings.Contains(string(rawState), "StructuredValue") || strings.Contains(string(rawState), "full output") {
			t.Fatalf("StateResult JSON leaked StructuredValue: %s", string(rawState))
		}
	})

	t.Run("repetition breaker sets BreakerHint alongside appended Output nudge", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		wantVal := map[string]any{"count": 1}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "repeat_probe",
				Description: "Always returns the same structured result",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReadOnly: true,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output: "same-body",
					Value:  wantVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		call := llm.ToolCallData{ID: "c1", Name: "repeat_probe", Arguments: json.RawMessage(`{}`)}
		r1 := reg.ExecuteCall(t.Context(), nil, call)
		if r1.BreakerHint != "" {
			t.Fatalf("call 1 BreakerHint = %q, want empty", r1.BreakerHint)
		}
		if r1.Output != "same-body" {
			t.Fatalf("call 1 Output = %q, want %q", r1.Output, "same-body")
		}

		call.ID = "c2"
		r2 := reg.ExecuteCall(t.Context(), nil, call)
		if r2.BreakerHint == "" {
			t.Fatalf("call 2 BreakerHint = empty, want non-empty repetition nudge")
		}
		if !IsBreakerNudge(r2.BreakerHint) {
			t.Fatalf("call 2 BreakerHint %q does not satisfy IsBreakerNudge", r2.BreakerHint)
		}
		if !strings.HasSuffix(r2.Output, "\n\n"+r2.BreakerHint) {
			t.Fatalf("call 2 Output %q does not end with BreakerHint %q", r2.Output, r2.BreakerHint)
		}
		if !reflect.DeepEqual(r2.StructuredValue, wantVal) {
			t.Fatalf("call 2 StructuredValue = %#v, want %#v", r2.StructuredValue, wantVal)
		}
	})
}
