package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
)

// deniedResult builds a tool.ExecResult carrying a typed file-tool sandbox denial,
// exactly as ExecuteCall would return one after a securepath refusal.
func deniedResult(path string) (tool.ExecResult, *sandbox.DeniedError) {
	d := &sandbox.DeniedError{
		Mode:        sandbox.ModeReadOnly,
		Tool:        "write_file",
		Path:        path,
		Reason:      "outside the sandbox's writable roots",
		ReasonKind:  sandbox.DenialOutsideWriteRoots, // a CURABLE containment denial
		GrantTarget: path,                            // whose grant could complete it
	}
	return tool.ExecResult{
		ToolName:   "write_file",
		CallID:     "call_1",
		Output:     d.Error(),
		FullOutput: d.Error(),
		IsError:    true,
		Err:        d,
	}, d
}

// succeededResult is what a re-run under a grant returns.
func succeededResult() tool.ExecResult {
	return tool.ExecResult{ToolName: "write_file", CallID: "call_1", Output: "wrote /etc/hosts", FullOutput: "wrote /etc/hosts"}
}

// escalatableSession returns a root, interactive session with one live subscriber
// — the only configuration that escalates.
func escalatableSession(t *testing.T, opts ...sessionOpt) *Session {
	t.Helper()
	s := newSession(t, opts...)
	s.SetSubscriberCountFunc(func() int { return 1 })
	return s
}

// pendingIDs snapshots the ids of currently-blocked escalations.
func pendingIDs(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.pendingEscalations))
	for id := range s.pendingEscalations {
		ids = append(ids, id)
	}
	return ids
}

// awaitPending blocks until exactly want escalations are pending (or fails).
func awaitPending(t *testing.T, s *Session, want int) []string {
	t.Helper()
	var ids []string
	testwait.UntilSeen(t, fmt.Sprintf("%d pending escalations", want), func() (bool, string) {
		ids = pendingIDs(s)
		return len(ids) == want, strconv.Itoa(len(ids))
	})
	return ids
}

// noRerun fails the test if the re-run path is ever taken.
func noRerun(t *testing.T) func(context.Context) tool.ExecResult {
	t.Helper()
	return func(context.Context) tool.ExecResult {
		t.Fatal("rerun must not be called for a non-escalating denial")
		return tool.ExecResult{}
	}
}

// startEscalation launches escalateOnSandboxDenial on s in its own goroutine
// and returns the buffered channel its final result lands in.
func startEscalation(ctx context.Context, s *Session, callName string, res tool.ExecResult, rerun func(context.Context) tool.ExecResult) <-chan tool.ExecResult {
	done := make(chan tool.ExecResult, 1)
	go func() { done <- s.escalateOnSandboxDenial(ctx, callName, res, rerun) }()
	return done
}

// rerunSucceeds is the re-run closure for an approval whose call succeeds.
func rerunSucceeds(context.Context) tool.ExecResult { return succeededResult() }

func TestEscalation_GateMatrix(t *testing.T) {
	t.Parallel()
	res, _ := deniedResult("/etc/hosts")

	// Each case configures the session fully: only "with a live subscriber, root,
	// interactive, non-sensitive" escalates. The base leaves subscriberCountFn nil.
	cases := []struct {
		name   string
		mutate func(*Session)
	}{
		{"non_interactive", func(s *Session) {
			s.SetSubscriberCountFunc(func() int { return 1 })
			s.cfg.NonInteractive = true
		}},
		{"subagent", func(s *Session) {
			s.SetSubscriberCountFunc(func() int { return 1 })
			s.restoredMetaIsSubagent = true
		}},
		{"zero_subscribers", func(s *Session) { s.SetSubscriberCountFunc(func() int { return 0 }) }},
		{"nil_subscriber_probe", func(s *Session) { /* leave subscriberCountFn nil */ }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t)
			tc.mutate(s)
			got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
			if !got.IsError || got.Err == nil {
				t.Fatalf("non-escalating denial must return the original typed error, got %+v", got)
			}
			if len(pendingIDs(s)) != 0 {
				t.Fatalf("no escalation should be pending, saw %v", pendingIDs(s))
			}
		})
	}
}

func TestEscalation_SensitiveDenialNeverEscalates(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	d := &sandbox.DeniedError{Mode: sandbox.ModeReadOnly, Tool: "read_file", Path: "/home/u/.ssh/id_rsa", Reason: "credential path masked", Sensitive: true, ReasonKind: sandbox.DenialMasked}
	res := tool.ExecResult{ToolName: "read_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
	got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
	if !errors.Is(got.Err, d) {
		t.Fatal("a sensitive (masked-secret) denial must stay final, never escalate")
	}
}

func TestEscalation_OnlySingleFileToolsEscalate(t *testing.T) {
	t.Parallel()
	// Only the single-file tools escalate; multi-file (apply_patch) and the browse
	// tools (which walk a directory subtree) stay final, so one grant can never
	// widen more than one leaf. Their underlying denials carry Tool=="write_file"
	// or a read tool, but the allowlist keys on the invoking call name.
	d := &sandbox.DeniedError{Mode: sandbox.ModeReadOnly, Tool: "write_file", Path: "/wt/f", Reason: "writes are denied in this sandbox mode", ReasonKind: sandbox.DenialWritesDisabled, GrantTarget: "/wt/f"}
	res := tool.ExecResult{ToolName: "x", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
	for _, callName := range []string{"apply_patch", "glob", "grep", "list_dir", "shell", "read_file_all"} {
		s := escalatableSession(t)
		got := s.escalateOnSandboxDenial(context.Background(), callName, res, noRerun(t))
		if !errors.Is(got.Err, d) {
			t.Fatalf("%s denial must stay final (not a single-file tool)", callName)
		}
		if len(pendingIDs(s)) != 0 {
			t.Fatalf("%s must not register a pending escalation", callName)
		}
	}
}

func TestEscalation_OnlyCurableContainmentDenialsEscalate(t *testing.T) {
	t.Parallel()
	// Uncurable reasons re-deny deterministically on re-run, so they must NOT raise
	// a futile approval card — they stay final like today. Includes the unspecified
	// zero value (fail-closed).
	final := []sandbox.DenialReason{
		sandbox.DenialGitProtected, sandbox.DenialSymlink, sandbox.DenialEscape,
		sandbox.DenialMasked, sandbox.DenialRootTarget, sandbox.DenialUnspecified,
	}
	for _, rk := range final {
		s := escalatableSession(t)
		d := &sandbox.DeniedError{Tool: "write_file", Path: "/wt/f", ReasonKind: rk, GrantTarget: "/wt/f"}
		res := tool.ExecResult{ToolName: "write_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
		got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
		if !errors.Is(got.Err, d) {
			t.Fatalf("reason %v is uncurable and must stay final", rk)
		}
		if len(pendingIDs(s)) != 0 {
			t.Fatalf("reason %v must not raise an escalation", rk)
		}
	}

	// Curable containment reasons DO escalate (for a single-file tool).
	curable := []sandbox.DenialReason{
		sandbox.DenialOutsideReadRoots, sandbox.DenialOutsideWriteRoots, sandbox.DenialWritesDisabled,
	}
	for _, rk := range curable {
		s := escalatableSession(t)
		d := &sandbox.DeniedError{Tool: "read_file", Path: "/etc/x", ReasonKind: rk, GrantTarget: "/etc/x"}
		res := tool.ExecResult{ToolName: "read_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
		done := startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
		ids := awaitPending(t, s, 1)
		if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
			t.Fatalf("resolve: %v", err)
		}
		<-done
	}

	// A containment denial with no GrantTarget is one the grant would refuse at
	// the resolved location (a missing parent, a symlinked leaf, a masked or
	// protected spelling), so it stays final too.
	for _, rk := range curable {
		s := escalatableSession(t)
		d := &sandbox.DeniedError{Tool: "read_file", Path: "/etc/x", ReasonKind: rk}
		res := tool.ExecResult{ToolName: "read_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
		got := s.escalateOnSandboxDenial(context.Background(), "read_file", res, noRerun(t))
		if !errors.Is(got.Err, d) || len(pendingIDs(s)) != 0 {
			t.Fatalf("reason %v without a grant target must stay final", rk)
		}
	}
}

func TestEscalation_HasAndListPending(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	if s.hasPendingEscalations() {
		t.Fatal("no escalation should be pending initially")
	}
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	if !s.hasPendingEscalations() {
		t.Fatal("HasPendingEscalations must be true while blocked (drives the cross-session attention flag)")
	}
	list := s.PendingEscalations()
	if len(list) != 1 || list[0].EscalationID != ids[0] || list[0].DeniedPath != "/etc/hosts" {
		t.Fatalf("PendingEscalations must expose the redacted card payload for the snapshot: %+v", list)
	}
	if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	<-done
	if s.hasPendingEscalations() || len(s.PendingEscalations()) != 0 {
		t.Fatal("pending escalation state must clear after resolve")
	}
}

func TestEscalation_SnapshotIsInStableRaiseOrder(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	// Raise three escalations in a known order; the snapshot must come back in that
	// raise order every time (not Go's random map order), so a fresh-entry client
	// answers them in the same FIFO as a client that saw them live.
	paths := []string{"/a/first", "/b/second", "/c/third"}
	dones := make([]<-chan tool.ExecResult, len(paths))
	for i, p := range paths {
		res, _ := deniedResult(p)
		dones[i] = startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
		awaitPending(t, s, i+1) // ensure this one registered before raising the next
	}

	for range 5 {
		snap := s.PendingEscalations()
		if len(snap) != len(paths) {
			t.Fatalf("expected %d pending, got %d", len(paths), len(snap))
		}
		for i, p := range paths {
			if snap[i].DeniedPath != p {
				t.Fatalf("snapshot must be in raise order; index %d = %q, want %q (%+v)", i, snap[i].DeniedPath, p, snap)
			}
		}
	}

	for _, id := range pendingIDs(s) {
		_ = s.ResolveSandboxEscalation(id, false)
	}
	for _, d := range dones {
		<-d
	}
}

func TestEscalation_NonSandboxErrorUntouched(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res := tool.ExecResult{ToolName: "shell", CallID: "c", IsError: true, FullOutput: "boom", Err: context.DeadlineExceeded}
	got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
	if got.FullOutput != "boom" {
		t.Fatal("a non-sandbox error must pass through untouched")
	}
}

func TestEscalation_ApproveThreadsInvocationGrant(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, denied := deniedResult("/etc/hosts")

	var gotGrant escalationGrant
	var grantOK bool
	rerun := func(ctx context.Context) tool.ExecResult {
		gotGrant, grantOK = invocationGrant(ctx)
		return succeededResult()
	}

	done := startEscalation(context.Background(), s, "write_file", res, rerun)

	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve approve: %v", err)
	}
	got := <-done

	if want := (escalationGrant{path: denied.Path, target: denied.Path}); !grantOK || gotGrant != want {
		t.Fatalf("re-run ctx must carry the granted path %+v, got %+v (ok=%v)", want, gotGrant, grantOK)
	}
	if got.IsError || got.FullOutput != "wrote /etc/hosts" {
		t.Fatalf("approve must return the successful re-run output, got %+v", got)
	}
	// The grant must not have leaked onto the session or its policy.
	if len(pendingIDs(s)) != 0 {
		t.Fatalf("escalation should be removed after resolve, saw %v", pendingIDs(s))
	}
}

// A denial whose path crosses a symlink shows the resolved target on the card,
// notes the path as requested, and grants exactly that target.
func TestEscalation_ApprovalTargetsResolvedLocation(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, denied := deniedResult("/tmp/link/out.txt")
	denied.GrantTarget = "/private/tmp/real/out.txt"

	grants := make(chan escalationGrant, 1)
	rerun := func(ctx context.Context) tool.ExecResult {
		grant, _ := invocationGrant(ctx)
		grants <- grant
		return succeededResult()
	}
	done := startEscalation(context.Background(), s, "write_file", res, rerun)

	ids := awaitPending(t, s, 1)
	card := s.PendingEscalations()[0]
	if card.DeniedPath != denied.GrantTarget || card.RequestedPath != denied.Path {
		t.Fatalf("card shows target %q requested as %q; want target %q requested as %q", card.DeniedPath, card.RequestedPath, denied.GrantTarget, denied.Path)
	}
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve approve: %v", err)
	}
	<-done
	if got, want := <-grants, (escalationGrant{path: denied.Path, target: denied.GrantTarget}); got != want {
		t.Fatalf("re-run grant = %+v, want %+v", got, want)
	}
}

func TestEscalation_DenyReturnsTypedError(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, denied := deniedResult("/etc/hosts")

	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))

	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve deny: %v", err)
	}
	got := <-done
	if !errors.Is(got.Err, denied) || !got.IsError || got.FullOutput != res.FullOutput {
		t.Fatalf("deny must return the original typed denial byte-for-byte, got %+v", got)
	}
}

func TestEscalation_ContextCancelDenies(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")
	ctx, cancel := context.WithCancel(context.Background())

	done := startEscalation(ctx, s, "write_file", res, noRerun(t))

	awaitPending(t, s, 1)
	cancel() // turn interrupt
	got := <-done
	if !got.IsError {
		t.Fatal("a context cancel (turn interrupt) must resolve to the typed denial")
	}
	if len(pendingIDs(s)) != 0 {
		t.Fatalf("cancel must clear the pending escalation, saw %v", pendingIDs(s))
	}
}

func TestEscalation_CloseCancels(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")

	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))

	awaitPending(t, s, 1)
	s.Close()
	select {
	case got := <-done:
		if !got.IsError {
			t.Fatal("Close must resolve a blocked escalation to the typed denial")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not unblock the escalation (goroutine leak)")
	}
}

func TestEscalation_UnknownResolveIsError(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	if err := s.ResolveSandboxEscalation("no_such_id", true); err == nil {
		t.Fatal("resolving an unknown id must return an error, not panic or block")
	}
}

func TestEscalation_DoubleResolveSecondIsError(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	<-done
	if err := s.ResolveSandboxEscalation(ids[0], true); err == nil {
		t.Fatal("a second resolve of the same id must error (no double-approve)")
	}
}

func TestEscalation_ConcurrentDenialsDistinctWaiters(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	resA, _ := deniedResult("/etc/hosts")
	resB, _ := deniedResult("/etc/passwd")

	outA := startEscalation(context.Background(), s, "write_file", resA, func(context.Context) tool.ExecResult {
		return tool.ExecResult{FullOutput: "approved"}
	})
	outB := startEscalation(context.Background(), s, "write_file", resB, func(context.Context) tool.ExecResult {
		return tool.ExecResult{FullOutput: "approved"}
	})

	ids := awaitPending(t, s, 2)
	// Approve one, deny the other. Map order is nondeterministic, so both reruns
	// return "approved"; we assert exactly one waiter approved and one denied —
	// proving each id routes to its own distinct waiter, never cross-wiring.
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve[0]: %v", err)
	}
	if err := s.ResolveSandboxEscalation(ids[1], false); err != nil {
		t.Fatalf("resolve[1]: %v", err)
	}
	approved := 0
	denied := 0
	for _, r := range []tool.ExecResult{<-outA, <-outB} {
		if r.FullOutput == "approved" && !r.IsError {
			approved++
		} else if r.IsError {
			denied++
		}
	}
	if approved != 1 || denied != 1 {
		t.Fatalf("two distinct waiters must each get their own decision; approved=%d denied=%d", approved, denied)
	}
}

func TestEscalation_EmitsRedactedRequestedEvent(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	// A non-sensitive denial carries the full literal path for informed consent.
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	_ = s.ResolveSandboxEscalation(ids[0], true)
	<-done

	s.Close()
	<-drained
	var found *events.SandboxEscalationRequestedData
	for i := range evs {
		if d, ok := evs[i].Data.(events.SandboxEscalationRequestedData); ok {
			found = &d
		}
	}
	if found == nil {
		t.Fatal("escalateOnSandboxDenial must emit EventSandboxEscalationRequested before blocking")
	}
	if found.DeniedPath != "/etc/hosts" {
		t.Fatalf("event must carry the full path for informed consent, got %q", found.DeniedPath)
	}
	if found.Kind != string(sandbox.EscalationFileTool) {
		t.Fatalf("a file-tool denial must project the file_tool kind, got %q", found.Kind)
	}
}

func TestEscalation_NeverAppendsHistory(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	before := len(s.history)
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	_ = s.ResolveSandboxEscalation(ids[0], true)
	<-done
	if len(s.history) != before {
		t.Fatalf("escalation must never append a turn to history: before=%d after=%d", before, len(s.history))
	}
}

// startEventDrain starts a goroutine appending every event on s.Events() to
// *evs (guarded by mu), for tests that need to inspect the raw event stream.
// The returned channel closes when the drain loop ends — i.e. after Close()
// has closed the event stream AND every delivered event has been appended —
// so a test that has closed the session can await it and then read *evs as
// final, with no sleep or deadline.
func startEventDrain(s *Session, mu *sync.Mutex, evs *[]events.SessionEvent) chan struct{} {
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range s.Events() {
			mu.Lock()
			*evs = append(*evs, ev)
			mu.Unlock()
		}
	}()
	return drained
}

// resolvedEventsAfterClose closes the session, waits for the drain to deliver
// every event, and counts the resolved events for the escalation id.
func resolvedEventsAfterClose(s *Session, drained <-chan struct{}, evs *[]events.SessionEvent, id string) int {
	s.Close()
	<-drained
	n := 0
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.SandboxEscalationResolvedData); ok && d.EscalationID == id {
			n++
		}
	}
	return n
}

// TestEscalation_EmitsResolvedEventOnExplicitResolve (wire-honesty spec Part
// B, clearing path 1 of 3: explicit resolve) proves escalateOnSandboxDenial's
// convergence-point exit emits EventSandboxEscalationResolved exactly once
// when ResolveSandboxEscalation delivers the human's decision.
func TestEscalation_EmitsResolvedEventOnExplicitResolve(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))
	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	<-done
	if n := resolvedEventsAfterClose(s, drained, &evs, ids[0]); n != 1 {
		t.Fatalf("escalation %q emitted %d resolved events, want exactly 1", ids[0], n)
	}
}

// TestEscalation_EmitsResolvedEventOnTurnInterrupt (wire-honesty spec Part B,
// clearing path 2 of 3: turn-interrupt) proves the same convergence-point exit
// emits EventSandboxEscalationResolved exactly once when the tool-exec ctx is
// cancelled (the select's ctx.Done() arm), independent of any explicit
// resolve.
func TestEscalation_EmitsResolvedEventOnTurnInterrupt(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	res, _ := deniedResult("/etc/hosts")
	ctx, cancel := context.WithCancel(context.Background())
	done := startEscalation(ctx, s, "write_file", res, noRerun(t))
	ids := awaitPending(t, s, 1)
	cancel() // turn interrupt
	<-done
	if n := resolvedEventsAfterClose(s, drained, &evs, ids[0]); n != 1 {
		t.Fatalf("escalation %q emitted %d resolved events, want exactly 1", ids[0], n)
	}
}

// TestEscalation_CloseEmitsAtMostOneResolvedEvent (wire-honesty spec Part B,
// clearing path 3 of 3: session close) pins what the close path actually
// guarantees. Unlike resolve/interrupt (paths 1-2 above, where the session
// outlives the emit and exactly-once delivery is deterministic), close races
// the convergence defer against its own teardown: cancelAllEscalations
// unblocks the waiter and Close then proceeds to
// close the event stream, so the defer's emit lands only if it reaches
// sendEvent before stream.closed flips — sendEvent drops post-close sends by
// design (best-effort, accepted at review). This test's escalation goroutine
// is caller-owned and unjoined by Close (the production tool-execution path
// is ordered by toolEventsWG; a bare test goroutine is not), so
// delivery here is genuinely unordered. The close-path contract is therefore:
// the escalation returns, the waiter is pruned, and the resolved event
// appears AT MOST once — never twice, regardless of which select arm won.
func TestEscalation_CloseEmitsAtMostOneResolvedEvent(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))
	ids := awaitPending(t, s, 1)
	s.Close()
	// done receives only after escalateOnSandboxDenial has fully returned —
	// deferred waiter-prune and emit attempt included — and drained closes
	// only after Close's close(s.stream.queue) ended the drain loop with every
	// delivered event appended. After both, evs is final: no sleep, no
	// deadline, and a dropped emit is indistinguishable from none ever sent,
	// which is exactly the contract under test.
	<-done
	n := resolvedEventsAfterClose(s, drained, &evs, ids[0])
	awaitPending(t, s, 0)
	if n > 1 {
		t.Fatalf("escalation %q emitted %d resolved events on close, want at most 1", ids[0], n)
	}
}

// recordingEscalationSession is escalatableSession with a transcript, so the
// approval history NOTICE has somewhere to land.
func recordingEscalationSession(t *testing.T) *Session {
	t.Helper()
	return escalatableSession(t, withConfig(SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
}

// approvalDecisions lists the approval NOTICE entries the transcript holds.
func approvalDecisions(t *testing.T, s *Session) []schema.ApprovalDecisionNotice {
	t.Helper()
	var decisions []schema.ApprovalDecisionNotice
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice) {
		if notice := turn.Notice; notice != nil && notice.Kind == schema.NoticeApprovalDecision {
			if notice.ApprovalDecision == nil {
				t.Fatalf("approval NOTICE without its payload: %+v", notice)
			}
			decisions = append(decisions, *notice.ApprovalDecision)
		}
	}
	return decisions
}

// A human's Allow or Deny is history (S16): the transcript records the
// decision, naming the tool, the card's kind and the path, so approval
// history reads the same after a reload as it did live.
func TestEscalation_RecordsTheHumansDecision(t *testing.T) {
	for _, approve := range []bool{true, false} {
		t.Run(fmt.Sprintf("approve=%v", approve), func(t *testing.T) {
			s := recordingEscalationSession(t)
			res, denied := deniedResult("/etc/hosts")
			done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
			ids := awaitPending(t, s, 1)
			if err := s.ResolveSandboxEscalation(ids[0], approve); err != nil {
				t.Fatalf("resolve: %v", err)
			}
			<-done
			want := schema.ApprovalDecisionNotice{EscalationID: ids[0], Approved: approve, Tool: denied.Tool, Kind: "file_tool", DeniedPath: denied.Path}
			if got := approvalDecisions(t, s); len(got) != 1 || got[0] != want {
				t.Fatalf("recorded %+v, want exactly %+v", got, want)
			}
		})
	}
}

// A decision the session accepted is history even when the waiting call
// never reads it: a stop that lands with the human's Allow can win the
// call's select, and the Allow must still be recorded. The waiter here has no
// call reading its channel at all, which is that race decided for the stop.
func TestEscalation_RecordsAnAcceptedDecisionTheStoppedCallNeverRead(t *testing.T) {
	s := recordingEscalationSession(t)
	_, denied := deniedResult("/etc/hosts")
	req := sandbox.NewEscalationRequest("esc_raced", denied)
	s.mu.Lock()
	s.pendingEscalations = map[string]*escalationWaiter{
		req.ID: {ch: make(chan sandbox.EscalationDecision, 1), data: escalationRequestedData(req)},
	}
	s.mu.Unlock()
	if err := s.ResolveSandboxEscalation(req.ID, true); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := schema.ApprovalDecisionNotice{EscalationID: req.ID, Approved: true, Tool: denied.Tool, Kind: "file_tool", DeniedPath: denied.Path}
	if got := approvalDecisions(t, s); len(got) != 1 || got[0] != want {
		t.Fatalf("recorded %+v, want exactly %+v", got, want)
	}
}

// Stopping the turn or closing the session ends the wait without a human
// decision, so nothing is recorded as allowed or denied.
func TestEscalation_RecordsNoDecisionWithoutAHuman(t *testing.T) {
	t.Run("turn interrupted", func(t *testing.T) {
		s := recordingEscalationSession(t)
		res, _ := deniedResult("/etc/hosts")
		ctx, cancel := context.WithCancel(context.Background())
		done := startEscalation(ctx, s, "write_file", res, noRerun(t))
		awaitPending(t, s, 1)
		cancel()
		<-done
		if got := approvalDecisions(t, s); len(got) != 0 {
			t.Fatalf("an interrupted escalation recorded %+v", got)
		}
	})
	t.Run("session closed", func(t *testing.T) {
		s := recordingEscalationSession(t)
		res, _ := deniedResult("/etc/hosts")
		done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))
		awaitPending(t, s, 1)
		s.Close()
		select {
		case got := <-done:
			if !got.IsError {
				t.Fatal("Close must still resolve a blocked escalation to the typed denial")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("Close did not unblock the escalation")
		}
		if got := approvalDecisions(t, s); len(got) != 0 {
			t.Fatalf("a closed session recorded %+v as a decision", got)
		}
	})
}
