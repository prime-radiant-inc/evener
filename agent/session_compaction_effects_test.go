package agent

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type failAfterCreateFile struct {
	afero.File
	writes int
}

func (f *failAfterCreateFile) Write(data []byte) (int, error) {
	if f.writes > 0 {
		return 0, errors.New("fixture-compaction-append-failure")
	}
	f.writes++
	return f.File.Write(data)
}

type failAfterCreateFS struct{ afero.Fs }

func (fs failAfterCreateFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &failAfterCreateFile{File: f}, nil
}

func TestFallbackCompactionWriteFailureStillResetsEnvironmentTracker(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "env-compaction-write-error", func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("unused")} }, withDir(t.TempDir()))
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriterWithFS(failAfterCreateFS{Fs: afero.NewMemMapFs()}, "/session.jsonl", transcript.Header{SessionID: s.id})
	if err != nil {
		t.Fatal(err)
	}
	s.attentionMu.Lock()
	s.mu.Lock()
	old := s.transcript
	s.transcript = writer
	s.recorder.Attach()
	s.mu.Unlock()
	s.attentionMu.Unlock()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	warnings := newChanCollector()
	go warnings.drain(s)
	s.handleCompactionTurn(schema.NewTurn(schema.TurnSummary, llm.Assistant("summary")))
	if s.envTracker.State().HasSent {
		t.Fatal("environment tracker retained a snapshot after compaction replaced history")
	}
	s.Close()
	<-warnings.done
	if !warnings.contains("fixture-compaction-append-failure") {
		t.Fatalf("compaction transcript write failure was not reported: %v", warnings.messages())
	}
}

func TestForceCompact_EnqueuesSingleTaskListReminder(t *testing.T) {
	t.Parallel()
	sess, _ := newCompactableSession(t)
	muteNoteElicitation(sess)
	if _, err := sess.getOrCreateTaskStore().Append([]taskpkg.TaskInput{{
		Type:        taskpkg.TaskTypeImplement,
		Description: "Fix compaction dedupe",
		Prompt:      "Ensure single task reminder",
	}}); err != nil {
		t.Fatalf("seed taskStore: %v", err)
	}

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.requestForceCompact("summarize earlier rounds"); err != nil {
		t.Fatalf("requestForceCompact: %v", err)
	}
	sess.applyPendingForceCompact(context.Background())

	sess.mu.Lock()
	queued := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	var taskReminders int
	for _, msg := range queued {
		if msg.Kind == events.SteeringKindTaskList {
			taskReminders++
		}
	}
	if taskReminders != 1 {
		t.Fatalf("ForceCompact enqueued %d SteeringKindTaskList reminders across checkpoint+summary layers, want 1", taskReminders)
	}

	sess.mu.Lock()
	sess.inbox.ReplaceSteering(nil)
	sess.mu.Unlock()
	sess.handleCompactionTurn(schema.NewTurn(schema.TurnUserInput, llm.User("ordinary turn")))
	sess.mu.Lock()
	afterNonCompaction := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	for _, msg := range afterNonCompaction {
		if msg.Kind == events.SteeringKindTaskList {
			t.Fatalf("non-compaction turn passed to handleCompactionTurn enqueued SteeringKindTaskList: %+v", msg)
		}
	}
}
