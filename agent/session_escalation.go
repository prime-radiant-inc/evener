package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sync/atomic"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// sandboxGranter is the execution environment's ability to produce a short-lived
// clone that permits EXACTLY one extra path for a single re-dispatch (the M7 grant),
// landing at the target the human approved. Only the real LocalExecutionEnvironment
// implements it; a test/other env that does not simply re-runs unchanged (and
// re-denies — safe).
type sandboxGranter interface {
	WithSandboxInvocationGrant(path, target string) execenv.ExecutionEnvironment
}

// M7 — in-UI sandbox-exemption escalation.
//
// This is a NEW human-gated approval primitive, the inverse of ask_user on every
// axis. ask_user is model-initiated, ends the turn, is visible in the transcript,
// and is answered by the user's next input. An escalation is HARNESS-initiated (a
// reaction to a typed sandbox denial, no tool call), BLOCKS mid-tool, is INVISIBLE
// to the model (never a schema.Turn), and is answered by a NEW resolve request that
// unblocks the specific waiting tool-exec goroutine.
//
// The four walls, each defended here:
//   - Not triggerable: only escalateOnSandboxDenial raises one, off a typed denial.
//     No tool exposes it to the model.
//   - Not approvable by the model: the only resolver is ResolveSandboxEscalation,
//     driven by the UI's out-of-band request; it is never advertised as a tool.
//   - Not observable: escalateOnSandboxDenial never appends to s.history — only the
//     final tool result (approved re-run OR typed denial) enters the model context.
//   - Not replayable: the pending map is never persisted, so a crashed/resumed
//     session has no pending escalation; the interrupted call reads as an IsError
//     orphan-repair placeholder, exactly like an interrupted ask_user.

// escalationWaiter is one blocked, unresolved escalation: the buffered channel its
// tool-exec goroutine parks on, plus the redacted card payload the daemon
// snapshots onto thread/read. The payload is the same
// human-facing event data emitted on the stream — never anything the model sees.
type escalationWaiter struct {
	ch   chan sandbox.EscalationDecision
	data events.SandboxEscalationRequestedData
	// seq is the monotonic raise order (from escalationSeq), so the snapshot can be
	// returned in a STABLE, raise-order FIFO — matching what a client that saw the
	// escalations live already tracks — instead of Go's random map order.
	seq uint64
}

// ctxEscalationGrantKey carries a single approved grant on the context of one
// approved re-dispatch. It is a per-invocation grant: it lives only on that one
// call's context, never on the session and never on the resolved policy, so it
// cannot leak to any later call.
type ctxEscalationGrantKey struct{}

// escalationGrant is one approved grant: the path the denied call named, and
// the target the approval card showed, where the re-dispatch lands.
type escalationGrant struct {
	path, target string
}

// withInvocationGrant returns ctx carrying a single grant for one tool
// re-dispatch. The execenv layer consults it for exactly that call.
func withInvocationGrant(ctx context.Context, grant escalationGrant) context.Context {
	return context.WithValue(ctx, ctxEscalationGrantKey{}, grant)
}

// invocationGrant returns the grant on ctx for the current re-dispatch, if any.
// A grant is present only inside an approved re-run.
func invocationGrant(ctx context.Context) (escalationGrant, bool) {
	g, ok := ctx.Value(ctxEscalationGrantKey{}).(escalationGrant)
	return g, ok && g.path != ""
}

// SetSubscriberCountFunc injects the "is a human actually watching this thread"
// probe. The daemon wires it to appserver.SubscriberCount(threadID); a session with
// no server attached leaves it nil, which reads as zero (never blocks a card no one
// can answer).
func (s *Session) SetSubscriberCountFunc(f func() int) {
	s.mu.Lock()
	s.subscriberCountFn = f
	s.mu.Unlock()
}

// subscriberCount reports the live AppWire subscriber count, or 0 when no probe is
// wired.
func (s *Session) subscriberCount() int {
	s.mu.Lock()
	f := s.subscriberCountFn
	s.mu.Unlock()
	if f == nil {
		return 0
	}
	return f()
}

// escalatableTools is the ALLOWLIST of tools whose denial may be escalated: the
// single-FILE tools, each of which touches exactly one leaf per call, so a
// single-leaf per-invocation grant is well-defined. Everything else stays final:
//   - apply_patch touches MANY files in one call, so one grant could not cover the
//     rest (re-running would just re-hit the next denial);
//   - the browse tools (glob/grep/list_dir) resolve a base DIRECTORY and walk its
//     subtree, so granting the base would widen a whole subtree, not one leaf;
//   - shell/kernel denials produce no re-runnable grant (see the M7 spec on why
//     bwrap masking makes shell escalation unbuildable).
//
// An allowlist (rather than a denylist) fails closed: a new tool is non-escalatable
// until it is explicitly, deliberately added here.
var escalatableTools = map[string]bool{
	"read_file":  true,
	"write_file": true,
	"edit_file":  true,
}

// escalationAllowed reports whether a denial is eligible for human escalation. It
// uses ask_user's root-only interactive gate (NonInteractive || subagent), except
// that an attached ask responder never enables it: a scripted answerer must not
// approve a sandbox bypass. It adds
// the reconciliation zero-subscriber rule, restricts escalation to the single-file
// tools (escalatableTools), and — critically — only raises a card for a denial a
// per-invocation single-leaf grant could actually CURE: a CONTAINMENT denial
// (outside the roots). A masked/git-protected/symlinked/escape denial re-denies
// deterministically on re-run, so escalating it would show the human "Allowed once"
// while the model still gets a denial; those stay final. The reason is a TYPED kind
// (denied.ReasonKind.Curable()), never a match on display text, and it fails closed
// for an unclassified kind. Curable() excludes DenialMasked, so it subsumes the old
// Sensitive check. A containment denial also needs a GrantTarget: the file-tool
// layer leaves it empty when the grant would refuse at the resolved location (a
// missing parent, a symlinked final component, a masked or git-protected
// spelling), and that denial stays final too.
//
// callName is the tool the MODEL invoked (apply_patch's underlying writes carry
// Tool=="write_file" on the denial, so the allowlist keys on the call, not the
// denial's Tool). Everything excluded stays final, exactly as a non-interactive
// session.
func (s *Session) escalationAllowed(callName string, denied *sandbox.DeniedError) bool {
	if !s.isInteractiveRoot() {
		return false
	}
	if !escalatableTools[callName] {
		return false
	}
	if !denied.ReasonKind.Curable() || denied.GrantTarget == "" {
		return false
	}
	if s.subscriberCount() == 0 {
		return false
	}
	return true
}

// escalateOnSandboxDenial is the primitive's chokepoint. Given a tool result that
// MAY carry a typed sandbox denial and a rerun closure that re-dispatches the same
// invocation, it decides:
//
//   - not a sandbox denial, or not escalatable → return res unchanged (final);
//   - escalatable → register a pending escalation, emit the human-facing approval
//     card, and BLOCK the tool-exec goroutine until a human resolves it or the turn
//     is interrupted / the session closes.
//
// On approve it calls rerun with the granted path threaded on the context (the
// grant is per-invocation and consumed by the execenv layer). On deny / interrupt /
// close it returns the original typed denial, exactly as a non-interactive session
// already does. It NEVER touches s.history.
func (s *Session) escalateOnSandboxDenial(ctx context.Context, callName string, res tool.ExecResult, rerun func(context.Context) tool.ExecResult) tool.ExecResult {
	return s.escalateOnSandboxDenialWithIDs(ctx, callName, "", "", res, rerun)
}

func (s *Session) escalateOnSandboxDenialWithIDs(ctx context.Context, callName, outerCallID, innerCallID string, res tool.ExecResult, rerun func(context.Context) tool.ExecResult) tool.ExecResult {
	denied, ok := sandbox.AsDenied(res.Err)
	if !ok || !s.escalationAllowed(callName, denied) {
		return res
	}
	work, admitted := s.beginEnvWork("sandbox-escalation")
	if !admitted {
		return res
	}
	defer s.endEnvWork(work)

	id, seq := newEscalationID()
	ch := make(chan sandbox.EscalationDecision, 1)
	req := sandbox.NewEscalationRequest(id, denied)
	data := escalationRequestedData(req)
	data.OuterCallID = outerCallID
	data.InnerCallID = innerCallID

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return res // a session already tearing down denies rather than blocks
	}
	if s.pendingEscalations == nil {
		s.pendingEscalations = map[string]*escalationWaiter{}
	}
	s.pendingEscalations[id] = &escalationWaiter{ch: ch, data: data, seq: seq}
	s.syncIdleBlockedLocked()
	s.mu.Unlock()

	// Remove the waiter on every exit path (resolve, interrupt, close). Idempotent
	// with ResolveSandboxEscalation's delete and cancelAllEscalations's clear.
	//
	// The resolved broadcast (wire-honesty spec Part B) fires from this SAME
	// defer — the convergence point every exit path funnels through — rather
	// than from each clearing site individually. That is deliberate: a close
	// begins by cancelling the turn ctx (session_lifecycle.go) before it calls
	// cancelAllEscalations, so the goroutine's own ctx.Done() arm below often
	// wins the race and clears the waiter first, leaving a close-site emit an
	// empty-map no-op. Emitting here instead fires exactly once per escalation
	// no matter which arm of the select unblocked it.
	defer func() {
		s.mu.Lock()
		delete(s.pendingEscalations, id)
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		s.emit(events.SandboxEscalationResolvedData{EscalationID: id})
	}()

	// Emit the card BEFORE blocking so RecordAppEvent → Broadcast pushes it to the
	// human, then the goroutine waits. The payload carries the FULL denied path for
	// informed consent (only non-sensitive, grant-curable denials reach here; a
	// sensitive path would degrade to "<denied>") — never file contents.
	s.emit(data)

	select {
	case d, decided := <-ch:
		if !decided {
			// cancelAllEscalations closed the channel: the session is closing,
			// and no human answered.
			return res
		}
		if d.Approve {
			return rerun(withInvocationGrant(ctx, escalationGrant{path: denied.Path, target: denied.GrantTarget}))
		}
		return res
	case <-ctx.Done():
		return res
	}
}

// ResolveSandboxEscalation delivers a human decision to the blocked tool-exec
// goroutine for id. It is the ONLY resolver — the daemon's UI resolve handler calls
// it, never the model. Resolving an unknown or already-resolved id is a clean error
// (no panic, no block), so a double-click or a stale card cannot double-approve.
func (s *Session) ResolveSandboxEscalation(id string, approve bool) error {
	return s.ResolveSandboxEscalationAs(id, approve, schema.SessionActor{Kind: "human"})
}

// ResolveSandboxEscalationAs delivers a sandbox decision attributed to actor.
func (s *Session) ResolveSandboxEscalationAs(id string, approve bool, actor schema.SessionActor) error {
	if err := validateSessionActor(actor, appwire.MethodEvenerSandboxEscalationResolve); err != nil {
		return err
	}
	s.mu.Lock()
	w, ok := s.pendingEscalations[id]
	if ok {
		delete(s.pendingEscalations, id)
		s.syncIdleBlockedLocked()
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("sandbox escalation %q is not pending (unknown or already resolved)", id)
	}
	// The human's answer is history. It is recorded here, where the session
	// accepts it, rather than by the waiting call: a turn stopped at the same
	// moment can win that call's select and never read the answer. Recording
	// before the send also puts it before the re-run's result.
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeApprovalDecision, Actor: actor, ApprovalDecision: &schema.ApprovalDecisionNotice{
		EscalationID: id,
		Approved:     approve,
		Tool:         w.data.Tool,
		Kind:         w.data.Kind,
		DeniedPath:   w.data.DeniedPath,
	}})
	w.ch <- sandbox.EscalationDecision{Approve: approve} // buffered(1); exactly one send
	return nil
}

// hasPendingEscalations reports whether any sandbox-exemption escalation is
// currently blocked awaiting a human. The daemon surfaces it on AppWire as an
// attention flag so the owning session lights up cross-session (the hub's
// needs-you badge) — it is a HUMAN-CLIENT signal, never shown to the model.
func (s *Session) hasPendingEscalations() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pendingEscalations) > 0
}

// PendingEscalations returns the redacted card payloads of the currently-blocked
// escalations, for the thread/read snapshot so a fresh / other client surfaces the
// card on entry. HUMAN-CLIENT data only — it is never appended to history or any
// model-visible projection.
func (s *Session) PendingEscalations() []events.SandboxEscalationRequestedData {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingEscalations) == 0 {
		return nil
	}
	waiters := make([]*escalationWaiter, 0, len(s.pendingEscalations))
	for _, w := range s.pendingEscalations {
		waiters = append(waiters, w)
	}
	// Stable raise-order (not Go's random map order), so a fresh-entry client queues
	// and answers escalations in the same FIFO a client that saw them live does.
	slices.SortFunc(waiters, func(a, b *escalationWaiter) int { return cmp.Compare(a.seq, b.seq) })
	out := make([]events.SandboxEscalationRequestedData, 0, len(waiters))
	for _, w := range waiters {
		out = append(out, w.data)
	}
	return out
}

// cancelAllEscalations withdraws every pending escalation. Called from Close so a
// blocked tool-exec goroutine unblocks (returning the typed denial) rather than
// leaking. Turn-interrupt cancellation is handled by the ctx.Done() arm of the
// select; this covers teardown, where the ctx may outlive the decision to stop.
func (s *Session) cancelAllEscalations() {
	s.mu.Lock()
	pending := s.pendingEscalations
	s.pendingEscalations = nil
	s.syncIdleBlockedLocked()
	s.mu.Unlock()
	// Closing, not sending a deny: the waiter tells a human's decision from
	// the session going away by whether the channel delivered one, and only a
	// human's decision is recorded. Each waiter left the map under s.mu before
	// this, so ResolveSandboxEscalation can never send on a closed channel.
	for _, w := range pending {
		close(w.ch)
	}
}

// escalationRequestedData maps the wire-agnostic request to the event payload the
// projector reads.
func escalationRequestedData(req sandbox.EscalationRequest) events.SandboxEscalationRequestedData {
	return events.SandboxEscalationRequestedData{
		EscalationID:  req.ID,
		Mode:          req.Mode.String(),
		Tool:          req.Tool,
		Kind:          string(req.Kind),
		DeniedPath:    req.DeniedPath,
		RequestedPath: req.RequestedPath,
		Command:       req.Command,
		OutputSoFar:   req.OutputSoFar,
		PartiallyRan:  req.PartiallyRan,
	}
}

// escalationSeq guarantees id uniqueness by construction: a process-monotonic
// counter, so two ids can never collide even in the (Linux-impossible) event that
// crypto/rand degenerates. The random suffix keeps the id unguessable.
var escalationSeq atomic.Uint64

// newEscalationID mints a unique, unguessable opaque handle for one escalation and
// returns its monotonic raise sequence (used to order the snapshot stably).
func newEscalationID() (id string, seq uint64) {
	seq = escalationSeq.Add(1)
	var b [12]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("esc_%d_%s", seq, hex.EncodeToString(b[:])), seq
}
