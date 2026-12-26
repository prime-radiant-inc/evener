package cmdutil

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestGitOriginURLFromDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()

	// A non-repo directory yields "".
	if got := GitOriginURLFromDir(dir); got != "" {
		t.Fatalf("GitOriginURLFromDir(non-repo)=%q, want empty", got)
	}

	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init")
	// A repo without an origin remote still yields "".
	if got := GitOriginURLFromDir(dir); got != "" {
		t.Fatalf("GitOriginURLFromDir(no-origin)=%q, want empty", got)
	}
	run("remote", "add", "origin", "https://example.com/repo.git")
	if got := GitOriginURLFromDir(dir); got != "https://example.com/repo.git" {
		t.Fatalf("GitOriginURLFromDir=%q, want the origin URL", got)
	}
}

func TestResolveSessionMeta(t *testing.T) {
	dir := t.TempDir()

	// Empty state dir: resume-last has nothing to resume.
	if _, err := ResolveSessionMeta(dir, "", true); err == nil || !strings.Contains(err.Error(), "no saved sessions") {
		t.Fatalf("resumeLast empty err=%v, want no-saved-sessions", err)
	}
	// Unknown session id surfaces the load error.
	if _, err := ResolveSessionMeta(dir, "01MISSING", false); err == nil {
		t.Fatal("expected error loading unknown session")
	}

	meta := schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeB"}
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	got, err := ResolveSessionMeta(dir, meta.ID, false)
	if err != nil {
		t.Fatalf("ResolveSessionMeta by id: %v", err)
	}
	if got.ID != meta.ID {
		t.Fatalf("by id got %q, want %q", got.ID, meta.ID)
	}

	last, err := ResolveSessionMeta(dir, "", true)
	if err != nil {
		t.Fatalf("ResolveSessionMeta resumeLast: %v", err)
	}
	if last.ID != meta.ID {
		t.Fatalf("resumeLast got %q, want %q", last.ID, meta.ID)
	}

	legacy := schema.SessionMeta{ID: "01LEGACYRESUME"}
	if err := schema.SaveSessionMeta(dir, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSessionMeta(dir, legacy.ID, false); err == nil {
		t.Fatal("legacy local direct resume must be rejected")
	}
}

func TestProfilingWritesOutputFile(t *testing.T) {
	tests := []struct {
		name  string
		file  string
		start func(string) (func(), error)
	}{
		{name: "cpu profile", file: "cpu.prof", start: StartCPUProfile},
		{name: "trace", file: "trace.out", start: StartTrace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tt.file)
			stop, err := tt.start(path)
			if err != nil {
				t.Fatalf("%s start: %v", tt.name, err)
			}
			stop()
			if info, err := os.Stat(path); err != nil || info.Size() == 0 {
				t.Fatalf("%s not written: err=%v", tt.name, err)
			}

			if _, err := tt.start(filepath.Join(t.TempDir(), "missing", tt.file)); err == nil {
				t.Fatalf("expected error creating %s under a missing dir", tt.name)
			}
		})
	}
}

func TestStartCPUProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpu.prof")
	stop, err := StartCPUProfile(path)
	if err != nil {
		t.Fatalf("StartCPUProfile: %v", err)
	}
	stop()
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatalf("cpu profile not written: err=%v", err)
	}

	if _, err := StartCPUProfile(filepath.Join(t.TempDir(), "missing", "cpu.prof")); err == nil {
		t.Fatal("expected error creating profile under a missing dir")
	}
}

func TestStartTrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.out")
	stop, err := StartTrace(path)
	if err != nil {
		t.Fatalf("StartTrace: %v", err)
	}
	stop()
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatalf("trace not written: err=%v", err)
	}

	if _, err := StartTrace(filepath.Join(t.TempDir(), "missing", "trace.out")); err == nil {
		t.Fatal("expected error creating trace under a missing dir")
	}
}

// AttachAPILogger installs a logger and returns a closer.
func TestAttachAPILogger(t *testing.T) {
	client := llm.NewClient()
	stateDir := t.TempDir()
	var warnings bytes.Buffer

	closeFn, err := AttachAPILogger(client, stateDir, &warnings)
	if err != nil {
		t.Fatalf("AttachAPILogger: %v", err)
	}
	if closeFn == nil {
		t.Fatal("expected a non-nil close function")
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sessions")); err != nil {
		t.Fatalf("sessions dir not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "api.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("frozen project-level api.jsonl was created (stat err=%v)", err)
	}
}
