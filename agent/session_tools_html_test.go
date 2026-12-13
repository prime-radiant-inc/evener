package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// TestForkInheritsFileDirectoryCollision proves that pins recorded in both
// publish orders of a.html and a.html/b.html — each publish individually
// valid against the real storage — still fork: replaying the retained
// displays must not fail when the source replaced a file with a directory or
// the other way around.
func TestForkInheritsFileDirectoryCollision(t *testing.T) {
	t.Parallel()
	for _, order := range []struct{ first, second string }{
		{"a.html", "a.html/b.html"},
		{"a.html/b.html", "a.html"},
		// Case-insensitive volumes treat these as one file, so the
		// replayed older pin must not clobber the newer draft's bytes.
		{"Chart.html", "chart.html"},
		{"chart.html", "Chart.html"},
		{"a.html", "a.html/sub/b.html"},
		{"a.html/sub/b.html", "a.html"},
	} {
		root := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		if err := env.BindAppsDir(root, "sessions/parent/apps"); err != nil {
			t.Fatal(err)
		}
		rt := displayHTMLTool(root, "parent")
		publish := func(path string) (llm.ContentPart, htmlapps.Display) {
			src := filepath.Join(env.AppsDir(), path)
			if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte(path), 0600); err != nil {
				t.Fatal(err)
			}
			v, err := rt.Exec(context.WithValue(t.Context(), ctxToolCallID, "call_"+path), env, map[string]any{"path": path})
			if err != nil {
				t.Fatal(err)
			}
			res := v.(tool.StateResult)
			if res.IsError {
				t.Fatalf("publish %s: %s", path, res.Output)
			}
			if err := os.RemoveAll(filepath.Join(env.AppsDir(), "a.html")); err != nil {
				t.Fatal(err)
			}
			var d htmlapps.Display
			if err := json.Unmarshal([]byte(res.Output), &d); err != nil {
				t.Fatal(err)
			}
			return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call_" + path, ToolState: json.RawMessage(res.Output)}}, d
		}
		first, d1 := publish(order.first)
		second, d2 := publish(order.second)
		entry := transcript.Entry{Turn: schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{first, second}})}
		if err := schema.SaveSessionMeta(root, schema.SessionMeta{ID: "parent", ProfileID: "openai", Model: "gpt-5.2", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		w, err := transcript.NewWriter(schema.SessionTranscriptPath(root, "parent"), transcript.Header{SessionID: "parent"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("fork me")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		child, err := ForkSession(root, "parent", 2, "forked task", "")
		if err != nil {
			t.Fatalf("fork with pins %s then %s: %v", order.first, order.second, err)
		}
		for _, d := range []htmlapps.Display{d1, d2} {
			if _, b, err := htmlapps.ReadRecorded(t.Context(), root, child, d.DisplayID); err != nil || string(b) != d.Path {
				t.Errorf("child pin %s: read %q, err %v", d.DisplayID, b, err)
			}
		}
		apps := filepath.Join(schema.SessionWorkDir(root, child), "apps")
		seeded, err := os.ReadFile(filepath.Join(apps, order.second))
		if err != nil || string(seeded) != order.second {
			t.Errorf("child editable %s = %q, err %v; want the latest draft's bytes", order.second, seeded, err)
		}
	}
}
