//go:build linux || darwin

package agent

import (
	"context"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"strings"
	"testing"
)

func TestSessionAppsRestore(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	s := newSession(t, withDir(workspace), withConfig(cfg))
	for name, key := range map[string]string{"display_html": "path", "debug_html": "snapshot_ref"} {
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
