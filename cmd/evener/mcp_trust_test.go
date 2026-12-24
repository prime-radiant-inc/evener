package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/launchconfig"
)

// approveProjectMCP approves dir's .evener/mcp.json in the launch config root the
// test runs with, choosing a temporary root when the test has none.
func approveProjectMCP(t *testing.T, dir string) {
	t.Helper()
	root := delegateLaunchConfigRoot()
	if os.Getenv("EVENER_LAUNCH_CONFIG_ROOT") == "" {
		root = t.TempDir()
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", root)
	}
	status, err := launchconfig.MCPStatus(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.ApproveMCP(root, dir, status.Hash, time.Now()); err != nil {
		t.Fatal(err)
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
		return projectMCPApproval(false)(path, data)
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
	if !projectMCPApproval(true)("/anything/.evener/mcp.json", nil) {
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
