package tool

import (
	"context"
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

func TestWithoutIntentParameterRemovesFromRequired(t *testing.T) {
	cases := []struct {
		name         string
		def          llm.ToolDefinition
		wantType     string
		wantRequired []string
	}{
		{
			name: "[]any required branch",
			def: llm.ToolDefinition{
				Name: "t",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"intent": map[string]any{"type": "string"},
						"foo":    map[string]any{"type": "string"},
					},
					"required": []any{"intent", "foo"},
				},
			},
			wantType:     "[]any",
			wantRequired: []string{"foo"},
		},
		{
			name: "[]string required branch",
			def: llm.ToolDefinition{
				Name: "t",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"intent": map[string]any{"type": "string"}},
					"required":   []string{"intent", "bar"},
				},
			},
			wantType:     "[]string",
			wantRequired: []string{"bar"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := WithoutIntentParameter(tc.def)
			props, _ := got.Parameters["properties"].(map[string]any)
			if _, ok := props["intent"]; ok {
				t.Fatal("intent should be removed from properties")
			}
			switch tc.wantType {
			case "[]any":
				req, ok := got.Parameters["required"].([]any)
				if !ok {
					t.Fatalf("required should stay []any, got %T", got.Parameters["required"])
				}
				if len(req) != 1 || req[0] != tc.wantRequired[0] {
					t.Fatalf("required = %v, want %v", req, tc.wantRequired)
				}
			case "[]string":
				req, ok := got.Parameters["required"].([]string)
				if !ok {
					t.Fatalf("required should stay []string, got %T", got.Parameters["required"])
				}
				if !reflect.DeepEqual(req, tc.wantRequired) {
					t.Fatalf("required = %v, want %v", req, tc.wantRequired)
				}
			}
		})
	}
}

func TestParseImageResultFormats(t *testing.T) {
	body := base64.StdEncoding.EncodeToString([]byte("PNGDATA"))
	cases := []struct {
		name    string
		path    string
		input   string
		wantNil bool
		wantMT  string
	}{
		{name: "valid png", path: "x.png", input: "[image: a chart]\n" + body, wantNil: false, wantMT: "image/png"},
		{name: "unknown extension falls back to png", path: "x.unknownext", input: "[image: a chart]\n" + body, wantNil: false, wantMT: "image/png"},
		{name: "not an image", path: "x.png", input: "plain text output", wantNil: true},
		{name: "no newline", path: "x.png", input: "[image: no newline here", wantNil: true},
		{name: "bad base64", path: "x.png", input: "[image: bad]\n!!!not base64!!!", wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseImageResult(tc.path, tc.input)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil ImageResult")
			}
			if string(got.Data) != "PNGDATA" {
				t.Fatalf("Data = %q, want PNGDATA", string(got.Data))
			}
			if got.MediaType != tc.wantMT {
				t.Fatalf("MediaType = %q, want %q", got.MediaType, tc.wantMT)
			}
			if got.Text != "[image: a chart]" {
				t.Fatalf("Text = %q", got.Text)
			}
		})
	}
}

func TestParseDocumentResultFormats(t *testing.T) {
	body := base64.StdEncoding.EncodeToString([]byte("PDFDATA"))
	cases := []struct {
		name    string
		path    string
		input   string
		wantNil bool
		wantMT  string
	}{
		{name: "valid pdf", path: "x.pdf", input: "[document: a report]\n" + body, wantNil: false, wantMT: "application/pdf"},
		{name: "unknown extension falls back to pdf", path: "x.noext", input: "[document: a report]\n" + body, wantNil: false, wantMT: "application/pdf"},
		{name: "not a document", path: "x.pdf", input: "plain text", wantNil: true},
		{name: "no newline", path: "x.pdf", input: "[document: no newline", wantNil: true},
		{name: "bad base64", path: "x.pdf", input: "[document: bad]\n!!!not base64!!!", wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseDocumentResult(tc.path, tc.input)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil ImageResult")
			}
			if string(got.Data) != "PDFDATA" {
				t.Fatalf("Data = %q, want PDFDATA", string(got.Data))
			}
			if got.MediaType != tc.wantMT {
				t.Fatalf("MediaType = %q, want %q", got.MediaType, tc.wantMT)
			}
		})
	}
}

func TestRegisterRejectsInvalidNameAndMissingExecutor(t *testing.T) {
	r := NewRegistry()

	err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: ""},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "tool name") {
		t.Fatalf("expected tool-name error, got %v", err)
	}

	err = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "bad name"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("expected invalid-name error, got %v", err)
	}

	err = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "no_exec", Description: "x"},
	})
	if err == nil || !strings.Contains(err.Error(), "missing executor") {
		t.Fatalf("expected missing-executor error, got %v", err)
	}
}

func TestRegisterBridgesExecuteAndAppliesDefaultLimit(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "apply_patch", Description: "x"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "bridged", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	got := r.Get("apply_patch")
	if got == nil {
		t.Fatal("tool not registered")
	}
	want := defaultToolLimit("apply_patch")
	if got.Limit != want {
		t.Fatalf("Limit = %+v, want %+v", got.Limit, want)
	}
	if got.Execute == nil {
		t.Fatal("Execute should be bridged from Exec")
	}
	out, err := got.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("bridged Execute: %v", err)
	}
	if out != "bridged" {
		t.Fatalf("bridged Execute output = %v, want bridged", out)
	}
}

func TestCompileSchemaNilParametersReturnsNonNilSchema(t *testing.T) {
	s, err := compileSchema(nil)
	if err != nil {
		t.Fatalf("compileSchema(nil): %v", err)
	}
	if s == nil {
		t.Fatal("compileSchema(nil) returned nil schema")
	}
}

func TestCompileSchemaNonObjectRootErrorNamesRootType(t *testing.T) {
	_, err := compileSchema(map[string]any{"type": "string"})
	if err == nil {
		t.Fatal("compileSchema accepted a non-object root type")
	}
	if !strings.Contains(err.Error(), "root type must be") {
		t.Fatalf("compileSchema error = %q, want it to name the root type requirement", err.Error())
	}
}
