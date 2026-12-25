package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// scriptedFileEnv answers the file tools' environment calls with fixed values
// so each handler's own result handling is observable.
type scriptedFileEnv struct {
	*agenttest.DenyEnv
	readOutput string
	readErr    error
	writeErr   error
	editErr    error
}

func (e *scriptedFileEnv) ReadFile(string, *int, *int) (string, error) {
	return e.readOutput, e.readErr
}
func (e *scriptedFileEnv) WriteFile(path, content string) (string, error) {
	return "wrote:" + path + ":" + content, e.writeErr
}
func (e *scriptedFileEnv) EditFile(path, oldText, newText string, all bool) (string, error) {
	return fmt.Sprintf("edited:%s:%s:%s:%t", path, oldText, newText, all), e.editErr
}

type fileToolHarness struct {
	t       *testing.T
	reg     *tool.Registry
	tracked []string
	warning string
	root    string
}

func newFileToolHarness(t *testing.T) *fileToolHarness {
	t.Helper()
	h := &fileToolHarness{t: t, warning: "warning: unread\n", root: t.TempDir()}
	deps := &toolDeps{readGuard: readGuard{
		trackRead:              func(path string) { h.tracked = append(h.tracked, path) },
		readBeforeWriteWarning: func(string) string { return h.warning },
	}}
	h.reg = tool.NewRegistry()
	if err := registerFileTools(h.reg, deps); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *fileToolHarness) call(env *scriptedFileEnv, name string, args map[string]any) tool.ExecResult {
	h.t.Helper()
	env.DenyEnv = &agenttest.DenyEnv{WorkDir: h.root}
	raw, err := json.Marshal(args)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "id-" + name, Name: name, Arguments: raw})
}

func TestReadFileTracksTheReadPathForEveryPayloadKind(t *testing.T) {
	for _, tc := range []struct{ path, output string }{
		{"pic.png", "[image: pic.png]\n" + base64.StdEncoding.EncodeToString(validPNGFixture(t))},
		{"doc.pdf", "[document: doc.pdf]\n" + base64.StdEncoding.EncodeToString(validPDFFixture(t))},
		{"plain.txt", "plain"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			h := newFileToolHarness(t)
			res := h.call(&scriptedFileEnv{readOutput: tc.output}, "read_file", map[string]any{"file_path": tc.path, "offset": 1.0, "limit": 2.0})
			if res.IsError || len(h.tracked) != 1 || h.tracked[0] != tc.path {
				t.Fatalf("read = %#v, tracked %q", res, h.tracked)
			}
		})
	}
}

func TestReadFileRejectsMalformedMediaPayloads(t *testing.T) {
	notRaster := base64.StdEncoding.EncodeToString([]byte("png"))
	for _, tc := range []struct{ name, output string }{
		{"raster", "[image: bad.png]\n" + notRaster},
		{"pdf", "[document: bad.pdf]\n" + notRaster},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFileToolHarness(t)
			res := h.call(&scriptedFileEnv{readOutput: tc.output}, "read_file", map[string]any{"file_path": "bad"})
			if !res.IsError || len(res.ImageData) != 0 {
				t.Fatalf("malformed %s result = %#v", tc.name, res)
			}
		})
	}
}

// A PDF is not something llm.RasterMediaType can decode, so the registry
// exempts application/pdf from raster decoding and nothing past the
// environment looks at the bytes again.
func TestReadFilePassesDocumentBytesThroughUndecoded(t *testing.T) {
	h := newFileToolHarness(t)
	doc := validPDFFixture(t)
	res := h.call(&scriptedFileEnv{readOutput: "[document: d.pdf]\n" + base64.StdEncoding.EncodeToString(doc)}, "read_file", map[string]any{"file_path": "d.pdf"})
	if res.IsError || res.ImageMediaType != "application/pdf" || !bytes.Equal(res.ImageData, doc) {
		t.Fatalf("document read = %#v", res)
	}
}

func TestFileToolsReportEnvironmentErrors(t *testing.T) {
	edit := map[string]any{"file_path": "x", "edits": []any{map[string]any{"old_string": "a", "new_string": "b"}}}
	for _, tc := range []struct {
		name string
		env  *scriptedFileEnv
		args map[string]any
	}{
		{"read_file", &scriptedFileEnv{readErr: errors.New("read failure")}, map[string]any{"file_path": "bad"}},
		{"write_file", &scriptedFileEnv{writeErr: errors.New("write failure")}, map[string]any{"file_path": "x", "content": "y"}},
		{"edit_file", &scriptedFileEnv{editErr: errors.New("edit failure")}, edit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFileToolHarness(t)
			if res := h.call(tc.env, tc.name, tc.args); !res.IsError {
				t.Fatalf("%s with an environment error = %#v", tc.name, res)
			}
			if len(h.tracked) != 0 {
				t.Fatalf("a failed %s was tracked as read: %q", tc.name, h.tracked)
			}
		})
	}
}

func TestWriteAndEditPrefixTheReadBeforeWriteWarning(t *testing.T) {
	h := newFileToolHarness(t)
	write := h.call(&scriptedFileEnv{}, "write_file", map[string]any{"file_path": "x", "content": "y"})
	if write.IsError || write.Output != h.warning+"wrote:x:y" {
		t.Fatalf("write result = %#v", write)
	}
	edit := h.call(&scriptedFileEnv{}, "edit_file", map[string]any{"file_path": "x", "edits": []any{map[string]any{"old_string": "a", "new_string": "b", "replace_all": true}}})
	if edit.IsError || edit.Output != h.warning+"edited:x:a:b:true" {
		t.Fatalf("edit result = %#v", edit)
	}
}

// The registry's schema check also refuses this shape, so the executor is
// driven directly to pin its own refusal.
func TestEditFileRejectsNonBooleanReplaceAll(t *testing.T) {
	env := &scriptedFileEnv{}
	args := map[string]any{"file_path": "x", "edits": []any{map[string]any{"old_string": "a", "new_string": "b", "replace_all": "yes"}}}
	if _, err := execFileEdit(context.Background(), env, args, readGuard{}); err == nil {
		t.Fatal("edit with a non-boolean replace_all was accepted")
	}
}

var _ execenv.ExecutionEnvironment = (*scriptedFileEnv)(nil)
