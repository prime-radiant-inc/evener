package agent

// Compaction folds away the turns that carried a deferred tool's full schema
// disclosure; until the model trips the reactive path again, prevalidation
// treats the tool as undisclosed. These tests pin the proactive repair: a
// fold that removes a deferred tool's call evidence must re-queue that tool's
// full schema before the next call can fail.

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// newRedisclosureSession builds the standard deferred-tools harness session:
// a cheap-model summarize responder, real registry, temp state.
func newRedisclosureSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("summary of earlier turns")
		},
	))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// runToolRecorded drives one call through result assembly so complete schema
// items are recorded on its tool-result turn exactly as in a live round.
func runToolRecorded(t *testing.T, sess *Session, call llm.ToolCallData) tool.ExecResult {
	t.Helper()
	ctx := tripwireCtx(t)
	sess.beginToolRound()
	results := []tool.ExecResult{sess.execTool(ctx, call, "")}
	if err := sess.persistToolResults(ctx, []llm.ToolCallData{call}, results); err != nil {
		t.Fatalf("persistToolResults(%s): %v", call.Name, err)
	}
	return results[0]
}

// TestCompactionProactivelyRedisclosesFoldedToolSchemas pins the proactive
// repair: after a fold removes the turns that carried a deferred tool's
// schema disclosure, the fold's own steering must re-queue that tool's full
// schema (with disclosure keys, so prevalidation sees it as disclosed) — the
// next call should not have to fail first.
func TestCompactionProactivelyRedisclosesFoldedToolSchemas(t *testing.T) {
	t.Parallel()
	sess := newRedisclosureSession(t)
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)

	// The model has used manage_worktree; its schema disclosure is recorded
	// on the tool-result turn, exactly as in a live round.
	used := llm.ToolCallData{ID: "mw-used-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	first := runToolRecorded(t, sess, used)
	if !first.IsError || !strings.Contains(first.Output, `"name":"manage_worktree"`) {
		t.Fatalf("test setup: first invalid manage_worktree missing schema disclosure: isErr=%v out=%q", first.IsError, first.Output)
	}

	// Push the disclosure-bearing turns out of the retained tail so the fold
	// drops them, then fold.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	msgs := sess.drainSteeringForCommunicate()
	var schemaNotices []steeringMessage
	for _, msg := range msgs {
		if strings.Contains(msg.Text, `"name":"manage_worktree"`) {
			schemaNotices = append(schemaNotices, msg)
		}
	}
	if len(schemaNotices) == 0 {
		t.Fatalf("compaction folded away manage_worktree's recorded schema disclosure, so the next call would fail prevalidation; the fold must proactively re-queue the full schema. Drained steering: %+v", msgs)
	}
	if len(schemaNotices[0].SchemaDisclosureKeys) == 0 {
		t.Fatalf("re-disclosure notice carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", schemaNotices[0])
	}
}

// TestCompactionWithoutDeferredToolUseSteersNoSchemaNotices is the spam guard:
// a fold of a span with no deferred tool calls must not queue any schema
// disclosure.
func TestCompactionWithoutDeferredToolUseSteersNoSchemaNotices(t *testing.T) {
	t.Parallel()
	sess := newRedisclosureSession(t)
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	for _, msg := range sess.drainSteeringForCommunicate() {
		if strings.Contains(msg.Text, deferredSchemaNoticeHeading) {
			t.Fatalf("fold of a span with no deferred tool use still steered a schema disclosure: %+v", msg)
		}
	}
}
