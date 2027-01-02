package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/llm"
)

// envctxFixedTime is the deterministic clock the injected envProbes seam
// reports, so a Snapshot's LocalDateHour never changes between calls within a
// test (the unchanged-environment fast path depends on that).
var envctxFixedTime = time.Date(2026, 8, 6, 14, 0, 0, 0, time.UTC)

// fixedEnvProbes returns the deterministic probe set a test needs when it
// asserts that no environment delta re-emits the block: the host clock may
// cross a local-hour boundary between two turns.
func fixedEnvProbes() *envctx.Probes {
	return &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}
}

// repeatFinalResponse builds n identical scripted "turn ends via communicate"
// steps, since fakeAdapter falls back to a bare-text (non-communicate)
// response once its steps list is exhausted, which the round loop rejects.
func repeatFinalResponse(n int, message string) []func(req llm.Request) llm.Response {
	steps := make([]func(req llm.Request) llm.Response, n)
	for i := range steps {
		steps[i] = func(llm.Request) llm.Response { return agenttest.FinalResponse(message) }
	}
	return steps
}

// newTestSessionForEnvctx builds a *Session with StateDir set (so meta.json
// persistence is exercised) and a deterministic envctx probe set injected via
// the testOnly.envProbes seam, mirroring newTestSession's pattern
// (subagents_test.go) plus a per-test StateDir. The default scripted
// adapter answers up to 4 model rounds (enough for every test in this file);
// pass withSteps(...) to override.
func newTestSessionForEnvctx(t *testing.T, opts ...sessionOpt) *Session {
	t.Helper()
	dir := t.TempDir()
	base := []sessionOpt{
		withDir(dir),
		withSteps(repeatFinalResponse(4, "ok")...),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			StateDir:         dir,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
				envProbes:           &envctx.Probes{Now: func() time.Time { return envctxFixedTime }},
			},
		}),
	}
	return newSession(t, append(base, opts...)...)
}

// sendOneUserInput drives one ProcessInput round to completion.
func sendOneUserInput(t *testing.T, s *Session, text string) {
	t.Helper()
	if _, err := s.ProcessInput(context.Background(), text, nil); err != nil {
		t.Fatalf("ProcessInput(%q): %v", text, err)
	}
}

// loadMetaForTest reloads the session's persisted meta.json from its state dir.
func loadMetaForTest(t *testing.T, s *Session) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(s.stateDir, s.id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	return meta
}

func countEnvironmentTurns(s *Session) int {
	n := 0
	for _, tn := range s.history {
		if tn.Kind == schema.TurnEnvironment {
			n++
		}
	}
	return n
}

func TestFirstUserTurnIsPrecededByEnvironmentContext(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	sendOneUserInput(t, s, "hello")

	turns := s.history
	var envIdx, userIdx = -1, -1
	for i, tn := range turns {
		switch tn.Kind {
		case schema.TurnEnvironment:
			envIdx = i
		case schema.TurnUserInput:
			userIdx = i
		}
	}
	if envIdx == -1 || userIdx == -1 || envIdx != userIdx-1 {
		t.Fatalf("want ENVIRONMENT immediately before USER_INPUT, got env=%d user=%d turns=%+v", envIdx, userIdx, turns)
	}
	if !strings.Contains(turns[envIdx].Message.Text(), "<environment_context>") {
		t.Fatalf("environment turn content: %q", turns[envIdx].Message.Text())
	}
}

func TestEnvironmentContextCrossesLiveEventBoundaryBeforeUserInput(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	sendOneUserInput(t, s, "hello")
	var kinds []events.EventKind
	for _, event := range drainPendingEvents(s) {
		kinds = append(kinds, event.Kind)
	}

	environment, user := -1, -1
	for i, kind := range kinds {
		if kind == events.EventEnvironment && environment == -1 {
			environment = i
		}
		if kind == events.EventUserInput && user == -1 {
			user = i
		}
	}
	if environment == -1 || user == -1 || environment >= user {
		t.Fatalf("live events must expose environment before user input: environment=%d user=%d kinds=%v", environment, user, kinds)
	}
}

func TestEnvironmentContextTranscriptFailureDoesNotPublishOrAdvanceTracker(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	initialEnvironmentTurns := countEnvironmentTurns(s)
	drainPendingEvents(s)
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{SessionID: s.id})
	if err != nil {
		t.Fatalf("create failing transcript: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	fs.fail = true
	s.mu.Lock()
	original := s.transcript
	if original != nil {
		t.Cleanup(func() { _ = original.Close() })
	}
	s.transcript = writer
	s.recorder.Attach()
	s.mu.Unlock()

	if err := s.maybeAppendEnvironmentContext(); err == nil {
		t.Fatal("environment append reported success over a failing transcript")
	}

	if got := countEnvironmentTurns(s); got != initialEnvironmentTurns {
		t.Fatalf("environment history turns = %d, want unchanged at %d after transcript failure", got, initialEnvironmentTurns)
	}
	if got := len(environmentTurnsInBytes(t, fs, "/session.jsonl")); got != 0 {
		t.Fatalf("failed environment append left %d durable environment turns, want 0", got)
	}
	for _, event := range drainPendingEvents(s) {
		if event.Kind == events.EventEnvironment {
			t.Fatal("transcript failure published an environment event")
		}
	}
	meta := loadMetaForTest(t, s)
	if meta.EnvContext != nil && meta.EnvContext.HasSent {
		t.Fatal("transcript failure advanced the persisted environment tracker")
	}

	fs.fail = false
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatalf("retry after a recovered transcript: %v", err)
	}
	if got := countEnvironmentTurns(s); got != initialEnvironmentTurns+1 {
		t.Fatalf("retry environment history turns = %d, want one emitted turn after failure", got)
	}
	var environmentEvents []events.SessionEvent
	for _, event := range drainPendingEvents(s) {
		if event.Kind == events.EventEnvironment {
			environmentEvents = append(environmentEvents, event)
		}
	}
	if len(environmentEvents) != 1 {
		t.Fatalf("retry published %d environment events, want 1", len(environmentEvents))
	}
	var retried schema.Turn
	for _, turn := range s.history {
		if turn.Kind == schema.TurnEnvironment {
			retried = turn
		}
	}
	if environmentEvents[0].Data.(events.EnvironmentData).TurnID != retried.StableTurnID {
		t.Fatalf("retry event stable ID = %q, durable turn ID = %q", environmentEvents[0].Data.(events.EnvironmentData).TurnID, retried.StableTurnID)
	}
	durable := environmentTurnsInBytes(t, fs, "/session.jsonl")
	if len(durable) != 1 {
		t.Fatalf("retry durable environment turns = %d, want exactly 1", len(durable))
	}
	if durable[0].StableTurnID != environmentEvents[0].Data.(events.EnvironmentData).TurnID {
		t.Fatalf("retry durable stable ID = %q, event stable ID = %q", durable[0].StableTurnID, environmentEvents[0].Data.(events.EnvironmentData).TurnID)
	}
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatalf("turn over an unchanged environment: %v", err)
	}
	if got := countEnvironmentTurns(s); got != initialEnvironmentTurns+1 {
		t.Fatalf("unchanged retry environment history turns = %d, want suppressed after success", got)
	}
}

func environmentTurnsInBytes(t *testing.T, fs afero.Fs, path string) []schema.Turn {
	t.Helper()
	var result []schema.Turn
	for _, turn := range transcriptTurnsInBytes(t, fs, path) {
		if turn.Kind == schema.TurnEnvironment {
			result = append(result, turn)
		}
	}
	return result
}

func transcriptTurnsInBytes(t *testing.T, fs afero.Fs, path string) []schema.Turn {
	t.Helper()
	contents, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read transcript bytes: %v", err)
	}
	var turns []schema.Turn
	for line := range bytes.SplitSeq(contents, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var record struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("decode record boundary: %v", err)
		}
		if record.Kind == "header" {
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatalf("decode transcript entry: %v", err)
		}
		turns = append(turns, entry.Turn)
	}
	return turns
}

func TestEnvironmentContextWriteFailureAbortsUserAcceptance(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{SessionID: s.id})
	if err != nil {
		t.Fatalf("create failing transcript: %v", err)
	}
	fs.fail = true
	t.Cleanup(func() { _ = writer.Close() })
	s.mu.Lock()
	original := s.transcript
	if original != nil {
		t.Cleanup(func() { _ = original.Close() })
	}
	s.transcript = writer
	s.recorder.Attach()
	before := len(s.history)
	s.mu.Unlock()

	if err := s.acceptUserInput(context.Background(), "must not reach model", nil, nil, false); err == nil {
		t.Fatal("acceptUserInput unexpectedly succeeded after environment transcript failure")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if snapshot := s.clientMutations.Snapshot(); snapshot.AcceptedTurns != uint64(s.turns) {
		t.Fatalf("accepted turns after environment write failure = %d, want %d", snapshot.AcceptedTurns, s.turns)
	}
	if len(s.history) != before {
		t.Fatalf("history length after environment write failure = %d, want %d", len(s.history), before)
	}
	for _, turn := range s.history {
		if turn.Kind == schema.TurnUserInput {
			t.Fatal("user input was appended despite environment durability failure")
		}
	}
}

func TestEnvironmentContextFailureRestoresPublicMutationClaimsForRetry(t *testing.T) {
	for _, kind := range []string{"direct", "start", "queue"} {
		t.Run(kind, func(t *testing.T) {
			s := newTestSessionForEnvctx(t, withSteps(repeatFinalResponse(2, "ok")...))
			s.cfg.MaxTurns = 1
			fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
			writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{SessionID: s.id})
			if err != nil {
				t.Fatalf("create transcript: %v", err)
			}
			t.Cleanup(func() { _ = writer.Close() })
			s.mu.Lock()
			original := s.transcript
			if original != nil {
				t.Cleanup(func() { _ = original.Close() })
			}
			s.transcript = writer
			s.recorder.Attach()
			s.mu.Unlock()
			fs.fail = true

			id := "retry-" + kind
			var run func() error
			switch kind {
			case "direct":
				run = func() error { _, err := s.ProcessInput(context.Background(), "retry direct", nil); return err }
			case "start":
				if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: "retry start"}}}); err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				run = func() error { _, _, err := s.ProcessClientMutationStart(context.Background(), nil); return err }
			case "queue":
				if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: "retry queue"}}}); err != nil {
					t.Fatalf("AcceptClientMutationQueue: %v", err)
				}
				run = func() error { _, _, err := s.ProcessPendingUserInput(context.Background(), nil); return err }
			}
			if err := run(); err == nil {
				t.Fatal("first attempt unexpectedly succeeded")
			}
			failed := s.clientMutations.Snapshot()
			if failed.AcceptedTurns != uint64(s.turns) {
				t.Fatalf("accepted turns after failed %s = %d, want %d", kind, failed.AcceptedTurns, s.turns)
			}
			for _, turn := range transcriptTurnsInBytes(t, fs, "/session.jsonl") {
				if turn.Kind == schema.TurnEnvironment || turn.Kind == schema.TurnUserInput {
					t.Fatalf("failed %s persisted %s", kind, turn.Kind)
				}
			}
			fs.fail = false
			if err := run(); err != nil {
				t.Fatalf("retry %s: %v", kind, err)
			}
			if got := countEnvironmentTurns(s); got != 1 {
				t.Fatalf("retry %s environment turns = %d, want 1", kind, got)
			}
			inputCount := 0
			for _, turn := range s.history {
				if turn.Kind == schema.TurnUserInput {
					inputCount++
				}
			}
			if inputCount != 1 {
				t.Fatalf("retry %s user input turns = %d, want 1", kind, inputCount)
			}
			var durableKinds []schema.TurnKind
			for _, turn := range transcriptTurnsInBytes(t, fs, "/session.jsonl") {
				if turn.Kind == schema.TurnEnvironment || turn.Kind == schema.TurnUserInput {
					durableKinds = append(durableKinds, turn.Kind)
				}
			}
			if len(durableKinds) != 2 || durableKinds[0] != schema.TurnEnvironment || durableKinds[1] != schema.TurnUserInput {
				t.Fatalf("retry %s durable input sequence = %v, want environment then exactly one user input", kind, durableKinds)
			}
		})
	}
}

func TestSecondUserTurnEmitsNoEnvironmentContextWhenUnchanged(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	sendOneUserInput(t, s, "hello")
	sendOneUserInput(t, s, "again")

	if count := countEnvironmentTurns(s); count != 1 {
		t.Fatalf("unchanged environment must emit exactly once, got %d", count)
	}
}

func TestEnvContextStatePersistsToMeta(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	sendOneUserInput(t, s, "hello")
	meta := loadMetaForTest(t, s)
	if meta.EnvContext == nil || !meta.EnvContext.HasSent {
		t.Fatalf("EnvContext not persisted: %+v", meta.EnvContext)
	}
}

// TestCompactionResetsEnvironmentContextTracker: a CHECKPOINT/SUMMARY turn
// folds the earlier ENVIRONMENT turn out of the model-visible history, so the
// tracker must forget what it last reported. Without the reset, the next user
// turn would stay silent (the collector observes the same unchanged
// environment) even though the model can no longer see any environment_context
// block at all — the controller ruling this test pins.
func TestCompactionResetsEnvironmentContextTracker(t *testing.T) {
	t.Parallel()
	okStep := func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }
	steps := []func(req llm.Request) llm.Response{
		okStep, // ProcessInput "hello"
		func(llm.Request) llm.Response { return agenttest.FinalResponse("forced summary") }, // Compact's L4 summarize call
		okStep, // ProcessInput "again"
	}
	s := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, s, "hello")
	if countEnvironmentTurns(s) != 1 {
		t.Fatalf("setup: want exactly one ENVIRONMENT turn before compaction, got %d: %+v", countEnvironmentTurns(s), s.history)
	}

	// Fold everything but the last turn away, guaranteeing the ENVIRONMENT
	// turn (near the front of history) gets compacted out.
	s.contextMgr.PreserveRecentTurns = 1
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if countEnvironmentTurns(s) != 0 {
		t.Fatalf("compaction should have folded away the ENVIRONMENT turn, still have %d: %+v", countEnvironmentTurns(s), s.history)
	}

	sendOneUserInput(t, s, "again")

	if count := countEnvironmentTurns(s); count != 1 {
		t.Fatalf("want a fresh full ENVIRONMENT turn after compaction, got %d: %+v", count, s.history)
	}
	meta := loadMetaForTest(t, s)
	if meta.EnvContext == nil || !meta.EnvContext.HasSent {
		t.Fatalf("post-compaction EnvContext not re-persisted: %+v", meta.EnvContext)
	}
}

// TestSession_MaybeAppendEnvironmentContext_NoRaceWithCompact hammers
// maybeAppendEnvironmentContext (reads envTracker, mutates it via RenderDiff)
// on one goroutine concurrently with resetEnvContextTrackerLocked (reassigns
// envTracker) on another — the exact pair the reviewer flagged: Session.Compact
// can reach the reset on a caller's own goroutine with no idle gate, racing the
// turn goroutine's maybeAppendEnvironmentContext. RED under -race before both
// sides took the locks around the tracker touch; GREEN after.
//
// The reset side is driven through the production sequence rather than a
// helper of its own: attentionMu then mu around resetEnvContextTrackerLocked,
// then the autosave outside both, which is exactly what handleCompactionTurn's
// CHECKPOINT/SUMMARY branch (session_namer.go) and publishFoldTransaction's
// foldCommit.resetEnvContextTrackerLocked do. Calling those two callers
// outright would drag in a transcript write, the compaction-turn effects and
// the async namer — unbounded work this race test has no use for.
//
// The append side calls maybeAppendEnvironmentContext directly rather than
// going through ProcessInput/Compact's full machinery: routing through
// Compact() (which unconditionally writes s.contextMgr.Meta, same as every
// per-round ManageContext call inside ProcessInput) surfaces a SEPARATE,
// pre-existing data race on contextMgr.Meta that predates this task and is out
// of its scope — see task-5-report.md's fix-round addendum. Calling the two
// sides directly isolates exactly the envTracker race under test without also
// tripping that unrelated one.
func TestSession_MaybeAppendEnvironmentContext_NoRaceWithCompact(t *testing.T) {
	if !raceDetectorEnabled {
		t.Skip("race-detector stress test; run with -race")
	}
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var hammer sync.WaitGroup
	hammer.Go(func() {
		for range 5000 {
			// The hammer races the append against the fold reset to drive the
			// tracker's locking; which attempts win and which report a failure
			// is the race under test, so the results are deliberately dropped.
			_ = sess.maybeAppendEnvironmentContext()
		}
	})
	hammer.Go(func() {
		for range 5000 {
			sess.attentionMu.Lock()
			sess.mu.Lock()
			changed := sess.resetEnvContextTrackerLocked()
			sess.mu.Unlock()
			sess.attentionMu.Unlock()
			if changed {
				sess.maybeAutoSave()
			}
		}
	})
	hammer.Wait()
}

// TestRestoredSessionWithMatchingEnvContextStaysSilent: a session persists
// EnvContext after its first turn, closes, and is restored against the SAME
// execution environment (same cwd, sandbox, and — via the fixed envProbes
// clock — the same observed date). The restored session's next turn must
// observe an unchanged environment and emit no ENVIRONMENT turn at all.
func TestRestoredSessionWithMatchingEnvContextStaysSilent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	probes := &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}
	testCfg := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, envProbes: probes}

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", repeatFinalResponse(2, "ok")...))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testCfg,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if countEnvironmentTurns(sess) != 1 {
		t.Fatalf("setup: want exactly one ENVIRONMENT turn, got %d: %+v", countEnvironmentTurns(sess), sess.history)
	}
	sess.Close()

	meta := loadMetaForTest(t, sess)
	if meta.EnvContext == nil || !meta.EnvContext.HasSent {
		t.Fatalf("setup: EnvContext not persisted: %+v", meta.EnvContext)
	}

	c2 := llm.NewClient()
	c2.Register(newFakeAdapter("openai", repeatFinalResponse(2, "ok")...))
	restored, err := RestoreSessionFromMetaWithConfig(c2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir: dir,
		testOnly: testCfg,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if _, err := restored.ProcessInput(context.Background(), "again", nil); err != nil {
		t.Fatalf("ProcessInput after restore: %v", err)
	}
	// The restored history already carries the ONE ENVIRONMENT turn from
	// before Close (restored verbatim from the transcript): a matching
	// environment on the "again" turn must not add a second one.
	if count := countEnvironmentTurns(restored); count != 1 {
		t.Fatalf("restored session with a matching environment must stay silent (want the original 1, no new one), got %d ENVIRONMENT turns: %+v", count, restored.history)
	}
}

// TestRestoredSessionReconcilesDurableEnvironmentAfterStaleMeta exercises the
// crash window after the ENVIRONMENT transcript append but before meta.json's
// EnvContext checkpoint. Restore must seed the tracker from the durable entry
// so the next unchanged turn does not append a duplicate block.
func TestRestoredSessionReconcilesDurableEnvironmentAfterStaleMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	probes := &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}
	testCfg := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, envProbes: probes}

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", repeatFinalResponse(1, "ok")...))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testCfg,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if countEnvironmentTurns(sess) != 1 {
		t.Fatalf("setup: want one durable environment turn, got %d", countEnvironmentTurns(sess))
	}
	meta := loadMetaForTest(t, sess)
	meta.EnvContext = &envctx.State{}
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("save stale meta: %v", err)
	}
	sess.Close()

	c2 := llm.NewClient()
	c2.Register(newFakeAdapter("openai", repeatFinalResponse(1, "ok")...))
	restored, err := RestoreSessionFromMetaWithConfig(c2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir: dir,
		testOnly: testCfg,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()
	if _, err := restored.ProcessInput(context.Background(), "again", nil); err != nil {
		t.Fatalf("ProcessInput after restore: %v", err)
	}
	if count := countEnvironmentTurns(restored); count != 1 {
		t.Fatalf("stale EnvContext duplicated durable environment: got %d turns, want original 1", count)
	}
}

// TestRestoredSessionWithNilEnvContextReemitsFullBlock: a session closed
// before ever processing a turn persists a nil EnvContext (predating the
// feature is the same shape: no prior report to be silent about). The
// restored session's first turn must re-emit a full ENVIRONMENT block, the
// same as a brand-new session's first turn.
func TestRestoredSessionWithNilEnvContextReemitsFullBlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	probes := &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}
	testCfg := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, envProbes: probes}

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testCfg,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.Close() // Closed without ever processing a turn: meta.EnvContext stays nil.

	meta := loadMetaForTest(t, sess)
	if meta.EnvContext != nil {
		t.Fatalf("setup: expected nil EnvContext before any turn, got %+v", meta.EnvContext)
	}

	c2 := llm.NewClient()
	c2.Register(newFakeAdapter("openai", repeatFinalResponse(1, "ok")...))
	restored, err := RestoreSessionFromMetaWithConfig(c2, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir: dir,
		testOnly: testCfg,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if _, err := restored.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput after restore: %v", err)
	}
	if count := countEnvironmentTurns(restored); count != 1 {
		t.Fatalf("restored session with nil EnvContext must re-emit a full block, got %d: %+v", count, restored.history)
	}
	restoredMeta := loadMetaForTest(t, restored)
	if restoredMeta.EnvContext == nil || !restoredMeta.EnvContext.HasSent {
		t.Fatalf("EnvContext not persisted after restore re-emit: %+v", restoredMeta.EnvContext)
	}
}

func TestEnvironmentContextResetIsAtomicWithFoldPublication(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "env-fold-provider", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nSaved work summary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir(), testOnly: testConfig{
		envProbes: &envctx.Probes{Now: func() time.Time { return envctxFixedTime }},
	}}))
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if got := countEnvironmentTurns(s); got != 1 {
		t.Fatalf("initial environment turns = %d, want 1", got)
	}
	seedNumberedSessionHistory(t, s, 12)
	s.contextMgr.PreserveRecentTurns = 1

	parked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			close(parked)
			<-release
		}
	})
	done := make(chan struct{})
	var compactErr error
	go func() {
		defer close(done)
		compactErr = s.Compact(context.Background())
	}()
	t.Cleanup(func() { unblock(); <-done })
	select {
	case <-parked:
	case <-done:
		t.Fatalf("Compact returned before publication barrier: %v", compactErr)
	}
	if got := countEnvironmentTurns(s); got != 0 {
		t.Fatalf("fold retained %d environment turns, want folded prefix removed", got)
	}
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if got := countEnvironmentTurns(s); got != 1 {
		t.Fatalf("published fold must permit fresh environment before deferred flush: got %d turns", got)
	}
	var environmentID string
	for _, turn := range currentHistory(t, s) {
		if turn.Kind == schema.TurnEnvironment {
			environmentID = turn.StableTurnID
		}
	}
	unblock()
	<-done
	if compactErr != nil {
		t.Fatal(compactErr)
	}
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if got := countEnvironmentTurns(s); got != 1 {
		t.Fatalf("deferred fold flush reset the fresh tracker: got %d environment turns", got)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var durableEnvironmentIDs []string
	for _, turn := range ResumeHistory(data.Entries) {
		if turn.Kind == schema.TurnEnvironment {
			durableEnvironmentIDs = append(durableEnvironmentIDs, turn.StableTurnID)
		}
	}
	if len(durableEnvironmentIDs) != 1 || durableEnvironmentIDs[0] != environmentID {
		t.Fatalf("reloaded environment IDs = %v, want exactly %s", durableEnvironmentIDs, environmentID)
	}
	meta := loadMetaForTest(t, s)
	if meta.EnvContext == nil || !meta.EnvContext.HasSent {
		t.Fatalf("fresh environment tracker not persisted: %+v", meta.EnvContext)
	}
}

func TestEnvironmentContextPreservedRecentTailStaysSilentAfterCompact(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "env-preserved-tail", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{envProbes: &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}}}))
	seedNumberedSessionHistory(t, s, 6)
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	s.contextMgr.PreserveRecentTurns = 2
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := countEnvironmentTurns(s)
	if before != 1 {
		t.Fatalf("compaction retained %d environment turns, want 1", before)
	}
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if got := countEnvironmentTurns(s); got != before {
		t.Fatalf("preserved environment tracker emitted duplicate: before=%d after=%d", before, got)
	}
}

func TestEnvironmentContextRemovedFullBlockResetsAgainstRetainedChangedBlock(t *testing.T) {
	t.Parallel()
	now := envctxFixedTime
	s := newTestSessionForEnvctx(t, withConfig(SessionConfig{testOnly: testConfig{envProbes: &envctx.Probes{Now: func() time.Time { return now }}}}))
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	oldID := ""
	for _, turn := range s.history {
		if turn.Kind == schema.TurnEnvironment {
			oldID = turn.StableTurnID
		}
	}
	seedNumberedSessionHistory(t, s, 8)
	now = now.Add(time.Hour)
	setProfile := func(model string) { s.mu.Lock(); s.profile = NewOpenAIProfile(model); s.mu.Unlock() }
	setProfile("gpt-5.2-b") // a runtime fact newer than the prompt
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	changedID := s.history[len(s.history)-1].StableTurnID
	if countEnvironmentTurns(s) != 2 || changedID == "" || changedID == oldID {
		t.Fatal("changed observation did not append a distinct environment turn")
	}
	s.contextMgr.PreserveRecentTurns = 2
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if oldID == "" {
		t.Fatal("missing original environment identity")
	}
	var retainedIDs []string
	for _, turn := range s.history {
		if turn.Kind == schema.TurnEnvironment {
			retainedIDs = append(retainedIDs, turn.StableTurnID)
		}
	}
	if len(retainedIDs) != 1 || retainedIDs[0] != changedID {
		t.Fatalf("retained environment IDs = %v, want only changed turn %s (old %s)", retainedIDs, changedID, oldID)
	}
	before := countEnvironmentTurns(s)
	setProfile("gpt-5.2") // switching back is a change the prompt never stated
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if b := lastTurnOfKind(t, s, schema.TurnEnvironment).Message.Text(); countEnvironmentTurns(s) != before+1 || !strings.Contains(b, "model: gpt-5.2\n") {
		t.Fatalf("retained runtime diff did not report the switch back: before=%d after=%d\n%s", before, countEnvironmentTurns(s), b)
	}
}

func TestEnvironmentContextFirstAppendBetweenFoldSnapshotAndPublicationStaysSilent(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	s := newScriptedSummaryCompactSession(t, "env-merge-tail", func(llm.Request) llm.Response {
		once.Do(func() { close(started) })
		<-release
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{envProbes: &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}}}))
	t.Cleanup(releaseProvider)
	seedNumberedSessionHistory(t, s, 12)
	s.contextMgr.PreserveRecentTurns = 1
	done := make(chan error, 1)
	go func() { done <- s.Compact(context.Background()) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Compact returned before provider barrier: %v", err)
	}
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	releaseProvider()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	before := countEnvironmentTurns(s)
	if before != 1 {
		t.Fatalf("compaction retained %d merged environment turns, want 1", before)
	}
	if err := s.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if countEnvironmentTurns(s) != before {
		t.Fatalf("merged environment duplicated after fold: before=%d after=%d", before, countEnvironmentTurns(s))
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, turn := range ResumeHistory(data.Entries) {
		if turn.Kind == schema.TurnEnvironment {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("reloaded environment turns = %d, want 1", got)
	}
}

func launchFactSession(t *testing.T, dir, provenance string) *Session {
	return newSession(t, withDir(dir), withSteps(repeatFinalResponse(8, "ok")...), withConfig(SessionConfig{
		StateDir: dir, CommitProvenance: provenance, AgentsDocPath: filepath.Join(dir, "AGENTS.md"),
		testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true, envProbes: &envctx.Probes{Now: func() time.Time { return envctxFixedTime }}},
	}))
}
func TestEnvironmentBlockStatesRuntimeFactsOnce(t *testing.T) {
	t.Parallel()
	s := launchFactSession(t, t.TempDir(), "coauthor")
	sendOneUserInput(t, s, "hello")
	if b := lastTurnOfKind(t, s, schema.TurnEnvironment).Message.Text(); !strings.Contains(b, "cwd: ") || strings.Contains(b, "model: ") || strings.Contains(b, "cutoff: ") || strings.Contains(b, "trailer: ") || strings.Contains(b, "dir: ") || strings.Contains(b, "tools: ") || strings.Contains(b, "skills: ") {
		t.Fatalf("first block restated the prompt or lost the environment: %q", b)
	}
	s.Close()
	restore := func(id string) *Session {
		r := restoreQueuePersistTestSessionWith(t, s.stateDir, id, RestoreSessionConfig{CommitProvenance: "off", testOnly: s.cfg.testOnly})
		r.client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "resumed")...))
		t.Cleanup(r.Close)
		return r
	}
	first := restore(s.ID())
	sendOneUserInput(t, first, "resume")
	if b := lastTurnOfKind(t, first, schema.TurnEnvironment).Message.Text(); !strings.Contains(b, "commit trailer: (disabled)") {
		t.Fatalf("opting out recorded no disable:\n%s", b)
	}
	second := restore(first.ID())
	settled := countEnvironmentTurns(second)
	sendOneUserInput(t, second, "resume again")
	if countEnvironmentTurns(second) != settled {
		t.Fatal("second restore appended an environment turn")
	}
	second.attentionMu.Lock()
	second.mu.Lock()
	second.profile, second.cfg.CommitProvenance = NewOpenAIProfile("gpt-5.2-changed"), "off"
	second.resetEnvContextTrackerLocked()
	second.mu.Unlock()
	second.attentionMu.Unlock()
	if err := second.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if b := lastTurnOfKind(t, second, schema.TurnEnvironment).Message.Text(); !strings.Contains(b, "model: gpt-5.2-changed") || strings.Contains(b, "knowledge cutoff: ") {
		t.Fatalf("post-compaction block is not a launch-relative diff:\n%s", b)
	}
	fresh := launchFactSession(t, t.TempDir(), "")
	fresh.mu.Lock()
	fresh.toolAdvert = fresh.toolAdvert.Rebuilt(append(fresh.toolAdvert.Definitions(), llm.ToolDefinition{Name: "update_goal"}), fresh.toolAdvert.DeferredFull)
	fresh.mu.Unlock()
	fresh.acceptContinuationInput(context.Background(), "keep going", "")
	if b, n := lastTurnOfKind(t, fresh, schema.TurnEnvironment).Message.Text(), len(fresh.history); !strings.Contains(b, "added tools: update_goal") ||
		fresh.history[n-2].Kind != schema.TurnEnvironment || fresh.history[n-1].Kind != schema.TurnSteering {
		t.Fatalf("a tool that became callable crossed no turn, or the driving prompt is not last:\n%s", b)
	}
	steady := countEnvironmentTurns(fresh)
	fresh.acceptContinuationInput(context.Background(), "keep going", "")
	if countEnvironmentTurns(fresh) != steady {
		t.Fatal("an unchanged continuation appended an environment turn")
	}
	fresh.Close()
	forkID, err := AsideSession(fresh.stateDir, fresh.ID())
	if err != nil {
		t.Fatalf("AsideSession: %v", err)
	}
	aside := restoreQueuePersistTestSessionWith(t, fresh.stateDir, forkID, RestoreSessionConfig{testOnly: fresh.cfg.testOnly})
	aside.client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "aside")...))
	t.Cleanup(aside.Close)
	before := len(aside.history)
	if err := aside.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if n := len(aside.history); n > before && strings.Contains(aside.history[n-1].Message.Text(), "added tools: ") {
		t.Fatalf("the aside re-announced launch tools as added:\n%s", aside.history[n-1].Message.Text())
	}
}

func TestOneShotResumeFromPersistentSessionEmitsRunLifetimeDiff(t *testing.T) {
	t.Parallel()
	s := launchFactSession(t, t.TempDir(), "")
	sendOneUserInput(t, s, "hello")
	if b := lastTurnOfKind(t, s, schema.TurnEnvironment).Message.Text(); strings.Contains(b, "run lifetime:") {
		t.Fatalf("fresh persistent session restated run lifetime:\n%s", b)
	}
	launchPrompt := s.cachedSystemPrompt
	s.Close()

	// Resuming with TurnEndsProcess=true emits run lifetime diff once while
	// keeping the launch prompt byte-identical.
	oneShot := restoreQueuePersistTestSessionWith(t, s.stateDir, s.ID(), RestoreSessionConfig{
		TurnEndsProcess: true,
		testOnly:        s.cfg.testOnly,
	})
	oneShot.client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "resumed")...))
	t.Cleanup(oneShot.Close)
	sendOneUserInput(t, oneShot, "one shot input")
	if oneShot.cachedSystemPrompt != launchPrompt {
		t.Fatal("one-shot resume mutated launch system prompt")
	}
	b := lastTurnOfKind(t, oneShot, schema.TurnEnvironment).Message.Text()
	if !strings.Contains(b, "run lifetime: one-shot") {
		t.Fatalf("one-shot resume did not emit run lifetime diff:\n%s", b)
	}
	countAfterFirst := countEnvironmentTurns(oneShot)
	sendOneUserInput(t, oneShot, "second one shot input")
	if countEnvironmentTurns(oneShot) != countAfterFirst {
		t.Fatalf("second turn re-emitted run lifetime: got %d, want %d", countEnvironmentTurns(oneShot), countAfterFirst)
	}
	oneShot.Close()

	// Legacy baselineless persistent session resumed via one-shot also receives
	// the run lifetime correction once.
	legacy := launchFactSession(t, t.TempDir(), "")
	legacy.Close()
	legacyMeta, err := schema.LoadSessionMeta(legacy.stateDir, legacy.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta(legacy): %v", err)
	}
	legacyMeta.LaunchEnvBaseline = envctx.Snapshot{}
	legacyMeta.EnvContext = nil
	if err := schema.SaveSessionMeta(legacy.stateDir, legacyMeta); err != nil {
		t.Fatalf("SaveSessionMeta(legacy): %v", err)
	}
	legacyOneShot := restoreQueuePersistTestSessionWith(t, legacy.stateDir, legacy.ID(), RestoreSessionConfig{
		TurnEndsProcess: true,
		testOnly:        legacy.cfg.testOnly,
	})
	legacyOneShot.client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "legacy")...))
	t.Cleanup(legacyOneShot.Close)
	sendOneUserInput(t, legacyOneShot, "legacy one shot")
	lb := lastTurnOfKind(t, legacyOneShot, schema.TurnEnvironment).Message.Text()
	if !strings.Contains(lb, "run lifetime: one-shot") {
		t.Fatalf("legacy baselineless one-shot resume did not emit run lifetime:\n%s", lb)
	}
	beforeSecond := countEnvironmentTurns(legacyOneShot)
	sendOneUserInput(t, legacyOneShot, "legacy second")
	if countEnvironmentTurns(legacyOneShot) != beforeSecond {
		t.Fatalf("legacy second turn re-emitted environment: got %d, want %d", countEnvironmentTurns(legacyOneShot), beforeSecond)
	}
}

func TestCompactedGitSessionResumedOutsideGitReportsNoRepo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		mutateMeta func(m *schema.SessionMeta)
	}{
		{name: "current-baseline"},
		{
			name: "6968-nonempty-baseline-empty-git-branch",
			mutateMeta: func(m *schema.SessionMeta) {
				m.LaunchEnvBaseline.GitBranch = ""
				m.EnvInfo.GitBranch = "main"
			},
		},
		{
			name: "legacy-saved-once-outside-git",
			mutateMeta: func(m *schema.SessionMeta) {
				m.LaunchEnvBaseline.GitBranch = ""
				m.EnvInfo.GitBranch = ""
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gitDir := t.TempDir()
			gittest.Run(t, gitDir, "init")
			if err := os.WriteFile(filepath.Join(gitDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
				t.Fatalf("write README.md: %v", err)
			}
			gittest.Run(t, gitDir, "add", "README.md")
			gittest.Run(t, gitDir, "commit", "-m", "initial")

			stateDir := t.TempDir()
			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", repeatFinalResponse(4, "ok")...))
			gitEnv := execenv.NewLocalExecutionEnvironment(gitDir)
			gitProbes := fixedEnvProbes()
			gitProbes.GitBranch = func(cwd string) string { return workspace.SnapshotGitBranch(gitEnv, cwd, gitExecTimeout) }
			s, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), gitEnv, SessionConfig{
				StateDir: stateDir,
				testOnly: testConfig{noSyncJobStore: true, envProbes: gitProbes},
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			sendOneUserInput(t, s, "in git")
			muteNoteElicitation(s)
			s.contextMgr.SummarizeThreshold = 2.0
			s.contextMgr.PreserveRecentTurns = 0
			if err := s.Compact(context.Background()); err != nil {
				t.Fatalf("Compact: %v", err)
			}
			id := s.ID()
			s.Close()

			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				t.Fatalf("LoadSessionMeta: %v", err)
			}
			if tc.mutateMeta != nil {
				tc.mutateMeta(&meta)
			}
			nonGitDir := t.TempDir()
			rClient := llm.NewClient()
			rClient.Register(newFakeAdapter("openai", repeatFinalResponse(16, "resumed")...))
			nonGitEnv := execenv.NewLocalExecutionEnvironment(nonGitDir)
			nonGitProbes := fixedEnvProbes()
			nonGitProbes.GitBranch = func(cwd string) string { return workspace.SnapshotGitBranch(nonGitEnv, cwd, gitExecTimeout) }
			r, err := RestoreSessionFromMetaWithConfig(rClient, NewOpenAIProfile("gpt-5.2"), nonGitEnv, meta, RestoreSessionConfig{
				StateDir: stateDir,
				testOnly: testConfig{noSyncJobStore: true, envProbes: nonGitProbes},
			})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer r.Close()
			sendOneUserInput(t, r, "outside git")
			if b := lastTurnOfKind(t, r, schema.TurnEnvironment).Message.Text(); !strings.Contains(b, "git branch: (not in a git repository)") {
				t.Fatalf("compacted git session resumed outside git missing git branch placeholder:\n%s", b)
			}
			settled := countEnvironmentTurns(r)
			sendOneUserInput(t, r, "still outside git")
			if countEnvironmentTurns(r) != settled {
				t.Fatalf("second turn outside git re-emitted environment block: got %d, want %d", countEnvironmentTurns(r), settled)
			}

			// Compact again after resuming outside git: resetEnvContextTrackerLocked
			// must still preserve the launch GitBranch on s.launchEnvBaseline.
			muteNoteElicitation(r)
			r.contextMgr.SummarizeThreshold = 2.0
			r.contextMgr.PreserveRecentTurns = 0
			if err := r.Compact(context.Background()); err != nil {
				t.Fatalf("Compact after resume: %v", err)
			}
			if err := r.maybeAppendEnvironmentContext(); err != nil {
				t.Fatalf("maybeAppendEnvironmentContext after resume compact: %v", err)
			}
			if b := lastTurnOfKind(t, r, schema.TurnEnvironment).Message.Text(); !strings.Contains(b, "git branch: (not in a git repository)") {
				t.Fatalf("post-compaction replacement outside git missing git branch placeholder:\n%s", b)
			}
			afterCompact := countEnvironmentTurns(r)
			sendOneUserInput(t, r, "after post-resume compact")
			if countEnvironmentTurns(r) != afterCompact {
				t.Fatalf("unchanged turn after post-resume compact re-emitted environment block: got %d, want %d", countEnvironmentTurns(r), afterCompact)
			}
		})
	}
}

type snapshotCountingEnv struct {
	root             string
	gitSnapshotCalls int
	commands         []string
}

func (e *snapshotCountingEnv) Initialize() error        { return nil }
func (e *snapshotCountingEnv) Cleanup()                 {}
func (e *snapshotCountingEnv) WorkingDirectory() string { return e.root }
func (e *snapshotCountingEnv) Platform() string         { return "linux" }
func (e *snapshotCountingEnv) OSVersion() string        { return "test" }
func (e *snapshotCountingEnv) ReadFile(string, *int, *int) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) WriteFile(string, string) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) EditFile(string, string, string, bool) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) FileExists(string) bool { return false }
func (e *snapshotCountingEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, nil
}
func (e *snapshotCountingEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", nil
}
func (e *snapshotCountingEnv) ListDirectory(string, int) ([]execenv.DirEntry, error) {
	return nil, nil
}
func (e *snapshotCountingEnv) ExecCommand(_ context.Context, command string, _ int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	e.commands = append(e.commands, command)
	if isGitSnapshotCommand(command) {
		e.gitSnapshotCalls++
	}
	return execenv.ExecResult{ExitCode: 1}, nil
}

func isGitSnapshotCommand(command string) bool {
	switch command {
	case "git rev-parse --is-inside-work-tree",
		"git rev-parse --abbrev-ref HEAD",
		"git -c core.fsmonitor=false status --porcelain",
		"git log -n 5 --pretty=format:%h%x20%s",
		"git remote get-url origin":
		return true
	default:
		return false
	}
}

func TestNewSession_TestConfigCanSkipGitSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	env := &snapshotCountingEnv{root: dir}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	if env.gitSnapshotCalls != 0 {
		t.Fatalf("git snapshot calls = %d, want 0 when git snapshot is skipped; commands=%v", env.gitSnapshotCalls, env.commands)
	}
	if sess.envInfo.IsGitRepo {
		t.Fatal("envInfo.IsGitRepo = true, want false when git snapshot is skipped")
	}
}

type sessionFakeWorker struct {
	exited atomic.Bool
	killed atomic.Bool
	exitCh chan struct{}
	once   sync.Once
}

func newSessionCodeWorkerPoolForTest(t *testing.T) (*codemode.WorkerPool, func() []*sessionFakeWorker) {
	t.Helper()
	var mu sync.Mutex
	var workers []*sessionFakeWorker

	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		BuildID: "session-pool-test",
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			errR, errW := io.Pipe()
			fw := &sessionFakeWorker{exitCh: make(chan struct{})}
			stop := func() {
				fw.once.Do(func() {
					_ = inR.Close()
					_ = inW.Close()
					_ = outW.Close()
					_ = errW.Close()
				})
			}
			go func() {
				defer func() {
					stop()
					fw.exited.Store(true)
					close(fw.exitCh)
				}()
				fr := codemodewire.NewFrameReader(inR, codemodewire.MaxFrameBytes)
				initFrame, err := fr.ReadFrame()
				if err != nil {
					return
				}
				var payload codemodewire.InitPayload
				_ = codemodewire.DecodePayload(initFrame, &payload)
				ready, _ := codemodewire.NewFrame(codemodewire.FrameReady, initFrame.WorkerEpoch, 0, initFrame.ReqID, codemodewire.ReadyPayload{
					OK:              true,
					ProtocolVersion: codemodewire.ProtocolVersion,
					BuildID:         payload.BuildID,
				})
				if err := codemodewire.WriteFrame(outW, ready); err != nil {
					return
				}
				for {
					f, err := fr.ReadFrame()
					if err != nil || f.Type == codemodewire.FrameShutdown {
						return
					}
				}
			}()
			mu.Lock()
			workers = append(workers, fw)
			mu.Unlock()
			return &execenv.PipeHandle{
				Stdin:  inW,
				Stdout: outR,
				Stderr: errR,
				Wait: func() (int, error) {
					<-fw.exitCh
					return 0, nil
				},
				Kill: func() {
					fw.killed.Store(true)
					stop()
				},
			}, nil
		},
	})
	t.Cleanup(pool.Close)
	return pool, func() []*sessionFakeWorker {
		mu.Lock()
		defer mu.Unlock()
		return append([]*sessionFakeWorker(nil), workers...)
	}
}

func TestCodeWorkerPool_InProcessLeaseIgnoresHostRSS(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const buildID = "in-process"
		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			BuildID: buildID,
			SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
				return spawnAgentTestCodeWorker(buildID, nil), nil
			},
			RSSProbe: func(int) (int64, error) { return codemode.DefaultRSSCeilingBytes + 1, nil },
		})
		defer pool.Close()
		lease, err := pool.AcquireWithInit(t.Context(), "session", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()

		time.Sleep(codemode.DefaultWatchdogInterval)
		synctest.Wait()
		if lease.RSSKilled() {
			t.Fatal("host memory usage killed an in-process worker")
		}
	})
}

func TestWorkerPool_ClosedOnBothCloseTerminalAndReleaseForRetirement(t *testing.T) {
	t.Parallel()

	t.Run("closeTerminal", func(t *testing.T) {
		t.Parallel()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		root, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			codeWorkerPool: pool,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		lease, err := root.codeMode.Pool().AcquireWithInit(context.Background(), root.ID(), nil)
		if err != nil {
			t.Fatalf("AcquireWithInit: %v", err)
		}
		lease.Release()
		if len(getWorkers()) != 1 {
			t.Fatalf("spawned workers before Close = %d, want 1", len(getWorkers()))
		}

		root.Close()

		if !pool.Closed() {
			t.Fatal("expected codeWorkerPool to be closed after Close()")
		}
		for i, w := range getWorkers() {
			if !w.exited.Load() {
				t.Fatalf("worker %d did not exit on Close()", i)
			}
		}
	})

	t.Run("releaseForRetirement", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		root := newQueuePersistTestSession(t, dir)
		if root.codeMode.Pool() != nil {
			root.codeMode.Pool().Close()
		}
		root.codeMode = newCodeModeRuntime(root, pool, true)

		lease, err := root.codeMode.Pool().AcquireWithInit(context.Background(), root.ID(), nil)
		if err != nil {
			t.Fatalf("AcquireWithInit: %v", err)
		}
		lease.Release()

		c, err := NewRetirementController(0, clock.Real())
		if err != nil {
			t.Fatalf("NewRetirementController: %v", err)
		}
		if err := c.AttachRoot(root); err != nil {
			t.Fatalf("AttachRoot: %v", err)
		}
		claim, _, err := c.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("TryClaim: claim=%v err=%v", claim, err)
		}
		prepared, err := c.Prepare(context.Background(), claim)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if err := c.Commit(claim); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if err := c.DrainReaders(context.Background()); err != nil {
			t.Fatalf("DrainReaders: %v", err)
		}
		if err := root.ReleaseForRetirement(context.Background(), prepared); err != nil {
			t.Fatalf("ReleaseForRetirement: %v", err)
		}

		if !pool.Closed() {
			t.Fatal("expected codeWorkerPool to be closed after ReleaseForRetirement()")
		}
		for i, w := range getWorkers() {
			if !w.exited.Load() {
				t.Fatalf("worker %d did not exit on ReleaseForRetirement()", i)
			}
		}
	})
}

func TestCodeWorkerPool_SessionInheritanceAndChildClose(t *testing.T) {
	t.Parallel()

	pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
	root, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		codeWorkerPool:   pool,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)

	childID := spawnRuntimeAgent(t, root, delegateArgs{Task: "child worker pool test"})
	child := root.getSub(childID)
	if child == nil || child.sess == nil {
		t.Fatal("child session not tracked")
	}

	if root.codeMode.Pool() != child.sess.codeMode.Pool() {
		t.Fatal("child session did not inherit root codeWorkerPool")
	}
	if !root.codeMode.OwnsPool() {
		t.Fatal("root session must own its codeWorkerPool")
	}
	if child.sess.codeMode.OwnsPool() {
		t.Fatal("child session must not own inherited codeWorkerPool")
	}

	rootLease, err := root.codeMode.Pool().AcquireWithInit(context.Background(), root.ID(), nil)
	if err != nil {
		t.Fatalf("AcquireWithInit(root): %v", err)
	}
	rootLease.Release()
	childLease, err := child.sess.codeMode.Pool().AcquireWithInit(context.Background(), child.sess.ID(), nil)
	if err != nil {
		t.Fatalf("AcquireWithInit(child): %v", err)
	}
	childLease.Release()

	// Closing child must close only the child's worker, leaving the shared pool and root worker open.
	child.sess.Close()

	workers := getWorkers()
	if len(workers) != 2 {
		t.Fatalf("spawned worker count = %d, want 2", len(workers))
	}
	if pool.Closed() {
		t.Fatal("child close must not close root's shared codeWorkerPool")
	}
	if !workers[1].exited.Load() {
		t.Fatal("child close must close child's own warm worker")
	}
	if workers[0].exited.Load() {
		t.Fatal("child close must not close root's warm worker")
	}

	// Closing root closes the entire shared pool and root's worker.
	root.Close()
	if !pool.Closed() || !workers[0].exited.Load() {
		t.Fatalf("after root close: closed=%v rootExited=%v", pool.Closed(), workers[0].exited.Load())
	}
}

func TestCodeWorkerPool_InitFailureClosesOwnedPool(t *testing.T) {
	t.Parallel()

	pool, _ := newSessionCodeWorkerPoolForTest(t)
	want := errors.New("init fault")
	_, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		codeWorkerPool: pool,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sessionInitFault: func(point string) error {
				if point == "new_job_manager" {
					return want
				}
				return nil
			},
		},
	})
	if !errors.Is(err, want) {
		t.Fatalf("NewSession err = %v, want %v", err, want)
	}
	if !pool.Closed() {
		t.Fatal("owned codeWorkerPool was not closed when NewSession failed")
	}
}

// newAuxCaller builds the shared auxiliary caller a session routes side calls
// through, so tests construct the same seam initSessionState passes in.
func newAuxCaller(client *llm.Client) *singlecall.Caller {
	return singlecall.New(singlecall.Config{Client: client})
}

// TestCheapModelRefusalIsLearnedOnceForTheWholeSession is the wiring proof for
// the cheap-model fallback: web_fetch and the context manager share one caller,
// so a refusal learned by one is respected by the other. The policy itself is
// tested in agent/internal/singlecall.
func TestCheapModelRefusalIsLearnedOnceForTheWholeSession(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	page := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<html><body><h1>Cheap Model Page</h1></body></html>`)
	}))
	t.Cleanup(page.Close)

	// The served model answers with a session-log entry, which satisfies both
	// consumers: web_fetch echoes the text, forkSummarize parses it.
	entry, err := json.Marshal(map[string]any{
		"action": "web_fetch", "summary": "Fetched a page.", "outcome": "success",
	})
	if err != nil {
		t.Fatalf("marshal session log entry: %v", err)
	}
	// A Codex backend on a ChatGPT account: it serves its own model and refuses
	// gpt-4.1-nano with an HTTP 400 (evener#313).
	fa := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	fa.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model != "test-model" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400,
				fmt.Sprintf("The '%s' model is not supported when using Codex with a ChatGPT account", req.Model), nil, nil)
		}
		return llm.Response{Message: llm.Assistant(string(entry))}, nil
	}

	c := llm.NewClient()
	c.Register(fa)
	profile := WithCheapModel(NewOpenAIProfile("test-model"), "gpt-4.1-nano")
	sess := newSession(t, withClient(c), withProfile(profile), withDir(t.TempDir()), withConfig(SessionConfig{
		ContextStrategy: "session-log",
		StateDir:        t.TempDir(),
	}))

	// Only the fixture transport trusts the page's certificate. The registered
	// tool must use the client installed after session construction.
	sess.httpClient = page.Client()
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "What is this page about?"}`, page.URL)),
	})
	if res.IsError {
		t.Fatalf("web_fetch failed after the cheap model was refused: %s", res.Output)
	}

	// The context manager's summarizer is a different call site in a different
	// package; it must inherit what web_fetch already paid to learn.
	history := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID: "wf1", Name: "web_fetch", Arguments: json.RawMessage(`{"url":"x"}`),
				}},
			},
		}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("wf1", "web_fetch", "fetched", false)},
	}
	if err := sess.strategy.AfterAction(context.Background(), history, sess.client); err != nil {
		t.Fatalf("AfterAction: %v", err)
	}

	want := []string{"gpt-4.1-nano", "test-model", "test-model"}
	if got := fa.Models(); !slices.Equal(got, want) {
		t.Fatalf("models addressed = %v, want %v", got, want)
	}
}

// TestWorkMillis_CompletedTurnCounts pins the WS2 A4 core accumulation
// behavior: a clean, completed turn's wall-clock elapsed — from the
// processing-begin transition (processOneInput) to the terminal boundary
// (finishProcessingAtBoundary, reached here via deliverIfCommunicated) — is
// added to Session.workMillis and surfaced via Meta().WorkMillis.
func TestWorkMillis_CompletedTurnCounts(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	const delta = 2500 * time.Millisecond
	sess := newSession(t, withConfig(SessionConfig{clock: clk}), withSteps(
		func(req llm.Request) llm.Response {
			clk.Advance(delta)
			return agenttest.FinalResponse("ok")
		},
	))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got, want := sess.Meta().WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("WorkMillis = %d, want %d", got, want)
	}
}

// TestWorkMillis_InterruptedTurnCounts pins Decision 4: an interrupted turn's
// elapsed wall-clock still counts. The turn is cut short by cancelling the
// caller's context mid-flight (the blockingAdapter blocks until ctx.Done());
// the interrupt path (processInputKindWithProvenance) reaches
// finishProcessingAtBoundary the same as a clean completion.
func TestWorkMillis_InterruptedTurnCounts(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	blocked := make(chan struct{})
	sess := newSession(t, withConfig(SessionConfig{clock: clk}),
		withAdapter(&blockingAdapter{name: "openai", blocked: blocked}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(ctx, "hello", nil)
		done <- err
	}()

	<-blocked // LLM call is in-flight.
	const delta = 1500 * time.Millisecond
	clk.Advance(delta)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ProcessInput err = %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ProcessInput did not return after cancel")
	}

	if got, want := sess.Meta().WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("WorkMillis = %d, want %d", got, want)
	}
}

// TestWorkMillis_FailedTurnCounts drives a terminal, recoverable model error
// (not a cancellation, not a close-triggering unrecoverable error) and asserts
// WorkMillis still advances. LLMRetryPolicy.MaxRetries=0 makes the plain
// errors.New("boom") — which Classify treats as retryable — surface after
// exactly one attempt (matching the documented recipe in
// TestCancelAgent_GenuineFailureRacingCancelStaysFailed), so the adapter's
// single clock-advancing step runs exactly once with no retry sleeps.
func TestWorkMillis_FailedTurnCounts(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	const delta = 800 * time.Millisecond
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t, withConfig(SessionConfig{clock: clk, LLMRetryPolicy: &noRetry}),
		withAdapter(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
			func(req llm.Request) (llm.Response, error) {
				clk.Advance(delta)
				return llm.Response{}, errors.New("boom")
			},
		})))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err == nil {
		t.Fatal("ProcessInput: want error, got nil")
	}
	if got := sess.State(); got == SessionClosed {
		t.Fatalf("State() = %s, want session to stay open on a recoverable model error", got)
	}

	if got, want := sess.Meta().WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("WorkMillis = %d, want %d", got, want)
	}
}

// TestWorkMillis_MultiTurnDrainEachCounts drives a user input followed by a
// queued message (two processOneInput calls in the same ProcessInput drain
// loop) and asserts each drained turn's elapsed contributes — not just the
// last one.
func TestWorkMillis_MultiTurnDrainEachCounts(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	const delta1 = 1000 * time.Millisecond
	const delta2 = 1500 * time.Millisecond
	sess := newSession(t, withConfig(SessionConfig{clock: clk}), withSteps(
		func(req llm.Request) llm.Response {
			clk.Advance(delta1)
			return agenttest.FinalResponse("first reply")
		},
		func(req llm.Request) llm.Response {
			clk.Advance(delta2)
			return agenttest.FinalResponse("second reply")
		},
	))
	if err := sess.Enqueue(context.Background(), "do second"); err != nil {
		t.Fatal(err)
	}

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "do first", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	want := (delta1 + delta2).Milliseconds()
	if got := sess.Meta().WorkMillis; got != want {
		t.Fatalf("WorkMillis = %d, want %d (sum of both turns)", got, want)
	}
}

// TestWorkMillis_CloseMidTurnCounts pins the L3 regression: when a terminal
// model error (or any other path) causes Close() to fire while the session is
// still SessionProcessing with turnStartedAt set, Close() must accumulate the
// dying turn's elapsed BEFORE flipping to SessionClosed — otherwise that
// turn's work silently vanishes (finishProcessingAtBoundary never runs on this
// path, since Close() bypasses it).
func TestWorkMillis_CloseMidTurnCounts(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.turnStartedAt = clk.Now()
	sess.mu.Unlock()

	const delta = 3 * time.Second
	clk.Advance(delta)

	sess.Close()

	if got := sess.State(); got != SessionClosed {
		t.Fatalf("State() = %s, want %s", got, SessionClosed)
	}
	if got, want := sess.Meta().WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("WorkMillis = %d, want %d (dying turn's elapsed must count)", got, want)
	}
}

// TestWorkMillis_InterruptThenCloseFlushesToDisk pins the persistence half of
// Decision 4/L3 that TestWorkMillis_InterruptedTurnCounts does not cover: an
// interrupted turn's accumulated work is correct in memory immediately (proven
// by that sibling test), but the accumulation happens in the interrupt-handling
// wrapper (processInputKindWithProvenance), AFTER processOneInput's own
// deferred autosave has already fired with a stale, pre-accumulation value.
// Nothing autosaves again afterward, so if the session is later closed with no
// further turn to trigger another deferred autosave, the correct in-memory
// total never reaches meta.json. Live-reproduced via e2e testing: work_millis
// was present and correct via the API but absent from the on-disk file both
// right after the interrupt and after a subsequent clean shutdown.
func TestWorkMillis_InterruptThenCloseFlushesToDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clk := agenttest.NewFakeClock()
	blocked := make(chan struct{})
	sess := newSession(t, withConfig(SessionConfig{clock: clk, StateDir: dir}),
		withAdapter(&blockingAdapter{name: "openai", blocked: blocked}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(ctx, "hello", nil)
		done <- err
	}()

	<-blocked // LLM call is in-flight.
	const delta = 1500 * time.Millisecond
	clk.Advance(delta)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ProcessInput err = %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ProcessInput did not return after cancel")
	}

	// Sanity check matching TestWorkMillis_InterruptedTurnCounts: the interrupt
	// is already correctly accounted for in memory before Close ever runs.
	if got, want := sess.Meta().WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("in-memory WorkMillis after interrupt = %d, want %d", got, want)
	}

	sess.Close() // e.g. an explicit /shutdown with no further turn.

	reloaded, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got, want := reloaded.WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("on-disk WorkMillis after Close = %d, want %d (Close must autosave the already-accumulated total)", got, want)
	}
}

// TestClose_MidTurnFlushesWorkAndUsageToDisk extends
// TestWorkMillis_CloseMidTurnCounts (which pins only the in-memory L3
// accumulation) to disk: Close must also autosave, or a session that dies
// mid-turn loses both its dying turn's work time and its last recorded token
// usage once the daemon restarts, since restore seeds strictly from the
// persisted meta.json. WorkMillis and CumulativeUsage are both mapped through
// the same Meta()/autosave route, so a turn's usage (recorded mid-round, before
// the turn's own boundary) is exposed to the identical gap.
func TestClose_MidTurnFlushesWorkAndUsageToDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk, StateDir: dir}))

	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.turnStartedAt = clk.Now()
	sess.mu.Unlock()
	// Simulate a round's usage already recorded mid-turn (recordResponseUsage),
	// before the turn ever reaches a boundary that would otherwise autosave it.
	sess.contextMgr.AddUsage(llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15})

	const delta = 3 * time.Second
	clk.Advance(delta)

	sess.Close()

	reloaded, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got, want := reloaded.WorkMillis, delta.Milliseconds(); got != want {
		t.Fatalf("on-disk WorkMillis after Close = %d, want %d (dying turn's elapsed must be flushed)", got, want)
	}
	wantUsage := schema.CumulativeUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	if reloaded.CumulativeUsage != wantUsage {
		t.Fatalf("on-disk CumulativeUsage after Close = %+v, want %+v (dying turn's usage must be flushed)", reloaded.CumulativeUsage, wantUsage)
	}
}

// TestRestoreThenTurnAutosaveKeepsPriorTotals is the WS2 K2 integration test:
// restoring a session from a meta carrying prior WorkMillis/CumulativeUsage,
// then running one turn and autosaving, must persist prior-plus-turn totals —
// not overwrite them with turn-only values. This exercises the same
// restore-then-accumulate path as TestRestoreSeedsMetricsIntoMeta (A3) plus
// this task's new accumulation logic together, end to end through disk.
func TestRestoreThenTurnAutosaveKeepsPriorTotals(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clk := agenttest.NewFakeClock()
	const delta = 2000 * time.Millisecond
	turnUsage := llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		clk.Advance(delta)
		resp := agenttest.FinalResponse("ok")
		resp.Usage = turnUsage
		return resp
	}))
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	meta := schema.SessionMeta{
		ID:         "01RESTOREK2AUTOSAVE000001",
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		CreatedAt:  time.Now().UTC(),
		WorkMillis: 5000,
		CumulativeUsage: schema.CumulativeUsage{
			InputTokens:     100,
			OutputTokens:    200,
			CacheReadTokens: 50,
			TotalTokens:     300,
		},
	}

	sess, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()
	// Restore has no public hook to inject a fake clock (RestoreSessionConfig
	// carries no clock field; applyDefaults always seeds cfg.clock with
	// clock.Real() before construction), so this test overrides the unexported
	// field directly. Safe here: restore ran with deferRestoreSideEffects=false
	// (the default), so every restore-time side effect already ran synchronously
	// above, and the only production goroutine that reads sclock() (the initial
	// prompt namer) is launched from acceptUserInput — i.e. from the
	// ProcessInput call below, strictly after this assignment.
	sess.clock = clk

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	sess.maybeAutoSave()

	reloaded, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}

	wantWorkMillis := int64(5000) + delta.Milliseconds()
	if reloaded.WorkMillis != wantWorkMillis {
		t.Fatalf("reloaded WorkMillis = %d, want %d (prior 5000 + turn %d)", reloaded.WorkMillis, wantWorkMillis, delta.Milliseconds())
	}
	wantUsage := schema.CumulativeUsage{
		InputTokens:     100 + 10,
		OutputTokens:    200 + 5,
		CacheReadTokens: 50, // turn carried no cache-read delta
		TotalTokens:     300 + 15,
	}
	if reloaded.CumulativeUsage != wantUsage {
		t.Fatalf("reloaded CumulativeUsage = %+v, want %+v (prior + turn, not turn-only)", reloaded.CumulativeUsage, wantUsage)
	}
}

// An instruction doc over its budget loses its tail from the prompt. Before
// #1048 the session set projectDocsTruncated and never told anyone, so the
// user could not learn why the model stopped following the end of the file.
func TestOversizedInstructionsEmitAWarningAfterSessionStart(t *testing.T) {
	t.Parallel()
	// 32,781 B (1,561 * 21 B) exceeds the 32,768 B budget.
	body := strings.Repeat("standing instruction\n", 1561)
	personalDoc := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personalDoc, body)
	projectDir := t.TempDir()
	writeTestFile(t, filepath.Join(projectDir, "AGENTS.md"), body)
	cases := []struct {
		name          string
		workDir       string
		agentsDocPath string
		wantPath      string
	}{
		{
			name:          "personal",
			agentsDocPath: personalDoc,
			wantPath:      requireUserDoc(t, personalDoc).Path,
		},
		{
			name:          "project",
			workDir:       projectDir,
			agentsDocPath: filepath.Join(t.TempDir(), "absent-AGENTS.md"),
			wantPath:      "AGENTS.md",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workDir := tc.workDir
			if workDir == "" {
				workDir = t.TempDir()
			}
			sess := newInstructionTruncationTestSession(t, workDir, tc.agentsDocPath)
			warning := requireInstructionTruncationWarning(t, sess)
			assertInstructionWarningMetadata(t, warning)
			assertContainsAll(t, warning.Message,
				tc.wantPath,
				"32,781 B",
				"32,768 B",
			)
		})
	}
}

func TestInstructionTruncationWarning_MultiFileOverflowAndOmission(t *testing.T) {
	t.Parallel()
	t.Run("combined_project_docs_truncate_second_file", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		nested := filepath.Join(root, "sub")
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 20_000))
		writeTestFile(t, filepath.Join(nested, "AGENTS.md"), strings.Repeat("b", 18_000))
		sess := newInstructionTruncationTestSession(t, nested, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			"AGENTS.md",
			filepath.Join("sub", "AGENTS.md"),
			"38,000 B",
			"32,768 B",
			"20,000 B",
			"18,000 B",
			"12,768 B",
		)
	})

	t.Run("later_file_omitted_when_zero_bytes_remain", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		nested := filepath.Join(root, "nested")
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 32_768))
		writeTestFile(t, filepath.Join(nested, "AGENTS.md"), strings.Repeat("b", 1_024))
		sess := newInstructionTruncationTestSession(t, nested, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			"AGENTS.md",
			filepath.Join("nested", "AGENTS.md"),
			"33,792 B",
			"32,768 B",
			"1,024 B",
		)
		if strings.Contains(warning.Message, "0 B") {
			t.Fatalf("omitted file reported as 0-byte partial truncation instead of omission: %q", warning.Message)
		}
	})

	t.Run("third_file_omitted_after_second_file_truncates", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		mid := filepath.Join(root, "mid")
		deep := filepath.Join(mid, "deep")
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("a", 20_000))
		writeTestFile(t, filepath.Join(mid, "AGENTS.md"), strings.Repeat("b", 18_000))
		writeTestFile(t, filepath.Join(deep, "AGENTS.md"), strings.Repeat("c", 4_000))
		sess := newInstructionTruncationTestSession(t, deep, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			"AGENTS.md",
			filepath.Join("mid", "AGENTS.md"),
			filepath.Join("mid", "deep", "AGENTS.md"),
			"42,000 B",
			"32,768 B",
			"12,768 B",
			"4,000 B",
		)
	})

	t.Run("both_personal_and_project_budgets_exceeded", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		personalDoc := filepath.Join(t.TempDir(), "personal-AGENTS.md")
		writeTestFile(t, personalDoc, strings.Repeat("p", 32_768+2_000))
		writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("r", 32_768+3_000))
		sess := newInstructionTruncationTestSession(t, root, personalDoc)
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		assertContainsAll(t, warning.Message,
			requireUserDoc(t, personalDoc).Path,
			"AGENTS.md",
			"34,768 B",
			"35,768 B",
			"32,768 B",
		)
	})

	t.Run("control_characters_in_doc_path_are_sanitized", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		markGitRoot(t, root)
		weirdDir := "dir\x1b[31m\rname"
		weird := filepath.Join(root, weirdDir)
		writeTestFile(t, filepath.Join(weird, "AGENTS.md"), strings.Repeat("x", 32_768+512))
		sess := newInstructionTruncationTestSession(t, weird, filepath.Join(t.TempDir(), "absent-AGENTS.md"))
		warning := requireInstructionTruncationWarning(t, sess)
		assertInstructionWarningMetadata(t, warning)
		if strings.ContainsAny(warning.Message, "\r\n\x1b") {
			t.Fatalf("warning.Message contains unsanitized control characters: %q", warning.Message)
		}
		assertContainsAll(t, warning.Message, "AGENTS.md", "33,280 B", "32,768 B")
	})
}

// Not parallel: sets HOME to verify the tilde-collapsed personal doc display path.
func TestInstructionTruncationWarning_TildeCollapsesPersonalDocPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	personalDoc := filepath.Join(home, ".config", "evener", "AGENTS.md")
	writeTestFile(t, personalDoc, strings.Repeat("p", 32_768+1_000))
	sess := newInstructionTruncationTestSession(t, t.TempDir(), personalDoc)
	warning := requireInstructionTruncationWarning(t, sess)
	assertInstructionWarningMetadata(t, warning)
	assertContainsAll(t, warning.Message, "~/.config/evener/AGENTS.md", "33,768 B", "32,768 B")
}

func TestUnderBudgetInstructionDocsEmitNoTruncationWarning(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	// Personal and project docs each have their own 32 KiB budget, so 16 KiB
	// personal + 17 KiB project must emit zero truncation warnings.
	personalDoc := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personalDoc, strings.Repeat("p", 32_768/2))
	writeTestFile(t, filepath.Join(root, "AGENTS.md"), strings.Repeat("r", 32_768/2+1024))
	sess := newInstructionTruncationTestSession(t, root, personalDoc)
	for _, ev := range transcriptWarningOrderingDrainAll(t, sess) {
		warning, ok := ev.Data.(events.WarningData)
		if ok && warning.Code == "instruction_docs_truncated" {
			t.Fatalf("under-budget docs unexpectedly emitted truncation warning: %+v", warning)
		}
	}
}

func newInstructionTruncationTestSession(t *testing.T, workDir, personalDoc string) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
			AgentsDocPath: personalDoc,
			testOnly:      testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func requireInstructionTruncationWarning(t *testing.T, sess *Session) events.WarningData {
	t.Helper()
	sawStart := false
	for _, ev := range transcriptWarningOrderingDrainAll(t, sess) {
		if ev.Kind == events.EventSessionStart {
			sawStart = true
			continue
		}
		warning, ok := ev.Data.(events.WarningData)
		if !ok || warning.Code != "instruction_docs_truncated" {
			continue
		}
		if !sawStart {
			t.Fatal("the instruction truncation warning arrived before SESSION_START")
		}
		if warning.Source != string(diagnostic.SourceEvener) {
			t.Fatalf("instruction truncation warning source = %q, want %q", warning.Source, diagnostic.SourceEvener)
		}
		return warning
	}
	t.Fatal("oversized instruction docs produced no warning")
	return events.WarningData{}
}

func assertInstructionWarningMetadata(t *testing.T, warning events.WarningData) {
	t.Helper()
	generic := diagnostic.FromFields(string(diagnostic.SourceEvener), "", "", "")
	if strings.TrimSpace(warning.Title) == "" || warning.Title == generic.Title {
		t.Fatalf("warning.Title = %q, want a specific non-empty title distinct from generic fallback %q", warning.Title, generic.Title)
	}
	if strings.TrimSpace(warning.Hint) == "" || warning.Hint == generic.Hint {
		t.Fatalf("warning.Hint = %q, want a specific non-empty hint distinct from generic fallback %q", warning.Hint, generic.Hint)
	}
}

func assertContainsAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Fatalf("warning.Message = %q, want substring %q", got, want)
		}
	}
}

func TestWorkspaceCommit_DoorSyncedAtomicAndMultiCellBatchRecovery(t *testing.T) {
	t.Parallel()

	t.Run("uses DoorSynced and never downgrades use_skill in same round", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		blobHash, _, err := s.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("cell-1-blob")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream: %v", err)
		}
		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"val":42}`), []string{blobHash})
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}

		syncCalls := 0
		fs := attachEnvironmentFailureFS(t, s)
		fs.mu.Lock()
		fs.failure = errors.New("first sync fails")
		fs.rollbackFailure = errors.New("rollback fails")
		fs.onFailure = func() {
			syncCalls++
		}
		fs.mu.Unlock()

		skillIdentity := schema.SkillContentIdentity{
			Name:         "code-skill",
			DeclaredName: "code-skill",
			Source:       filepath.Join(t.TempDir(), "code-skill", "SKILL.md"),
			FileDigest:   "digest-1",
		}
		obligation := schema.SkillDeliveryObligation{
			InvocationID: "inv-code-skill",
			ToolCallID:   "call-skill",
			Identity:     skillIdentity,
			Route:        "model_tool",
		}
		skillStateBytes, err := json.Marshal(skillToolState{
			Outcome: schema.SkillActivationOutcome{
				SessionID:    s.id,
				InvocationID: obligation.InvocationID,
				ToolCallID:   "call-skill",
				Identity:     skillIdentity,
				Status:       "pending",
			},
			Obligation: &obligation,
		})
		if err != nil {
			t.Fatalf("marshal skillToolState: %v", err)
		}

		calls := []llm.ToolCallData{
			{ID: "call-code", Name: "run_code", Type: "function"},
			{ID: "call-skill", Name: "use_skill", Type: "function"},
		}
		results := []tool.ExecResult{
			{
				ToolName: "run_code",
				CallID:   "call-code",
				Output:   "ok",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:       "call-code",
					ResultOrdinal:     0,
					CellID:            "cell-1",
					WorkspaceGenID:    g1,
					WorkspaceManifest: "[workspace] val:number=42",
					Status:            "completed",
				},
			},
			{
				ToolName:  "use_skill",
				CallID:    "call-skill",
				Output:    "loaded",
				ToolState: skillStateBytes,
			},
		}
		parts := []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-code", Name: "run_code", Content: "ok"}},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-skill", Name: "use_skill", Content: "loaded", ToolState: skillStateBytes}},
		}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults: %v", err)
		}
		if syncCalls == 0 {
			t.Fatal("expected DoorSynced sync fault to trigger")
		}

		gotGen, gotSnap, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || gotGen != g1 || string(gotSnap) != `{"val":42}` {
			t.Fatalf("LoadHead after DoorSynced commit = (%q, %q, %v), want (%q, val=42, nil)", gotGen, gotSnap, err, g1)
		}

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		var found *schema.Turn
		for i := range data.Entries {
			if data.Entries[i].Turn.Kind == schema.TurnToolResults {
				found = &data.Entries[i].Turn
			}
		}
		if found == nil {
			t.Fatal("missing TurnToolResults in transcript")
		}
		foundCalls := found.CodeCalls.Slice()
		if len(foundCalls) != 1 || foundCalls[0].OuterCallID != "call-code" || foundCalls[0].ResultOrdinal != 0 || foundCalls[0].WorkspaceGenID != g1 {
			t.Fatalf("persisted CodeCalls = %+v, want outer_call_id=call-code ordinal=0 gen=%q", foundCalls, g1)
		}
		if found.SkillState == nil || len(found.SkillState.Obligations) != 1 {
			t.Fatalf("persisted SkillState = %+v, want 1 obligation preserved", found.SkillState)
		}

		meta := s.buildCompactionMeta()
		if meta.CodeWorkspaceGenID != g1 || meta.CodeWorkspaceManifest != "[workspace] val:number=42" {
			t.Fatalf("compaction meta = (%q, %q), want (%q, manifest)", meta.CodeWorkspaceGenID, meta.CodeWorkspaceManifest, g1)
		}
	})

	t.Run("absent DoorSynced failure does not promote head, clears staged head, and discards warm worker", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		s := newSession(t, withConfig(SessionConfig{
			StateDir:       stateDir,
			ForceRealIO:    true,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		defer s.Close()

		// Warm a session worker that holds the unrecorded mutation in RAM.
		lease, err := pool.AcquireWithInit(context.Background(), s.id, nil)
		if err != nil {
			t.Fatalf("AcquireWithInit: %v", err)
		}
		lease.Release()

		g0, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":0}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g0: %v", err)
		}
		if err := s.codeMode.WorkspaceStore().PromoteHead(g0); err != nil {
			t.Fatalf("PromoteHead g0: %v", err)
		}

		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":1}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}
		attachEnvironmentRolledBackWrite(t, s, errors.New("sync failed"), errors.New("seek failed"))

		calls := []llm.ToolCallData{{ID: "call-absent", Name: "run_code", Type: "function"}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-absent",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    "call-absent",
				WorkspaceGenID: g1,
				Status:         "completed",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-absent", Name: "run_code", Content: "ok"}}}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err == nil {
			t.Fatal("appendToolResults succeeded on rolled-back DoorSynced failure, want error")
		}

		durGen, _, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g0 {
			t.Fatalf("LoadHead after absent failure = (%q, %v), want %q", durGen, err, g0)
		}
		actGen, _, err := s.codeMode.WorkspaceStore().ActiveHead()
		if err != nil || actGen != g0 {
			t.Fatalf("ActiveHead after absent failure = (%q, %v), want %q (staged head cleared)", actGen, err, g0)
		}
		workers := getWorkers()
		if len(workers) != 1 || !workers[0].exited.Load() {
			t.Fatalf("warm session worker must be discarded on rolled-back round (workers=%d, exited=%v)", len(workers), len(workers) > 0 && workers[0].exited.Load())
		}
	})

	t.Run("retained-unsynced adopts turn without duplicating and defers head promotion", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		pool, getWorkers := newSessionCodeWorkerPoolForTest(t)
		s := newSession(t, withConfig(SessionConfig{
			StateDir:       stateDir,
			ForceRealIO:    true,
			CodeMode:       true,
			codeWorkerPool: pool,
		}))
		defer s.Close()

		lease, err := pool.AcquireWithInit(context.Background(), s.id, nil)
		if err != nil {
			t.Fatalf("AcquireWithInit: %v", err)
		}
		lease.Release()

		g0, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":0}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g0: %v", err)
		}
		if err := s.codeMode.WorkspaceStore().PromoteHead(g0); err != nil {
			t.Fatalf("PromoteHead g0: %v", err)
		}

		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"v":1}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}
		attachEnvironmentUnverifiableWrite(t, s, errors.New("sync fail"), errors.New("rollback fail"), errors.New("barrier fail"))

		calls := []llm.ToolCallData{{ID: "call-retained", Name: "run_code", Type: "function"}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-retained",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    "call-retained",
				WorkspaceGenID: g1,
				Status:         "completed",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-retained", Name: "run_code", Content: "ok"}}}

		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults on retained-unsynced err = %v, want nil (adopted)", err)
		}

		durGen, _, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g0 {
			t.Fatalf("LoadHead on retained-unsynced = (%q, %v), want %q (not promoted yet)", durGen, err, g0)
		}
		actGen, _, err := s.codeMode.WorkspaceStore().ActiveHead()
		if err != nil || actGen != g1 {
			t.Fatalf("ActiveHead on retained-unsynced = (%q, %v), want %q", actGen, err, g1)
		}
		if workers := getWorkers(); len(workers) != 1 || workers[0].exited.Load() {
			t.Fatalf("warm worker should remain alive when transcript entry was retained-unsynced")
		}

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		toolResultTurns := 0
		for _, entry := range data.Entries {
			if entry.Turn.Kind == schema.TurnToolResults {
				toolResultTurns++
			}
		}
		if toolResultTurns != 1 {
			t.Fatalf("transcript TurnToolResults count = %d, want 1", toolResultTurns)
		}
	})

	t.Run("head promoted when transcript succeeds even if post-commit delivery plan fails", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		seedDelegateControllerIdle(t, s.delegateController, "dlg_postcommit", "")
		lease, waiter := startDelegateDeliveryGeneration(t, s.delegateController, "dlg_postcommit", true)
		plan := finishDelegateDeliveryGeneration(t, s.delegateController, lease, "inline").deliveries[0]
		if _, err := deliverDelegatePacket(plan, nil); err != nil {
			t.Fatalf("handoff inline delivery: %v", err)
		}
		resolution := <-waiter.resolution
		if resolution.commit == nil {
			t.Fatal("inline handoff returned no delivery commit")
		}

		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"committed":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}

		s.queueDelegateDeliveryCommit("call-with-delivery", resolution.commit)
		if err := s.delegateController.store.Close(); err != nil {
			t.Fatalf("close delegate store to trigger post-commit error: %v", err)
		}

		calls := []llm.ToolCallData{{ID: "call-with-delivery", Name: "run_code", Type: "function"}}
		results := []tool.ExecResult{{
			ToolName: "run_code",
			CallID:   "call-with-delivery",
			Output:   "ok",
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    "call-with-delivery",
				WorkspaceGenID: g1,
				Status:         "completed",
			},
		}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-with-delivery", Name: "run_code", Content: "ok"}}}

		err = s.appendToolResults(context.Background(), calls, results, parts)
		if err == nil {
			t.Fatal("appendToolResults succeeded after delegate store close, want post-commit delivery error")
		}

		durGen, gotSnap, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g1 || string(gotSnap) != `{"committed":true}` {
			t.Fatalf("LoadHead after post-commit delivery error = (%q, %q, %v), want (%q, committed, nil)", durGen, gotSnap, err, g1)
		}
	})

	t.Run("multi-cell batch recovery and appendCanceledToolResults adopts completed generations", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		b1, _, err := s.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("from-cell-1")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream b1: %v", err)
		}
		g1, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"cell1":"ok"}`), []string{b1})
		if err != nil {
			t.Fatalf("StageGeneration g1: %v", err)
		}

		rehydratedGen, rehydratedSnap, err := s.codeMode.WorkspaceStore().ActiveHead()
		if err != nil || rehydratedGen != g1 || string(rehydratedSnap) != `{"cell1":"ok"}` {
			t.Fatalf("cell 3 rehydration ActiveHead = (%q, %q, %v), want (%q, cell1 ok, nil)", rehydratedGen, rehydratedSnap, err, g1)
		}

		b3, _, err := s.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader([]byte("from-cell-3")), 1<<20)
		if err != nil {
			t.Fatalf("PutBlobStream b3: %v", err)
		}
		g3, err := s.codeMode.WorkspaceStore().StageGeneration([]byte(`{"cell1":"ok","cell3":"ok"}`), []string{b1, b3})
		if err != nil {
			t.Fatalf("StageGeneration g3: %v", err)
		}

		calls := []llm.ToolCallData{
			{ID: "cell-1", Name: "run_code", Type: "function"},
			{ID: "cell-2", Name: "run_code", Type: "function"},
			{ID: "cell-3", Name: "run_code", Type: "function"},
			{ID: "cell-4", Name: "run_code", Type: "function"},
		}
		results := []tool.ExecResult{
			{
				ToolName: "run_code",
				CallID:   "cell-1",
				Output:   "cell1-out",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "cell-1",
					ResultOrdinal:  0,
					WorkspaceGenID: g1,
					Status:         "completed",
				},
			},
			{
				ToolName: "run_code",
				CallID:   "cell-2",
				Output:   "worker killed",
				IsError:  true,
			},
			{
				ToolName: "run_code",
				CallID:   "cell-3",
				Output:   "cell3-out",
				CodeCallEvidence: &schema.CodeCallEvidence{
					OuterCallID:    "cell-3",
					ResultOrdinal:  2,
					WorkspaceGenID: g3,
					Status:         "completed",
				},
			},
		}

		s.appendCanceledToolResults(calls, results, context.Canceled)

		durGen, gotSnap, err := s.codeMode.WorkspaceStore().LoadHead()
		if err != nil || durGen != g3 || string(gotSnap) != `{"cell1":"ok","cell3":"ok"}` {
			t.Fatalf("LoadHead after canceled round = (%q, %q, %v), want (%q, cell1+cell3, nil)", durGen, gotSnap, err, g3)
		}

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		var found *schema.Turn
		for i := range data.Entries {
			if data.Entries[i].Turn.Kind == schema.TurnToolResults {
				found = &data.Entries[i].Turn
			}
		}
		if found == nil || len(found.CodeCalls.Slice()) != 2 || found.CodeCalls.Slice()[1].WorkspaceGenID != g3 {
			t.Fatalf("canceled round persisted CodeCalls = %+v, want 2 records ending at %q", found, g3)
		}
	})

	t.Run("live and persisted TurnToolResults share exact Timestamp for compaction tail matching", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, ForceRealIO: true}))
		defer s.Close()

		calls := []llm.ToolCallData{{ID: "call-ts-1", Name: "read_file", Type: "function"}}
		results := []tool.ExecResult{{ToolName: "read_file", CallID: "call-ts-1", Output: "ok"}}
		parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-ts-1", Name: "read_file", Content: "ok"}}}
		if err := s.appendToolResults(context.Background(), calls, results, parts); err != nil {
			t.Fatalf("appendToolResults: %v", err)
		}

		// Also exercise appendCanceledToolResults.
		cancelCalls := []llm.ToolCallData{{ID: "call-ts-2", Name: "read_file", Type: "function"}}
		s.appendCanceledToolResults(cancelCalls, nil, context.Canceled)

		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, s.id), "")
		if err != nil {
			t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
		}
		var persistedTurns []schema.Turn
		for _, e := range data.Entries {
			if e.Turn.Kind == schema.TurnToolResults {
				persistedTurns = append(persistedTurns, e.Turn)
			}
		}
		s.mu.Lock()
		var liveTurns []schema.Turn
		for _, h := range s.history {
			if h.Kind == schema.TurnToolResults {
				liveTurns = append(liveTurns, h)
			}
		}
		s.mu.Unlock()
		if len(liveTurns) != 2 || len(persistedTurns) != 2 {
			t.Fatalf("tool result turn counts live=%d persisted=%d, want 2/2", len(liveTurns), len(persistedTurns))
		}
		for i := range liveTurns {
			if !liveTurns[i].Timestamp.Equal(persistedTurns[i].Timestamp) {
				t.Fatalf("turn %d live Timestamp (%v) != persisted Timestamp (%v)", i, liveTurns[i].Timestamp, persistedTurns[i].Timestamp)
			}
		}
	})
}

func TestForkRetryWorkspace(t *testing.T) {
	// Recovery yields to any concurrent writer on the same metadata stripe.
	for _, cut := range []string{"copied", "pruned", "before blob", "before manifest", "before promotion", "other head", "other head without body", "missing blob", "wrong blob", "wrong body", "wrong manifest"} {
		t.Run(cut, func(t *testing.T) {
			state := t.TempDir()
			parent := newSession(t, withConfig(SessionConfig{StateDir: state, CodeMode: true, ToolMode: ToolModeCodeModeOnly, ForceRealIO: true}))
			payload := []byte("blob-g1-content")
			gen, hash := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, payload)
			if err := parent.saveMeta(); err != nil {
				t.Fatal(err)
			}
			id := parent.ID()
			parent.Close()
			generation := filepath.Join(schema.SessionWorkDir(state, id), codemode.WorkspaceDirName, "generations", gen+".json")
			if cut == "pruned" {
				if err := os.Remove(generation); err != nil {
					t.Fatal(err)
				}
			}
			child, err := AsideSession(state, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(schema.SessionMetaPath(state, child)); err != nil {
				t.Fatal(err)
			}
			path := schema.SessionTranscriptPath(state, child)
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dst := schema.SessionWorkDir(state, child)
			if cut == "other head" || cut == "other head without body" {
				store := codemode.NewWorkspaceStore(dst)
				other, err := store.StageGeneration([]byte(`{"other":1}`), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.PromoteHead(other); err != nil {
					t.Fatal(err)
				}
				if cut == "other head without body" {
					err = os.Remove(path)
				} else {
					err = os.Truncate(path, int64(bytes.IndexByte(body, '\n')+1))
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := AsideSession(state, id, WithForkChildID(child)); err == nil {
					t.Error("claimed a workspace with another head")
				}
				if _, err := os.Lstat(schema.SessionMetaPath(state, child)); !os.IsNotExist(err) {
					t.Errorf("published metadata despite conflicting workspace: %v", err)
				}
				if got, _, err := store.LoadHead(); err != nil || got != other {
					t.Fatalf("workspace = %s, %v; want retained %s", got, err, other)
				}
				return
			}
			workspace := filepath.Join(dst, codemode.WorkspaceDirName)
			head := filepath.Join(workspace, "head.json")
			blob := filepath.Join(workspace, "blobs", hash)
			manifest := filepath.Join(workspace, "generations", gen+".json")
			partial := cut == "before blob" || cut == "before manifest" || cut == "wrong blob"
			if partial || cut == "before promotion" || cut == "wrong body" || cut == "wrong manifest" {
				if err := os.Remove(head); err != nil {
					t.Fatal(err)
				}
			}
			if partial {
				if err := os.Remove(manifest); err != nil {
					t.Fatal(err)
				}
			}
			var existing os.FileInfo
			var changed []byte
			switch cut {
			case "before manifest":
				existing, err = os.Stat(blob)
			case "before blob", "missing blob":
				err = os.Remove(blob)
			case "wrong blob":
				err = os.WriteFile(blob, []byte("unrelated"), 0o600)
			case "wrong body":
				err = os.WriteFile(path, append(body, 'x'), 0o600)
			case "wrong manifest":
				raw, readErr := os.ReadFile(manifest)
				if readErr != nil || !bytes.Contains(raw, []byte(`{"turn":1}`)) {
					t.Fatalf("original manifest: %s, %v", raw, readErr)
				}
				changed = bytes.Replace(raw, []byte(`{"turn":1}`), []byte(`{"turn":2}`), 1)
				err = os.WriteFile(manifest, changed, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if cut == "missing blob" || cut == "wrong blob" || cut == "wrong body" || cut == "wrong manifest" {
				if _, err := AsideSession(state, id, WithForkChildID(child)); err == nil {
					t.Error("accepted inconsistent child")
				}
				if _, err := os.Lstat(schema.SessionMetaPath(state, child)); !os.IsNotExist(err) {
					t.Errorf("published inconsistent child: %v", err)
				}
				if cut == "wrong blob" {
					if got, err := os.ReadFile(blob); err != nil || string(got) != "unrelated" {
						t.Fatalf("overwrote conflicting blob: %q, %v", got, err)
					}
				}
				if cut == "wrong manifest" {
					if got, err := os.ReadFile(manifest); err != nil || !bytes.Equal(got, changed) {
						t.Fatalf("overwrote conflicting generation: %v", err)
					}
				}
				if _, err := os.Lstat(head); cut != "missing blob" && !os.IsNotExist(err) {
					t.Fatalf("published head despite mismatched child: %v", err)
				}
				return
			}
			if cut == "copied" || cut == "before promotion" {
				// A copied workspace may be the last copy by the time the hub retries.
				if err := os.Remove(generation); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := AsideSession(state, id, WithForkChildID(child)); err != nil || got != child {
				t.Fatalf("retry = %s, %v; want %s", got, err, child)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
				t.Fatalf("transcript changed: %v", err)
			}
			if existing != nil {
				if got, err := os.Stat(blob); err != nil || !os.SameFile(existing, got) {
					t.Fatalf("replaced the copied blob: %v", err)
				}
			}
			if cut != "pruned" {
				assertWorkspaceGen(t, state, child, gen, `{"turn":1}`, hash, payload)
			} else if got := steeringTurnCount(t, state, child); got != 1 {
				t.Fatalf("got %d workspace notices", got)
			}
		})
	}
}

func TestWorkspacePrefixCopy(t *testing.T) {
	t.Parallel()

	// A real two-cell session: promoting the second cell's generation reclaims
	// the first cell's generation and blobs, so only the surviving generation
	// can travel into an aside or a tip fork.
	t.Run("asides and tip forks copy the surviving generation after pruning", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		b1Payload := []byte("blob-g1-content")
		g1, b1 := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, b1Payload)
		b2Payload := []byte("blob-g2-content")
		g2, b2 := appendCodeCell(t, parent, "c2", "turn-2", `{"turn":2}`, b2Payload)
		assertGenerationFileAbsent(t, stateDir, parent.ID(), g1)
		assertBlobFileAbsent(t, stateDir, parent.ID(), b1)

		// A third user turn gives the tip fork a boundary after both cells.
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-3"))
		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn3Pos := userTurnPosition(t, stateDir, parentID, "turn-3")

		asideID, err := AsideSession(stateDir, parentID)
		if err != nil {
			t.Fatalf("AsideSession: %v", err)
		}
		tipForkID, _, err := ForkSessionAtUserTurn(stateDir, parentID, turn3Pos, "tip-fork")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn at tip: %v", err)
		}

		for _, suffix := range schema.SessionArtifactSuffixes {
			if err := os.Remove(filepath.Join(schema.SessionsDir(stateDir), parentID+suffix)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		if err := os.RemoveAll(schema.SessionWorkDir(stateDir, parentID)); err != nil {
			t.Fatal(err)
		}

		for _, childID := range []string{asideID, tipForkID} {
			assertWorkspaceGen(t, stateDir, childID, g2, `{"turn":2}`, b2, b2Payload)
			assertGenerationFileAbsent(t, stateDir, childID, g1)
			assertBlobFileAbsent(t, stateDir, childID, b1)
		}

		// A fork of the aside copies the same surviving generation without the
		// original parent present.
		grandchildID, _, err := ForkSessionAtUserTurn(stateDir, asideID, turn3Pos, "grandchild")
		if err != nil {
			t.Fatalf("fork-of-fork ForkSessionAtUserTurn: %v", err)
		}
		assertWorkspaceGen(t, stateDir, grandchildID, g2, `{"turn":2}`, b2, b2Payload)
		assertGenerationFileAbsent(t, stateDir, grandchildID, g1)
		assertBlobFileAbsent(t, stateDir, grandchildID, b1)
	})

	// A historical fork whose prefix generation was already reclaimed still
	// succeeds: the child starts with an empty workspace and carries a steering
	// boundary notice instead of inheriting unresolved variables.
	t.Run("historical fork past a pruned prefix generation records a steering boundary", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		g1, _ := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, []byte("blob-g1-content"))
		g2, b2 := appendCodeCell(t, parent, "c2", "turn-2", `{"turn":2}`, []byte("blob-g2-content"))
		assertGenerationFileAbsent(t, stateDir, parent.ID(), g1)

		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn2Pos := userTurnPosition(t, stateDir, parentID, "turn-2")

		childID, originalInput, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "historical")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn past pruned generation: %v", err)
		}
		if originalInput != "turn-2" {
			t.Fatalf("originalInput = %q, want turn-2", originalInput)
		}
		if _, err := schema.LoadSessionMetaWithFS(afero.NewOsFs(), stateDir, childID); err != nil {
			t.Fatalf("forked session meta: %v", err)
		}
		assertNoCodeWorkspaceDir(t, stateDir, childID)
		assertGenerationFileAbsent(t, stateDir, childID, g2)
		assertBlobFileAbsent(t, stateDir, childID, b2)
		if got := steeringTurnCount(t, stateDir, childID); got == 0 {
			t.Fatal("forked session has no steering boundary notice for the pruned prefix workspace")
		}
	})

	// When the prefix generation still exists, the fork carries exactly that
	// generation and leaves a later staged generation behind.
	t.Run("fork at a retained prefix generation excludes a later staged generation", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		b1Payload := []byte("blob-g1-content")
		g1, b1 := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, b1Payload)
		b2Payload := []byte("blob-g2-content")
		b2, _, err := parent.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader(b2Payload), codemode.MaxBlobBytes)
		if err != nil {
			t.Fatalf("PutBlobStream b2: %v", err)
		}
		g2, err := parent.codeMode.WorkspaceStore().StageGeneration([]byte(`{"turn":2}`), []string{b2})
		if err != nil {
			t.Fatalf("StageGeneration g2: %v", err)
		}
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-2"))

		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn2Pos := userTurnPosition(t, stateDir, parentID, "turn-2")

		childID, _, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "retained-prefix")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn: %v", err)
		}
		assertWorkspaceGen(t, stateDir, childID, g1, `{"turn":1}`, b1, b1Payload)
		assertGenerationFileAbsent(t, stateDir, childID, g2)
		assertBlobFileAbsent(t, stateDir, childID, b2)

		// The post-fork generation remains staged on the parent.
		parentGenPath := filepath.Join(schema.SessionWorkDir(stateDir, parentID), codemode.WorkspaceDirName, "generations", g2+".json")
		if _, err := os.Stat(parentGenPath); err != nil {
			t.Fatalf("parent staged generation missing: %v", err)
		}
	})

	t.Run("delegate fork_context copies the completed generation when child has code workspace access", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		enableRunCodeOnRoot(t, root)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		b1Payload := []byte("delegate-inherited-blob")
		g1, b1 := appendCodeCell(t, root, "c1", "seed-code-workspace", `{"shared":"yes"}`, b1Payload)
		// Unfinished spawn tool round in progress.
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		// A later generation staged in the in-flight round must never leak.
		g2, err := root.codeMode.WorkspaceStore().StageGeneration([]byte(`{"inflight":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration inflight: %v", err)
		}

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-with-workspace",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}
		awaitChildRequest(t, adapter)

		// Delete parent's code_workspace/ to prove child owns an independent copy.
		if err := os.RemoveAll(filepath.Join(schema.SessionWorkDir(root.stateDir, root.id), codemode.WorkspaceDirName)); err != nil {
			t.Fatalf("remove parent code_workspace: %v", err)
		}

		assertWorkspaceGen(t, root.stateDir, result.ChildSessionID, g1, `{"shared":"yes"}`, b1, b1Payload)
		assertGenerationFileAbsent(t, root.stateDir, result.ChildSessionID, g2)
	})

	// An in-flight round can promote a newer generation and reclaim the one the
	// completed transcript still names. The delegate must still be created, with
	// an empty workspace and a boundary notice, and the in-flight generation must
	// never leak.
	t.Run("delegate fork_context degrades when the completed generation was reclaimed", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		enableRunCodeOnRoot(t, root)
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		g1, _ := appendCodeCell(t, root, "c1", "seed-before-inflight", `{"turn":1}`, []byte("blob-pruned"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		// The in-flight round promotes its generation on disk without recording
		// it in the transcript, reclaiming the completed round's generation.
		g2, err := root.codeMode.WorkspaceStore().StageGeneration([]byte(`{"inflight":true}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration inflight: %v", err)
		}
		if err := root.codeMode.WorkspaceStore().PromoteHead(g2); err != nil {
			t.Fatalf("PromoteHead inflight: %v", err)
		}
		assertGenerationFileAbsent(t, root.stateDir, root.id, g1)

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-after-inflight-prune",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate after in-flight prune: %v", result.Err)
		}
		awaitChildRequest(t, adapter)

		assertNoCodeWorkspaceDir(t, root.stateDir, result.ChildSessionID)
		assertWorkspaceFileAbsent(t, root.stateDir, result.ChildSessionID, "generations", g2+".json")
		if got := steeringTurnCount(t, root.stateDir, result.ChildSessionID); got == 0 {
			t.Fatal("child has no steering boundary notice for the reclaimed workspace generation")
		}
	})

	t.Run("delegate fork_context without code workspace access skips copy and emits boundary notice", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		// CodeMode is false on root (and no run_code tool registered), so child has no code workspace access.
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		g1, _ := appendCodeCell(t, root, "c1", "seed-without-child-access", `{"private":1}`, []byte("blob-private"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-no-workspace",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}
		awaitChildRequest(t, adapter)

		// Child must NOT have copied workspace generations.
		assertNoCodeWorkspaceDir(t, root.stateDir, result.ChildSessionID)
		assertGenerationFileAbsent(t, root.stateDir, result.ChildSessionID, g1)

		// Child transcript must carry an extra Steering boundary notice after the inherited context boundary.
		if got := steeringTurnCount(t, root.stateDir, result.ChildSessionID); got < 2 {
			t.Fatalf("child TurnSteering count = %d, want >= 2 (inherited context boundary + workspace-empty boundary notice)", got)
		}
	})

	// Production can request CodeMode with no worker spawn capability
	// configured. The child cannot run code then, so it must not inherit a
	// workspace it cannot use; it gets the boundary notice instead.
	t.Run("delegate fork_context with CodeMode but no worker spawn capability skips copy and emits boundary notice", func(t *testing.T) {
		t.Parallel()
		root, client, _ := newDelegateResourceBootstrapSession(t)
		// CodeMode alone does not make run_code usable: the bootstrap root's
		// pool has no spawn function, so neither parent nor child registers it.
		root.cfg.CodeMode = true
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)

		g1, _ := appendCodeCell(t, root, "c1", "seed-without-spawn-capability", `{"private":1}`, []byte("blob-unusable"))
		root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))

		args, err := decodeDelegateArgs(map[string]any{
			"prompt":               "child-without-spawn-capability",
			"fork_context":         true,
			"delegation_allowance": float64(0),
		})
		if err != nil {
			t.Fatal(err)
		}
		result := root.createDelegate(context.Background(), args)
		if result.Err != nil {
			t.Fatalf("createDelegate: %v", result.Err)
		}
		awaitChildRequest(t, adapter)

		// An unusable workspace must not be copied, and the boundary notice
		// must stand in for it.
		assertNoCodeWorkspaceDir(t, root.stateDir, result.ChildSessionID)
		assertGenerationFileAbsent(t, root.stateDir, result.ChildSessionID, g1)
		if got := steeringTurnCount(t, root.stateDir, result.ChildSessionID); got < 2 {
			t.Fatalf("child TurnSteering count = %d, want >= 2 (inherited context boundary + workspace-empty boundary notice)", got)
		}
	})

	// Blob corruption is not a pruning condition: it fails the fork closed and
	// leaves no child transcript or workspace behind.
	t.Run("corrupt parent blob fails the fork closed and cleans up the child", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		parent := newSession(t, withConfig(SessionConfig{
			StateDir:    stateDir,
			CodeMode:    true,
			ToolMode:    ToolModeCodeModeOnly,
			ForceRealIO: true,
		}))

		_, b1 := appendCodeCell(t, parent, "c1", "turn-1", `{"turn":1}`, []byte("blob-that-will-be-corrupted"))
		parent.appendTurn(schema.TurnUserInput, llm.User("turn-2"))
		if err := parent.saveMeta(); err != nil {
			t.Fatalf("parent.saveMeta: %v", err)
		}
		parentID := parent.ID()
		parent.Close()
		turn2Pos := userTurnPosition(t, stateDir, parentID, "turn-2")

		blobPath := filepath.Join(schema.SessionWorkDir(stateDir, parentID), codemode.WorkspaceDirName, "blobs", b1)
		corrupted, err := os.ReadFile(blobPath)
		if err != nil {
			t.Fatalf("read parent blob: %v", err)
		}
		corrupted[0] ^= 0xff
		if err := os.WriteFile(blobPath, corrupted, 0o600); err != nil {
			t.Fatalf("corrupt parent blob: %v", err)
		}

		childID, _ := transcripttest.NewIDWithForkLocks(t, stateDir)
		filesBefore := sessionFlatFiles(t, stateDir)
		workspacesBefore := codeWorkspaceDirs(t, stateDir)

		if _, _, err := ForkSessionAtUserTurn(stateDir, parentID, turn2Pos, "corrupt", WithForkChildID(childID)); !errors.Is(err, codemode.ErrBlobDigestMismatch) {
			t.Fatalf("fork with corrupt parent blob err = %v, want ErrBlobDigestMismatch", err)
		}

		if filesAfter := sessionFlatFiles(t, stateDir); !slices.Equal(filesAfter, filesBefore) {
			t.Fatalf("session files after failed fork = %v, want %v (no child transcript)", filesAfter, filesBefore)
		}
		if workspacesAfter := codeWorkspaceDirs(t, stateDir); !slices.Equal(workspacesAfter, workspacesBefore) {
			t.Fatalf("code workspace dirs after failed fork = %v, want %v (no child workspace)", workspacesAfter, workspacesBefore)
		}
	})

	t.Run("delegate fork_context snapshot does not fall back to an unrecorded durable head", func(t *testing.T) {
		t.Parallel()
		root, _, _ := newDelegateResourceBootstrapSession(t)

		// A durable head that no completed transcript round names must not be
		// treated as the delegate's inherited workspace: only completed rounds'
		// recorded generations are eligible.
		ws := root.codeMode.WorkspaceStore()
		g1, err := ws.StageGeneration([]byte(`{"bindings":{"dataset":"two-level-ok"}}`), nil)
		if err != nil {
			t.Fatalf("StageGeneration: %v", err)
		}
		if err := ws.PromoteHead(g1); err != nil {
			t.Fatalf("PromoteHead: %v", err)
		}
		root.appendTurn(schema.TurnUserInput, llm.User("analyze dataset"))
		root.appendTurn(schema.TurnAssistant, llm.Assistant("ready to fork again"))

		snap, err := root.snapshotDelegateContextWithWorkspace()
		if err != nil {
			t.Fatalf("snapshotDelegateContextWithWorkspace: %v", err)
		}
		if snap.activeWorkspaceGen != "" {
			t.Fatalf("activeWorkspaceGen = %q, want empty (durable head must not leak)", snap.activeWorkspaceGen)
		}
	})
}

// appendCodeCell records one completed run_code round: a user turn, an
// assistant tool call, a staged and promoted generation holding payload, and
// the tool result that records the generation as the completed round's
// workspace evidence.
func appendCodeCell(t *testing.T, sess *Session, callID, userText, snapshot string, payload []byte) (genID, blobHash string) {
	t.Helper()
	sess.appendTurn(schema.TurnUserInput, llm.User(userText))
	sess.appendTurn(schema.TurnAssistant, forkContextToolCall(callID, "run_code"))
	blobHash, _, err := sess.codeMode.WorkspaceStore().PutBlobStream(bytes.NewReader(payload), codemode.MaxBlobBytes)
	if err != nil {
		t.Fatalf("PutBlobStream %s: %v", callID, err)
	}
	genID, err = sess.codeMode.WorkspaceStore().StageGeneration([]byte(snapshot), []string{blobHash})
	if err != nil {
		t.Fatalf("StageGeneration %s: %v", callID, err)
	}
	if err := sess.appendToolResults(
		context.Background(),
		[]llm.ToolCallData{{ID: callID, Name: "run_code", Type: "function"}},
		[]tool.ExecResult{{
			ToolName: "run_code",
			CallID:   callID,
			Output:   "done-" + callID,
			CodeCallEvidence: &schema.CodeCallEvidence{
				OuterCallID:    callID,
				ResultOrdinal:  0,
				WorkspaceGenID: genID,
				Status:         "ok",
			},
		}},
		[]llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "run_code", Content: "done-" + callID}}},
	); err != nil {
		t.Fatalf("appendToolResults %s: %v", callID, err)
	}
	return genID, blobHash
}

func assertWorkspaceGen(t *testing.T, stateDir, sessionID, wantGen, wantSnapshot, wantBlobHash string, wantBlob []byte) {
	t.Helper()
	ws := codemode.NewWorkspaceStore(schema.SessionWorkDir(stateDir, sessionID))
	gotGen, gotSnap, err := ws.LoadHead()
	if err != nil || gotGen != wantGen || string(gotSnap) != wantSnapshot {
		t.Fatalf("session %s LoadHead = (%q, %q, %v), want (%q, %q, nil)", sessionID, gotGen, gotSnap, err, wantGen, wantSnapshot)
	}
	gotBlob, err := ws.ReadBlob(wantBlobHash)
	if err != nil || !bytes.Equal(gotBlob, wantBlob) {
		t.Fatalf("session %s ReadBlob(%s) = (%q, %v), want %q", sessionID, wantBlobHash, gotBlob, err, wantBlob)
	}
}

func assertNoCodeWorkspaceDir(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	dir := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), codemode.WorkspaceDirName)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("code workspace dir %s present (err=%v), want absent", dir, err)
	}
}

func userTurnPosition(t *testing.T, stateDir, sessionID, text string) int {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, sessionID), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull(%s): %v", sessionID, err)
	}
	for i, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnUserInput && entry.Turn.Message.Text() == text {
			return i + 1
		}
	}
	t.Fatalf("user turn %q not found in session %s", text, sessionID)
	return 0
}

func steeringTurnCount(t *testing.T, stateDir, sessionID string) int {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, sessionID), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull(%s): %v", sessionID, err)
	}
	count := 0
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnSteering {
			count++
		}
	}
	return count
}

func sessionFlatFiles(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatalf("ReadDir sessions: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	return names
}

func codeWorkspaceDirs(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatalf("ReadDir sessions: %v", err)
	}
	var found []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(schema.SessionsDir(stateDir), entry.Name(), codemode.WorkspaceDirName)
		if _, err := os.Stat(dir); err == nil {
			found = append(found, dir)
		}
	}
	return found
}

func awaitChildRequest(t *testing.T, adapter *task6FrozenDescriptorAdapter) {
	t.Helper()
	select {
	case <-adapter.entered:
	case <-tripwireCtx(t).Done():
		t.Fatal("child did not issue a request")
	}
}

// enableRunCodeOnRoot gives a bootstrap root a spawnable code worker pool and
// registers run_code the way NewSession does when CodeMode is configured, so a
// forked delegate inherits real run_code availability rather than a bare
// CodeMode flag.
func enableRunCodeOnRoot(t *testing.T, root *Session) {
	t.Helper()
	root.cfg.CodeMode = true
	root.codeMode.Pool().Close()
	root.codeMode = newCodeModeRuntime(root, newTestCodeWorkerPoolStub(t, nil), true)
	if err := root.codeMode.RegisterTools(root.reg, root.execRunCode); err != nil {
		t.Fatalf("register run_code on root: %v", err)
	}
}

func assertGenerationFileAbsent(t *testing.T, stateDir, sessionID, genID string) {
	t.Helper()
	if genID != "" {
		assertWorkspaceFileAbsent(t, stateDir, sessionID, "generations", genID+".json")
	}
}

func assertBlobFileAbsent(t *testing.T, stateDir, sessionID, hash string) {
	t.Helper()
	if hash != "" {
		assertWorkspaceFileAbsent(t, stateDir, sessionID, "blobs", hash)
	}
}

func assertWorkspaceFileAbsent(t *testing.T, stateDir, sessionID, subdir, name string) {
	t.Helper()
	if name == "" {
		return
	}
	path := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), codemode.WorkspaceDirName, subdir, name)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s file %s present (err=%v), want absent", subdir, path, err)
	}
}
