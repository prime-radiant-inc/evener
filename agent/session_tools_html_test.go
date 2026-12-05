package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestPublishHTMLToolAndForkPin(t *testing.T) {
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	if err := env.BindAppsDir(root, "sessions/parent/apps"); err != nil {
		t.Fatal(err)
	}
	parent := "parent"
	child := "fork"
	rt := displayHTMLTool(root, parent)
	path := "a/b.html"
	src := filepath.Join(env.AppsDir(), path)
	if err := os.Mkdir(filepath.Dir(src), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(call, path string) tool.StateResult {
		t.Helper()
		v, err := rt.Exec(context.WithValue(t.Context(), ctxToolCallID, call), env, map[string]any{"path": path})
		if err != nil {
			t.Fatal(err)
		}
		return v.(tool.StateResult)
	}
	write := func(s string) {
		if err := os.WriteFile(src, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("blue")
	result := run("call1", path)
	if result.IsError {
		t.Fatal(result)
	}
	d := result.State.(htmlapps.Display)
	var model htmlapps.Display
	if err := json.Unmarshal([]byte(result.Output), &model); err != nil || model != d {
		t.Fatal(model, err)
	}
	write("pink")
	pink := run("call2", path).State.(htmlapps.Display)
	if pink.BlobOID == d.BlobOID {
		t.Fatal("edit not captured")
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "other"), src); err != nil {
		t.Fatal(err)
	}
	fail := run("call3", path)
	if !fail.IsError || fail.State != nil {
		t.Fatal(fail)
	}
	entry := transcript.Entry{Turn: schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call1", ToolState: json.RawMessage(result.Output)}}}})}
	w, err := transcript.NewWriter(schema.SessionTranscriptPath(root, parent), transcript.Header{SessionID: parent})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		session, ref string
		timeout      int
		want         string
	}{
		{parent, d.SnapshotRef, 15000, "no_compatible_browser"},
		{child, d.SnapshotRef, 15000, "snapshot_unavailable"},
		{parent, d.SnapshotRef, 60001, "invalid_input"},
	} {
		out, err := debugHTMLTool(root, tc.session).Exec(t.Context(), nil, map[string]any{"snapshot_ref": tc.ref, "javascript": "return 1", "timeout_ms": tc.timeout})
		if err != nil {
			t.Fatal(err)
		}
		state := out.(tool.StateResult)
		var failure struct{ Reason string }
		if !state.IsError || json.Unmarshal([]byte(state.Output), &failure) != nil || failure.Reason != tc.want {
			t.Fatalf("debug result: %+v", state)
		}
	}
	if err := inheritHTMLDisplays(root, parent, child, []transcript.Entry{entry}); err != nil {
		t.Fatal(err)
	}
	apps := filepath.Join(schema.SessionWorkDir(root, child), "apps")
	fi, err := os.Stat(apps)
	if err != nil || fi.Mode().Perm() != 0700 {
		t.Fatal(fi, err)
	}
	file, err := os.ReadFile(filepath.Join(apps, path))
	if err != nil || string(file) != "blue" {
		t.Fatal(string(file), err)
	}
	if err = htmlapps.ReleaseSession(t.Context(), root, parent); err != nil {
		t.Fatal(err)
	}
	if _, _, err = htmlapps.Read(t.Context(), root, parent, d.DisplayID); !errors.Is(err, htmlapps.ErrStorage) {
		t.Fatal(err)
	}
	if _, _, err = htmlapps.Read(t.Context(), root, child, pink.DisplayID); err == nil {
		t.Fatal("fork retained display beyond cut")
	}
	if _, b, err := htmlapps.Read(t.Context(), root, child, d.DisplayID); err != nil || string(b) != "blue" {
		t.Fatal(string(b), err)
	}
}
