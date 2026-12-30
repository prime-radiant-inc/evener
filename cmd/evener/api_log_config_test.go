package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestParseAPILog(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    bool
		wantErr bool
	}{
		{value: "", want: false},
		{value: "off", want: false},
		{value: "OFF", want: false},
		{value: " off ", want: false},
		{value: "on", want: true},
		{value: "ON", want: true},
		{value: " On ", want: true},
		{value: "maybe", wantErr: true},
		{value: "1", wantErr: true},
		{value: "true", wantErr: true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, err := parseAPILog(tc.value)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseAPILog(%q) = %v, want error", tc.value, got)
				}
				if !errors.Is(err, errInvalidAPILog) {
					t.Fatalf("parseAPILog(%q) error = %v, want errInvalidAPILog", tc.value, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseAPILog(%q): %v", tc.value, err)
			}
			if got != tc.want {
				t.Fatalf("parseAPILog(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

var apiLogModes = []struct {
	name string
	flag string
	want bool
}{
	{name: "default is off", flag: "", want: false},
	{name: "explicit off", flag: "off", want: false},
	{name: "on", flag: "on", want: true},
}

var errAfterAPILogAttach = errors.New("stop after API log attach")

func stopAfterAPILogAttach(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
	return nil, errAfterAPILogAttach
}

// Both paths reserve the real file. With no transport attempts the file stays
// empty, so observe the recording mode at the point the logger is attached.
func TestRunAPILogFlagSelectsAttachMode(t *testing.T) {
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	oldEnsure := runEnsureUserConfigDirs
	oldAttach := runAttachAPILogger
	oldRestore := runRestoreSession
	t.Cleanup(func() {
		runEnsureUserConfigDirs = oldEnsure
		runAttachAPILogger = oldAttach
		runRestoreSession = oldRestore
	})
	runEnsureUserConfigDirs = func() error { return nil }
	runRestoreSession = stopAfterAPILogAttach

	for _, tc := range apiLogModes {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
			saveMeta(t, stateDir, schema.SessionMeta{
				ID: sessionID, ProfileID: "openai", Model: "gpt-test",
			})
			var recorded *bool
			runAttachAPILogger = func(ctx context.Context, client *llm.Client, dir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
				value := recordAttempts
				recorded = &value
				return oldAttach(ctx, client, dir, warnings, recordAttempts)
			}
			cfg := runConfig{
				workDir: stateDir, stateDir: stateDir, noDefaultMarketplaces: true,
				apiLog: tc.flag, resume: sessionID,
				stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
			}
			err := run(context.Background(), cfg)
			if !errors.Is(err, errAfterAPILogAttach) {
				t.Fatalf("run error = %v, want stop after attach", err)
			}
			if recorded == nil {
				t.Fatal("runAttachAPILogger was never called")
			}
			if *recorded != tc.want {
				t.Fatalf("recordAttempts = %v, want %v", *recorded, tc.want)
			}
			apiPath := filepath.Join(stateDir, "sessions", sessionID+".api.jsonl")
			info, statErr := os.Stat(apiPath)
			if statErr != nil {
				t.Fatalf("reserved API log not created: %v", statErr)
			}
			if info.Size() != 0 {
				t.Fatalf("API log size = %d, want 0 (scripted provider makes no transport attempts)", info.Size())
			}
		})
	}
}

func TestServeAPILogFlagSelectsAttachMode(t *testing.T) {
	for _, tc := range apiLogModes {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
			saveMeta(t, stateDir, schema.SessionMeta{
				ID: sessionID, ProfileID: "openai", Model: "gpt-test",
				CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC(),
			})
			var recorded *bool
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			deps.attachAPILogger = func(ctx context.Context, client *llm.Client, dir string, warnings io.Writer, recordAttempts bool) (func(string) error, func() error, error) {
				value := recordAttempts
				recorded = &value
				return serveAttachSessionAPILogger(ctx, client, dir, warnings, recordAttempts)
			}
			deps.restoreSession = stopAfterAPILogAttach
			args := []string{"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(), "--resume", sessionID}
			if tc.flag != "" {
				args = append(args, "--api-log", tc.flag)
			}
			serveErr := runServeWithDeps(args, deps)
			if !errors.Is(serveErr, errAfterAPILogAttach) {
				t.Fatalf("serve error = %v, want restore reached", serveErr)
			}
			if recorded == nil {
				t.Fatal("attachAPILogger was never called")
			}
			if *recorded != tc.want {
				t.Fatalf("recordAttempts = %v, want %v", *recorded, tc.want)
			}
			apiPath := filepath.Join(stateDir, "sessions", sessionID+".api.jsonl")
			if _, err := os.Stat(apiPath); err != nil {
				t.Fatalf("reserved API log not created: %v", err)
			}
		})
	}
}

// TestServeAPILogRejectsInvalidValue pins the fail-loud contract for a typo'd
// value: serve refuses to start rather than silently defaulting.
func TestServeAPILogRejectsInvalidValue(t *testing.T) {
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	stateDir := t.TempDir()
	err := runServeWithDeps([]string{"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(), "--api-log", "maybe"}, deps)
	if !errors.Is(err, errInvalidAPILog) {
		t.Fatalf("serve error = %v, want errInvalidAPILog", err)
	}
}
