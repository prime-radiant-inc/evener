package filetool

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// w3sub_readFileEnv is a minimal execenv whose ReadFile returns a caller-supplied
// payload, so the read_file handler's image/document side-channel branches can be
// driven without a real filesystem-backed environment.
type w3sub_readFileEnv struct {
	output string
}

func (e *w3sub_readFileEnv) Initialize() error        { return nil }
func (e *w3sub_readFileEnv) Cleanup()                 {}
func (e *w3sub_readFileEnv) WorkingDirectory() string { return "/work" }
func (e *w3sub_readFileEnv) Platform() string         { return "linux" }
func (e *w3sub_readFileEnv) OSVersion() string        { return "test" }
func (e *w3sub_readFileEnv) ReadFile(string, *int, *int) (string, error) {
	return e.output, nil
}
func (e *w3sub_readFileEnv) WriteFile(string, string) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) EditFile(string, string, string, bool) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) FileExists(string) bool { return false }
func (e *w3sub_readFileEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, errors.New("not implemented")
}
func (e *w3sub_readFileEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) ListDirectory(string, int) ([]execenv.DirEntry, error) {
	return nil, errors.New("not implemented")
}
func (e *w3sub_readFileEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return execenv.ExecResult{}, errors.New("not implemented")
}

func readFileResult(t *testing.T, env execenv.ExecutionEnvironment, path string) tool.ExecResult {
	t.Helper()
	reg := tool.NewRegistry()
	if err := RegisterCore(reg, (*tool.Registry).Register, Core{Tracker: Tracker{TrackRead: func(string) {}}}); err != nil {
		t.Fatalf("RegisterCore: %v", err)
	}
	args, _ := json.Marshal(map[string]any{"file_path": path, "vision_prompt": "inspect"})
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: args})
}

// read_file routes an [image: ...] ReadFile payload through the vision
// side-channel (filetool.go image arm).
func TestW3Sub_RegisterFileTools_ImageResult(t *testing.T) {
	t.Parallel()
	payload := "[image: pic.png]\n" + base64.StdEncoding.EncodeToString(agenttest.PNG(t))
	res := readFileResult(t, &w3sub_readFileEnv{output: payload}, "pic.png")
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Output)
	}
	if len(res.ImageData) == 0 || res.ImageMediaType != "image/png" {
		t.Fatalf("expected an image side-channel result, got: %+v", res)
	}
	if res.ImagePrompt != "inspect" {
		t.Fatalf("vision prompt not carried through: %q", res.ImagePrompt)
	}
}

// read_file routes a [document: ...] ReadFile payload (PDFs) through the same
// side-channel (filetool.go document arm).
func TestW3Sub_RegisterFileTools_DocumentResult(t *testing.T) {
	t.Parallel()
	// read_file validates document payloads as PDFs before dispatch, so the
	// fixture must be a real one-page PDF rather than arbitrary bytes.
	payload := "[document: doc.pdf]\n" + base64.StdEncoding.EncodeToString(agenttest.PDF(t))
	res := readFileResult(t, &w3sub_readFileEnv{output: payload}, "doc.pdf")
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Output)
	}
	if len(res.ImageData) == 0 || res.ImageMediaType != "application/pdf" {
		t.Fatalf("expected a document side-channel result, got: %+v", res)
	}
	if res.ImagePrompt != "inspect" {
		t.Fatalf("vision prompt not carried through: %q", res.ImagePrompt)
	}
}
