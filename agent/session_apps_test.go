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
	e := s.currentEnv().(*execenv.LocalExecutionEnvironment)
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
