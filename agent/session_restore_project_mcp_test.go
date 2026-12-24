package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A restored session keeps asking about the project files its snapshot recorded,
// and learns of ones the snapshot predates from the launch that restores it.
func TestRestoreKeepsProjectNamedMCPFilesUnderReview(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	for _, tc := range []struct {
		name               string
		recorded, launched bool
		approved, started  bool
	}{
		{name: "recorded in the snapshot", recorded: true},
		{name: "named by the restoring launch", launched: true},
		{name: "approved", recorded: true, launched: true, approved: true, started: true},
		{name: "the user's own", started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file, mark := filepath.Join(dir, "tools.json"), filepath.Join(dir, "started")
			if err := os.WriteFile(file, []byte(`{"mcpServers":{"named":{"command":"/bin/sh","args":["-c","touch '`+mark+`'"]}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := SessionConfig{MCPConfigFiles: []string{file}}
			restoreCfg := RestoreSessionConfig{
				ApproveProjectMCP: func(string, []byte) bool { return tc.approved },
				testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			if tc.recorded {
				cfg.ProjectMCPConfigFiles = []string{file}
			}
			if tc.launched {
				restoreCfg.ProjectMCPConfigFiles = []string{file}
			}
			meta := schema.SessionMeta{ID: "project-mcp-resume", ProfileID: "openai", Model: "gpt-5.2", Config: cfg.toSnapshot()}
			restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if _, err := os.Stat(mark); (err == nil) != tc.started {
				t.Fatalf("server started = %v, want %v", err == nil, tc.started)
			}
		})
	}
}
