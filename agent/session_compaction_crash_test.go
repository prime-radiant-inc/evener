package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// A daemon can die at any byte of the write that records a compaction. Whatever
// is left of it, a restart resumes either the complete compaction or the
// history from before it, and records the next entry behind that history.
func TestCompactionCutShortByACrashResumesWholeOrNotAtAll(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "crash-in-commit-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-crash-summary\n[END SUMMARY]")}
	}, withStateDir(dir))
	if err := s.Rename("Crash fixture"); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		for _, turn := range []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("opaque question")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("opaque answer")),
		} {
			s.recordTurn(turn, turn)
		}
	}
	s.setPinnedNote("opaque note")

	path := s.TranscriptPath()
	read := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
		}
		return data
	}
	var before, whole []byte
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() { before = read() }
		cfg.beforeFoldSideEffectsFlush = func() { whole = read() }
	})
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 || len(whole) <= len(before) {
		t.Fatalf("the fold committed %d bytes behind %d", len(whole)-len(before), len(before))
	}

	cut := filepath.Join(t.TempDir(), "transcript.jsonl")
	// resume restarts on the first n bytes, records one entry and restarts
	// again: the histories both restarts see.
	resume := func(n int) (first, second []string) {
		t.Helper()
		if err := os.WriteFile(cut, whole[:n], 0o600); err != nil {
			t.Fatal(err)
		}
		texts := func(entries []transcript.Entry) []string {
			var out []string
			for _, turn := range ResumeHistory(entries) {
				out = append(out, string(turn.Kind)+turn.Message.Text())
			}
			return out
		}
		w, entries, err := transcript.OpenWriterForSession(cut, s.ID())
		if err != nil {
			t.Fatalf("cut at %d: %v", n, err)
		}
		next := schema.NewTurn(schema.TurnAssistant, llm.Assistant("opaque next"))
		if _, err := w.Record(next, transcript.RecordOptions{Door: transcript.DoorDeferred}); err != nil {
			t.Fatalf("cut at %d: %v", n, err)
		}
		_ = w.Close()
		w, reread, err := transcript.OpenWriterForSession(cut, s.ID())
		if err != nil {
			t.Fatalf("cut at %d: %v", n, err)
		}
		_ = w.Close()
		return texts(entries), texts(reread)
	}
	old, _ := resume(len(before))
	compacted, _ := resume(len(whole))
	if len(compacted) >= len(old) || !slices.Contains(compacted, old[len(old)-1]) {
		t.Fatalf("the fixture's fold kept no tail: %q of %q", compacted, old)
	}
	next := string(schema.TurnAssistant) + "opaque next"
	for n := len(before) + 1; n < len(whole); n++ {
		if whole[n-1] == '\n' {
			continue // looks the same as a commit that ends here
		}
		first, second := resume(n)
		if !slices.Equal(first, old) {
			t.Fatalf("cut %d bytes into a commit of %d: resumed %d turns %q, want the %d from before the compaction", n-len(before), len(whole)-len(before), len(first), first, len(old))
		}
		if !slices.Equal(second, append(slices.Clone(old), next)) {
			t.Fatalf("cut %d bytes into the commit: the entry recorded after the restart resumes behind %d turns, want %d", n-len(before), len(second)-1, len(old))
		}
	}
}
