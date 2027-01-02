//go:build linux || darwin

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// A live end-to-end proof of the M7 file-tool escalation through a REAL turn: a
// scripted model calls read_file on an out-of-worktree path (denied in restricted
// mode); the escalation blocks the turn's tool exec and rides the session event
// stream; a "human" (the test) watching that stream approves or denies; approve
// re-runs the ONE read through the real securepath grant and the content reaches
// the model, deny returns the typed denial. Ground-truth is asserted from the
// session history the model actually saw.
//
// The AppWire serialization hop (event → projector notification → daemon resolve
// handler → this same ResolveSandboxEscalation) is covered by the projector and
// server handler tests; here the human resolves in-process so the turn loop + the
// real fd-anchored grant are exercised end to end.

func sbxRestrictedTurnSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	return sbxEscalationSession(t, sandbox.ModeRestricted, SessionConfig{MaxSubagentDepth: 1}, steps...)
}

// watchAndResolve drains the session event stream and answers the FIRST escalation
// with the given decision, recording the path shown on the card.
func watchAndResolve(sess *Session, approve bool, sawPath *string) {
	watchAndResolveCard(sess, approve, func(card events.SandboxEscalationRequestedData) {
		*sawPath = card.DeniedPath
	})
}

// watchAndResolveCard drains the session event stream and answers each escalation
// with the given decision after handing its card to beforeResolve, which runs
// while the tool call is still blocked on the human.
func watchAndResolveCard(sess *Session, approve bool, beforeResolve func(events.SandboxEscalationRequestedData)) {
	go func() {
		for ev := range sess.Events() {
			if ev.Kind != events.EventSandboxEscalationRequested {
				continue
			}
			d, ok := ev.Data.(events.SandboxEscalationRequestedData)
			if !ok {
				continue
			}
			beforeResolve(d)
			_ = sess.ResolveSandboxEscalation(d.EscalationID, approve)
		}
	}()
}

// toolResultsText concatenates every tool-result output in the session history —
// exactly what the model saw for its tool calls.
func toolResultsText(sess *Session) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var b strings.Builder
	for _, turn := range sess.history {
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil {
				fmt.Fprintf(&b, "%v\n", part.ToolResult.Content)
			}
		}
	}
	return b.String()
}

func readFileTurn(t *testing.T, outside string) []func(llm.Request) llm.Response {
	t.Helper()
	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":` + strconv.Quote(outside) + `}`),
		Type:      "function",
	}
	return []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	}
}

func TestE2E_FileToolEscalation_ApproveReadSucceeds(t *testing.T) {
	outside := filepath.Join(testfs.CanonicalTempDir(t), "secret.txt")
	const secret = "TOP-SECRET-PAYLOAD-42"
	if err := os.WriteFile(outside, []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, readFileTurn(t, outside)...)

	var sawPath string
	watchAndResolve(sess, true, &sawPath)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "read the file", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// The card showed the FULL path (informed consent), and approve let the ONE
	// read succeed — the content reached the model.
	if sawPath != outside {
		t.Fatalf("card must show the full denied path, got %q want %q", sawPath, outside)
	}
	results := toolResultsText(sess)
	if !strings.Contains(results, secret) {
		t.Fatalf("approve must let the read succeed; the content must reach the model, got:\n%s", results)
	}
}

func TestE2E_FileToolEscalation_DenyReturnsTypedError(t *testing.T) {
	outside := filepath.Join(testfs.CanonicalTempDir(t), "secret.txt")
	const secret = "TOP-SECRET-PAYLOAD-42"
	if err := os.WriteFile(outside, []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, readFileTurn(t, outside)...)

	var sawPath string
	watchAndResolve(sess, false, &sawPath)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "read the file", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	results := toolResultsText(sess)
	if strings.Contains(results, secret) {
		t.Fatal("deny must NOT let the read succeed — the content must not reach the model")
	}
	if !strings.Contains(results, "sandbox") || !strings.Contains(results, "denied") {
		t.Fatalf("deny must return the typed sandbox denial to the model, got:\n%s", results)
	}
}

func fileToolTurn(name string, args map[string]any) []func(llm.Request) llm.Response {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	call := llm.ToolCallData{ID: "c1", Name: name, Arguments: raw, Type: "function"}
	return []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	}
}

// symlinkedOutsideDir builds, outside every sandbox root, a real directory and a
// symlink naming it, and returns both.
func symlinkedOutsideDir(t *testing.T) (realDir, link string) {
	t.Helper()
	base := testfs.CanonicalTempDir(t)
	realDir = filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	// The base is canonical, so the card names the canonical location.
	return realDir, link
}

func runApprovalTurn(t *testing.T, sess *Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "change the file", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

// An approved write requested through a symlinked directory lands at the
// resolved location the card showed.
func TestE2E_FileToolEscalation_ApprovedWriteThroughSymlinkLandsAtResolvedTarget(t *testing.T) {
	realDir, link := symlinkedOutsideDir(t)
	const content = "APPROVED-THROUGH-SYMLINK"
	requested := filepath.Join(link, "target.txt")
	sess, _ := sbxRestrictedTurnSession(t, fileToolTurn("write_file", map[string]any{
		"file_path": requested, "content": content,
	})...)
	cards := make(chan events.SandboxEscalationRequestedData, 1)
	watchAndResolveCard(sess, true, func(card events.SandboxEscalationRequestedData) { cards <- card })
	runApprovalTurn(t, sess)

	card := <-cards
	if card.DeniedPath != filepath.Join(realDir, "target.txt") || card.RequestedPath != requested {
		t.Fatalf("card shows target %q requested as %q; want target %q requested as %q", card.DeniedPath, card.RequestedPath, filepath.Join(realDir, "target.txt"), requested)
	}
	got, err := os.ReadFile(filepath.Join(realDir, "target.txt"))
	if err != nil || string(got) != content {
		t.Fatalf("approved write did not land at the resolved target: data=%q err=%v\nmodel saw:\n%s", got, err, toolResultsText(sess))
	}
}

// An approved edit requested through a symlinked directory edits the file at
// the resolved location the card showed.
func TestE2E_FileToolEscalation_ApprovedEditThroughSymlinkLandsAtResolvedTarget(t *testing.T) {
	realDir, link := symlinkedOutsideDir(t)
	if err := os.WriteFile(filepath.Join(realDir, "target.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, fileToolTurn("edit_file", map[string]any{
		"file_path": filepath.Join(link, "target.txt"), "edits": []any{map[string]any{"old_string": "before", "new_string": "after"}},
	})...)
	watchAndResolveCard(sess, true, func(events.SandboxEscalationRequestedData) {})
	runApprovalTurn(t, sess)

	got, err := os.ReadFile(filepath.Join(realDir, "target.txt"))
	if err != nil || string(got) != "after\n" {
		t.Fatalf("approved edit did not change the resolved target: data=%q err=%v\nmodel saw:\n%s", got, err, toolResultsText(sess))
	}
}

// A symlink retargeted while the card waits never redirects the approved write:
// the requested spelling no longer resolves to the approved target, so the
// write is refused and neither directory gains the file.
func TestE2E_FileToolEscalation_SymlinkSwappedAfterCardRefusesWrite(t *testing.T) {
	realDir, link := symlinkedOutsideDir(t)
	other := filepath.Join(filepath.Dir(realDir), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, fileToolTurn("write_file", map[string]any{
		"file_path": filepath.Join(link, "target.txt"), "content": "SWAPPED",
	})...)
	swapErr := make(chan error, 1)
	watchAndResolveCard(sess, true, func(events.SandboxEscalationRequestedData) {
		err := os.Remove(link)
		if err == nil {
			err = os.Symlink(other, link)
		}
		swapErr <- err
	})
	runApprovalTurn(t, sess)
	if err := <-swapErr; err != nil {
		t.Fatalf("retarget the symlink: %v", err)
	}

	for _, dir := range []string{realDir, other} {
		if _, err := os.Lstat(filepath.Join(dir, "target.txt")); !os.IsNotExist(err) {
			t.Fatalf("a write approved for %s must not land in %s after the swap (err=%v)", realDir, dir, err)
		}
	}
	if !toolResultIsError(sess, "c1") {
		t.Fatalf("the refused write must reach the model as an error, got:\n%s", toolResultsText(sess))
	}
}

// toolResultIsError reports whether the model saw callID's result as an error.
func toolResultIsError(sess *Session, callID string) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, turn := range sess.history {
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return part.ToolResult.IsError
			}
		}
	}
	return false
}

// An approved edit of a file outside the roots changes that file.
func TestE2E_FileToolEscalation_ApprovedEditOutsideRootsSucceeds(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "target.txt")
	if err := os.WriteFile(outside, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, fileToolTurn("edit_file", map[string]any{
		"file_path": outside, "edits": []any{map[string]any{"old_string": "before", "new_string": "after"}},
	})...)
	watchAndResolveCard(sess, true, func(events.SandboxEscalationRequestedData) {})
	runApprovalTurn(t, sess)

	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "after\n" {
		t.Fatalf("approved edit did not change the file: data=%q err=%v\nmodel saw:\n%s", got, err, toolResultsText(sess))
	}
}

// sbxEscalationSession builds a root session whose file-tool layer enforces
// mode over a fresh worktree, with a live subscriber — the configuration that
// escalates. File tools run in-process, so setting env.Sandbox is enough; no
// kernel wrapper is needed. steps scripts the openai fake adapter.
func sbxEscalationSession(t *testing.T, mode sandbox.Mode, cfg SessionConfig, steps ...func(llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	home := t.TempDir()
	worktree := filepath.Join(home, "wt")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, facts, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", steps...))
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	sess.SetSubscriberCountFunc(func() int { return 1 })
	return sess, worktree
}

// sbxReadOnlySession builds the read-only execution fixture: all writes denied.
func sbxReadOnlySession(t *testing.T) (*Session, string) {
	t.Helper()
	return sbxEscalationSession(t, sandbox.ModeReadOnly, SessionConfig{MaxSubagentDepth: 1})
}

func TestExecTool_SandboxWriteEscalatesApproveReruns(t *testing.T) {
	sess, worktree := sbxReadOnlySession(t)
	target := filepath.Join(worktree, "escalated.txt")
	call := writeFileCall("c1", target, "approved via escalation")

	done := make(chan tool.ExecResult, 1)
	go func() { done <- sess.execTool(context.Background(), call, "") }()

	ids := awaitPending(t, sess, 1)
	if err := sess.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve approve: %v", err)
	}
	res := <-done
	if res.IsError {
		t.Fatalf("approve must re-run the write successfully, got error: %s", res.FullOutput)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("granted write must land on disk: %v", err)
	}
	if string(got) != "approved via escalation" {
		t.Fatalf("on-disk content %q, want %q", got, "approved via escalation")
	}

	// Per-invocation proof: a SECOND identical write raises a FRESH escalation —
	// approving once created no standing allowance.
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	done2 := make(chan tool.ExecResult, 1)
	go func() { done2 <- sess.execTool(context.Background(), writeFileCall("c2", target, "again"), "") }()
	ids2 := awaitPending(t, sess, 1)
	_ = sess.ResolveSandboxEscalation(ids2[0], false) // deny this one
	res2 := <-done2
	if !res2.IsError {
		t.Fatal("a second write to the same path must escalate afresh (no standing grant); deny returns the typed error")
	}
}

func TestExecTool_SandboxWriteDenyReturnsTypedError(t *testing.T) {
	t.Parallel()
	sess, worktree := sbxReadOnlySession(t)
	target := filepath.Join(worktree, "denied.txt")
	call := writeFileCall("c1", target, "should not be written")

	done := make(chan tool.ExecResult, 1)
	go func() { done <- sess.execTool(context.Background(), call, "") }()

	ids := awaitPending(t, sess, 1)
	if err := sess.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve deny: %v", err)
	}
	res := <-done
	if !res.IsError {
		t.Fatal("deny must return the typed sandbox error to the model")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("deny must not write the file")
	}
}

func TestExecTool_ApplyPatchDenialStaysFinal(t *testing.T) {
	t.Parallel()
	sess, _ := sbxReadOnlySession(t)
	patch := "*** Begin Patch\n*** Add File: newfile.txt\n+hello\n*** End Patch\n"
	args, _ := json.Marshal(map[string]string{"patch": patch})
	call := llm.ToolCallData{ID: "c1", Name: "apply_patch", Arguments: args}

	// Must return synchronously (no escalation) with the typed denial.
	res := sess.execTool(context.Background(), call, "")
	if !res.IsError {
		t.Fatalf("an apply_patch write in read-only mode must be denied, got: %s", res.FullOutput)
	}
	if len(pendingIDs(sess)) != 0 {
		t.Fatalf("apply_patch denial must NOT raise an escalation, saw %v", pendingIDs(sess))
	}
}

// Non-interactive parity: a --sandbox NON-interactive session's denial is unchanged
// from pre-M7 — the typed error is final, no escalation event is emitted, nothing
// blocks.
func TestEscalation_NonInteractiveDenialUnchanged(t *testing.T) {
	t.Parallel()
	sess, _ := sbxEscalationSession(t, sandbox.ModeRestricted, SessionConfig{MaxSubagentDepth: 1, NonInteractive: true})
	// A live subscriber exists, so ONLY the NonInteractive flag makes this final.

	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(sess, &mu, &evs)

	outside := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(outside, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"file_path": outside})
	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: args}, "")

	if !res.IsError {
		t.Fatal("a non-interactive out-of-root read must be denied")
	}
	if _, ok := sandbox.AsDenied(res.Err); !ok {
		t.Fatalf("the denial must be the typed sandbox error, got %v", res.Err)
	}
	if len(pendingIDs(sess)) != 0 {
		t.Fatal("a non-interactive session must never block on an escalation")
	}
	sess.Close()
	<-drained
	if slices.ContainsFunc(evs, func(ev events.SessionEvent) bool { return ev.Kind == events.EventSandboxEscalationRequested }) {
		t.Fatal("a non-interactive session must emit NO escalation event")
	}
}

// The four model-isolation walls (not triggerable / not approvable / not
// observable / not replayable), consolidated.

// Wall 1 — NOT TRIGGERABLE: no model-facing tool can raise an escalation; only the
// harness seam does.
func TestEscalationWall_NotTriggerableByAnyTool(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	for _, name := range s.reg.Names() {
		if strings.Contains(strings.ToLower(name), "escalat") {
			t.Fatalf("no model-facing tool may be named for escalation; found %q", name)
		}
	}
}

// Wall 2 — NOT APPROVABLE / NOT OBSERVABLE via a watch: the escalation event is
// absent from the model-facing watch allowlist, so no model-configured watch can
// see (or react to) it.
func TestEscalationWall_NotModelWatchable(t *testing.T) {
	t.Parallel()
	for name, kind := range watch.ModelEventKinds {
		if kind == events.EventSandboxEscalationRequested {
			t.Fatalf("the escalation event must not be model-watchable (found under %q)", name)
		}
	}
}

// Wall 3 — NOT OBSERVABLE in history: after a full approve→re-run turn, the model's
// history contains only the tool round — the escalation id appears nowhere.
func TestEscalationWall_NotObservableInHistory(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("PAYLOAD"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, _ := sbxRestrictedTurnSession(t, readFileTurn(t, outside)...)

	var mu sync.Mutex
	var sawID string
	go func() {
		for ev := range sess.Events() {
			if ev.Kind != events.EventSandboxEscalationRequested {
				continue
			}
			d := ev.Data.(events.SandboxEscalationRequestedData)
			mu.Lock()
			sawID = d.EscalationID
			mu.Unlock()
			_ = sess.ResolveSandboxEscalation(d.EscalationID, true)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "read", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	mu.Lock()
	id := sawID
	mu.Unlock()
	if id == "" {
		t.Fatal("expected an escalation to have been raised")
	}
	sess.mu.Lock()
	blob, _ := json.Marshal(sess.history)
	sess.mu.Unlock()
	if strings.Contains(string(blob), id) {
		t.Fatalf("the escalation id %q must never appear in the model-visible history", id)
	}
	// And the escalation event itself is never a persisted turn kind.
	if strings.Contains(string(blob), "SANDBOX_ESCALATION") {
		t.Fatal("no escalation must be recorded as a transcript turn")
	}
}

// Wall 3b — NOT OBSERVABLE via the snapshot: the thread/read PendingEscalations
// snapshot is a HUMAN-CLIENT field. While an escalation is pending it appears in the
// human snapshot (PendingEscalations) but NEVER in the model's history — the
// snapshot is a separate channel, not built from (or leaking into) what the model sees.
func TestEscalationWall_SnapshotIsHumanOnlyNotInHistory(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/secret/path/xyz")
	done := startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
	awaitPending(t, s, 1)

	snap := s.PendingEscalations()
	if len(snap) != 1 || snap[0].DeniedPath != "/secret/path/xyz" {
		t.Fatalf("the human snapshot must carry the pending escalation: %+v", snap)
	}
	s.mu.Lock()
	blob, _ := json.Marshal(s.history)
	s.mu.Unlock()
	if strings.Contains(string(blob), "/secret/path/xyz") || strings.Contains(string(blob), snap[0].EscalationID) {
		t.Fatalf("the escalation must never appear in the model's history despite the snapshot: %s", blob)
	}
	_ = s.ResolveSandboxEscalation(snap[0].EscalationID, false)
	<-done
}

// Wall 4 — NOT REPLAYABLE: an escalation blocked mid-wait resolves to the typed
// denial (an IsError result) when the session closes, exactly like an interrupted
// ask_user; nothing is persisted to replay. (The pending map is in-memory only.)
func TestEscalationWall_NotReplayable_CloseYieldsErrorPlaceholder(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "read_file", res, noRerun(t))
	awaitPending(t, s, 1)
	s.Close() // interrupt mid-wait
	got := <-done
	if !got.IsError {
		t.Fatal("a mid-wait close must yield an IsError result (the orphan-repair placeholder)")
	}
	// Nothing persists: a fresh restart has no pending escalation to replay.
	if len(pendingIDs(s)) != 0 {
		t.Fatal("no escalation may remain pending after close")
	}
}

// memoryRaceRounds is how many rounds of racing writes one run of the
// concurrency test plays.

const memoryRaceRounds = 100

// memoryWithoutStamps is a page's bytes with the updated and by stamps
// removed from its frontmatter, so a stamped page compares equal to the
// content a tool wrote.
func memoryWithoutStamps(raw string) string {
	block, body, ok := frontmatter.Split(raw)
	if !ok {
		return raw
	}
	var kept []string
	for line := range strings.Lines(block) {
		if !strings.HasPrefix(line, "updated:") && !strings.HasPrefix(line, "by:") {
			kept = append(kept, line)
		}
	}
	return "---\n" + strings.Join(kept, "") + "---\n" + body
}

// memoryRaceFields are the memory_write arguments of a racing write.
func memoryRaceFields(who string, round int, step string) (when, body string) {
	return fmt.Sprintf("%s wrote round %d %s", who, round, step), fmt.Sprintf("%s-%d-%s\n", who, round, step)
}

// memoryRacePage is the page a racing write gives a page, stamps aside.
func memoryRacePage(who string, round int, step string) string {
	when, body := memoryRaceFields(who, round, step)
	return "---\nwhen: " + when + "\n---\n\n" + body
}

// memoryPageState is a page's content, stamps aside, or "" when it is absent.
func memoryPageState(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return memoryWithoutStamps(string(raw))
}

// Two sessions writing one scope at once, with a third rendering its index
// throughout. Each round, A writes shared.md and doomed.md and edits its own
// page; B writes shared.md twice and writes then deletes doomed.md. When a
// round ends, each page must hold one session's last operation on it:
// shared.md is A's write or B's second write, doomed.md is A's write or
// absent. B's first shared.md write or its doomed.md write surviving means a
// stamp wrote back content its session had read before a later write. The
// observer must never render a "(no description)" or "(frontmatter
// unreadable)" line: every page written here has a when line.
func TestMemoryConcurrentSessionsKeepEachPageLastWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "memory")
	memorySeedPage(t, root, "memory", "a-own.md", "A's own page")
	open := func() *Session {
		return newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
	}
	a, b, observer := open(), open(), open()
	ctx := context.Background()
	// Each call reports whether the tool succeeded; every call here should.
	write := func(s *Session, file, who string, round int, step string) bool {
		when, body := memoryRaceFields(who, round, step)
		_, err := s.memory.ExecWrite(ctx, s.memoryHost(), s.memoryDeps(), map[string]any{"scope": "personal", "file_path": file, "when": when, "content": body})
		return err == nil
	}
	del := func(s *Session, file string) bool {
		_, err := s.memory.ExecDelete(s.memoryHost(), s.memoryDeps(), map[string]any{"scope": "personal", "file_path": file})
		return err == nil
	}
	edit := func(s *Session, file, old, replacement string) bool {
		_, err := s.memory.ExecEdit(ctx, s.memoryHost(), s.memoryDeps(), map[string]any{"scope": "personal", "file_path": file, "edits": []any{map[string]any{"old_string": old, "new_string": replacement}}})
		return err == nil
	}
	if !edit(a, "a-own.md", "updated: 2026-10-01\n---\n", "updated: 2026-10-01\n---\nbody-v0\n") {
		t.Fatal("A could not seed its own page's body")
	}

	var writersDone atomic.Bool
	var observed sync.WaitGroup
	var renders, badRenders atomic.Int64
	var firstBad atomic.Value
	observed.Go(func() {
		for !writersDone.Load() {
			p := observer.readMemoryIndex("personal")
			renders.Add(1)
			if p.Status != "current" && p.Status != "missing" || strings.Contains(p.Content, memorypages.NoDescription) || strings.Contains(p.Content, memorypages.FrontmatterUnreadable) {
				badRenders.Add(1)
				firstBad.CompareAndSwap(nil, fmt.Sprintf("status=%s content=%q", p.Status, p.Content))
			}
		}
	})

	var lostWrites, resurrected int
	var firstViolation string
	for round := range memoryRaceRounds {
		start := make(chan struct{})
		var aOK, bOK [3]bool
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			aOK[0] = write(a, "shared.md", "A", round, "only")
			aOK[1] = write(a, "doomed.md", "A", round, "only")
			aOK[2] = edit(a, "a-own.md", fmt.Sprintf("body-v%d\n", round), fmt.Sprintf("body-v%d\n", round+1))
		})
		wg.Go(func() {
			<-start
			bOK[0] = write(b, "shared.md", "B", round, "first")
			bOK[1] = write(b, "shared.md", "B", round, "second")
			bOK[2] = write(b, "doomed.md", "B", round, "doomed") && del(b, "doomed.md")
		})
		close(start)
		wg.Wait()
		if aOK != [3]bool{true, true, true} || bOK != [3]bool{true, true, true} {
			t.Fatalf("round %d: a tool call failed (A=%v B=%v)", round, aOK, bOK)
		}
		shared := memoryPageState(t, filepath.Join(scope, "shared.md"))
		if shared != memoryRacePage("A", round, "only") && shared != memoryRacePage("B", round, "second") {
			lostWrites++
			if firstViolation == "" {
				firstViolation = fmt.Sprintf("round %d: shared.md=%q, want A's write or B's second write", round, shared)
			}
		}
		doomed := memoryPageState(t, filepath.Join(scope, "doomed.md"))
		if doomed != "" && doomed != memoryRacePage("A", round, "only") {
			resurrected++
			if firstViolation == "" {
				firstViolation = fmt.Sprintf("round %d: doomed.md=%q, want A's write or absent", round, doomed)
			}
		}
	}
	writersDone.Store(true)
	observed.Wait()

	own, err := os.ReadFile(filepath.Join(scope, "a-own.md"))
	ownOK := err == nil && strings.HasSuffix(string(own), fmt.Sprintf("---\nbody-v%d\n", memoryRaceRounds))
	t.Logf("%d rounds: %d lost writes, %d resurrected pages, %d of %d renders bad, own page ok=%t", memoryRaceRounds, lostWrites, resurrected, badRenders.Load(), renders.Load(), ownOK)
	if lostWrites > 0 || resurrected > 0 || badRenders.Load() > 0 || !ownOK {
		bad, _ := firstBad.Load().(string)
		t.Fatalf("%d rounds: %d lost writes, %d resurrected pages, %d of %d renders bad; own page=%q err=%v\nfirst page violation: %s\nfirst bad render: %.400s",
			memoryRaceRounds, lostWrites, resurrected, badRenders.Load(), renders.Load(), own, err, firstViolation, bad)
	}
}

// postWritePausingClock is the real clock, except that once armed, the first
// Now() made while the page at path already holds marker blocks until
// release closes. A tool that stamps the content it writes reads the clock
// before its write lands, so it never pauses. A stamp that reads the page
// back after the tool's write and writes it again reads the clock between
// the two, and is held there.
type postWritePausingClock struct {
	clock.Clock
	path, marker string
	armed        atomic.Bool
	paused       chan struct{}
	release      chan struct{}
}

func newPostWritePausingClock(path, marker string) *postWritePausingClock {
	return &postWritePausingClock{Clock: clock.Real(), path: path, marker: marker, paused: make(chan struct{}), release: make(chan struct{})}
}

func (c *postWritePausingClock) Now() time.Time {
	if c.armed.Load() {
		if raw, err := os.ReadFile(c.path); err == nil && strings.Contains(string(raw), c.marker) && c.armed.CompareAndSwap(true, false) {
			close(c.paused)
			<-c.release
		}
	}
	return c.Clock.Now()
}

// memoryStampRace runs A's memory_write of page with when and body, where body
// holds marker, and returns once A's write has landed: either A's tool
// returned, or it read the clock after the write and is held there. Either
// way, the page on disk must already carry A's stamps, so the tool wrote
// them with the page. finish lets A's tool go on and waits for it.
func memoryStampRace(t *testing.T, root, page, when, body, marker string) (finish func()) {
	t.Helper()
	clk := newPostWritePausingClock(filepath.Join(root, "memory", page), marker)
	a := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, clock: clk}))
	clk.armed.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := a.memory.ExecWrite(context.Background(), a.memoryHost(), a.memoryDeps(), map[string]any{"scope": "personal", "file_path": page, "when": when, "content": body})
		done <- err
	}()
	var aErr error
	returned := false
	select {
	case <-clk.paused:
	case aErr = <-done:
		returned = true
		if !clk.armed.CompareAndSwap(true, false) {
			// A late clock read paused after the tool returned; let it go.
			<-clk.paused
		}
	}
	raw, err := os.ReadFile(clk.path)
	if err != nil || !strings.Contains(string(raw), frontmatter.YAMLField("by", a.ID())) {
		t.Errorf("A's write landed without A's stamps (A returned=%t): page=%q err=%v", returned, raw, err)
	}
	return func() {
		close(clk.release)
		if !returned {
			aErr = <-done
		}
		if aErr != nil {
			t.Fatalf("A's write: %v", aErr)
		}
	}
}

// B reads the page A just wrote and deletes it, while A's tool may still be
// running. B saw A's content, so A's write came before B's delete: the page
// must stay deleted.
func TestMemoryStampDoesNotResurrectAPageDeletedAfterItWasRead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "memory", "fact.md")
	finish := memoryStampRace(t, root, "fact.md", "A's fact", "A-fact\n", "A-fact")
	b := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
	read, err := b.memory.ExecRead(context.Background(), b.memoryHost(), b.memoryDeps(), map[string]any{"scope": "personal", "file_path": "fact.md"})
	if err != nil || !strings.Contains(fmt.Sprint(read), "A-fact") {
		t.Fatalf("B's read=%v err=%v, want A's content", read, err)
	}
	if _, err := b.memory.ExecDelete(b.memoryHost(), b.memoryDeps(), map[string]any{"scope": "personal", "file_path": "fact.md"}); err != nil {
		t.Fatalf("B's delete: %v", err)
	}
	finish()
	if raw, err := os.ReadFile(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("B deleted the page after reading A's write, but it exists again: %q (err=%v)", raw, err)
	}
}

// B edits the content A just wrote, while A's tool may still be running.
// B's edit applied to A's content, so it came after A's write: the page must
// keep B's edit.
func TestMemoryStampDoesNotUndoAnEditOfThePageItStamps(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "memory", "fact.md")
	finish := memoryStampRace(t, root, "fact.md", "A's fact", "A-fact\n", "A-fact")
	b := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
	if _, err := b.memory.ExecEdit(context.Background(), b.memoryHost(), b.memoryDeps(), map[string]any{"scope": "personal", "file_path": "fact.md", "edits": []any{map[string]any{"old_string": "A-fact", "new_string": "B-corrected-fact"}}}); err != nil {
		t.Fatalf("B's edit: %v", err)
	}
	finish()
	if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), "B-corrected-fact") {
		t.Fatalf("B's edit of A's write was lost: page=%q err=%v", raw, err)
	}
}
