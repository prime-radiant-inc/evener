package displaytool

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestPublishHTMLToolAndForkPin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	if err := env.BindAppsDir(root, "sessions/parent/apps"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.CloseAppsDir)
	parent := "parent"
	child := "fork"
	type callIDKey struct{}
	rt := Tool(root, parent, func(ctx context.Context) string { return ctx.Value(callIDKey{}).(string) })
	path := "a/b.html"
	src := filepath.Join(env.AppsDir(), path)
	if err := os.Mkdir(filepath.Dir(src), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(call, path string) tool.StateResult {
		t.Helper()
		v, err := rt.Exec(context.WithValue(t.Context(), callIDKey{}, call), env, map[string]any{"path": path})
		if err != nil {
			t.Fatal(err)
		}
		return v.(tool.StateResult)
	}
	write := func(s string) {
		t.Helper()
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
	if replay := run("call1", path); replay.State != d || replay.Output != result.Output || replay.IsError {
		t.Fatalf("replayed display = %+v, want %+v", replay, result)
	}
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
	transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: parent}, entry.Turn)
	if err := branch.InheritHTMLDisplays(root, parent, child, []transcript.Entry{entry}, true); err != nil {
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

func TestDisplayFailureReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{htmlapps.ErrInvalid, "invalid_input"},
		{htmlapps.ErrOwner, "unavailable_owner"},
		{&sandbox.DeniedError{}, "denied_access"},
		{&fs.PathError{Err: fs.ErrPermission}, "denied_access"},
		{&fs.PathError{Err: fs.ErrNotExist}, "source_disappeared"},
		{htmlapps.ErrChanged, "source_changed"},
		{htmlapps.ErrOversized, "oversized_content"},
		{htmlapps.ErrStorage, "storage_failure"},
	} {
		result := displayFailure(tc.err)
		var failure struct{ Reason, Hint string }
		if err := json.Unmarshal([]byte(result.Output), &failure); err != nil {
			t.Fatal(err)
		}
		if !result.IsError || result.State != nil || failure.Reason != tc.reason || failure.Hint == "" {
			t.Errorf("display failure for %v = %+v, want %q and no state", tc.err, result, tc.reason)
		}
	}
}
