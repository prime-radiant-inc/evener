package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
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
	approveProjectMCP(t, projectDir)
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

func TestMCPStatusRejectsStaleExplicitDir(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
		"global": {"type": "stdio", "command": "/bin/sh"},
	})

	stateDir := filepath.Join(t.TempDir(), "state")
	staleDir := filepath.Join(t.TempDir(), "does-not-exist")
	var stdout, stderr bytes.Buffer
	err := runMCP([]string{
		"status", "--dir", staleDir, "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatalf("status with stale --dir succeeded: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	authErr, ok := errors.AsType[*mcpauth.AuthError](err)
	if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
		t.Fatalf("status error = %T %v, want configuration *mcpauth.AuthError", err, err)
	}
	if strings.TrimSpace(stdout.String()) != "" {
		t.Fatalf("status with stale --dir emitted rows: %q", stdout.String())
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "mcp-oauth")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("status with stale --dir created credential store: stat err=%v", statErr)
	}
}

func TestMCPStatusOmittedDirUsesCurrentDirectory(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
		"global": {"type": "stdio", "command": "/bin/sh"},
	})
	t.Chdir(t.TempDir())

	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if rows["global"]["status"] != "available" {
		t.Fatalf("global row = %v, want available\nstdout=%s\nstderr=%s", rows["global"], stdout.String(), stderr.String())
	}
}

func TestMCPStatusUsesLaunchPathForBareStdioCommand(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	launchRoot := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

	binDir := t.TempDir()
	const bareCommand = "evener-status-launch-path-server"
	if err := os.WriteFile(filepath.Join(binDir, bareCommand), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	launchTOML := fmt.Sprintf("[env]\nPATH = %q\n", binDir)
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
		t.Fatalf("writing launch.toml: %v", err)
	}

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
		"bare": {"type": "stdio", "command": bareCommand},
	})
	approveProjectMCP(t, projectDir)
	t.Chdir(t.TempDir())
	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", projectDir, "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if rows["bare"]["status"] != "available" {
		t.Fatalf("bare row = %v, want available from launch PATH\nstdout=%s\nstderr=%s", rows["bare"], stdout.String(), stderr.String())
	}
}

func TestMCPStatusRejectsRelativeAndEmptyLaunchPathEntryMatches(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	launchRoot := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	invokingDir := t.TempDir()
	absoluteDir := t.TempDir()

	writeExecutable := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const (
		relSelected   = "evener-status-rel-selected"
		relInvoking   = "evener-status-rel-invoking"
		emptySelected = "evener-status-empty-selected"
		emptyInvoking = "evener-status-empty-invoking"
		absCommand    = "evener-status-abs-command"
	)
	writeExecutable(filepath.Join(projectDir, "bin"), relSelected)
	writeExecutable(filepath.Join(invokingDir, "bin"), relInvoking)
	writeExecutable(projectDir, emptySelected)
	writeExecutable(invokingDir, emptyInvoking)
	writeExecutable(absoluteDir, absCommand)

	// PATH entries: absolute, relative "bin", and empty (the working directory).
	launchPath := strings.Join([]string{absoluteDir, "bin", ""}, string(os.PathListSeparator))
	launchTOML := fmt.Sprintf("[env]\nPATH = %q\n", launchPath)
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
		t.Fatalf("writing launch.toml: %v", err)
	}
	writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
		"rel-selected":   {"type": "stdio", "command": relSelected},
		"rel-invoking":   {"type": "stdio", "command": relInvoking},
		"empty-selected": {"type": "stdio", "command": emptySelected},
		"empty-invoking": {"type": "stdio", "command": emptyInvoking},
		"absolute":       {"type": "stdio", "command": absCommand},
	})
	approveProjectMCP(t, projectDir)
	t.Chdir(invokingDir)

	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", projectDir, "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	for name, want := range map[string]string{
		"rel-selected":   "missing",
		"rel-invoking":   "missing",
		"empty-selected": "missing",
		"empty-invoking": "missing",
		"absolute":       "available",
	} {
		if rows[name]["status"] != want {
			t.Errorf("%s row = %v, want %s\nstdout=%s\nstderr=%s", name, rows[name], want, stdout.String(), stderr.String())
		}
	}
	for _, name := range []string{"rel-selected", "empty-selected"} {
		lineHasErrDot := false
		for line := range strings.SplitSeq(stderr.String(), "\n") {
			if strings.HasPrefix(line, "warning="+name+": ") && strings.Contains(line, exec.ErrDot.Error()) {
				lineHasErrDot = true
			}
		}
		if !lineHasErrDot {
			t.Errorf("stderr missing ErrDot lookup failure for %s:\n%s", name, stderr.String())
		}
	}
}

func TestMCPStatusRelativeLaunchPathMatchIsLookupFailure(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	launchRoot := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	binDir := filepath.Join(projectDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const serverName = "evener-status-relative-path-server"
	if err := os.WriteFile(filepath.Join(binDir, serverName), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
		"relative-path": {"type": "stdio", "command": serverName},
	})
	approveProjectMCP(t, projectDir)
	t.Chdir(t.TempDir())

	writeLaunchPath := func(pathValue string) {
		t.Helper()
		launchTOML := fmt.Sprintf("[env]\nPATH = %q\n", pathValue)
		if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
			t.Fatalf("writing launch.toml: %v", err)
		}
	}

	writeLaunchPath("bin")
	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", projectDir, "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if got := rows["relative-path"]["status"]; got != "missing" {
		t.Fatalf("relative launch PATH row = %v, want lookup failure (missing)\nstdout=%s\nstderr=%s", rows["relative-path"], stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), exec.ErrDot.Error()) {
		t.Fatalf("relative launch PATH warning = %q, want %q", stderr.String(), exec.ErrDot.Error())
	}

	writeLaunchPath(binDir)
	stdout.Reset()
	stderr.Reset()
	if err := runMCP([]string{
		"status", "--dir", projectDir, "--state-dir", stateDir,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error with absolute launch PATH = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ = parseMCPStatusOutput(t, stdout.String())
	if got := rows["relative-path"]["status"]; got != "available" {
		t.Fatalf("absolute launch PATH row = %v, want available\nstdout=%s\nstderr=%s", rows["relative-path"], stdout.String(), stderr.String())
	}
}

func TestMCPStatusCommandResolutionCases(t *testing.T) {
	// Not parallel: rows mutate process-wide environment and current directory state.
	tests := []struct {
		name  string
		setup func(t *testing.T) (args []string, want map[string]map[string]string, wantErrDot []string)
	}{
		{
			name: "selected dir resolves stdio commands",
			setup: func(t *testing.T) ([]string, map[string]map[string]string, []string) {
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
				approveProjectMCP(t, projectDir)
				t.Chdir(t.TempDir())

				stateDir := filepath.Join(t.TempDir(), "state")
				return []string{"--dir", projectDir, "--state-dir", stateDir}, map[string]map[string]string{
					"relative": {"status": "available"},
					"absolute": {"status": "available"},
					"bare":     {"status": "available"},
				}, nil
			},
		},
		{
			name: "omitted dir uses current directory",
			setup: func(t *testing.T) ([]string, map[string]map[string]string, []string) {
				t.Setenv("EVENER_NO_USER_SKILLS", "")
				t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
				configHome := t.TempDir()
				t.Setenv("XDG_CONFIG_HOME", configHome)
				writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
					"global": {"type": "stdio", "command": "/bin/sh"},
				})
				t.Chdir(t.TempDir())

				stateDir := filepath.Join(t.TempDir(), "state")
				return []string{"--state-dir", stateDir}, map[string]map[string]string{
					"global": {"status": "available"},
				}, nil
			},
		},
		{
			name: "launch path resolves bare stdio command",
			setup: func(t *testing.T) ([]string, map[string]map[string]string, []string) {
				t.Setenv("EVENER_NO_USER_SKILLS", "")
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				launchRoot := t.TempDir()
				t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

				binDir := t.TempDir()
				const bareCommand = "evener-status-launch-path-server"
				if err := os.WriteFile(filepath.Join(binDir, bareCommand), []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				launchTOML := fmt.Sprintf("[env]\nPATH = %q\n", binDir)
				if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
					t.Fatalf("writing launch.toml: %v", err)
				}

				projectDir := t.TempDir()
				gittest.Run(t, projectDir, "init", "-q")
				writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
					"bare": {"type": "stdio", "command": bareCommand},
				})
				approveProjectMCP(t, projectDir)
				t.Chdir(t.TempDir())
				stateDir := filepath.Join(t.TempDir(), "state")
				return []string{"--dir", projectDir, "--state-dir", stateDir}, map[string]map[string]string{
					"bare": {"status": "available"},
				}, nil
			},
		},
		{
			name: "relative and empty launch path entries reject matches",
			setup: func(t *testing.T) ([]string, map[string]map[string]string, []string) {
				t.Setenv("EVENER_NO_USER_SKILLS", "")
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				launchRoot := t.TempDir()
				t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

				projectDir := t.TempDir()
				gittest.Run(t, projectDir, "init", "-q")
				invokingDir := t.TempDir()
				absoluteDir := t.TempDir()

				writeExecutable := func(dir, name string) {
					t.Helper()
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				const (
					relSelected   = "evener-status-rel-selected"
					relInvoking   = "evener-status-rel-invoking"
					emptySelected = "evener-status-empty-selected"
					emptyInvoking = "evener-status-empty-invoking"
					absCommand    = "evener-status-abs-command"
				)
				writeExecutable(filepath.Join(projectDir, "bin"), relSelected)
				writeExecutable(filepath.Join(invokingDir, "bin"), relInvoking)
				writeExecutable(projectDir, emptySelected)
				writeExecutable(invokingDir, emptyInvoking)
				writeExecutable(absoluteDir, absCommand)

				launchPath := strings.Join([]string{absoluteDir, "bin", ""}, string(os.PathListSeparator))
				launchTOML := fmt.Sprintf("[env]\nPATH = %q\n", launchPath)
				if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
					t.Fatalf("writing launch.toml: %v", err)
				}
				writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
					"rel-selected":   {"type": "stdio", "command": relSelected},
					"rel-invoking":   {"type": "stdio", "command": relInvoking},
					"empty-selected": {"type": "stdio", "command": emptySelected},
					"empty-invoking": {"type": "stdio", "command": emptyInvoking},
					"absolute":       {"type": "stdio", "command": absCommand},
				})
				approveProjectMCP(t, projectDir)
				t.Chdir(invokingDir)

				stateDir := filepath.Join(t.TempDir(), "state")
				return []string{"--dir", projectDir, "--state-dir", stateDir}, map[string]map[string]string{
					"rel-selected":   {"status": "missing"},
					"rel-invoking":   {"status": "missing"},
					"empty-selected": {"status": "missing"},
					"empty-invoking": {"status": "missing"},
					"absolute":       {"status": "available"},
				}, []string{"rel-selected", "empty-selected"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args, want, wantErrDot := tc.setup(t)
			var stdout, stderr bytes.Buffer
			if err := runMCP(append([]string{"status"}, args...), strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
			}
			rows, _ := parseMCPStatusOutput(t, stdout.String())
			for name, wantFields := range want {
				row, ok := rows[name]
				if !ok {
					t.Errorf("missing server %q in status output\nstdout=%s\nstderr=%s", name, stdout.String(), stderr.String())
					continue
				}
				for field, wantValue := range wantFields {
					if row[field] != wantValue {
						t.Errorf("%s %s = %q, want %q\nrow=%v\nstdout=%s\nstderr=%s", name, field, row[field], wantValue, row, stdout.String(), stderr.String())
					}
				}
			}
			for _, name := range wantErrDot {
				lineHasErrDot := false
				for line := range strings.SplitSeq(stderr.String(), "\n") {
					if strings.HasPrefix(line, "warning="+name+": ") && strings.Contains(line, exec.ErrDot.Error()) {
						lineHasErrDot = true
					}
				}
				if !lineHasErrDot {
					t.Errorf("stderr missing ErrDot lookup failure for %s:\n%s", name, stderr.String())
				}
			}
		})
	}
}
