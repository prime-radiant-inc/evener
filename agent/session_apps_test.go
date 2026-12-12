//go:build linux || darwin

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestSessionAppsCodeMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{ToolModeHybrid, ToolModeCodeModeOnly} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			state := t.TempDir()
			var s *Session
			var source []byte
			var readErr error
			s = newSession(t, withDir(workspace), withConfig(SessionConfig{
				StateDir: state,
				Project:  identifier.Project{ID: "project", CanonicalPath: workspace},
				ToolMode: mode, CodeMode: true, codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
			}), withSteps(
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID: "publish", Type: "function", Name: "display_html",
						Arguments: json.RawMessage(`{"path":"demo.html","intent":"Preview demo"}`),
					})
				},
				func(req llm.Request) llm.Response {
					// The viewer must be able to fetch this display before the agent finishes the turn.
					var display htmlapps.Display
					if readErr = json.Unmarshal([]byte(lastToolResultText(req.Messages)), &display); readErr == nil {
						_, source, readErr = htmlapps.ReadRecorded(t.Context(), state, s.id, display.DisplayID)
					}
					return agenttest.FinalResponse("done")
				},
			))
			direct := toolNameSetFromDefinitions(s.ToolDefinitions())
			if !direct["run_code"] {
				t.Fatal("missing run_code")
			}
			catalog := s.buildCodeCatalog()
			if !direct["display_html"] {
				t.Fatal("missing direct display_html")
			}
			if direct["debug_html"] {
				t.Fatal("unexpected direct debug_html")
			}
			if _, nested := catalog.Resolve("display_html"); nested {
				t.Error("nested display_html in catalog")
			}
			out := s.execNestedTool(t.Context(), t.Context(), "outer", "cell", nil, NestedToolRequest{Tool: "display_html", Args: []byte("{}")})
			if out.OK || out.ErrorCode != codeErrRejected {
				t.Errorf("nested display_html result = %+v", out)
			}
			dir := s.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
			if dir == "" {
				t.Fatal("missing app directory")
			}
			const body = "<p>demo</p>"
			if err := os.WriteFile(filepath.Join(dir, "demo.html"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
				t.Fatal(err)
			}
			if readErr != nil || string(source) != body {
				t.Fatalf("published source = %q, error = %v", source, readErr)
			}
		})
	}
}

func TestSessionAppsRestore(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	s := newSession(t, withDir(workspace), withConfig(cfg))
	for name, key := range map[string]string{"display_html": "path"} {
		found := false
		for _, def := range s.ToolDefinitions() {
			if def.Name == name {
				props, _ := def.Parameters["properties"].(map[string]any)
				found = props[key] != nil
			}
		}
		if !found {
			t.Fatalf("missing wire parameter %s.%s", name, key)
		}
	}
	e := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	guide, err := s.skills.Resolve("building-html-apps")
	if err != nil || !guide.Bundled {
		t.Fatalf("bundled guide discovery: %v", err)
	}
	for _, route := range []string{"model_tool", "user_slash"} {
		batch, err := s.prepareSkillActivations(t.Context(), []skillInvocation{{Name: "building-html-apps", Route: route, InvocationID: "html-guide"}})
		if err != nil || len(batch.Items) != 1 || batch.Items[0].Loaded.Descriptor.CatalogName != "building-html-apps" || batch.Items[0].Loaded.Body == "" {
			t.Fatalf("HTML guide activation via %s: %v", route, err)
		}
	}
	dir := e.AppsDir()
	if dir == "" || !strings.Contains(sandboxPromptLine(e), dir) {
		t.Fatal("missing authoring root")
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("private root: %v %v", info, err)
	}
	path := filepath.Join(dir, "app.html")
	if _, _, err := tool.ApplyPatch(context.Background(), e, "*** Begin Patch\n*** Add File: "+path+"\n+saved\n*** End Patch"); err != nil {
		t.Fatal(err)
	}
	child, owns, err := s.prepareSubagentEnvironmentFor("", nil, "child")
	if err != nil || !owns || child.(*execenv.LocalExecutionEnvironment).AppsDir() != "" {
		t.Fatalf("child inherited root: %v", err)
	}
	s.Close()
	meta, err := schema.LoadSessionMeta(state, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: state, Project: cfg.Project})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	restored := r.currentEnv().(*execenv.LocalExecutionEnvironment)
	if restored.AppsDir() != dir || restored.WorkingDirectory() != workspace {
		t.Fatal("restore changed workspace or apps root")
	}
	f, err := restored.OpenHTMLApp("app.html")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
