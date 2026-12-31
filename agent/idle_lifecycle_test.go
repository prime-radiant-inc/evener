package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testperm"
	"primeradiant.com/evener/llm"
)

func TestIdleLifecycleJobsHooksAndCloseExport(t *testing.T) {
	t.Parallel()
	root, work := t.TempDir(), t.TempDir()
	owner, err := llm.NewSessionOwnershipAPILogger(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	contender, err := llm.NewSessionOwnershipAPILogger(root)
	if err != nil {
		t.Fatal(err)
	}
	defer contender.Close()
	client := llm.NewClient()
	client.Use(owner)
	env := execenv.NewLocalExecutionEnvironment(work)
	tests := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true}
	plainExport := filepath.Join(root, "plain.json")
	s, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		StateDir: root, AcquireSessionOwnership: owner.ReserveSession, ExportATIFPath: plainExport, testOnly: tests,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := s.ID()
	path := schema.SessionTranscriptPath(root, id)
	input := strings.Repeat("a", 128<<10)
	s.appendTurn(schema.TurnUserInput, llm.User(input))

	runJob := func(s *Session, env *execenv.LocalExecutionEnvironment, output string) string {
		t.Helper()
		result := runShell(t.Context(), s.jobManager, env, shelltool.Request{
			Command: "printf %s " + shellquote.Literal(output), Mode: shelltool.Foreground, WorkingDir: work,
		})
		if result.ExitCode == nil || *result.ExitCode != 0 || result.Settle == nil {
			t.Fatalf("shell job: %+v", result)
		}
		return result.Settle(true)
	}
	checkOutput := func(job, want string) string {
		t.Helper()
		read, err := loadSessionJobRecord(root, id, job, nil)
		if err != nil || !read.found || !filepath.IsAbs(read.record.OutputPath) {
			t.Fatalf("absolute output reference for %s: %+v, %v", job, read.record, err)
		}
		page, ok, err := LoadSessionJobOutputPage(root, id, job, nil, 1024, nil)
		if err != nil || !ok || page.Data != want {
			t.Fatalf("job %s output: %q, found=%v, err=%v", job, page.Data, ok, err)
		}
		return read.record.OutputPath
	}
	oldJob := runJob(s, env, "one")
	oldOutput := checkOutput(oldJob, "one")
	closeWithIdleHook(t, s, path, contender)
	control := readExportedATIF(t, plainExport)
	if control.SessionID != id || len(control.Steps) != 1 || control.Steps[0].Message != input {
		t.Fatalf("plain export: session=%q steps=%d", control.SessionID, len(control.Steps))
	}

	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	transcripttest.Archive(t, path)
	if checkOutput(oldJob, "one") != oldOutput {
		t.Fatal("archive moved retained output")
	}
	meta, err := schema.LoadSessionMeta(root, id)
	if err != nil {
		t.Fatal(err)
	}
	resumedExport := filepath.Join(root, "resumed.json")
	env = execenv.NewLocalExecutionEnvironment(work)
	resumed, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
		StateDir: root, AcquireSessionOwnership: owner.ReserveSession, ExportATIFPath: resumedExport, testOnly: tests,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	// Append through the restored writer without changing the model-visible trajectory.
	notice := schema.NoticeInfo{Kind: schema.NoticeTurnLimit, TurnLimit: &schema.TurnLimitNotice{MaxTurns: 1}}
	if !resumed.recordTranscriptOnlyAt(schema.Turn{Kind: schema.TurnNotice, Notice: &notice}, transcript.PlaceSession).Recorded {
		t.Fatal("restored session did not record the notice")
	}
	newJob := runJob(resumed, env, "two")
	newOutput := checkOutput(newJob, "two")
	closeWithIdleHook(t, resumed, path, contender)
	if checkOutput(oldJob, "one") != oldOutput || checkOutput(newJob, "two") != newOutput {
		t.Fatal("restore moved retained output")
	}
	if got := readExportedATIF(t, resumedExport); !reflect.DeepEqual(got, control) {
		t.Fatalf("resumed export differs: session=%q steps=%d", got.SessionID, len(got.Steps))
	}
}

func TestIdleLifecycleHookWithoutPersistence(t *testing.T) {
	t.Parallel()
	s, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	closeWithIdleHook(t, s, "", nil)
}

func closeWithIdleHook(t *testing.T, s *Session, path string, contender *llm.APILogger) {
	t.Helper()
	input := filepath.Join(t.TempDir(), "hook.json")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Command: "cat > " + shellquote.Literal(input), Timeout: 30,
	})
	var checked bool
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, _ events.EventData) {
		if kind != events.EventHookEnd || path == "" {
			return
		}
		checked = true
		if err := contender.ReserveSession(s.ID()); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Errorf("session reservation at hook end: %v", err)
		}
		release, err := transcript.GuardRemoval(path)
		if release != nil {
			release()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("writer claim at hook end: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) == 0 {
			t.Errorf("hook transcript: bytes=%d err=%v", len(raw), err)
		}
		for line := range bytes.Lines(raw) {
			if !json.Valid(line) {
				t.Errorf("hook transcript is not plain JSONL")
				break
			}
		}
	})
	s.hookRunner = runner
	s.Close()
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	var hook map[string]any
	if err := json.Unmarshal(data, &hook); err != nil {
		t.Fatal(err)
	}
	got, present := hook["transcript_path"]
	if path == "" {
		if present {
			t.Fatalf("unpersisted hook got path %v", got)
		}
	} else if !checked || got != path {
		t.Fatalf("hook path=%v want=%q checked=%v", got, path, checked)
	}
}

func TestIdleLifecycleATIFPreservesTranscripts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		other bool
		link  func(string, string) error
	}{
		{"source", false, nil},
		{"source hard link", false, os.Link},
		{"source symlink", false, os.Symlink},
		{"another archive", true, nil},
		{"archive hard link", true, os.Link},
		{"archive symlink", true, os.Symlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := w3sub_writeATIFTranscript(t, root)
			target := src
			if tc.other {
				target, _ = transcripttest.SeedIdle(t, root, "other")
			}
			out := target
			if tc.link != nil {
				out = filepath.Join(root, "trajectory.json")
				if err := tc.link(target, out); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			exportErr := exportATIF(src, out, "")
			after, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("export changed transcript from %d bytes to %d: export=%v read=%v", len(before), len(after), exportErr, err)
			}
			if exportErr == nil {
				readExportedATIF(t, out)
			}
		})
	}
}

func TestIdleLifecycleATIFOverwritesPrivateExport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := w3sub_writeATIFTranscript(t, root)
	out := filepath.Join(root, "trajectory.json")
	if err := os.WriteFile(out, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exportATIF(src, out, ""); err != nil {
		t.Fatal(err)
	}
	if len(readExportedATIF(t, out).Steps) == 0 {
		t.Fatal("empty trajectory")
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("private export permissions widened to %v", info.Mode())
	}
	t.Run("read-only", func(t *testing.T) {
		testperm.RequireUnwritableDirEnforced(t)
		previous := []byte("{}")
		if err := os.WriteFile(out, previous, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(out, 0o400); err != nil {
			t.Fatal(err)
		}
		exportErr := exportATIF(src, out, "")
		after, err := os.ReadFile(out)
		if !errors.Is(exportErr, os.ErrPermission) || err != nil || !bytes.Equal(previous, after) {
			t.Fatalf("read-only export: export=%v read=%v, saved %d bytes, now %d", exportErr, err, len(previous), len(after))
		}
	})
}
