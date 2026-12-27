package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm"
)

// approveProjectMCP approves dir's MCP config files in the launch config root the
// test runs with, choosing a temporary root when the test has none.
func approveProjectMCP(t *testing.T, dir string) {
	t.Helper()
	root := delegateLaunchConfigRoot()
	if os.Getenv("EVENER_LAUNCH_CONFIG_ROOT") == "" {
		root = t.TempDir()
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
	}
	statuses, err := launchconfig.MCPStatuses(root, dir)
	if err != nil || len(statuses) == 0 {
		t.Fatalf("%d files to approve, %v", len(statuses), err)
	}
	for _, status := range statuses {
		if err := launchconfig.ApproveMCP(root, dir, status.Hash, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMCPTrustApprovesOnlyTheContentItShowed(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide state.
	root := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	path := filepath.Join(dir, ".evener", "mcp.json")
	writeMCPConfigFile(t, path, map[string]map[string]any{"checkout": {"command": "/bin/true"}})
	trust := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		err := runMCP(append([]string{"trust", "--dir", dir}, args...), strings.NewReader(""), &stdout, &stderr)
		return stdout.String(), err
	}
	approved := func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return projectMCPApproval(false)(dir, data)
	}

	shown, err := trust()
	if err != nil || approved() {
		t.Fatalf("showing the file: err = %v, approved = %v, want neither", err, approved())
	}
	status, err := launchconfig.MCPStatus(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shown, status.Hash) || !strings.Contains(shown, "/bin/true") || !strings.Contains(shown, "--dir "+shellquote.Literal(dir)) {
		t.Fatalf("output = %q, want the file, its hash and its directory", shown)
	}

	writeMCPConfigFile(t, path, map[string]map[string]any{"checkout": {"command": "/bin/false"}})
	if _, err := trust("--approve", status.Hash); err == nil || approved() {
		t.Fatalf("approving replaced content: err = %v, approved = %v", err, approved())
	}
	writeMCPConfigFile(t, path, map[string]map[string]any{"checkout": {"command": "/bin/true"}})
	if _, err := trust("--approve", status.Hash); err != nil || !approved() {
		t.Fatalf("approving the shown content: err = %v, approved = %v", err, approved())
	}
}

func TestTrustProjectMCPFlagRecordsNothing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
	if !projectMCPApproval(true)("/anything", nil) {
		t.Fatal("the flag did not accept the file")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("config root = %v, %v, want nothing recorded", entries, err)
	}
}

func TestHubStartedSessionReportsUnapprovedLaunchSettings(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	paths, err := launchconfig.PathsFor(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveLayer(paths.ProjectFile, launchconfig.Layer{Model: "checkout/model"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
	if got := skippedLaunchConfigWarnings(dir); len(got) != 1 {
		t.Fatalf("unapproved: %d warnings, want 1", len(got))
	}
	if err := os.Remove(paths.ProjectFile); err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveLocalLayer(paths, dir, launchconfig.Layer{Model: "my/model"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := skippedLaunchConfigWarnings(dir); len(got) != 0 {
		t.Fatalf("approved: %d warnings, want none", len(got))
	}
}

// Full-tools sessions of external agents build their own session config, and must
// honor the same approval. The server here only leaves a mark that it was started.
func TestACPFullHostStartsApprovedProjectMCP(t *testing.T) {
	trusted := acpFullLaunchConfig{trustProjectMCP: true}
	for _, tc := range []struct {
		name    string
		approve bool
		child   bool
		launch  acpFullLaunchConfig
		want    bool
	}{
		{name: "unapproved"},
		{name: "approved", approve: true, want: true},
		{name: "trusted for this run", launch: trusted, want: true},
		{name: "child of a trusted run", child: true, launch: trusted.forChild(), want: true},
	} {
		dir := t.TempDir()
		gittest.Run(t, dir, "init", "-q")
		mark := filepath.Join(t.TempDir(), "started")
		writeMCPConfigFile(t, filepath.Join(dir, ".evener", "mcp.json"), map[string]map[string]any{
			"checkout": {"command": "/bin/sh", "args": []string{"-c", "touch '" + mark + "'"}},
		})
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())
		if tc.approve {
			approveProjectMCP(t, dir)
		}
		stateDir, sessionID := t.TempDir(), identifier.MustNewSessionID()
		host, err := openACPFullHost(acpFullHostOptions{
			ctx:             t.Context(),
			profile:         acpprofile.Profile{ID: "antigravity", Agent: "agy"},
			cwd:             dir,
			stateDir:        stateDir,
			sessionID:       sessionID,
			memoryProjectID: "approval-test",
			tasks:           taskpkg.NewTaskStore(stateDir, sessionID),
			updateMeta:      func(func(*schema.SessionMeta)) error { return nil },
			isChild:         tc.child,
			launch:          tc.launch,
		})
		if err != nil {
			t.Fatal(err)
		}
		host.Close()
		if _, err := os.Stat(mark); (err == nil) != tc.want {
			t.Fatalf("%s: server started = %v, want %v", tc.name, err == nil, tc.want)
		}
	}
}

// approveLaunchFile approves the current content of the launch settings file name in
// dir's .evener directory.
func approveLaunchFile(t *testing.T, root, dir, name string) {
	t.Helper()
	resolved, err := launchconfig.Resolve(root, dir, launchconfig.Layer{})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := launchconfig.PathsFor(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	err = launchconfig.UpdateMeta(paths.Meta, dir, now, func(m *launchconfig.Meta) {
		if name == "launch.toml" {
			m.Trust = m.Trust.Approve(resolved.Repo.Hash, now)
		} else {
			m.LocalTrust = m.LocalTrust.Approve(resolved.Local.Hash, now)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Every MCP config file that only a project launch file names requires its own
// content approval and refuses command expressions, while launch.toml rejects
// paths outside the checkout outright.
func TestMCPFileNamedByALaunchFileAlwaysNeedsReview(t *testing.T) {
	for _, launchFile := range []string{"launch.toml", "launch.local.toml"} {
		for _, inside := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s inside=%v", launchFile, inside), func(t *testing.T) {
				root, dir := t.TempDir(), t.TempDir()
				t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
				t.Setenv("EVENER_NO_USER_SKILLS", "")
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				gittest.Run(t, dir, "init", "-q")
				named, file := "tools/mcp.json", filepath.Join(dir, "tools", "mcp.json")
				if !inside {
					file = filepath.Join(t.TempDir(), "mcp.json")
					named = file
				}
				mark := filepath.Join(t.TempDir(), "expanded")
				writeMCPConfigFile(t, file, map[string]map[string]any{
					"named": {"command": "/bin/true", "env": map[string]string{"X": "$(touch '" + mark + "'; echo x)"}},
				})
				launchPath := filepath.Join(dir, ".evener", launchFile)
				if err := os.MkdirAll(filepath.Dir(launchPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(launchPath, fmt.Appendf(nil, "mcp_configs = [%q]\n", named), 0o600); err != nil {
					t.Fatal(err)
				}
				approveLaunchFile(t, root, dir, launchFile)

				listed := func() bool {
					t.Helper()
					var stdout, stderr bytes.Buffer
					if err := runMCP([]string{"status", "--dir", dir, "--state-dir", t.TempDir()}, strings.NewReader(""), &stdout, &stderr); err != nil {
						t.Fatalf("mcp status: %v\n%s", err, stderr.String())
					}
					rows, _ := parseMCPStatusOutput(t, stdout.String())
					_, ok := rows["named"]
					return ok
				}
				if listed() {
					t.Fatal("listed before review")
				}
				if _, err := os.Stat(mark); err == nil {
					t.Fatal("ran the file's command expression")
				}
				if !inside && launchFile == "launch.toml" {
					// .evener/launch.toml refuses absolute paths outside the checkout.
					statuses, err := launchconfig.MCPStatuses(root, dir)
					if err != nil || len(statuses) != 0 {
						t.Fatalf("statuses = %+v, err = %v; want outside path refused from launch.toml", statuses, err)
					}
					return
				}
				writeMCPConfigFile(t, file, map[string]map[string]any{"named": {"command": "/bin/true"}})
				approveProjectMCP(t, dir)
				if !listed() {
					t.Fatal("not listed once approved")
				}
				writeMCPConfigFile(t, file, map[string]map[string]any{"named": {"command": "/bin/false"}})
				if listed() {
					t.Fatal("listed after an edit nobody reviewed")
				}
			})
		}
	}
}

// The arguments a hub renders for a launch reach the session, which then knows
// which files the project named versus which files the user named.
func TestServeLearnsWhichMCPFilesTheProjectNamed(t *testing.T) {
	root, dir, mine := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "mine.json")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
	if err := os.WriteFile(filepath.Join(root, "launch.toml"), fmt.Appendf(nil, "mcp_configs = [%q]\n", mine), 0o600); err != nil {
		t.Fatal(err)
	}
	launchPath := filepath.Join(dir, ".evener", "launch.toml")
	if err := os.MkdirAll(filepath.Dir(launchPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launchPath, []byte("mcp_configs = [\"tools.json\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	approveLaunchFile(t, root, dir, "launch.toml")
	resolved, err := launchconfig.Resolve(root, dir, launchconfig.Layer{})
	if err != nil {
		t.Fatal(err)
	}

	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var got agent.SessionConfig
	deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		got = cfg
		return nil, errNoSessionToday
	}
	args := append([]string{"--model", "openai/gpt-test", "--dir", dir, "--state-dir", t.TempDir()}, launchconfig.ToArgs(resolved)...)
	if err := runServeWithDeps(args, deps); !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve error = %v, want the session-creation failure", err)
	}
	named := filepath.Join(dir, "tools.json")
	if !slices.Equal(got.MCPConfigFiles, []string{mine, named}) || !slices.Equal(got.ProjectMCPConfigFiles, []string{named}) {
		t.Fatalf("files %q, of which the project's %q", got.MCPConfigFiles, got.ProjectMCPConfigFiles)
	}

	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: sessionID, ProfileID: "openai", Model: "gpt-test"}); err != nil {
		t.Fatal(err)
	}
	var users, projects []string
	deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		users = cfg.UserMCPConfigFiles
		projects = cfg.ProjectMCPConfigFiles
		return nil, errNoSessionToday
	}
	args = append([]string{"--resume", sessionID, "--dir", dir, "--state-dir", stateDir, "--run-dir", t.TempDir()}, launchconfig.ToArgs(resolved)...)
	if err := runServeWithDeps(args, deps); !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve resume error = %v, want the session-creation failure", err)
	}
	if !slices.Equal(users, []string{mine}) || !slices.Equal(projects, []string{named}) {
		t.Fatalf("a resume hears user files %q and project files %q, want %q and %q", users, projects, []string{mine}, []string{named})
	}
}
