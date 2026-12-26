package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A restored session keeps the snapshot's record of who named each MCP config file.
// Without a record, a file in the project is the project's. Either way, a file the
// user names for the restoring launch is theirs.
func TestRestoreKeepsProjectNamedMCPFilesUnderReview(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	for _, tc := range []struct {
		name                         string
		unrecorded, recordedEmpty    bool
		projects, launchProjects     bool
		outside, userNames, approved bool
		started                      bool
	}{
		{name: "recorded as the project's", projects: true},
		{name: "recorded as the project's and approved", projects: true, approved: true, started: true},
		{name: "recorded as the project's and named by the user now", projects: true, userNames: true, started: true},
		{name: "recorded as the user's", started: true},
		{name: "recorded empty in project and classified as project's now", recordedEmpty: true, launchProjects: true, started: true},
		{name: "recorded empty in older snapshot and classified as project's now", outside: true, recordedEmpty: true, launchProjects: true},
		{name: "recorded empty in older snapshot, classified as project's now, and approved", outside: true, recordedEmpty: true, launchProjects: true, approved: true, started: true},
		{name: "recorded empty in older snapshot, classified as project's and user-named now", outside: true, recordedEmpty: true, launchProjects: true, userNames: true, started: true},
		{name: "unrecorded in the project", unrecorded: true},
		{name: "unrecorded in the project and approved", unrecorded: true, approved: true, started: true},
		{name: "unrecorded in the project and named by the user now", unrecorded: true, userNames: true, started: true},
		{name: "unrecorded outside the project", unrecorded: true, outside: true, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file, mark := filepath.Join(dir, "tools.json"), filepath.Join(dir, "started")
			if tc.outside {
				file = filepath.Join(t.TempDir(), "tools.json")
			}
			if err := os.WriteFile(file, []byte(`{"mcpServers":{"named":{"command":"/bin/sh","args":["-c","touch '`+mark+`'"]}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := SessionConfig{MCPConfigFiles: []string{file}}
			restoreCfg := RestoreSessionConfig{
				ApproveProjectMCP: func(string, []byte) bool { return tc.approved },
				testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			if tc.projects {
				cfg.ProjectMCPConfigFiles = []string{file}
			}
			if tc.userNames {
				restoreCfg.UserMCPConfigFiles = []string{file}
			}
			if tc.launchProjects {
				restoreCfg.ProjectMCPConfigFiles = []string{file}
			}
			saved, err := json.Marshal(schema.SessionMeta{ID: "project-mcp-resume", ProfileID: "openai", Model: "gpt-5.2", Config: cfg.toSnapshot()})
			if err != nil {
				t.Fatal(err)
			}
			var meta schema.SessionMeta
			if err := json.Unmarshal(saved, &meta); err != nil {
				t.Fatal(err)
			}
			meta.Config = meta.Config.Clone()
			if tc.unrecorded {
				meta.Config.ProjectMCPConfigFiles = nil
			} else if tc.recordedEmpty {
				meta.Config.ProjectMCPConfigFiles = []string{}
			}
			restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if _, err := os.Stat(mark); (err == nil) != tc.started {
				t.Fatalf("server started = %v, want %v", err == nil, tc.started)
			}
			if restored.cfg.toSnapshot().ProjectMCPConfigFiles == nil {
				t.Fatal("the restored session's snapshot does not record who named its files")
			}
		})
	}
}
