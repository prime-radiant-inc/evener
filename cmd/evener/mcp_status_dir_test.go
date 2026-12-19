package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

func TestMCPStatusResolvesStdioCommandsAgainstSelectedDir(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	relativeServer := filepath.Join(projectDir, "bin", "server")
	if err := os.MkdirAll(filepath.Dir(relativeServer), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relativeServer, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	absoluteServer := filepath.Join(t.TempDir(), "absolute-server")
	if err := os.WriteFile(absoluteServer, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pathDir := t.TempDir()
	const bareCommand = "evener-status-bare-server"
	if err := os.WriteFile(filepath.Join(pathDir, bareCommand), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
		"relative": {"type": "stdio", "command": "./bin/server"},
		"absolute": {"type": "stdio", "command": absoluteServer},
		"bare":     {"type": "stdio", "command": bareCommand},
	})
	t.Chdir(t.TempDir())

	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", projectDir, "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	for _, name := range []string{"relative", "absolute", "bare"} {
		if rows[name]["status"] != "available" {
			t.Fatalf("%s row = %v, want available\nstdout=%s\nstderr=%s", name, rows[name], stdout.String(), stderr.String())
		}
	}
}
