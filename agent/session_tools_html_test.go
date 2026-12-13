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
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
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
	if err := inheritHTMLDisplays(root, parent, child, []transcript.Entry{entry}, true); err != nil {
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

// A fork_context delegate pins the displays its inherited transcript records
// while gaining no authoring surface: the delegate's recorded reads and an
// aside from the delegate replay the display, and the delegate's own pin
// keeps it readable after the parent releases its pin. Drafts stay exclusive
// to eligible roots, so the delegate holds the pin but never a draft file.
func TestDelegateForkContextInheritsDisplayPins(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	if err := env.BindAppsDir(root.stateDir, "sessions/"+root.id+"/apps"); err != nil {
		t.Fatal(err)
	}
	path := "a/b.html"
	src := filepath.Join(env.AppsDir(), path)
	if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("blue"), 0600); err != nil {
		t.Fatal(err)
	}
	published, err := displayHTMLTool(root.stateDir, root.id).Exec(context.WithValue(t.Context(), ctxToolCallID, "call1"), env, map[string]any{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	result := published.(tool.StateResult)
	if result.IsError {
		t.Fatal(result)
	}
	display := result.State.(htmlapps.Display)
	root.appendTurn(schema.TurnAssistant, forkContextToolCall("call1", "display_html"))
	root.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call1", ToolState: json.RawMessage(result.Output)}}}})
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("child-result-sentinel") }))
	delegate := root.createDelegate(context.Background(), delegateArgs{Task: "child-unit-sentinel", ForkContext: true, DelegationAllowance: new(0)})
	if delegate.Err != nil {
		t.Fatal(delegate.Err)
	}
	sub := root.getSub(delegate.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // TRIPWIRE: scripted completion; synchronization is the closed run channel.
		t.Fatal("child did not complete")
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, delegate.ChildSessionID, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("delegate recorded read = %q, %v; want the pinned display's bytes", b, err)
	}
	aside, err := AsideSession(root.stateDir, delegate.ChildSessionID)
	if err != nil {
		t.Fatalf("aside from delegate: %v", err)
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, aside, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("aside recorded read = %q, %v; want the replayed display's bytes", b, err)
	}
	if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(root.stateDir, delegate.ChildSessionID), "apps", path)); !os.IsNotExist(err) {
		t.Fatalf("delegate holds an editable draft: %v", err)
	}
	if sub.sess.reg.Get("display_html") != nil {
		t.Fatal("delegate gained the display_html authoring tool")
	}
	if err := htmlapps.ReleaseSession(t.Context(), root.stateDir, root.id); err != nil {
		t.Fatal(err)
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, delegate.ChildSessionID, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("delegate recorded read after parent release = %q, %v", b, err)
	}
	if _, err := AsideSession(root.stateDir, delegate.ChildSessionID); err != nil {
		t.Fatalf("aside from delegate after parent release: %v", err)
	}
}

func TestForkKeepsHealthyHTMLDisplay(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}, MaxSubagentDepth: 1, ForceRealIO: true}
	parent := newSession(t, withDir(workspace), withConfig(cfg), withSteps(
		fixedStep(agenttest.ToolCallResponse(
			mkToolCall("good", "display_html", map[string]any{"path": "good.html", "intent": "Preview"}),
			mkToolCall("empty", "display_html", map[string]any{"path": "empty.html", "intent": "Preview"}),
			mkToolCall("older", "display_html", map[string]any{"path": "bad.html", "intent": "Preview"}),
		)), replyStep("first"),
		fixedStep(agenttest.ToolCallResponse(mkToolCall("bad", "display_html", map[string]any{"path": "bad.html", "intent": "Preview"}))),
		replyStep("parent"), replyStep("intact child"), replyStep("missing source child"),
	))
	apps := filepath.Join(schema.SessionWorkDir(state, parent.id), "apps")
	writeTestFile(t, filepath.Join(apps, "good.html"), "<p>1</p>")
	writeTestFile(t, filepath.Join(apps, "empty.html"), "")
	writeTestFile(t, filepath.Join(apps, "bad.html"), "<p>0</p>")
	if _, err := parent.ProcessInput(tripwireCtx(t), "first", nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(apps, "bad.html"), "<p>2</p>")
	if _, err := parent.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, parent)
	var good, empty, older, bad htmlapps.Display
	for call, d := range map[string]*htmlapps.Display{"good": &good, "empty": &empty, "older": &older, "bad": &bad} {
		r, ok := findToolResultInEntries(entries, call)
		if err := json.Unmarshal(r.ToolState, d); !ok || r.IsError || err != nil {
			t.Fatalf("display %s: %+v, %v", call, r, err)
		}
	}
	checkSnapshot := func(t *testing.T, session string, d htmlapps.Display, want string) {
		t.Helper()
		if got, b, err := htmlapps.ReadRecorded(t.Context(), state, session, d.DisplayID); err != nil || got != d || string(b) != want {
			t.Fatalf("%s snapshot %s = %+v, %q, %v", session, d.Path, got, b, err)
		}
	}
	checkChildren := func(t *testing.T, missing bool) []string {
		var children []string
		checkPins := func(t *testing.T, child string) {
			children = append(children, child)
			checkSnapshot(t, child, good, "<p>1</p>")
			checkSnapshot(t, child, empty, "")
			checkSnapshot(t, child, older, "<p>0</p>")
			if !missing {
				checkSnapshot(t, child, bad, "<p>2</p>")
			} else if _, b, err := htmlapps.ReadRecorded(t.Context(), state, child, bad.DisplayID); !errors.Is(err, htmlapps.ErrStorage) || b != nil {
				t.Fatalf("unavailable snapshot = %q, %v", b, err)
			}
		}
		t.Run("Aside", func(t *testing.T) {
			child, err := AsideSession(state, parent.id)
			if err != nil {
				t.Fatal(err)
			}
			checkPins(t, child)
			apps := filepath.Join(schema.SessionWorkDir(state, child), "apps")
			for path, want := range map[string]string{good.Path: "<p>1</p>", empty.Path: "", bad.Path: "<p>2</p>"} {
				b, err := os.ReadFile(filepath.Join(apps, path))
				if missing && path == bad.Path {
					if !os.IsNotExist(err) {
						t.Fatalf("substitute draft = %q, %v", b, err)
					}
				} else if err != nil || string(b) != want {
					t.Fatalf("Aside draft %q = %q, %v", path, b, err)
				}
			}
		})
		t.Run("fork_context", func(t *testing.T) {
			d := parent.createDelegate(t.Context(), delegateArgs{Task: "child", ForkContext: true, DelegationAllowance: new(0)})
			if d.Err != nil {
				t.Fatal(d.Err)
			}
			sub := parent.getSub(d.ChildSessionID)
			waitSubagentRun(t, sub)
			checkPins(t, d.ChildSessionID)
			if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(state, d.ChildSessionID), "apps")); !os.IsNotExist(err) || sub.sess.reg.Get("display_html") != nil {
				t.Fatalf("delegate gained authoring access: apps stat = %v", err)
			}
		})
		return children
	}
	checkSnapshot(t, parent.id, bad, "<p>2</p>")
	t.Run("intact", func(t *testing.T) { checkChildren(t, false) })
	t.Run("missing", func(t *testing.T) {
		// Confine the loss to the loose object named by this test's pinned source.
		repo := filepath.Join(state, "html-apps.git")
		ref := "refs/evener/displays/" + parent.id + "/" + bad.DisplayID
		oid := gittest.Run(t, repo, "rev-parse", "--verify", ref+":source.html")
		if oid != bad.BlobOID || oid == good.BlobOID {
			t.Fatalf("unexpected source object %s", oid)
		}
		store, err := os.OpenRoot(repo)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		object := filepath.Join("objects", oid[:2], oid[2:])
		if info, err := store.Lstat(object); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("loose source %s: %v, %v", object, info, err)
		}
		if err := store.Rename(object, "saved-source"); err != nil {
			t.Fatal(err)
		}
		var pinned htmlapps.Display
		raw := gittest.Run(t, repo, "cat-file", "blob", ref+":display.json")
		if err := json.Unmarshal([]byte(raw), &pinned); err != nil || pinned != bad {
			t.Fatalf("parent pin = %+v, %v", pinned, err)
		}
		if _, _, err := htmlapps.ReadRecorded(t.Context(), state, parent.id, bad.DisplayID); !errors.Is(err, htmlapps.ErrStorage) {
			t.Fatalf("missing source read = %v", err)
		}
		checkSnapshot(t, parent.id, good, "<p>1</p>")
		children := checkChildren(t, true)
		tree := gittest.Run(t, repo, "rev-parse", "--verify", ref)
		for _, child := range children {
			if got := gittest.Run(t, repo, "rev-parse", "--verify", "refs/evener/displays/"+child+"/"+bad.DisplayID); got != tree {
				t.Fatalf("child tree = %s, want %s", got, tree)
			}
		}
		if err := htmlapps.ReleaseSession(t.Context(), state, parent.id); err != nil {
			t.Fatal(err)
		}
		if err := store.Rename("saved-source", object); err != nil {
			t.Fatal(err)
		}
		for _, child := range children {
			checkSnapshot(t, child, bad, "<p>2</p>")
		}
	})
}

func TestForkPreservesLeadingSpaceInHTMLDraftNames(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	var apps string
	drafts := []struct{ id, path, body string }{
		{"spaced", " chart.html", "<p>1</p>"},
		{"plain", "chart.html", "<p>2</p>"},
		{"nested", " plots.html/detail.html", "<p>3</p>"},
		{"file", "plots.html", "<p>4</p>"},
	}
	var steps []func(llm.Request) llm.Response
	for _, d := range drafts {
		steps = append(steps, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(mkToolCall("write_"+d.id, "write_file", map[string]any{
				"file_path": filepath.Join(apps, d.path), "content": d.body, "intent": "Write draft",
			}))
		}, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(mkToolCall(d.id, "display_html", map[string]any{"path": d.path, "intent": "Preview draft"}))
		})
	}
	steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(steps...))
	apps = s.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
	if !filepath.IsAbs(apps) {
		t.Fatalf("authoring root = %q", apps)
	}
	if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	s.appendTurn(schema.TurnUserInput, llm.User("fork here"))
	s.Close()
	entries := readPersistedTranscriptEntries(t, state, s.id)
	child, err := ForkSession(state, s.id, len(entries), "forked task", "")
	if err != nil {
		t.Fatal(err)
	}
	childApps := filepath.Join(schema.SessionWorkDir(state, child), "apps")
	for _, d := range drafts {
		if b, err := os.ReadFile(filepath.Join(apps, d.path)); err != nil || string(b) != d.body {
			t.Fatalf("parent draft %q = %q, %v", d.path, b, err)
		}
		r, ok := findToolResultInEntries(entries, d.id)
		var published htmlapps.Display
		if err := json.Unmarshal(r.ToolState, &published); !ok || r.IsError || err != nil {
			t.Fatalf("publish %q: %+v, %v", d.path, r, err)
		}
		display, b, err := htmlapps.ReadRecorded(t.Context(), state, child, published.DisplayID)
		if err != nil || display.Path != d.path || string(b) != d.body {
			t.Fatalf("child snapshot %s = %q: %q, %v", d.id, display.Path, b, err)
		}
		if draft, err := os.ReadFile(filepath.Join(childApps, d.path)); err != nil || string(draft) != d.body {
			t.Errorf("child draft %q = %q, %v; pinned bytes = %q", d.path, draft, err, b)
		}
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
