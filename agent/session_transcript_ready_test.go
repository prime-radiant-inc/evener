package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The transcript writer cannot be created until initSessionState has run: its
// header carries the rendered system prompt and the agent's starting task list,
// neither of which exists until plugins, skills and tools are loaded. SessionStart
// hooks run inside that same window, so a session has a period during which turns
// are produced and there is nowhere to put them.
//
// transcript.Writer.Append is nil-safe by design — a session with no state
// directory must be able to write without every call site nil-checking — which
// means a write into that window returns nil and vanishes. Kata qm9y lost every
// SessionStart hook exit that way with a green suite; kata d4es is the hazard
// itself. These tests pin the gate that makes the window safe for any writer,
// not just the one that discovered it.

// transcriptTurnKinds returns the kind of every entry in a transcript file.
func transcriptTurnKinds(t *testing.T, path string) []schema.TurnKind {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	kinds := make([]schema.TurnKind, 0, len(data.Entries))
	for _, e := range data.Entries {
		kinds = append(kinds, e.Turn.Kind)
	}
	return kinds
}

// A turn recorded before the writer exists must reach the file once it does.
// recordTurn is the path four of the six transcript call sites funnel through,
// so gating it is what stops the next construction-time writer repeating qm9y.
func TestTurnRecordedBeforeTranscriptWriterExistsReachesTheFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir, MaxSubagentDepth: 1}))
	drainSessionEvents(sess)
	tpath := sess.TranscriptPath()

	// Reproduce the construction window: the writer has not been attached yet.
	w := sess.transcript
	sess.mu.Lock()
	sess.transcript = nil
	sess.recorder = conversation.Recorder{}
	sess.mu.Unlock()

	sess.recordTurn(
		schema.NewTurn(schema.TurnSteering, llm.User("written before the writer existed")),
		schema.NewTurn(schema.TurnSteering, llm.User("written before the writer existed")),
	)

	// The writer arrives, exactly as session_init.go attaches it.
	sess.attachTranscript(w, nil)
	sess.Close()

	var found int
	for _, k := range transcriptTurnKinds(t, tpath) {
		if k == schema.TurnSteering {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("STEERING entries in transcript: got %d, want 1 — a turn recorded before the writer existed was dropped", found)
	}
}

// The durable variant is the same window with a stronger promise, so it has to
// be gated too. Its returned error stays nil: a held turn has not failed.
func TestDurableTurnRecordedBeforeTranscriptWriterExistsReachesTheFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir, MaxSubagentDepth: 1}))
	drainSessionEvents(sess)
	tpath := sess.TranscriptPath()

	w := sess.transcript
	sess.mu.Lock()
	sess.transcript = nil
	sess.recorder = conversation.Recorder{}
	sess.mu.Unlock()

	// A non-owner durable write (recorded-or-nil): pre-attach it is held, then
	// flushed at attachTranscript. (A durability OWNER uses the synced door,
	// which refuses a held turn — see TestSyncedWriteRefusesAHeldPreAttachTurn —
	// because a held turn is neither recorded nor synced.)
	msg := llm.User("held")
	if err := sess.appendTurnWithDurableTranscriptMessage(schema.TurnSteering, msg, msg); err != nil {
		t.Fatalf("durable append before the writer exists: %v, want nil", err)
	}
	sess.attachTranscript(w, nil)
	sess.Close()

	var found int
	for _, k := range transcriptTurnKinds(t, tpath) {
		if k == schema.TurnSteering {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("STEERING entries in transcript: got %d, want 1 — a durable turn recorded before the writer existed was dropped", found)
	}
}

// The reverse risk. A session with no state directory never gets a writer, and
// a session whose writer failed to open never gets one either — both are
// legitimate, permanent nil, and by far the common case (the whole agent suite
// runs that way). Holding turns for a sink that will never exist would grow the
// slice for the session's lifetime, so readiness, not the writer's presence, has
// to be what releases the gate.
func TestTurnsAreNotHeldOnceTheSessionKnowsItHasNoTranscript(t *testing.T) {
	t.Parallel()
	// No StateDir: attachTranscript is still reached, with a nil writer.
	sess := newSession(t)
	drainSessionEvents(sess)
	if sess.transcript != nil {
		t.Fatalf("session without a state directory has a transcript writer")
	}
	for range 32 {
		sess.recordTurn(
			schema.NewTurn(schema.TurnSteering, llm.User("no sink")),
			schema.NewTurn(schema.TurnSteering, llm.User("no sink")),
		)
	}
	sess.mu.Lock()
	ready := sess.recorder.Ready()
	held := sess.recorder.Attach()
	sess.mu.Unlock()
	if !ready {
		t.Fatal("a session with no state directory never became transcript-ready; turns would accumulate for its lifetime")
	}
	if len(held) != 0 {
		t.Fatalf("held turns: got %d, want 0 — turns are being buffered for a sink that will never exist", len(held))
	}
}

// attachTranscript is the single readiness transition, so it must tolerate the
// nil writer that a failed transcript.NewWriter leaves behind without losing the
// hold on subsequent writes.
func TestAttachTranscriptWithNilWriterDrainsWithoutPanic(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	sess.mu.Lock()
	sess.transcript = nil
	sess.recorder = conversation.Recorder{}
	sess.recorder.Hold(schema.NewTurn(schema.TurnSteering, llm.User("orphan")), false)
	sess.mu.Unlock()

	sess.attachTranscript(nil, nil)

	sess.mu.Lock()
	held := sess.recorder.Attach()
	sess.mu.Unlock()
	if len(held) != 0 {
		t.Fatalf("held turns after attaching a nil writer: got %d, want 0", len(held))
	}
}

// TestTranscriptCreateFailedWarningRidesAfterSessionStart (kata et0x) asserts
// that a transcript-create failure during NewSession no longer jumps the
// SESSION_START envelope. Before the fix this warning was emitted via a bare
// s.emit call at the point of failure — strictly before
// s.emitSessionStartEnvelope ran later in the same function — making it the
// one construction-time diagnostic a client could see before being told the
// session had started at all. It is now buffered into
// pendingTranscriptWarnings and flushed by emitSessionStartEnvelope, same as
// the pre-existing plugin/hook/MCP buffers.
//
// Mirrors mcp_warning_flush_test.go's TestMCPWarningFlush_NewSession
// (same fault-injection-then-drain-then-assert-order shape), forcing the
// transcript.NewWriter failure via the sessionInitFault("new_transcript")
// test seam, and asserts the WARNING's position on the stream.
func TestTranscriptCreateFailedWarningRidesAfterSessionStart(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	cfg := SessionConfig{}
	cfg.StateDir = t.TempDir()
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "new_transcript" {
			return errTranscriptCreateFaultForTest
		}
		return nil
	}

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession must survive a transcript-create failure (fail-open), got: %v", err)
	}

	collect := drainEvents(sess)
	sess.Close()
	evs := collect()
	sessionStartIdx := -1
	warningIdx := -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok && strings.Contains(w.Message, "transcript create failed") && warningIdx == -1 {
				warningIdx = i
			}
		}
	}
	if sessionStartIdx == -1 {
		t.Fatalf("no SESSION_START event found; got %d events", len(evs))
	}
	if warningIdx == -1 {
		t.Fatalf(`no "transcript create failed" WARNING event found; got %+v`, evs)
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("transcript-create-failed WARNING event (index %d) did not arrive after SESSION_START (index %d)", warningIdx, sessionStartIdx)
	}
}

var errTranscriptCreateFaultForTest = errors.New("injected transcript create fault")
