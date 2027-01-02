//go:build evenerfuzz

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// This file fuzzes four session-lifecycle + subagent-slot cores:
//
//   - Session.AcceptClientMutationDrainAsSteer (session_client_mutation.go):
//     the atomic force-steer path that appends an optional composer payload,
//     drains the whole input queue, and injects it as ONE steering message.
//     Fuzzed with a program of enqueue/state-flip/drain/pop/close ops.
//   - Session.discardRestoredCandidate (session_lifecycle.go): the restored-
//     candidate teardown twin of Close (closeOnce-guarded, recursive over live
//     children). Fuzzed with an interleaving of discard/Close teardown calls on a
//     parent that may own spawned children.
//   - delegateTreeController.ClaimRuntimeReclamation (delegate_tree_reclaim.go):
//     admission under retention pressure with busy and quiescent siblings.
//   - Session.initPlugins (session_skills.go): the plugin-load + merge step. Fuzzed
//     against real plugin dirs materialized under t.TempDir with fuzz-selected
//     manifests, skills, agents, hooks, and mcp configs.
//
// ORACLES (lcyc_):
//   - never-panic: no decoded program panics any target.
//   - drain order-consistency: a successful drain injects exactly one steering
//     message whose text is the FIFO "\n\n"-join of the non-empty queued texts (an
//     all-empty drain injects none), the input queue is left empty, and image
//     attachments carry through in order. An empty drain is refused as a
//     conflict and leaves the queue unmutated.
//   - slot accounting: exclusive claims release only the preferred quiescent
//     runtimes needed to admit one more; a refusal leaves residency intact.
//   - teardown post-state: after any teardown interleaving the session is Closed and
//     re-teardown is a no-op.
//   - determinism: the same program replayed on a fresh session/controller yields a
//     byte-identical projection (drain trace, reclamation sequence, plugin
//     merge result).
//
// Anti-collision: every top-level identifier is prefixed lcyc. The byte->spec
// decode reuses the in-package seqReader cursor and the safzNewParent /
// newSession scaffolding rather than redefining them.

// --- shared vocab ---

var lcycDrainTexts = []string{"", "  ", "hello", "line1\nline2", "  padded  ", "résumé", "step 2"}

// lcycImages builds n deterministic image attachments (distinct data bytes so an
// ordering bug in the carry-through is observable).
func lcycImages(n int) []ImageAttachment {
	if n <= 0 {
		return nil
	}
	out := make([]ImageAttachment, n)
	for i := range out {
		out[i] = ImageAttachment{MediaType: "image/png", Data: []byte{byte(i)}, Name: "img"}
	}
	return out
}

// ============================================================================
// DrainAsSteerWithInput
// ============================================================================

// lcycDrainOp is one decoded queue/steer instruction.
type lcycDrainOp struct {
	code   int // 0 enqueue, 1 -> Processing, 2 -> Idle, 3 drain, 4 pop-head, 5 close
	text   string
	images int
}

// lcycDecodeDrain maps bytes to a stable op program (append fields, never
// reorder, so the persisted corpus keeps its meaning). The 4th byte per op was
// historically "prov" (whether an enqueued entry carried causal provenance);
// the client-mutation queue has no provenance field on a queued entry (see
// lcycRunDrain case 0), so it is still consumed to hold the corpus's existing
// byte layout but no longer decoded into anything.
func lcycDecodeDrain(data []byte) []lcycDrainOp {
	r := &seqReader{data: data}
	n := r.intn(12) + 1
	ops := make([]lcycDrainOp, 0, n)
	for i := 0; i < n; i++ {
		op := lcycDrainOp{code: r.intn(6)}
		op.text = lcycDrainTexts[r.intn(len(lcycDrainTexts))]
		op.images = r.intn(3)
		_ = r.intn(2) // formerly prov; see doc comment above
		ops = append(ops, op)
	}
	return ops
}

// FuzzLcyc_DrainAsSteer drives DrainAsSteerWithInput across its empty-queue and
// success branches, with and without a turn running, using a fuzzed op program,
// asserting the order-consistency oracle after each drain and the determinism
// oracle across a replay on a fresh session.
func FuzzLcyc_DrainAsSteer(f *testing.F) {
	// Byte layout: data[0]->op count (%12+1); then 4 bytes per op
	// (code%6, text%7, images%3, prov%2).
	seeds := [][]byte{
		{},
		// enqueue "hello", enqueue "step 2", enqueue image+prov, processing,
		// drain with "résumé"+image, pop -> success join of 3 texts + 3 images.
		{5, 0, 2, 0, 0, 0, 6, 0, 0, 0, 0, 2, 1, 1, 0, 0, 0, 3, 5, 1, 0, 4, 0, 0, 0},
		{2, 0, 2, 0, 0, 5, 0, 0, 0, 3, 0, 0, 0}, // enqueue, close, drain -> not drained
		{0, 3, 0, 0, 0},                         // drain on idle -> empty-queue branch
		{1, 1, 0, 0, 0, 3, 0, 0, 0},             // processing, drain empty -> queue-empty branch
		{2, 0, 1, 0, 0, 1, 0, 0, 0, 3, 0, 0, 0}, // blank entry, processing, drain -> success, no steer
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		ops := lcycDecodeDrain(data)
		d1 := lcycRunDrain(t, lcycNewDrainSession(t), ops)
		d2 := lcycRunDrain(t, lcycNewDrainSession(t), ops)
		if d1 != d2 {
			t.Fatalf("determinism: drain trace differs:\n first: %s\nsecond: %s", d1, d2)
		}
	})
}

func lcycNewDrainSession(t *testing.T) *Session {
	t.Helper()
	// emit() is non-blocking (drop-on-full), so no events drain goroutine is
	// needed; newSession registers Close via t.Cleanup.
	return newSession(t)
}

// lcycRunDrain executes the op program, asserting the per-drain order-consistency
// oracle, and returns a deterministic trace of the drain outcomes.
func lcycRunDrain(t *testing.T, sess *Session, ops []lcycDrainOp) string {
	t.Helper()
	var sb strings.Builder
	for idx, op := range ops {
		switch op.code {
		case 0:
			// Enqueue through the client-mutation store (the inbox input queue is now
			// only a read projection of it, rebuilt by reflectDurableInputQueue;
			// DrainAsSteerWithInput reads the store directly, so a direct append
			// to the legacy field is invisible to it). This goes around
			// EnqueueWithImages's validation, the same way the old direct-field
			// append went around it, so an image-only entry is still reachable.
			// A blank-or-whitespace-only, image-less entry has no representation
			// at this layer either: appwire.NormalizeMutationInput drops a
			// text item whose TrimSpace is empty, and AcceptClientMutationQueue then
			// rejects the resulting empty input exactly as EnqueueWithImages
			// does ("input is required") — so it is skipped, matching
			// lcycCheckDrain's own driveAdded predicate below.
			if strings.TrimSpace(op.text) != "" || op.images > 0 {
				sess.mu.Lock()
				closing := sess.closingOrClosedLocked()
				sess.mu.Unlock()
				if !closing {
					if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
						Ref:              sess.ID(),
						ClientMutationID: "lcyc_" + delivery.NewQueueEntryID(),
						Input:            clientMutationInput(op.text, lcycImages(op.images), nil),
					}); err != nil {
						t.Fatalf("enqueue op %d: %v", idx, err)
					}
				}
			}
		case 1:
			sess.mu.Lock()
			sess.setStateIfOpenLocked(SessionProcessing)
			sess.mu.Unlock()
		case 2:
			sess.mu.Lock()
			sess.setStateIfOpenLocked(SessionIdle)
			sess.mu.Unlock()
		case 3:
			lcycCheckDrain(t, sess, op, idx, &sb)
		case 4:
			sess.popQueueHead()
		case 5:
			sess.Close()
		}
	}
	return sb.String()
}

// lcycCheckDrain snapshots the pre-drain state, computes the expected disposition,
// runs the drain, and asserts the order-consistency oracle.
func lcycCheckDrain(t *testing.T, sess *Session, op lcycDrainOp, idx int, sb *strings.Builder) {
	t.Helper()
	images := lcycImages(op.images)

	sess.mu.Lock()
	closed := sess.closingOrClosedLocked()
	queueSnap := sess.inbox.QueueChangedData()
	preSteer := len(sess.inbox.SteeringSnapshot())
	sess.mu.Unlock()

	// The drive payload is appended to the queue only when it carries real content.
	driveAdded := strings.TrimSpace(op.text) != "" || len(images) > 0

	// Whether a closed session should refuse input is the handler's to decide,
	// so the oracle does not drain one.
	if closed {
		fmt.Fprintf(sb, "d%d:closed;", idx)
		return
	}
	// A drain with nothing to take is the only refusal; it applies whether or
	// not a turn is running.
	refused := queueSnap.Depth == 0 && !driveAdded

	texts := make([]string, 0, len(queueSnap.Texts)+1)
	imgCount := 0
	for i, text := range queueSnap.Texts {
		if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
		imgCount += queueSnap.ImageCounts[i]
	}
	if driveAdded {
		if strings.TrimSpace(op.text) != "" {
			texts = append(texts, op.text)
		}
		imgCount += len(images)
	}
	combined := strings.Join(texts, "\n\n")
	// A steering message is injected only when the drained payload is non-blank
	// (trySteer rejects a blank text with no images).
	steerAdded := !refused && (strings.TrimSpace(combined) != "" || imgCount > 0)

	err := sess.DrainAsSteerWithInput(context.Background(), op.text, images)

	if !refused {
		if err != nil {
			t.Fatalf("drain op %d: unexpected error %v", idx, err)
		}
		sess.mu.Lock()
		queueLen := sess.inbox.InputDepth()
		postSteer := len(sess.inbox.SteeringSnapshot())
		var last steeringMessage
		if postSteer > 0 {
			last = sess.inbox.SteeringSnapshot()[postSteer-1]
		}
		sess.mu.Unlock()
		if queueLen != 0 {
			t.Fatalf("drain op %d: input queue not drained: %d left", idx, queueLen)
		}
		if steerAdded {
			if postSteer != preSteer+1 {
				t.Fatalf("drain op %d: steering count %d -> %d, want +1", idx, preSteer, postSteer)
			}
			if last.Text != combined {
				t.Fatalf("drain op %d: steering text %q != expected FIFO join %q", idx, last.Text, combined)
			}
			if len(last.Images) != imgCount {
				t.Fatalf("drain op %d: steering images %d != expected %d", idx, len(last.Images), imgCount)
			}
		} else if postSteer != preSteer {
			t.Fatalf("drain op %d: blank drain injected steering (%d -> %d)", idx, preSteer, postSteer)
		}
		fmt.Fprintf(sb, "d%d:ok,steer=%v,text=%q,img=%d;", idx, steerAdded, combined, imgCount)
	} else {
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeConflict {
			t.Fatalf("drain op %d: err %v, want an empty-queue conflict", idx, err)
		}
		sess.mu.Lock()
		queueLen := sess.inbox.InputDepth()
		sess.mu.Unlock()
		if queueLen != queueSnap.Depth {
			t.Fatalf("drain op %d: error path mutated queue %d -> %d", idx, queueSnap.Depth, queueLen)
		}
		fmt.Fprintf(sb, "d%d:refused;", idx)
	}
}

// ============================================================================
// discardRestoredCandidate
// ============================================================================

// FuzzLcyc_DiscardRestoredCandidate spawns a fuzzed number of children, then runs
// a fuzzed interleaving of discardRestoredCandidate/Close teardown calls,
// asserting the never-panic + closed-post-state + idempotence oracles.
func FuzzLcyc_DiscardRestoredCandidate(f *testing.F) {
	seeds := [][]byte{
		{},
		{0, 0},          // no children, single discard
		{1, 0, 1, 1},    // one child, discard-then-close
		{2, 1, 0, 1, 0}, // two children, close-then-discard
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &seqReader{data: data}
		nChildren := r.intn(3)
		nTeardown := r.intn(4) + 1
		teardown := make([]int, nTeardown)
		for i := range teardown {
			teardown[i] = r.intn(2) // 0 discard, 1 close
		}

		clk := agenttest.NewFakeClock()
		parent := safzNewParent(t, clk, 2, nil, &agenttest.DenyEnv{WorkDir: t.TempDir()})

		for i := 0; i < nChildren; i++ {
			if res := parent.createDelegate(context.Background(), delegateArgs{Task: "child task"}); res.Err != nil {
				break // allowance exhausted; the teardown oracle still runs
			}
		}

		parent.ownsEnv = true
		for _, code := range teardown {
			if code == 0 {
				parent.discardRestoredCandidate()
			} else {
				parent.Close()
			}
			if st := parent.State(); st != SessionClosed {
				t.Fatalf("after teardown the session is %q, want %q", st, SessionClosed)
			}
		}
		// Idempotence: a final round of both must remain a no-op.
		parent.discardRestoredCandidate()
		parent.Close()
		if st := parent.State(); st != SessionClosed {
			t.Fatalf("post-idempotence state %q, want %q", st, SessionClosed)
		}
	})
}

// ============================================================================
// Retained delegate capacity
// ============================================================================

// FuzzLcyc_ReserveSlot replays the same admission pressure on two fresh trees.
func FuzzLcyc_ReserveSlot(f *testing.F) {
	// Byte layout: data[0]->cap (%4+1); next->sub count (%10); then 4 bytes per
	// sub (status%5, acknowledged%2, closed%2, busy%2); then rounds (%3+1).
	seeds := [][]byte{
		{},
		{0, 2, 1, 1, 0, 0, 1, 1, 0, 0, 1}, // tied outcomes, then below cap
		{0, 2, 1, 0, 0, 0, 1, 0, 0, 0, 0}, // pending results can give up residency
		{0, 2, 1, 0, 1, 0, 1, 1, 0, 0, 1}, // closed before acknowledged
		{2, 3, 0, 0, 0, 1, 0, 0, 0, 1, 1, 1, 1, 0, 2}, // running siblings don't count
		{3, 1, 1, 1, 0, 0, 1},                         // below cap
		{1, 2, 1, 0, 0, 0, 2, 1, 0, 0, 1},             // acknowledged before pending
		{0, 2, 1, 1, 0, 1, 3, 0, 0, 0, 1},             // busy sibling prevents partial release
		{1, 3, 2, 0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 2}, // oldest first, running protected
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		trace1 := lcycRunReserve(t, data)
		trace2 := lcycRunReserve(t, data)
		if trace1 != trace2 {
			t.Fatalf("reclamation trace differs:\n first: %s\nsecond: %s", trace1, trace2)
		}
	})
}

func lcycRunReserve(t *testing.T, data []byte) string {
	t.Helper()
	r := &seqReader{data: data}
	c, _ := newDelegateControllerTestHarness(t, 16, 12)
	limit := r.intn(4) + 1
	c.maxRetainedTerminal = limit
	runtimes := make(map[string]*Session)
	var closedAck, closedPending, ack, pending []string
	resident := 0
	for i := range r.intn(10) {
		status, acknowledged, closed, busy := r.intn(5), r.intn(2) == 1, r.intn(2) == 1, r.intn(2) == 1
		// Generate siblings oldest first, lexically ordered within ties but
		// reverse-ordered between ages so ID cannot substitute for age.
		id := fmt.Sprintf("dlg_%d_%d", 9-i/2, i)
		seedDelegateControllerIdle(t, c, id, "")
		if status == 4 { // never started
			continue
		}
		runtime := &Session{id: "child-" + id}
		runtimes[id] = runtime
		lease := startHarnessDelegateGeneration(t, c, rootDelegateActor(c.rootSessionID), id, runtime)
		if status == 0 { // running
			continue
		}
		finish := delegateFinish{endedAt: time.Unix(int64(1000+i/2), 0).UTC()}
		switch status {
		case 1:
			packet := delegateControllerReportedPacket(id)
			finish.outcome, finish.packet = delegatestore.OutcomeCompleted, &packet
		case 2:
			finish.outcome = delegatestore.OutcomeFailed
		case 3:
			finish.outcome = delegatestore.OutcomeCancelled
		}
		finishDelegateReclaimRuntime(t, c, lease, finish, acknowledged, closed)
		if outcome := c.durable[id].LatestOutcome; outcome == nil || outcome.Status != finish.outcome || !outcome.EndedAt.Equal(finish.endedAt) {
			t.Fatalf("%s outcome=%+v, want %s at %s", id, outcome, finish.outcome, finish.endedAt)
		}
		resident++
		switch {
		case busy:
			runtime.inputsInFlight.Store(1)
		case closed && acknowledged:
			closedAck = append(closedAck, id)
		case closed:
			closedPending = append(closedPending, id)
		case acknowledged:
			ack = append(ack, id)
		default:
			pending = append(pending, id)
		}
	}
	eligible := slices.Concat(closedAck, closedPending, ack, pending)
	var trace strings.Builder
	rounds := r.intn(3) + 1
	for round := range rounds {
		need := max(0, resident+1-limit)
		claim, err := c.ClaimRuntimeReclamation(1)
		wantRefusal := need > len(eligible)
		wantClaim := !wantRefusal && need > 0
		if (err != nil) != wantRefusal || (claim != nil) != wantClaim {
			t.Fatalf("round %d: need %d of %v, claim=%v err=%v", round, need, eligible, claim, err)
		}
		fmt.Fprintf(&trace, "round %d refused=%t;", round, err != nil)
		if claim != nil {
			ids := reclamationDelegateIDs(claim)
			want := eligible[:need]
			if !slices.Equal(ids, want) || !slices.Equal(reclamationRootIDs(claim), want) {
				t.Fatalf("round %d: entries=%v roots=%v, want %v", round, ids, reclamationRootIDs(claim), want)
			}
			fmt.Fprint(&trace, ids)
			if other, err := c.ClaimRuntimeReclamation(1); err != nil || other != nil {
				t.Fatalf("settling capacity claimed twice: claim=%v err=%v", other, err)
			}
			if rounds == 3 && round == 0 {
				if err := c.AbortRuntimeReclamation(claim); err != nil {
					t.Fatal(err)
				}
			} else {
				closed := make(map[string]*Session, len(ids))
				for _, id := range ids {
					closed[id] = runtimes[id]
					runtimes[id] = nil
				}
				if err := c.CompleteRuntimeReclamation(claim, closed); err != nil {
					t.Fatal(err)
				}
				resident -= len(ids)
				eligible = eligible[need:]
			}
		}
		lcycCheckResidency(t, c, runtimes, round)
	}
	return trace.String()
}

func lcycCheckResidency(t *testing.T, c *delegateTreeController, runtimes map[string]*Session, round int) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, want := range runtimes {
		if got := c.liveRuntimeLocked(id); got != want || c.durable[id] == nil {
			t.Fatalf("round %d: %s runtime=%p, want %p with durable delegate", round, id, got, want)
		}
	}
	if len(c.reclaiming) != 0 || len(c.reclamations) != 0 {
		t.Fatalf("round %d left a reclamation in flight", round)
	}
}

// ============================================================================
// initPlugins
// ============================================================================

// lcycPluginSpec is one decoded plugin dir shape.
type lcycPluginSpec struct {
	name         string
	skill        bool
	agent        bool
	hooks        bool
	badMatcher   bool
	reservedType bool
	mcp          bool
}

// lcycDecodeInit decodes the plugin-dir program plus the SessionStart kind.
func lcycDecodeInit(data []byte) (specs []lcycPluginSpec, kind plugin.SessionStartKind) {
	r := &seqReader{data: data}
	n := r.intn(3) + 1
	kinds := []plugin.SessionStartKind{
		plugin.SessionStartKindStartup, plugin.SessionStartKindResume,
		plugin.SessionStartKindClear, plugin.SessionStartKindCompact, "",
	}
	kind = kinds[r.intn(len(kinds))]
	// A collide bit forces two dirs to share a name so the duplicate-name skip
	// branch is reachable.
	collide := r.intn(3) == 0
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("lcyc-plugin-%d", i)
		if collide {
			name = "lcyc-plugin-dup"
		}
		specs = append(specs, lcycPluginSpec{
			name:         name,
			skill:        r.intn(2) == 1,
			agent:        r.intn(2) == 1,
			hooks:        r.intn(2) == 1,
			badMatcher:   r.intn(2) == 1,
			reservedType: r.intn(2) == 1,
			mcp:          r.intn(2) == 1,
		})
	}
	return specs, kind
}

// FuzzLcyc_InitPlugins materializes fuzz-selected plugin dirs under t.TempDir and
// drives initPlugins (hooks NEVER executed — runSessionStartHooks is false and the
// Resume kind defers), asserting never-panic and the determinism oracle across a
// fresh session pointed at the same dirs.
func FuzzLcyc_InitPlugins(f *testing.F) {
	seeds := [][]byte{
		{},
		{0, 1, 1, 1, 1, 0, 0, 0, 0},          // one plugin, skill
		{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, // full component set + hooks
		{2, 1, 0, 0, 1, 1, 1, 1, 0, 0, 0, 0}, // resume kind
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		specs, kind := lcycDecodeInit(data)
		root := t.TempDir()
		dirs := make([]string, 0, len(specs))
		for i, spec := range specs {
			dir := filepath.Join(root, fmt.Sprintf("p%d", i))
			lcycMaterializePlugin(t, dir, spec)
			dirs = append(dirs, dir)
		}

		res1 := lcycRunInit(t, dirs, kind)
		res2 := lcycRunInit(t, dirs, kind)
		if res1 != res2 {
			t.Fatalf("determinism: initPlugins result differs:\n first: %s\nsecond: %s", res1, res2)
		}
	})
}

// lcycRunInit builds a fresh session, points it at the dirs, runs initPlugins with
// hooks disabled, and returns a deterministic projection of the merge result.
func lcycRunInit(t *testing.T, dirs []string, kind plugin.SessionStartKind) string {
	t.Helper()
	sess := newSession(t)
	sess.cfg.PluginDirs = dirs
	// runSessionStartHooks=false keeps every hook unexecuted (no subprocess); the
	// Resume kind additionally exercises the defer branch.
	err := sess.initPlugins(kind, false)

	skillNames := make([]string, 0, len(sess.skills.Catalog().Entries))
	for name := range sess.skills.Catalog().Entries {
		skillNames = append(skillNames, name)
	}
	slices.Sort(skillNames)
	agentNames := make([]string, 0, len(sess.plugins.agents))
	for name := range sess.plugins.agents {
		agentNames = append(agentNames, name)
	}
	slices.Sort(agentNames)

	errStr := "nil"
	if err != nil {
		errStr = err.Error()
	}
	return fmt.Sprintf("err=%s;plugins=%d;skills=%v;agents=%v;mcp=%d;warnings=%d",
		errStr, len(sess.plugins.loaded), skillNames, agentNames, len(sess.plugins.mcpConfigs), len(sess.pendingHookWarnings))
}

// lcycMaterializePlugin writes a valid plugin tree selected by the spec. All path
// components are compile-time constants, so nothing is written outside dir.
func lcycMaterializePlugin(t *testing.T, dir string, spec lcycPluginSpec) {
	t.Helper()
	write := func(rel, content string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write(filepath.Join(".claude-plugin", "plugin.json"),
		fmt.Sprintf(`{"name":%q,"version":"1.0.0"}`, spec.name))
	if spec.skill {
		write(filepath.Join("skills", "lcyc-skill", "SKILL.md"),
			"---\nname: lcyc-skill\ndescription: a lcyc fuzz skill\n---\nbody")
	}
	if spec.agent {
		write(filepath.Join("agents", "lcyc-agent.md"),
			"---\nname: lcyc-agent\ndescription: a lcyc fuzz agent\ntools:\n  - read_file\n---\nrole prompt")
	}
	if spec.hooks {
		write(filepath.Join("hooks", "hooks.json"), lcycHooksJSON(spec))
	}
	if spec.mcp {
		write(".mcp.json", `{"mcpServers":{"lcyc-server":{"command":"echo","args":["hi"]}}}`)
	}
}

// lcycHooksJSON renders a hooks.json that reaches the supported / unsupported /
// unknown / reserved-handler-type / invalid-matcher diagnostic loops per the spec.
func lcycHooksJSON(spec lcycPluginSpec) string {
	matcher := "*"
	if spec.badMatcher {
		matcher = "[" // invalid regex -> Runner.Validate diagnostic
	}
	handlerType := "command"
	if spec.reservedType {
		handlerType = "http" // reserved handler type -> unsupportedHandlerTypeWarnings
	}
	// SessionStart: supported event; "Setup": recognized-but-unsupported;
	// "LcycMadeUpEvent": unknown. The command is never executed by this harness.
	return fmt.Sprintf(`{
  "SessionStart": [{"matcher": %q, "hooks": [{"type": %q, "command": "echo lcyc"}]}],
  "Setup": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo reserved"}]}],
  "LcycMadeUpEvent": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo unknown"}]}]
}`, matcher, handlerType)
}

// FuzzPersistentSessionInitRestoreProgram drives the persistent constructor
// boundary without ever starting a model turn. It combines real Session setup
// and persistence with the three external seams that make the program
// deterministic: a scripted provider for prompt hooks, a deny execution
// environment, and a fake clock. The only filesystem surface is t.TempDir:
// the session state, prompt files, and plugin tree are all materialized below
// it. In particular, no Git, shell, MCP server, network request, or ambient
// user configuration participates in this target.
//
// The program covers fresh NewSession and RestoreSessionFromMetaWithConfig
// setup, including prompt composition, plugin prompt-hook delivery, durable
// meta/transcript creation, persisted config recovery, tool policy rebuilding,
// and the deferred-resume hook state. It intentionally does not process user
// input, create jobs, run shell tools, discover transcripts, or drive
// ask/goal/compaction workflows; those stateful lanes have dedicated targets.
func FuzzPersistentSessionInitRestoreProgram(f *testing.F) {
	for strategy := range pifStrategies {
		// The repeated byte vector makes every finite selector reachable from the
		// fixed corpus that the coverage runner replays, not just from long fuzzing.
		f.Add([]byte{byte(strategy), byte(strategy), byte(strategy), byte(strategy), byte(strategy), byte(strategy)})
	}
	f.Add([]byte{0, 0, 0, 0, 0, 0})
	f.Add([]byte{8, 3, 1, 1, 1, 1})

	f.Fuzz(func(t *testing.T, data []byte) {
		program := decodePIFProgram(data)
		root := t.TempDir()
		t.Setenv(envvars.XDGConfigHome.Name, filepath.Join(root, "xdg"))

		stateDir, workspace, pluginDir, promptFile, appendFile := pifMaterializeFixture(t, root)
		newClock := agenttest.NewFakeClock()
		newClient, newAdapter := pifClient(t)
		newEnv := pifNewDenyEnv(workspace, uint64(program.seed))
		cfg := pifSessionConfig(program, stateDir, pluginDir, promptFile, appendFile, newClock)

		fresh, err := NewSession(newClient, NewOpenAIProfile("gpt-5.2"), newEnv, cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		pifAssertFreshSession(t, fresh, program, workspace, promptFile, appendFile, newAdapter)

		meta, err := schema.LoadSessionMeta(stateDir, fresh.ID())
		if err != nil {
			fresh.Close()
			t.Fatalf("load fresh meta: %v", err)
		}
		pifAssertPersistedMeta(t, meta, fresh.ID(), program, workspace, pluginDir, promptFile, appendFile)
		freshEvents := pifDrainEvents(fresh)
		pifAssertStartEvents(t, freshEvents, false, true)

		fresh.Close()
		pifAssertInitialTranscript(t, fresh.TranscriptPath(), fresh.ID(), workspace, program.startup())

		restoreClock := agenttest.NewFakeClock()
		restoreClient, restoreAdapter := pifClient(t)
		restoreEnv := pifNewDenyEnv(workspace, uint64(program.seed)+1)
		restored, err := RestoreSessionFromMetaWithConfig(
			restoreClient,
			NewOpenAIProfile("gpt-5.2"),
			restoreEnv,
			meta,
			RestoreSessionConfig{
				StateDir:                stateDir,
				deferRestoreSideEffects: program.deferRestoreSideEffects,
				clock:                   restoreClock,
				testOnly:                pifTestConfig(),
			},
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer restored.Close()

		pifAssertRestoredSession(t, restored, meta, program, workspace, promptFile, appendFile, restoreAdapter)
		restoredEvents := pifDrainEvents(restored)
		pifAssertStartEvents(t, restoredEvents, true, false)
	})
}

var pifStrategies = []string{
	"",
	"compact",
	"recall",
	"session-log",
	"ooda",
}

type pifProgram struct {
	strategy                string
	startKind               plugin.SessionStartKind
	resultToolName          string
	nonInteractive          bool
	pluginAgent             bool
	deferRestoreSideEffects bool
	seed                    byte
}

type pifReader struct {
	data []byte
	pos  int
}

func (r *pifReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	v := r.data[r.pos]
	r.pos++
	return v
}

func (r *pifReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *pifReader) bool() bool { return r.next()%2 == 1 }

func decodePIFProgram(data []byte) pifProgram {
	r := &pifReader{data: data}
	startKinds := []plugin.SessionStartKind{
		"",
		plugin.SessionStartKindStartup,
		plugin.SessionStartKindClear,
		plugin.SessionStartKindCompact,
	}
	resultTools := []string{"", "pif_result"}
	return pifProgram{
		strategy:                pifStrategies[r.intn(len(pifStrategies))],
		startKind:               startKinds[r.intn(len(startKinds))],
		resultToolName:          resultTools[r.intn(len(resultTools))],
		nonInteractive:          r.bool(),
		pluginAgent:             r.bool(),
		deferRestoreSideEffects: r.bool(),
		seed:                    r.next(),
	}
}

// pifDenyEnv preserves DenyEnv's deterministic file-tool behavior while
// denying every command request. This makes the incidental Git-root probe in
// prompt/project-doc setup return its documented no-repository result without
// consulting the host Git binary or PATH.
type pifDenyEnv struct {
	*agenttest.DenyEnv
}

var _ execenv.ExecutionEnvironment = (*pifDenyEnv)(nil)

func pifNewDenyEnv(workspace string, seed uint64) *pifDenyEnv {
	return &pifDenyEnv{DenyEnv: &agenttest.DenyEnv{WorkDir: workspace, Seed: seed}}
}

func (e *pifDenyEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return execenv.ExecResult{ExitCode: 127}, errors.New("pif: command execution is disabled")
}

func pifClient(t *testing.T) (*llm.Client, *agenttest.ScriptedAdapter) {
	t.Helper()
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			if len(req.Messages) != 1 {
				t.Fatalf("prompt hook request has %d messages, want 1", len(req.Messages))
			}
			if got := req.Messages[0].Text(); !strings.Contains(got, "PIF_HOOK") {
				t.Fatalf("unexpected scripted-provider request %q", got)
			}
			return llm.Response{Message: llm.Assistant(`{"systemMessage":"PIF_HOOK_USER","hookSpecificOutput":{"additionalContext":"PIF_HOOK_CONTEXT"}}`)}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	return client, adapter
}

func pifTestConfig() testConfig {
	return testConfig{
		skipGitSnapshot: true,
		environmentInfo: pifEnvironmentInfo,
		noSyncJobStore:  true,
	}
}

func pifEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "pif",
		OSVersion:  "pif-deny-env",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func pifSessionConfig(
	program pifProgram,
	stateDir, pluginDir, promptFile, appendFile string,
	clk clock.Clock,
) SessionConfig {
	agentName := ""
	if program.pluginAgent {
		agentName = "pif-init-plugin:pif-agent"
	}
	return SessionConfig{
		StateDir:           stateDir,
		MaxSubagentDepth:   1,
		PluginDirs:         []string{pluginDir},
		SystemPromptFile:   promptFile,
		SystemPromptAppend: []string{appendFile},
		ContextStrategy:    program.strategy,
		ResultToolName:     program.resultToolName,
		NonInteractive:     program.nonInteractive,
		AgentName:          agentName,
		SessionStartKind:   program.startKind,
		clock:              clk,
		testOnly:           pifTestConfig(),
	}
}

func pifMaterializeFixture(t *testing.T, root string) (stateDir, workspace, pluginDir, promptFile, appendFile string) {
	t.Helper()
	stateDir = filepath.Join(root, "state")
	workspace = filepath.Join(root, "workspace")
	pluginDir = filepath.Join(root, "plugin")
	promptFile = filepath.Join(root, "base.md")
	appendFile = filepath.Join(root, "append.md")
	for _, dir := range []string{stateDir, workspace, pluginDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir parent %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	write(promptFile, "PIF_BASE_PROMPT")
	write(appendFile, "PIF_APPEND_PROMPT")
	write(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), `{"name":"pif-init-plugin","version":"1.0.0"}`)
	write(filepath.Join(pluginDir, "agents", "pif-agent.md"), "---\nname: pif-agent\ndescription: pif init role\ntools:\n  - read_file\n---\nPIF_AGENT_ROLE")
	write(filepath.Join(pluginDir, "hooks", "hooks.json"), `{
  "SessionStart": [{
    "matcher": "startup|clear|compact|resume",
    "hooks": [{"type": "prompt", "prompt": "PIF_HOOK $MESSAGE"}]
  }]
}`)
	return stateDir, workspace, pluginDir, promptFile, appendFile
}

func pifAssertFreshSession(
	t *testing.T,
	s *Session,
	program pifProgram,
	workspace, promptFile, appendFile string,
	adapter *agenttest.ScriptedAdapter,
) {
	t.Helper()
	if s.ID() == "" {
		t.Fatal("NewSession returned an empty session ID")
	}
	if got := s.State(); got != SessionIdle {
		t.Fatalf("fresh state = %q, want %q", got, SessionIdle)
	}
	if s.TranscriptPath() == "" {
		t.Fatal("persistent session has an empty transcript path")
	}
	pifAssertPromptAndTools(t, s, program, workspace, promptFile, appendFile)
	pifAssertHookDelivery(t, s, adapter, 1, !program.startup())
}

func pifAssertRestoredSession(
	t *testing.T,
	s *Session,
	meta schema.SessionMeta,
	program pifProgram,
	workspace, promptFile, appendFile string,
	adapter *agenttest.ScriptedAdapter,
) {
	t.Helper()
	if s.ID() != meta.ID {
		t.Fatalf("restored ID = %q, want %q", s.ID(), meta.ID)
	}
	if got := s.State(); got != SessionIdle {
		t.Fatalf("restored empty-history state = %q, want %q", got, SessionIdle)
	}
	if got := s.Meta().Origin; got != meta.Origin {
		t.Fatalf("restored origin = %q, want the persisted %q", got, meta.Origin)
	}
	pifAssertPromptAndTools(t, s, program, workspace, promptFile, appendFile)
	// Resume hooks are always deferred until an accepted user turn. The broader
	// restore-side-effects flag changes job/watch recovery timing, but does not
	// make a resume hook run during construction.
	pifAssertHookDelivery(t, s, adapter, 0, false)
	if s.pendingSessionStartKind == nil || *s.pendingSessionStartKind != plugin.SessionStartKindResume {
		t.Fatalf("restored session has pending SessionStart kind %#v, want resume", s.pendingSessionStartKind)
	}
}

func pifAssertPromptAndTools(t *testing.T, s *Session, program pifProgram, workspace, promptFile, appendFile string) {
	t.Helper()
	if s.envInfo.WorkingDir != workspace {
		t.Fatalf("env working dir = %q, want %q", s.envInfo.WorkingDir, workspace)
	}
	prompt := s.cachedSystemPrompt
	for _, marker := range []string{"PIF_BASE_PROMPT", "PIF_APPEND_PROMPT"} {
		if !strings.Contains(prompt, marker) {
			t.Fatalf("cached prompt missing %q:\n%s", marker, prompt)
		}
	}
	if program.pluginAgent && !strings.Contains(prompt, "PIF_AGENT_ROLE") {
		t.Fatalf("plugin role prompt missing from cached system prompt:\n%s", prompt)
	}
	restored := pifHasPromptSource(s.promptSourceLog, restoredSystemPromptLabel)
	if !restored && (!pifHasPromptSource(s.promptSourceLog, "cli:"+promptFile) || !pifHasPromptSource(s.promptSourceLog, "append:"+appendFile)) {
		t.Fatalf("prompt source log has neither the restored label nor override %q and append %q: %+v", promptFile, appendFile, s.promptSourceLog)
	}

	resultTool := s.resultToolName()
	if resultTool == "" || s.reg.Get(resultTool) == nil {
		t.Fatalf("result tool %q is not registered", resultTool)
	}
	if !pifHasToolDefinition(s.ToolDefinitions(), resultTool) {
		t.Fatalf("result tool %q is not advertised", resultTool)
	}
	wantAsk := !program.nonInteractive
	if got := s.reg.Get("ask_user") != nil; got != wantAsk {
		t.Fatalf("ask_user registered=%v, want %v for nonInteractive=%v", got, wantAsk, program.nonInteractive)
	}
}

func (p pifProgram) startup() bool {
	return p.startKind == "" || p.startKind == plugin.SessionStartKindStartup
}

func pifAssertHookDelivery(t *testing.T, s *Session, adapter *agenttest.ScriptedAdapter, wantRequests int, wantQueued bool) {
	t.Helper()
	if got := len(adapter.Requests()); got != wantRequests {
		t.Fatalf("prompt hook requests = %d, want %d", got, wantRequests)
	}
	queue := s.SteeringQueueSnapshot()
	if wantQueued {
		if len(queue) != 1 || !strings.Contains(queue[0].Text, "PIF_HOOK_CONTEXT") {
			t.Fatalf("expected one prompt-hook reminder: %+v", queue)
		}
	} else if len(queue) != 0 {
		t.Fatalf("unexpected queued context: %+v", queue)
	}
}

func pifAssertPersistedMeta(
	t *testing.T,
	meta schema.SessionMeta,
	id string,
	program pifProgram,
	workspace, pluginDir, promptFile, appendFile string,
) {
	t.Helper()
	if meta.ID != id {
		t.Fatalf("persisted ID = %q, want %q", meta.ID, id)
	}
	if meta.Origin != "" {
		t.Fatalf("fresh persisted origin = %q, want empty", meta.Origin)
	}
	if meta.EnvInfo.WorkingDir != workspace {
		t.Fatalf("persisted working dir = %q, want %q", meta.EnvInfo.WorkingDir, workspace)
	}
	if meta.Config.ContextStrategy != program.strategy {
		t.Fatalf("persisted ContextStrategy = %q, want %q", meta.Config.ContextStrategy, program.strategy)
	}
	if meta.Config.ResultToolName != program.resultToolName {
		t.Fatalf("persisted ResultToolName = %q, want %q", meta.Config.ResultToolName, program.resultToolName)
	}
	if meta.Config.NonInteractive != program.nonInteractive {
		t.Fatalf("persisted NonInteractive = %v, want %v", meta.Config.NonInteractive, program.nonInteractive)
	}
	if meta.Config.SystemPromptFile != promptFile {
		t.Fatalf("persisted SystemPromptFile = %q, want %q", meta.Config.SystemPromptFile, promptFile)
	}
	if len(meta.Config.SystemPromptAppend) != 1 || meta.Config.SystemPromptAppend[0] != appendFile {
		t.Fatalf("persisted SystemPromptAppend = %v, want [%q]", meta.Config.SystemPromptAppend, appendFile)
	}
	if len(meta.Config.PluginDirs) != 1 || meta.Config.PluginDirs[0] != pluginDir {
		t.Fatalf("persisted PluginDirs = %v, want [%q]", meta.Config.PluginDirs, pluginDir)
	}
}

func pifAssertInitialTranscript(t *testing.T, path, id, workspace string, startup bool) {
	t.Helper()
	header, entries, skipped, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("read initial transcript: %v", err)
	}
	if header.SessionID != id {
		t.Fatalf("transcript SessionID = %q, want %q", header.SessionID, id)
	}
	if header.WorkingDir != workspace {
		t.Fatalf("transcript WorkingDir = %q, want %q", header.WorkingDir, workspace)
	}
	if !strings.Contains(header.SystemPrompt, "PIF_BASE_PROMPT") || !strings.Contains(header.SystemPrompt, "PIF_APPEND_PROMPT") {
		t.Fatalf("transcript header lost composed prompt: %q", header.SystemPrompt)
	}
	want := 1 // Every start kind records the hook completion.
	if startup {
		want++
	}
	if len(entries) != want || skipped != 0 {
		t.Fatalf("initial transcript entries=%d skipped=%d, want %d entries", len(entries), skipped, want)
	}
	if startup {
		turn := entries[1].Turn
		if turn.Kind != schema.TurnSteering || turn.SteeringKind != events.SteeringKindHookContext || !strings.Contains(turn.Message.Text(), "PIF_HOOK_CONTEXT") {
			t.Fatalf("unexpected startup reminder: %+v", turn)
		}
	}
	if entries[0].Turn.Kind != schema.TurnHookCompleted {
		t.Fatalf("initial transcript entry kind = %q, want %q", entries[0].Turn.Kind, schema.TurnHookCompleted)
	}
}

func pifDrainEvents(s *Session) []events.SessionEvent {
	var out []events.SessionEvent
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				return out
			}
			out = append(out, event)
		default:
			return out
		}
	}
}

func pifAssertStartEvents(t *testing.T, eventsSeen []events.SessionEvent, restored, hookRan bool) {
	t.Helper()
	seen := map[events.EventKind]bool{}
	var start *events.SessionStartData
	for _, event := range eventsSeen {
		seen[event.Kind] = true
		if data, ok := event.Data.(events.SessionStartData); ok {
			copy := data
			start = &copy
		}
	}
	for _, kind := range []events.EventKind{events.EventSessionStart, events.EventPluginLoaded, events.EventPromptLoaded} {
		if !seen[kind] {
			t.Fatalf("missing %s in startup events: %v", kind, pifEventKinds(eventsSeen))
		}
	}
	if start == nil || start.Restored != restored {
		t.Fatalf("SessionStart restored=%v, want %v; events=%v", start, restored, pifEventKinds(eventsSeen))
	}
	if hookRan {
		for _, kind := range []events.EventKind{events.EventHookStart, events.EventHookEnd} {
			if !seen[kind] {
				t.Fatalf("missing %s for prompt hook: %v", kind, pifEventKinds(eventsSeen))
			}
		}
	} else if seen[events.EventHookStart] || seen[events.EventHookEnd] {
		t.Fatalf("deferred restore emitted hook events: %v", pifEventKinds(eventsSeen))
	}
}

func pifHasPromptSource(sources []promptSource, want string) bool {
	for _, source := range sources {
		if source.Label == want {
			return true
		}
	}
	return false
}

func pifHasToolDefinition(definitions []llm.ToolDefinition, want string) bool {
	for _, definition := range definitions {
		if definition.Name == want {
			return true
		}
	}
	return false
}

func pifEventKinds(eventsSeen []events.SessionEvent) []string {
	kinds := make([]string, len(eventsSeen))
	for i, event := range eventsSeen {
		kinds[i] = fmt.Sprintf("%s", event.Kind)
	}
	return kinds
}

func FuzzSessionMetadataHelpers(f *testing.F) {
	f.Add("  Fix flaky tests!!!  ", "gpt-5", "GPT-5", byte(0))
	f.Add("\"quoted title\"", " claude ", "CLAUDE", byte(1))
	f.Add(strings.Repeat("界", 100), "", "other", byte(2))

	f.Fuzz(func(t *testing.T, text, model, alternate string, mode byte) {
		if len(text) > 16<<10 {
			text = text[:16<<10]
		}
		if len(model) > 256 {
			model = model[:256]
		}
		if len(alternate) > 256 {
			alternate = alternate[:256]
		}
		rows := []registry.Resolved{{ModelID: alternate, WireID: "alternate"}, {ModelID: model, WireID: "exact"}}
		row, ok := liveModelFor(rows, model)
		if strings.TrimSpace(model) == "" {
			if ok {
				t.Fatalf("empty model unexpectedly matched %+v", row)
			}
		} else if !ok || row.ModelID != model {
			t.Fatalf("exact model match lost: got=(%+v,%v), model=%q", row, ok, model)
		}
		if row, ok := liveModelFor([]registry.Resolved{{ModelID: " normalized "}}, "normalized"); !ok || row.ModelID != " normalized " {
			t.Fatalf("trimmed exact model match lost: (%+v,%v)", row, ok)
		}
		if resolveLiveModelProfile(context.Background(), nil, nil) != nil {
			t.Fatal("nil live-model profile must remain nil")
		}

		recs := make([]*jobstore.JobRecord, 0, wantDetailedStatusTerminalJobs+4)
		recs = append(recs, &jobstore.JobRecord{JobID: "running", Type: jobstore.JobShell, Status: jobstore.StatusRunning})
		for i := 0; i < wantDetailedStatusTerminalJobs+3; i++ {
			recs = append(recs, &jobstore.JobRecord{JobID: string(rune(i + 1)), Type: jobstore.JobShell, Status: jobstore.StatusCompleted, Reason: text})
		}
		kept := jobview.DetailedStatus(recs)
		if len(kept) != wantDetailedStatusTerminalJobs+1 || kept[0].JobID != "running" {
			t.Fatalf("terminal retention mismatch: kept=%d first=%q", len(kept), kept[0].JobID)
		}
		projected := projectJobStatusInfos(kept)
		if len(projected) != len(kept) || projected[0].Status != string(jobstore.StatusRunning) {
			t.Fatalf("job projection mismatch: records=%d projected=%+v", len(kept), projected)
		}

		warning := warningHookMessage(events.WarningData{Message: text})
		if warning != text {
			t.Fatalf("warning rendering mismatch: %q", warning)
		}
		reminder := sysmsg.FormatCurrentTaskSteering(taskpkg.Task{ID: int(mode), Description: text, Prompt: alternate}, mode%2 == 0)
		if !strings.HasPrefix(reminder, "<SYSTEM-REMINDER>") || !strings.HasSuffix(reminder, "</SYSTEM-REMINDER>") {
			t.Fatalf("task reminder envelope missing: %q", reminder)
		}
		if taskReminderAllDone(text) == "" {
			t.Fatal("the all-done task reminder must be non-empty")
		}
		eventCh := make(chan events.SessionEvent)
		if got := (&Session{stream: eventStream{queue: eventCh}}).Events(); got != eventCh {
			t.Fatal("Events returned a different channel")
		}
	})
}

func FuzzSessionGoalCompactState(f *testing.F) {
	f.Add(-1, uint8(0), "preserve this")
	f.Add(0, uint8(1), "")
	f.Add(1000, uint8(2), "new instructions")

	f.Fuzz(func(t *testing.T, configured int, kindByte uint8, instructions string) {
		if len(instructions) > 4096 {
			instructions = instructions[:4096]
		}
		kind := EntryKind(int(kindByte) % int(entryKindCount))
		wantCap := configured
		if kind.isContinuation() && (configured < 0 || configured >= goal.GoalTurnMaxRounds) {
			wantCap = goal.GoalTurnMaxRounds
		}
		if got := turn.NewRounds(kind.isContinuation(), configured, 0).Finish(false).Limit; got != configured {
			t.Fatalf("reported limit=%d, want the configured %d", got, configured)
		}
		checkRounds := func(spent, wantCalls int) {
			t.Helper()
			rounds := turn.NewRounds(kind.isContinuation(), configured, spent)
			calls := 0
			_, atLimit, err := rounds.Run(func() turn.RoundResult {
				calls++
				if calls > wantCalls {
					t.Fatalf("extra round with cap=%d spent=%d", wantCap, spent)
				}
				if wantCap < 0 && calls == wantCalls {
					return turn.End("", nil)
				}
				return turn.NextRound()
			})
			if calls != wantCalls || atLimit != (wantCap >= 0) || err != nil {
				t.Fatalf("cap=%d spent=%d: calls=%d want=%d atLimit=%t err=%v", wantCap, spent, calls, wantCalls, atLimit, err)
			}
		}
		if wantCap < 0 {
			checkRounds(0, 4)
		} else {
			checkRounds(wantCap, 0)
			if wantCap > 0 {
				checkRounds(wantCap-1, 1)
			}
		}

		s := &Session{}
		s.setPinnedNote(instructions)
		if got := s.pinnedNote(); got != instructions {
			t.Fatalf("pinned note=%q, want %q", got, instructions)
		}
		_, gen := s.pinnedNoteSnapshot()
		s.mu.Lock()
		s.claimPinnedNoteLocked(gen)
		s.mu.Unlock()
		if got := s.pinnedNote(); got != "" {
			t.Fatalf("claimPinnedNoteLocked left %q", got)
		}

		if err := s.requestForceCompact(instructions); err != nil {
			t.Fatalf("first force request failed: %v", err)
		}
		if err := s.requestForceCompact("second"); err == nil {
			t.Fatal("second force request must be rejected until the first is consumed")
		}
		got, ok := s.takeForceRequest()
		if !ok || got != instructions {
			t.Fatalf("force request consume=(%q,%v), want (%q,true)", got, ok, instructions)
		}
		if got, ok := s.takeForceRequest(); ok || got != "" {
			t.Fatalf("consumed force request repeated as (%q,%v)", got, ok)
		}

		if goalRootShutdown(context.Background(), errors.New("other")) {
			t.Fatal("non-cancellation error classified as root shutdown")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if goalRootShutdown(ctx, context.Canceled) {
			t.Fatal("ordinary canceled context classified as queued root shutdown")
		}

		goalSession := &Session{}
		kicks := 0
		goalSession.SetKickFunc(func(prompt string) {
			if strings.TrimSpace(prompt) == "" {
				t.Fatal("goal kick prompt is empty")
			}
			kicks++
		})
		started, err := goalSession.SetGoal(context.Background(), instructions)
		if strings.TrimSpace(instructions) == "" {
			if err == nil || started || kicks != 0 {
				t.Fatalf("empty goal result=(%v,%v,kicks=%d)", started, err, kicks)
			}
		} else {
			if err != nil || !started || kicks != 1 {
				t.Fatalf("non-empty goal result=(%v,%v,kicks=%d)", started, err, kicks)
			}
			status, iterations, ok := goalSession.GoalStatus()
			if !ok || status != "active" || iterations != 0 || len(goalSession.getOrCreateGoalStore().CompactionSteering()) != 1 {
				t.Fatalf("active goal projection=(%q,%d,%v)", status, iterations, ok)
			}
			if prompt, ok := goalSession.getOrCreateGoalStore().CurrentContinuation(); !ok || strings.TrimSpace(prompt) == "" {
				t.Fatalf("active continuation=(%q,%v)", prompt, ok)
			}
			if err := goalSession.ClearGoal(); err != nil {
				t.Error(err)
			}
			if _, _, ok := goalSession.GoalStatus(); ok {
				t.Fatal("cleared goal remained visible")
			}
		}
	})
}

// FuzzSessionQueueLifecycleProgram drives the small state machines surrounding
// queued input, steering, follow-ups, interrupt draining, and job-notification
// retry scheduling. The target is deliberately single-threaded and uses a fake
// clock so replay never depends on provider, network, or wall-clock behavior.
// An expected queue of ids and texts is compared with the session's queue after
// every operation, so a reordering or a lost entry fails the input itself.
func FuzzSessionQueueLifecycleProgram(f *testing.F) {
	// A program byte is op + 16*variant. The variant picks the text (variant%6)
	// and image count (variant/6%3), so 32 is an "alpha" enqueue, 48 "beta" and
	// 80 "delta"; op 2 pushes an entry onto the queue head and op 3 pops it.
	for _, seed := range [][]byte{
		{},
		{1},
		{2},
		{3},
		{4},
		{5},
		{6},
		{7},
		{0, 1, 2, 3, 4, 5, 6, 7},
		{8, 9, 10, 11, 12, 13, 15, 14},
		{32, 48, 80, 3, 3, 3},
		{32, 48, 3, 2, 3, 3, 3},
		{32, 48, 6, 3, 14, 3, 32},
		{0, 1, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31},
		{102, 119, 204, 205, 206, 207, 208, 209, 210, 211, 212, 213, 214, 215, 216, 217, 218, 219, 220},
		{112, 3}, // blank text with an image: the queue holds the image and no text
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		first := qlifRunProgram(t, data)
		second := qlifRunProgram(t, data)
		if first != second {
			t.Fatalf("non-deterministic replay:\nfirst:  %s\nsecond: %s", first, second)
		}
		qlifCheckDrainContext(t, data)
	})
}

func qlifRunProgram(t *testing.T, data []byte) string {
	t.Helper()
	clk := agenttest.NewFakeClock()
	s := newSession(t, withConfig(SessionConfig{clock: clk}))
	if len(data) == 0 {
		data = []byte{0}
	}
	if len(data) > 32 {
		data = data[:32]
	}
	var trace strings.Builder
	notifyCount := 0
	s.SetNotifyFunc(func() { notifyCount++ })
	var want []qlifQueueEntry
	closed := false
	var claimed []queuedInput

	for _, raw := range data {
		op := int(raw) % 16
		variant := int(raw) / 16
		imageCount := (variant / 6) % 3
		text := []string{"", "  ", "alpha", "beta\nrest", "gamma\r", "delta"}[variant%6]
		switch op {
		case 0, 1: // enqueue, including the image-only and blank-text branches
			// Whether a closed session should refuse input is the handler's to
			// decide, so the program stops enqueueing once it closes.
			if closed {
				trace.WriteString("e:closed;")
				break
			}
			images := qlifImages(imageCount)
			err := s.EnqueueWithImages(context.Background(), text, images)
			wantErr := strings.TrimSpace(text) == "" && len(images) == 0
			if (err != nil) != wantErr {
				t.Fatalf("EnqueueWithImages(op=%d text=%q images=%d) error = %v, want error=%v", op, text, len(images), err, wantErr)
			}
			if err == nil {
				// The queue assigns the id; it must be new and stay fixed.
				got := qlifQueueSnapshot(s)
				if len(got) != len(want)+1 {
					t.Fatalf("queue after enqueue = %v, want %d entries", got, len(want)+1)
				}
				// Input keeps nonblank text exactly and drops blank text.
				queuedText := text
				if strings.TrimSpace(text) == "" {
					queuedText = ""
				}
				want = append(want, qlifQueueEntry{ID: got[len(got)-1].ID, Text: queuedText})
			}
			if err == nil && len(images) > 0 {
				images[0] = ImageAttachment{Name: "replacement"}
				// The inbox queue is rebuilt from the committed store, so the
				// store's image is what a drain reads.
				committed := s.clientMutations.Committed()
				copied := queuedInputFromClientMutation(committed.InputQueue[len(committed.InputQueue)-1]).Images[0].Name
				if copied == images[0].Name {
					t.Fatal("EnqueueWithImages retained caller image storage")
				}
			}
			fmt.Fprintf(&trace, "e:%v:%d;", err != nil, s.queueDepth())
		case 2:
			// Return the most recently claimed entry to the queue head, as a
			// turn that could not run it does.
			if len(claimed) == 0 {
				trace.WriteString("h:-;")
				break
			}
			entry := claimed[len(claimed)-1]
			claimed = claimed[:len(claimed)-1]
			if err := s.pushQueueHead(entry); err != nil {
				t.Fatal(err)
			}
			want = append([]qlifQueueEntry{{ID: entry.ID, Text: entry.Text}}, want...)
			fmt.Fprintf(&trace, "h:%d;", s.queueDepth())
		case 3:
			entry := s.popQueueHead()
			switch {
			case len(want) == 0:
				if entry.ID != "" || entry.Text != "" {
					t.Fatalf("pop from an empty queue returned %q %q", entry.ID, entry.Text)
				}
			case entry.ID != want[0].ID || entry.Text != want[0].Text:
				t.Fatalf("pop returned %q %q, want the head %q %q", entry.ID, entry.Text, want[0].ID, want[0].Text)
			default:
				want = want[1:]
				claimed = append(claimed, entry)
			}
			fmt.Fprintf(&trace, "p:%q:%d;", entry.Text, len(entry.Images))
		case 4:
			before := len(s.SteeringQueueSnapshot())
			images := qlifImages(imageCount)
			s.SteerWithImages(text, images)
			if len(images) > 0 {
				images[0] = ImageAttachment{Name: "replacement"}
			}
			after := s.SteeringQueueSnapshot()
			if len(after) > before && len(after[len(after)-1].Images) > 0 && after[len(after)-1].Images[0].Name == images[0].Name {
				t.Fatal("SteerWithImages retained caller image storage")
			}
			fmt.Fprintf(&trace, "s:%d;", len(after))
		case 5:
			drained := s.drainSteering()
			s.prependSteering(drained)
			fmt.Fprintf(&trace, "d:%d;", len(drained))
		case 6:
			preview := s.QueuePreview()
			if len(preview) > 0 {
				preview[0] = "mutated"
				if s.QueuePreview()[0] == "mutated" {
					t.Fatal("QueuePreview returned mutable session storage")
				}
			}
			fmt.Fprintf(&trace, "v:%q;", preview)
		case 7:
			n := delivery.JobNotification{JobID: fmt.Sprintf("job-%d", variant%4), Reason: text}
			s.jobNotifs.enqueueAndNotify(n, s.notify)
			fmt.Fprintf(&trace, "n:%d:%d;", s.jobNotifs.peek(), notifyCount)
		case 8:
			n := delivery.JobNotification{JobID: fmt.Sprintf("retry-%d", variant%4), Reason: text}
			s.jobNotifs.requeue([]delivery.JobNotification{n}, s.sclock(), s.beginRetirementMutation, s.notify)
			s.jobNotifs.mu.Lock()
			retry := s.jobNotifs.inbox.RetryState()
			active := retry.Active()
			s.jobNotifs.mu.Unlock()
			fmt.Fprintf(&trace, "r:%d:%v;", s.jobNotifs.peek(), active)
		case 9:
			drained := s.jobNotifs.drain()
			if len(drained) > 0 {
				fmt.Fprintf(&trace, "j:%s:%d;", drained[0].JobID, len(drained))
			} else {
				trace.WriteString("j::0;")
			}
		case 10:
			s.jobNotifs.resetRetry()
			s.jobNotifs.mu.Lock()
			retry := s.jobNotifs.inbox.RetryState()
			active := retry.Active()
			delay := retry.Delay()
			s.jobNotifs.mu.Unlock()
			fmt.Fprintf(&trace, "x:%v:%s;", active, delay)
		case 11:
			s.SetNotifyFunc(nil)
			trace.WriteString("z;")
		case 12:
			s.SetNotifyFunc(func() { notifyCount++ })
			fmt.Fprintf(&trace, "w:%d;", notifyCount)
		case 13:
			entries := s.drainSteering()
			if len(entries) > 0 {
				msg := (&Session{}).steeringMessageToLLM(entries[0])
				fmt.Fprintf(&trace, "m:%s:%d;", msg.Role, len(msg.Content))
			} else {
				trace.WriteString("m::0;")
			}
		case 14:
			s.Close()
			closed = true
			trace.WriteString("c;")
		case 15:
			entry := steeringMessage{Text: text, Images: qlifImages(imageCount), Provenance: queueWatchProvenance()}
			data := steeringInjectedDataFromMessage(entry)
			fmt.Fprintf(&trace, "i:%q:%d;", data.Text, len(data.Images))
		}
		qlifCheckQueue(t, s, want)
	}

	return trace.String()
}

type qlifQueueEntry struct{ ID, Text string }

func qlifQueueSnapshot(s *Session) []qlifQueueEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.inbox.QueueChangedData()
	got := make([]qlifQueueEntry, 0, data.Depth)
	for i, id := range data.IDs {
		got = append(got, qlifQueueEntry{ID: id, Text: data.Texts[i]})
	}
	return got
}

func qlifCheckQueue(t *testing.T, s *Session, want []qlifQueueEntry) {
	t.Helper()
	got := qlifQueueSnapshot(s)
	if len(got) != len(want) {
		t.Fatalf("queue = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("queue = %v, want %v", got, want)
		}
	}
}

func qlifImages(n int) []ImageAttachment {
	images := make([]ImageAttachment, n)
	for i := range images {
		images[i] = ImageAttachment{MediaType: "image/png", Name: fmt.Sprintf("image-%d", i), Data: []byte{byte(i + 1)}}
	}
	return images
}

func qlifCheckDrainContext(t *testing.T, data []byte) {
	t.Helper()
	r := &seqReader{data: data}
	root, cancelRoot := context.WithCancel(context.Background())
	turn, cancelTurn := context.WithCancel(root)
	mode := r.intn(8)
	var nextCanceled context.CancelFunc
	marked := WithQueuedInputDrainOnInterruptHandler(turn, root, func(parent context.Context) (context.Context, context.CancelFunc) {
		if mode == 7 {
			return nil, func() {}
		}
		next, cancel := context.WithCancel(parent)
		nextCanceled = cancel
		return next, cancel
	})

	err := error(context.Canceled)
	want := true
	switch mode {
	case 0:
		marked = context.Background()
		want = false
	case 1:
		err = errors.New("ordinary failure")
		want = false
	case 2:
		err = context.DeadlineExceeded
		want = false
	case 3:
		err = llm.NewAbortError("sub-operation", context.Canceled)
		want = false
	case 4:
		cancelTurn()
		err = llm.NewAbortError("turn canceled", context.Canceled)
	case 5:
		cancelRoot()
		want = false
	case 6:
		cancelTurn()
	case 7:
		// The factory declines to build a next-turn context. Draining is still
		// allowed: by the time a context is wanted the queue head is already
		// durably claimed, so refusing here would mean putting it back, and the
		// pop/restore pair is the two-commit window kata 9f5x closed. A
		// declining factory drains under the root context instead, exactly as a
		// handler that installs no factory at all already did.
		cancelTurn()
	}
	cfg, ok := interruptDrainConfig(marked, err)
	if ok != want {
		t.Fatalf("mode %d: interruptDrainConfig ok=%v, want %v (err=%v)", mode, ok, want, err)
	}
	if !ok {
		cancelTurn()
		cancelRoot()
		return
	}
	got := cfg.nextTurnContext()
	if got == nil || got.Err() != nil {
		t.Fatalf("mode %d: drain context = %#v, err=%v", mode, got, got.Err())
	}
	if mode == 7 && got != root {
		t.Fatalf("mode 7: a declining factory must drain under the root context, got %#v", got)
	}
	if nextCanceled != nil {
		nextCanceled()
	}
	cancelTurn()
	cancelRoot()
}

// This program drives two adjacent session boundaries that ordinary tool and
// stream fuzzers intentionally do not own:
//
//   - a complete turn through non-streaming completion, continuation recovery,
//     same-provider model fallback, and terminal model errors; and
//   - the human-only sandbox escalation waiter lifecycle, including approval,
//     denial, cancellation, close, and stable pending-card ordering.
//
// Every model call is answered by tfpAdapter and every execution-environment
// operation is handled by agenttest.DenyEnv. The only filesystem writes are
// transcript and state files below t.TempDir.

// -----------------------------------------------------------------------------
// Turn completion, continuation recovery, and model fallbacks.

type tfpScenario uint8

const (
	tfpDirect tfpScenario = iota
	tfpModelFallback
	tfpFallbackExhausted
	tfpContinuationRecovery
	tfpContinuationThenModelFallback
	tfpRetryableFailure
	tfpContextLengthFailure
	tfpContentFilterRecovery
)

type tfpProgram struct {
	scenario           tfpScenario
	systemPromptAsUser bool
	effort             string
	text               string
	seed               uint64
}

type tfpReader struct {
	data []byte
	pos  int
}

func (r *tfpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *tfpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *tfpReader) bool() bool { return r.next()&1 != 0 }

func decodeTFPProgram(data []byte) tfpProgram {
	r := &tfpReader{data: data}
	p := tfpProgram{
		scenario:           tfpScenario(r.intn(int(tfpContentFilterRecovery) + 1)),
		systemPromptAsUser: r.bool(),
		effort:             []string{"", "low", "high", "xhigh"}[r.intn(4)],
		text:               []string{"done", "completed", "reviewed", "finished"}[r.intn(4)],
	}
	for shift := uint(0); shift < 64; shift += 8 {
		p.seed |= uint64(r.next()) << shift
	}
	// A responses-delta request requires a system message, so keep that branch
	// eligible while separately exercising SystemPromptAsUser in the other paths.
	if p.usesContinuation() {
		p.systemPromptAsUser = false
	}
	return p
}

func (p tfpProgram) usesContinuation() bool {
	return p.scenario == tfpContinuationRecovery || p.scenario == tfpContinuationThenModelFallback
}

func (p tfpProgram) expectsSuccess() bool {
	switch p.scenario {
	case tfpDirect, tfpModelFallback, tfpContinuationRecovery, tfpContinuationThenModelFallback, tfpContentFilterRecovery:
		return true
	default:
		return false
	}
}

// tfpAdapter implements the provider boundary with a bounded local state
// machine. It deliberately advertises streaming as unsupported, exercising the
// Session's stream-to-complete fallback without any transport or network.
type tfpAdapter struct {
	program tfpProgram

	mu       sync.Mutex
	requests []llm.Request
}

func (a *tfpAdapter) Name() string { return "openai" }

func (a *tfpAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *tfpAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	call := len(a.requests)
	a.mu.Unlock()

	resp, err := a.outcome(req, call)
	if err != nil {
		return llm.Response{}, err
	}
	resp.Provider = "openai"
	if resp.Model == "" {
		resp.Model = req.Model
	}
	resp.ID = fmt.Sprintf("resp_tfp_%d", call)
	resp.Raw = map[string]any{
		"endpoint_url": "https://offline.invalid/v1/responses",
		"id_hash":      fmt.Sprintf("tfp-id-hash-%d", call),
	}
	return resp, nil
}

func (a *tfpAdapter) PlanResponsesContinuation(llm.Request) (llm.ResponsesContinuationPlan, error) {
	return llm.ResponsesContinuationPlan{
		EndpointFamily:             llm.ResponsesEndpointFamilyOpenAIPublic,
		RequestFingerprint:         "tfp-request-fingerprint",
		StorageScopeFingerprint:    "tfp-storage-scope",
		StoragePolicyLabel:         llm.ResponsesStoragePolicyPublicOpenAIStore,
		ContinuationStorageAllowed: true,
	}, nil
}

func (a *tfpAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func (a *tfpAdapter) outcome(req llm.Request, call int) (llm.Response, error) {
	final := func() llm.Response { return agenttest.FinalResponse(a.program.text) }
	switch a.program.scenario {
	case tfpDirect:
		return final(), nil
	case tfpModelFallback:
		if req.Model == "primary" {
			return llm.Response{}, tfpPermanentError("primary rejected the request")
		}
		return final(), nil
	case tfpFallbackExhausted:
		return llm.Response{}, tfpPermanentError("all models rejected the request")
	case tfpContinuationRecovery:
		if req.HistoryMode == llm.HistoryModeResponsesDelta {
			return llm.Response{}, tfpContinuationError()
		}
		return final(), nil
	case tfpContinuationThenModelFallback:
		if req.HistoryMode == llm.HistoryModeResponsesDelta {
			return llm.Response{}, tfpContinuationError()
		}
		if req.Model == "primary" {
			return llm.Response{}, tfpPermanentError("full-history primary rejected the request")
		}
		return final(), nil
	case tfpRetryableFailure:
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "offline transient failure", nil, nil)
	case tfpContextLengthFailure:
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 413, "offline context length exceeded", nil, nil)
	case tfpContentFilterRecovery:
		if call == 1 {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "offline content filter", nil, nil)
		}
		return final(), nil
	default:
		return final(), nil
	}
}

func tfpPermanentError(message string) error {
	return llm.ErrorFromHTTPStatus("openai", 403, message, nil, nil)
}

func tfpContinuationError() error {
	return llm.ErrorFromHTTPStatus("openai", 404, "previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "previous response not found",
		},
	}, nil)
}

func tfpNewSession(t *testing.T, program tfpProgram, adapter *tfpAdapter) *Session {
	t.Helper()
	stateDir := t.TempDir()
	workspace := t.TempDir()
	client := llm.NewClient()
	client.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	cfg := SessionConfig{
		StateDir:           stateDir,
		MaxSubagentDepth:   1,
		ModelFallbacks:     []string{"fallback-a", "fallback-b"},
		LLMRetryPolicy:     &policy,
		ReasoningEffort:    program.effort,
		SystemPromptAsUser: program.systemPromptAsUser,
		clock:              agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	}
	if program.usesContinuation() {
		cfg.OpenAIResponsesContinuation = "auto"
		cfg.testOnly.responsesContinuationSupportRegistry = map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
			llm.ResponsesEndpointFamilyOpenAIPublic: {
				EndpointFamily:       llm.ResponsesEndpointFamilyOpenAIPublic,
				StorageShapeProven:   true,
				ProductionPathProven: true,
				Enabled:              true,
				MaxAnchorAgeSeconds:  3600,
			},
		}
	}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("primary")), &agenttest.DenyEnv{WorkDir: workspace, Seed: program.seed}, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	tfpDrainSessionEvents(sess)
	if program.usesContinuation() {
		tfpSeedContinuationHistory(sess)
	}
	return sess
}

func tfpDrainSessionEvents(sess *Session) {
	go func() {
		for range sess.Events() {
		}
	}()
}

func tfpSeedContinuationHistory(sess *Session) {
	stamp := sess.sclock().Now()
	anchor := schema.Turn{
		Kind:                            schema.TurnAssistant,
		Message:                         llm.Assistant("prior assistant"),
		Timestamp:                       stamp,
		ResponseID:                      "resp_tfp_anchor",
		ResponseIDHash:                  "tfp-anchor-hash",
		ResponseEndpoint:                "https://offline.invalid/v1/responses",
		ResponseStorageScopeFingerprint: "tfp-storage-scope",
		ResponseRequestFingerprint:      "tfp-request-fingerprint",
		ResponseContextMarker:           "cont-ctx-v2",
	}
	sess.mu.Lock()
	sess.history = []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("tfp prior user input"), Timestamp: stamp},
		anchor,
	}
	sess.mu.Unlock()
}

// FuzzTurnFallbackLifecycleProgram covers a full accepted user turn across the
// response-continuation recovery and fallback paths. Requests remain
// provider/model complete, and each scenario reaches the documented terminal
// state without a live provider or subprocess.
func FuzzTurnFallbackLifecycleProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{byte(tfpDirect), 0, 0, 0, 1},
		{byte(tfpModelFallback), 1, 1, 1, 2},
		{byte(tfpFallbackExhausted), 0, 2, 2, 3},
		{byte(tfpContinuationRecovery), 0, 3, 3, 4},
		{byte(tfpContinuationThenModelFallback), 0, 0, 1, 5},
		{byte(tfpRetryableFailure), 1, 1, 2, 6},
		{byte(tfpContextLengthFailure), 0, 2, 3, 7},
		{byte(tfpContentFilterRecovery), 1, 3, 0, 8},
		{},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := decodeTFPProgram(data)
		adapter := &tfpAdapter{program: program}
		sess := tfpNewSession(t, program, adapter)

		out, err := sess.ProcessInput(context.Background(), "tfp current user input", nil)
		requests := adapter.Requests()
		if len(requests) == 0 {
			t.Fatal("turn made no scripted provider completion request")
		}
		for i, req := range requests {
			if req.Provider != "openai" || strings.TrimSpace(req.Model) == "" {
				t.Fatalf("request %d lost provider/model identity: %+v", i, req)
			}
			if len(req.Messages) == 0 {
				t.Fatalf("request %d has no messages", i)
			}
		}

		if program.expectsSuccess() {
			if err != nil {
				t.Fatalf("successful scenario %d returned error: %v", program.scenario, err)
			}
			if !strings.Contains(out, program.text) {
				t.Fatalf("successful scenario %d output %q does not contain %q", program.scenario, out, program.text)
			}
			if got := sess.State(); got != SessionIdle {
				t.Fatalf("successful scenario %d ended in state %q, want idle", program.scenario, got)
			}
		} else {
			if err == nil {
				t.Fatalf("failure scenario %d returned nil error", program.scenario)
			}
			if got := sess.State(); got != SessionIdle {
				t.Fatalf("failure scenario %d ended in state %q, want %q (err=%v)", program.scenario, got, SessionIdle, err)
			}
		}

		tfpAssertScenarioRequests(t, program, requests)
	})
}

func tfpAssertScenarioRequests(t *testing.T, program tfpProgram, requests []llm.Request) {
	t.Helper()
	switch program.scenario {
	case tfpModelFallback:
		if len(requests) < 2 || requests[0].Model != "primary" || requests[len(requests)-1].Model == "primary" {
			t.Fatalf("model fallback requests do not leave primary: %+v", requests)
		}
	case tfpFallbackExhausted:
		if len(requests) < 3 || requests[0].Model != "primary" {
			t.Fatalf("exhausted fallback chain did not attempt primary and both fallbacks: %+v", requests)
		}
	case tfpContinuationRecovery, tfpContinuationThenModelFallback:
		if len(requests) < 2 {
			t.Fatalf("continuation scenario made %d requests, want delta plus full-history recovery", len(requests))
		}
		if requests[0].HistoryMode != llm.HistoryModeResponsesDelta || requests[0].PreviousResponseID == "" {
			t.Fatalf("first continuation request is not a delta request: %+v", requests[0])
		}
		if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback || requests[1].PreviousResponseID != "" || requests[1].Continuation != nil {
			t.Fatalf("continuation recovery request is malformed: %+v", requests[1])
		}
		if program.scenario == tfpContinuationThenModelFallback {
			if len(requests) < 3 || requests[len(requests)-1].Model == "primary" || requests[len(requests)-1].HistoryMode != llm.HistoryModeFullHistory {
				t.Fatalf("continuation fallback request did not use full history on fallback model: %+v", requests)
			}
		}
	case tfpContentFilterRecovery:
		if len(requests) < 2 {
			t.Fatalf("content-filter recovery made %d requests, want retry", len(requests))
		}
	}
}

// -----------------------------------------------------------------------------
// Sandbox escalation lifecycle.

type sefProgram struct {
	callName          string
	reason            sandbox.DenialReason
	nonSandbox        bool
	nonInteractive    bool
	subagent          bool
	noSubscriberProbe bool
	subscribers       int
	count             int
	action            int // approve, deny, cancel, close
	closeBefore       bool
}

type sefReader struct {
	data []byte
	pos  int
}

func (r *sefReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *sefReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *sefReader) bool() bool { return r.next()&1 != 0 }

var sefCallNames = []string{"read_file", "write_file", "edit_file", "apply_patch", "shell", "glob"}

var sefReasons = []sandbox.DenialReason{
	sandbox.DenialOutsideReadRoots,
	sandbox.DenialOutsideWriteRoots,
	sandbox.DenialWritesDisabled,
	sandbox.DenialGitProtected,
	sandbox.DenialSymlink,
	sandbox.DenialMasked,
	sandbox.DenialUnspecified,
}

func decodeSEFProgram(data []byte) sefProgram {
	r := &sefReader{data: data}
	return sefProgram{
		callName:          sefCallNames[r.intn(len(sefCallNames))],
		reason:            sefReasons[r.intn(len(sefReasons))],
		nonSandbox:        r.bool(),
		nonInteractive:    r.bool(),
		subagent:          r.bool(),
		noSubscriberProbe: r.bool(),
		subscribers:       r.intn(2),
		count:             r.intn(3) + 1,
		action:            r.intn(4),
		closeBefore:       r.bool(),
	}
}

func (p sefProgram) mayEscalate() bool {
	return !p.nonSandbox && !p.nonInteractive && !p.subagent && !p.noSubscriberProbe && p.subscribers > 0 && escalatableTools[p.callName] && p.reason.Curable()
}

func sefNewSession(t *testing.T) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&tfpAdapter{program: tfpProgram{scenario: tfpDirect, text: "unused"}})
	sess, err := NewSession(client, NewOpenAIProfile("primary"), &agenttest.DenyEnv{WorkDir: t.TempDir()}, SessionConfig{
		MaxSubagentDepth: 1,
		clock:            agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	for {
		select {
		case <-sess.Events():
		default:
			return sess
		}
	}
}

type sefRun struct {
	path string
	res  tool.ExecResult
	done chan tool.ExecResult
}

// FuzzSandboxEscalationLifecycleProgram drives the human-only escalation
// waiter without a shell, sandbox wrapper, or live UI. The event channel is the
// deterministic rendezvous: it proves registration happened before a resolver,
// cancellation, or Close is allowed to act on the waiter.
func FuzzSandboxEscalationLifecycleProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{0, 0, 0, 0, 0, 0, 1, 0, 0, 0}, // approved read-file containment denial
		{1, 1, 0, 0, 0, 0, 1, 1, 1, 0}, // denied write-file containment denial
		{2, 2, 0, 0, 0, 0, 1, 2, 2, 0}, // cancelled edit-file containment denial
		{0, 1, 0, 0, 0, 0, 1, 2, 3, 0}, // close with multiple waiters
		{3, 0, 0, 0, 0, 0, 1, 0, 0, 0}, // non-allowlisted tool stays final
		{0, 3, 0, 0, 0, 0, 1, 0, 0, 0}, // uncurable denial stays final
		{0, 0, 1, 0, 0, 0, 1, 0, 0, 0}, // non-sandbox error stays final
		{0, 0, 0, 1, 0, 0, 1, 0, 0, 0}, // non-interactive stays final
		{0, 0, 0, 0, 0, 1, 1, 0, 0, 0}, // nil subscriber probe stays final
		{0, 0, 0, 0, 0, 0, 1, 0, 0, 1}, // close before waiter registration
		{},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := decodeSEFProgram(data)
		sess := sefNewSession(t)
		sess.cfg.NonInteractive = program.nonInteractive
		sess.restoredMetaIsSubagent = program.subagent
		if !program.noSubscriberProbe {
			sess.SetSubscriberCountFunc(func() int { return program.subscribers })
		}
		if program.closeBefore {
			res := sefDeniedResult(program, "/tfp/closed")
			sess.Close()
			got := sess.escalateOnSandboxDenial(context.Background(), program.callName, res, func(context.Context) tool.ExecResult {
				t.Fatal("closed session unexpectedly reran an escalation")
				return tool.ExecResult{}
			})
			if !errors.Is(got.Err, res.Err) || !got.IsError || sess.hasPendingEscalations() {
				t.Fatalf("closed session changed escalation result: %+v", got)
			}
			return
		}

		if !program.mayEscalate() {
			res := sefDeniedResult(program, "/tfp/final")
			rerun := false
			got := sess.escalateOnSandboxDenial(context.Background(), program.callName, res, func(context.Context) tool.ExecResult {
				rerun = true
				return tool.ExecResult{}
			})
			if rerun {
				t.Fatalf("non-escalating program unexpectedly reran %q", program.callName)
			}
			if !errors.Is(got.Err, res.Err) || !got.IsError {
				t.Fatalf("non-escalating result changed: got=%+v want error=%v", got, res.Err)
			}
			if sess.hasPendingEscalations() || len(sess.PendingEscalations()) != 0 {
				t.Fatal("non-escalating result registered a pending escalation")
			}
			return
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runs := make([]sefRun, 0, program.count)
		requested := make([]events.SandboxEscalationRequestedData, 0, program.count)
		for i := 0; i < program.count; i++ {
			path := fmt.Sprintf("/tfp/outside/%d", i)
			run := sefRun{path: path, res: sefDeniedResult(program, path), done: make(chan tool.ExecResult, 1)}
			go func(run sefRun) {
				run.done <- sess.escalateOnSandboxDenial(ctx, program.callName, run.res, func(rerunCtx context.Context) tool.ExecResult {
					grant, ok := invocationGrant(rerunCtx)
					if !ok {
						return tool.ExecResult{ToolName: program.callName, IsError: true, Err: errors.New("missing invocation grant")}
					}
					return tool.ExecResult{ToolName: program.callName, Output: grant.path, FullOutput: grant.path}
				})
			}(run)
			runs = append(runs, run)
			requested = append(requested, sefAwaitRequestedEvent(t, sess))
		}

		pending := sess.PendingEscalations()
		if len(pending) != len(runs) {
			t.Fatalf("pending snapshot has %d entries, want %d", len(pending), len(runs))
		}
		for i := range pending {
			if pending[i].EscalationID != requested[i].EscalationID || pending[i].DeniedPath != runs[i].path {
				t.Fatalf("pending snapshot is not stable raise order at %d: got=%+v want id=%q path=%q", i, pending[i], requested[i].EscalationID, runs[i].path)
			}
		}

		switch program.action {
		case 0: // approve, deliberately resolve reverse order
			for i := len(requested) - 1; i >= 0; i-- {
				if err := sess.ResolveSandboxEscalation(requested[i].EscalationID, true); err != nil {
					t.Fatalf("approve %q: %v", requested[i].EscalationID, err)
				}
			}
		case 1: // deny
			for _, req := range requested {
				if err := sess.ResolveSandboxEscalation(req.EscalationID, false); err != nil {
					t.Fatalf("deny %q: %v", req.EscalationID, err)
				}
			}
		case 2: // turn interruption
			cancel()
		case 3: // session teardown
			sess.Close()
		}

		for _, run := range runs {
			got := <-run.done
			if program.action == 0 {
				if got.IsError || got.FullOutput != run.path {
					t.Fatalf("approved escalation result = %+v, want invocation grant %q", got, run.path)
				}
			} else if !errors.Is(got.Err, run.res.Err) || !got.IsError {
				t.Fatalf("non-approved escalation changed typed denial: got=%+v want=%v", got, run.res.Err)
			}
		}
		if sess.hasPendingEscalations() || len(sess.PendingEscalations()) != 0 {
			t.Fatal("resolved, cancelled, or closed escalations remained pending")
		}
		if err := sess.ResolveSandboxEscalation(requested[0].EscalationID, true); err == nil {
			t.Fatal("resolving an already-settled escalation unexpectedly succeeded")
		}
	})
}

func sefDeniedResult(program sefProgram, path string) tool.ExecResult {
	var err error
	if program.nonSandbox {
		err = errors.New("offline non-sandbox failure")
	} else {
		err = &sandbox.DeniedError{
			Mode:        sandbox.ModeReadOnly,
			Tool:        program.callName,
			Path:        path,
			Reason:      "offline sandbox denial",
			ReasonKind:  program.reason,
			GrantTarget: path,
		}
	}
	return tool.ExecResult{
		ToolName:   program.callName,
		CallID:     "tfp_call",
		Output:     err.Error(),
		FullOutput: err.Error(),
		IsError:    true,
		Err:        err,
	}
}

func sefAwaitRequestedEvent(t *testing.T, sess *Session) events.SandboxEscalationRequestedData {
	t.Helper()
	for event := range sess.Events() {
		if event.Kind != events.EventSandboxEscalationRequested {
			continue
		}
		data, ok := event.Data.(events.SandboxEscalationRequestedData)
		if !ok {
			t.Fatalf("escalation event data type = %T", event.Data)
		}
		if data.EscalationID == "" || data.DeniedPath == "" {
			t.Fatalf("escalation event omitted id/path: %+v", data)
		}
		return data
	}
	t.Fatal("session event stream closed before escalation request")
	return events.SandboxEscalationRequestedData{}
}

// -----------------------------------------------------------------------------
// Loop-detection completion decisions.

// FuzzSessionLoopRecoveryProgram keeps the loop-warning portion of the turn
// boundary deterministic and independent of providers. It verifies repeated
// signature detection, short-window rejection, and that every escalation tier
// produces a recovery message.
func FuzzSessionLoopRecoveryProgram(f *testing.F) {
	for _, seed := range [][]byte{{0, 0, 0, 0}, {1, 1, 1, 1}, {2, 2, 2, 2}, {3, 0, 3, 3}, {3, 3, 3, 3}, {4, 0, 4, 4}, {4, 4, 4, 4}, {255, 255, 255, 255}, {}} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		r := &tfpReader{data: data}
		efforts := []string{"", "low", "medium", "high", "xhigh", "max"}
		// The corpus reserves its first stepped byte for the effort selector;
		// consume it so later fields keep their original byte positions.
		_ = efforts[r.intn(len(efforts))]
		count := r.intn(5) + 1
		message := turn.StuckEscalation(count)
		if strings.TrimSpace(message) == "" {
			t.Fatal("stuck escalation returned an empty recovery message")
		}

		detectLoop := func(names []string, window int) bool {
			calls := make([]llm.ToolCallData, len(names))
			for i, name := range names {
				calls[i].Name = name
			}
			var loops turn.ToolLoops
			return loops.Observe(calls, nil, true, window).Detected
		}
		patLen := r.intn(3) + 1
		repeats := r.intn(4) + 1
		pattern := make([]string, patLen)
		for i := range pattern {
			pattern[i] = fmt.Sprintf("tool-%d", r.intn(4))
		}
		signatures := make([]string, 0, patLen*repeats)
		for i := 0; i < patLen*repeats; i++ {
			signatures = append(signatures, pattern[i%patLen])
		}
		if !detectLoop(signatures, len(signatures)) {
			t.Fatalf("repeating signature pattern %v was not detected", signatures)
		}
		if detectLoop(signatures[:len(signatures)-1], len(signatures)) {
			t.Fatalf("short signature window unexpectedly detected a loop: %v", signatures)
		}
		first := detectLoop(signatures, len(signatures))
		second := detectLoop(signatures, len(signatures))
		if first != second {
			t.Fatalf("loop detection was not deterministic for %v", signatures)
		}
		if detectLoop([]string{"read", "write", "read", "shell"}, 4) {
			t.Fatal("non-repeating signatures unexpectedly detected as a loop")
		}
	})
}

// FuzzResumeTurnQueueProgram drives a persisted session through the first
// user-turn boundary that follows restore. The fixture deliberately puts the
// provider at the only model boundary: prompt hooks and regular turns are
// answered by one scripted adapter, while the real Session owns persistence,
// hook deferral/delivery, history ordering, event emission, cancellation, and
// queued-input recovery. It never uses a network, shell, Git, MCP server, or
// ambient configuration.
//
// The program has three semantic paths:
//   - an ordinary first user turn, followed by a MaxTurns acceptance/rejection;
//   - a canceled turn whose queued input is deliberately continued under root;
//   - a canceled turn whose queued input must be put back before recovery.
//
// Across all paths, a deferred resume hook must run exactly once on the first
// accepted user input, inject its model context before that input, surface its
// user message as a diagnostic event, and never resurrect the interrupted
// input as a model-visible user turn.
func FuzzResumeTurnQueueProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{0, 0, 0, 0}, // direct first turn, unlimited
		{0, 1, 1, 2}, // direct first turn, MaxTurns rejection, image
		{1, 0, 1, 3}, // canceled turn drains queued input under root
		{2, 2, 0, 4}, // canceled turn requeues input before recovery
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := rttDecodeProgram(data)
		sess, adapter := rttRestoredSession(t, program)
		defer sess.Close()

		// Restore itself only records the pending resume hook; it must not make a
		// provider request or mutate history before an accepted user input exists.
		if got := len(adapter.Requests()); got != 0 {
			t.Fatalf("restore invoked scripted provider %d times before a user turn", got)
		}
		if got := rttHistoryText(sess); strings.Contains(got, rttHookContext) {
			t.Fatalf("restore injected resume context before user input: %q", got)
		}
		drainPendingEvents(sess)

		// A pre-existing steering entry proves that the hook context is persisted
		// directly before the user turn while ordinary steering still drains through
		// the normal first-turn path.
		sess.Steer(rttManualSteering)

		switch program.mode {
		case rttDirect:
			rttRunDirect(t, sess, adapter, program)
		case rttDrainInterrupted:
			rttRunInterruptedDrain(t, sess, adapter, program)
		case rttRequeueInterrupted:
			rttRunInterruptedRequeue(t, sess, adapter, program)
		default:
			t.Fatalf("unknown program mode %d", program.mode)
		}

		rttAssertResumeHookLifecycle(t, sess, adapter)
	})
}

type rttMode int

const (
	rttDirect rttMode = iota
	rttDrainInterrupted
	rttRequeueInterrupted
)

const (
	rttHookPrompt     = "RTH_HOOK"
	rttHookContext    = "RTH_HOOK_CONTEXT"
	rttHookUser       = "RTH_HOOK_USER"
	rttManualSteering = "RTH_MANUAL_STEERING"
	rttPriorUser      = "RTH_PRIOR_USER"
	rttPriorAssistant = "RTH_PRIOR_ASSISTANT"
	rttQueuedInput    = "RTH_QUEUED_INPUT"
	rttInterrupted    = "RTH_INTERRUPTED_INPUT"
	rttRecoveryInput  = "RTH_RECOVERY_INPUT"
	rttDone           = "RTH_DONE"
)

var rttUserInputs = []string{
	"RTH_USER_ALPHA",
	"RTH_USER_BRAVO",
	"RTH_USER_CHARLIE",
}

type rttProgram struct {
	mode      rttMode
	maxTurns  int
	withImage bool
	userInput string
}

func rttDecodeProgram(data []byte) rttProgram {
	byteAt := func(i int) byte {
		if i >= len(data) {
			return 0
		}
		return data[i]
	}
	maxTurns := []int{0, 1, 2}[int(byteAt(1))%3]
	mode := rttMode(int(byteAt(0)) % 3)
	// The requeue path intentionally completes two recovery turns. Keeping it
	// unlimited lets the oracle distinguish a requeued input from a dropped one.
	if mode == rttRequeueInterrupted {
		maxTurns = 0
	}
	return rttProgram{
		mode:      mode,
		maxTurns:  maxTurns,
		withImage: byteAt(2)&1 == 1,
		userInput: rttUserInputs[int(byteAt(3))%len(rttUserInputs)],
	}
}

func rttRestoredSession(t *testing.T, program rttProgram) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	pluginDir := rttWriteResumeHookPlugin(t, root)
	clk := agenttest.NewFakeClock()
	cfg := SessionConfig{
		StateDir:   stateDir,
		MaxTurns:   program.maxTurns,
		PluginDirs: []string{pluginDir},
		clock:      clk,
		testOnly:   rttTestConfig(),
	}

	// The initial session creates the real metadata/transcript pair. Its plugin
	// matches only resume, so construction cannot consume a hook response.
	freshClient, _ := rttClient()
	fresh, err := NewSession(freshClient, withTestSessionNamer(freshClient, NewOpenAIProfile("gpt-5.2")), &agenttest.DenyEnv{WorkDir: workspace}, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := fresh.Meta()
	fresh.Close()
	tw, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, meta.ID), meta.ID)
	if err != nil {
		t.Fatalf("transcript.OpenWriterForSession: %v", err)
	}
	transcripttest.RecordTurns(t, tw, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(rttPriorUser)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(rttPriorAssistant)),
	})

	restoreClient, adapter := rttClient()
	restored, err := RestoreSessionFromMetaWithConfig(
		restoreClient,
		withTestSessionNamer(restoreClient, NewOpenAIProfile("gpt-5.2")),
		&agenttest.DenyEnv{WorkDir: workspace},
		meta,
		RestoreSessionConfig{
			StateDir:                stateDir,
			deferRestoreSideEffects: true,
			clock:                   clk,
			testOnly:                rttTestConfig(),
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored, adapter
}

func rttClient() (*llm.Client, *agenttest.ScriptedAdapter) {
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			if rttIsHookRequest(req) {
				return llm.Response{Message: llm.Assistant(`{"systemMessage":"RTH_HOOK_USER","hookSpecificOutput":{"additionalContext":"RTH_HOOK_CONTEXT"}}`)}
			}
			return agenttest.FinalResponse(rttDone)
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	return client, adapter
}

func rttTestConfig() testConfig {
	return testConfig{
		skipGitSnapshot: true,
		noSyncJobStore:  true,
		environmentInfo: func(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
			return schema.EnvironmentInfo{
				WorkingDir: env.WorkingDirectory(),
				Platform:   "rtt",
				OSVersion:  "deny-env",
				Today:      clk.Now().UTC().Format("2006-01-02"),
			}
		},
	}
}

func rttWriteResumeHookPlugin(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "plugin")
	for _, path := range []string{
		filepath.Join(dir, ".claude-plugin"),
		filepath.Join(dir, "hooks"),
	} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), []byte(`{"name":"rtt-resume-plugin","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
	hooks := `{"SessionStart":[{"matcher":"resume","hooks":[{"type":"prompt","prompt":"RTH_HOOK $MESSAGE"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "hooks", "hooks.json"), []byte(hooks), 0o600); err != nil {
		t.Fatalf("write hook config: %v", err)
	}
	return dir
}

func rttRunDirect(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter, program rttProgram) {
	t.Helper()
	images := rttImages(program.withImage)
	out, err := sess.ProcessInput(context.Background(), program.userInput, images)
	if err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if !strings.Contains(out, rttDone) {
		t.Fatalf("first ProcessInput output = %q, want %q", out, rttDone)
	}
	requests := rttModelRequests(adapter.Requests())
	if len(requests) != 1 {
		t.Fatalf("first direct turn model requests = %d, want 1", len(requests))
	}
	requireRequestContainsInOrder(t, requests[0], rttPriorUser, rttPriorAssistant, rttHookContext, program.userInput, rttManualSteering)
	if program.withImage && !rttRequestHasImage(requests[0]) {
		t.Fatal("first direct request lost its user image")
	}

	// The second input proves both sides of the MaxTurns gate and that a drained
	// resume hook cannot run a second time after its first accepted delivery.
	out, err = sess.ProcessInput(context.Background(), "RTH_SECOND_INPUT", nil)
	requests = rttModelRequests(adapter.Requests())
	if program.maxTurns == 1 {
		requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
		if out != "" || len(requests) != 1 {
			t.Fatalf("MaxTurns=1 accepted a second model turn: output=%q requests=%d", out, len(requests))
		}
		return
	}
	if err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	if !strings.Contains(out, rttDone) || len(requests) != 2 {
		t.Fatalf("unlimited/2-turn session second output=%q requests=%d, want another model turn", out, len(requests))
	}
	if got := strings.Count(requestText(requests[1]), rttHookContext); got != 1 {
		t.Fatalf("second direct request resume context count = %d, want 1", got)
	}
}

func rttRunInterruptedDrain(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter, program rttProgram) {
	t.Helper()
	if err := sess.EnqueueWithImages(context.Background(), rttQueuedInput, rttImages(program.withImage)); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("queue depth after enqueue = %d, want 1", got)
	}
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	marked := WithQueuedInputDrainOnInterruptHandler(turnCtx, context.Background(), func(root context.Context) (context.Context, context.CancelFunc) {
		return root, func() {}
	})
	cancelTurn()
	out, err := sess.ProcessInput(marked, rttInterrupted, nil)
	if err != nil {
		t.Fatalf("interrupted queued drain: %v", err)
	}
	if !strings.Contains(out, rttDone) || sess.queueDepth() != 0 {
		t.Fatalf("interrupted queued drain output=%q queue=%d, want completed queued turn", out, sess.queueDepth())
	}
	requests := rttModelRequests(adapter.Requests())
	if len(requests) != 1 {
		t.Fatalf("queued drain model requests = %d, want 1", len(requests))
	}
	requireRequestContainsInOrder(t, requests[0], rttPriorUser, rttHookContext, rttQueuedInput, rttManualSteering)
	if strings.Contains(requestText(requests[0]), rttInterrupted) {
		t.Fatalf("canceled input leaked into drained model request: %q", requestText(requests[0]))
	}
}

func rttRunInterruptedRequeue(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter, program rttProgram) {
	t.Helper()
	if err := sess.EnqueueWithImages(context.Background(), rttQueuedInput, rttImages(program.withImage)); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	cancelRoot()
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	marked := WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx)
	cancelTurn()
	if _, err := sess.ProcessInput(marked, rttInterrupted, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("non-drain interrupt error = %v, want context canceled", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("non-drain interrupt queue depth = %d, want requeued entry", got)
	}
	if got := sess.QueuePreview(); len(got) != 1 || got[0] != rttQueuedInput {
		t.Fatalf("requeued preview = %v, want [%q]", got, rttQueuedInput)
	}
	if got := len(rttModelRequests(adapter.Requests())); got != 0 {
		t.Fatalf("canceled input unexpectedly reached model %d times", got)
	}

	out, err := sess.ProcessInput(context.Background(), rttRecoveryInput, nil)
	if err != nil {
		t.Fatalf("recovery ProcessInput: %v", err)
	}
	if strings.Count(out, rttDone) != 2 || sess.queueDepth() != 0 {
		t.Fatalf("recovery output=%q queue=%d, want recovery plus requeued completion", out, sess.queueDepth())
	}
	requests := rttModelRequests(adapter.Requests())
	if len(requests) != 2 {
		t.Fatalf("recovery model requests = %d, want 2", len(requests))
	}
	requireRequestContainsInOrder(t, requests[0], rttPriorUser, rttHookContext, rttRecoveryInput, rttManualSteering)
	if !strings.Contains(requestText(requests[1]), rttQueuedInput) {
		t.Fatalf("requeued input missing from second recovery request: %q", requestText(requests[1]))
	}
}

func rttAssertResumeHookLifecycle(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter) {
	t.Helper()
	requests := adapter.Requests()
	hookCount := 0
	for _, req := range requests {
		if rttIsHookRequest(req) {
			hookCount++
		}
	}
	if hookCount != 1 {
		t.Fatalf("resume hook requests = %d, want exactly 1 (requests=%d)", hookCount, len(requests))
	}
	sess.mu.Lock()
	pending := sess.pendingSessionStartKind
	sess.mu.Unlock()
	if pending != nil {
		t.Fatalf("resume hook remained pending after accepted user input: %q", *pending)
	}
	if got := strings.Count(rttHistoryText(sess), rttHookContext); got != 1 {
		t.Fatalf("persisted resume context count = %d, want 1", got)
	}

	seenContext := false
	seenUser := false
	for _, ev := range drainPendingEvents(sess) {
		switch data := ev.Data.(type) {
		case events.SteeringInjectedData:
			seenContext = seenContext || data.Text == "<SYSTEM-REMINDER>"+rttHookContext+"</SYSTEM-REMINDER>"
		case events.WarningData:
			seenUser = seenUser || data.Message == rttHookUser
		}
	}
	if !seenContext || !seenUser {
		t.Fatalf("resume hook events: context=%v user=%v", seenContext, seenUser)
	}
}

func rttImages(include bool) []ImageAttachment {
	if !include {
		return nil
	}
	return []ImageAttachment{{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}, Name: "rtt.png"}}
}

func rttIsHookRequest(req llm.Request) bool {
	return len(req.Messages) == 1 && strings.Contains(requestText(req), rttHookPrompt)
}

func rttModelRequests(requests []llm.Request) []llm.Request {
	out := make([]llm.Request, 0, len(requests))
	for _, req := range requests {
		if !rttIsHookRequest(req) {
			out = append(out, req)
		}
	}
	return out
}

func rttRequestHasImage(req llm.Request) bool {
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentImage && part.Image != nil && part.Image.MediaType == "image/png" && len(part.Image.Data) > 0 {
				return true
			}
		}
	}
	return false
}

func rttHistoryText(sess *Session) string {
	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	// A turn past the preserve-recent tail carries a stub between turns, so the
	// text this helper reports is the hydrated history every reader sees.
	turns = sess.hydration.HydrateTurnsBestEffort(sess.TranscriptPath(), sess.stateDir, turns)
	parts := make([]string, 0, len(turns))
	for _, turn := range turns {
		parts = append(parts, turn.Message.Text())
	}
	return strings.Join(parts, "\n---\n")
}

// FuzzSessionNamerProgram drives the session naming pipeline with an offline
// scripted provider. It deliberately covers both the direct naming contract and
// the session-owned prompt/compaction lifecycle without issuing a provider call.
//
// Oracles:
//   - a scripted model's JSON name is applied exactly once with the expected
//     source/model selection; and
//   - prompt and compaction launchers preserve their precedence rules.
func FuzzSessionNamerProgram(f *testing.F) {
	for _, seed := range []struct {
		program   []byte
		text      string
		candidate string
	}{
		{[]byte{0}, "repair the session name fuzzer", "Repair Session Name Fuzzer"},
		{[]byte{1}, "[CONTEXT SUMMARY] parser work complete", `  "Parser Work Complete!!!"  `},
		{[]byte{2}, strings.Repeat("long source ", 700), strings.Repeat("Long Name ", 20)},
		{[]byte{3}, "non-ascii input", "\u66f4\u65b0\u4f1a\u8bdd\u6807\u9898"},
		{[]byte{4}, "punctuation", "...!!!"},
		{[]byte{5}, "", "Empty Source"},
	} {
		f.Add(seed.program, seed.text, seed.candidate)
	}

	f.Fuzz(func(t *testing.T, program []byte, text, candidate string) {
		mode := byte(0)
		if len(program) > 0 {
			mode = program[0]
		}
		text = namerFuzzText(text)
		candidate = namerFuzzText(candidate)

		source := "unexpected"
		if mode&1 != 0 {
			source = naming.SourceCompaction
		}
		profile := NewOpenAIProfile("gpt-main")
		if mode&2 != 0 {
			profile = WithCheapModel(profile, "gpt-cheap")
		}
		responseName := candidate
		wantNameError := mode%5 == 4
		if wantNameError {
			responseName = "!!!"
		}
		body, err := json.Marshal(map[string]string{"name": responseName})
		if err != nil {
			t.Fatalf("marshal scripted name: %v", err)
		}
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant(string(body)), Usage: llm.Usage{TotalTokens: 7}}
		})
		client := llm.NewClient()
		client.Register(adapter)
		result, err := naming.Infer(context.Background(), client, profile, source, text, "", noNamerSleep)
		if wantNameError {
			if _, providerFailure := errors.AsType[llm.Error](err); err == nil || providerFailure || result.Name != "" {
				t.Fatalf("empty scripted name error = %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("naming.Infer: %v", err)
		}
		if result.Name == "" || result.Source != naming.NormalizeSource(source) || result.Usage.TotalTokens != 7 {
			t.Fatalf("name result = %#v, want a nonempty name, source=%q usage=7", result, naming.NormalizeSource(source))
		}
		requests := adapter.Requests()
		if len(requests) != 1 {
			t.Fatalf("scripted provider calls = %d, want 1", len(requests))
		}
		wantModel := "gpt-main"
		if mode&2 != 0 {
			wantModel = "gpt-cheap"
		}
		if requests[0].Provider != "openai" || requests[0].Model != wantModel {
			t.Fatalf("namer request = provider=%q model=%q, want openai/%q", requests[0].Provider, requests[0].Model, wantModel)
		}

		namerFuzzSessionLifecycle(t, mode, text, result.Name)
	})
}

func namerFuzzText(text string) string {
	if len(text) > 6000 {
		text = text[:6000]
	}
	text = strings.ToValidUTF8(text, "?")
	if strings.TrimSpace(text) == "" {
		return "repair fuzz coverage"
	}
	return text
}

func namerFuzzSessionLifecycle(t *testing.T, mode byte, text, name string) {
	t.Helper()
	dir := t.TempDir()
	profile := WithCheapModel(NewOpenAIProfile("gpt-main"), "gpt-cheap")
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatalf("marshal lifecycle name: %v", err)
	}
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(string(body))} })
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, profile, &agenttest.DenyEnv{WorkDir: dir}, SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if err := sess.nameSessionFromText(context.Background(), naming.SourcePrompt, text); err != nil {
		t.Fatalf("nameSessionFromText: %v", err)
	}
	meta := sess.Meta()
	if meta.Name != name || meta.NameSource != naming.SourcePrompt || meta.NameUpdatedAt.IsZero() {
		t.Fatalf("applied session name meta = %#v", meta)
	}

	compactionCalls := 0
	sess.nameSessionFromTextFunc = func(_ context.Context, source, gotText string) error {
		compactionCalls++
		if source != naming.SourceCompaction || strings.TrimSpace(gotText) == "" {
			t.Fatalf("compaction naming input = source=%q text=%q", source, gotText)
		}
		return nil
	}
	turn := schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY] "+text))
	if mode&8 != 0 {
		sess.mu.Lock()
		sess.naming.ApplyUser("Manual Name", sess.sclock().Now().UTC())
		sess.mu.Unlock()
	}
	if err := sess.nameSessionFromCompactionTurn(context.Background(), turn); err != nil {
		t.Fatalf("nameSessionFromCompactionTurn: %v", err)
	}
	if mode&8 != 0 {
		if compactionCalls != 0 || sess.shouldNameFromCompaction() {
			t.Fatalf("manual name was not protected from compaction")
		}
	} else if compactionCalls != 1 || !sess.shouldNameFromCompaction() {
		t.Fatalf("compaction naming calls=%d, want one permitted call", compactionCalls)
	}
	if err := sess.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))); err != nil {
		t.Fatalf("non-compaction turn: %v", err)
	}
	if mode&8 == 0 && compactionCalls != 1 {
		t.Fatalf("non-compaction turn started a namer")
	}

	// Reset the precedence state so the asynchronous launchers run through their
	// real goroutine paths. WaitGroup joins make this deterministic without sleep
	// or polling.
	sess.mu.Lock()
	sess.naming = naming.State{}
	sess.mu.Unlock()
	launcherCalls := 0
	launcherProblem := ""
	sess.nameSessionFromTextFunc = func(_ context.Context, source, gotText string) error {
		launcherCalls++
		if strings.TrimSpace(gotText) == "" {
			launcherProblem = "launcher passed empty naming text"
			return nil
		}
		switch launcherCalls {
		case 1:
			if source != naming.SourcePrompt {
				launcherProblem = "initial launcher source = " + source
			}
		case 2, 3:
			if source != naming.SourceCompaction {
				launcherProblem = "compaction launcher source = " + source
			}
		default:
			launcherProblem = "unexpected namer launcher call"
		}
		return nil
	}
	sess.launchInitialPromptNamer(context.Background(), text)
	sess.sendersWG.Wait()
	if launcherCalls != 1 {
		t.Fatalf("initial launcher calls = %d, want 1", launcherCalls)
	}
	if launcherProblem != "" {
		t.Fatal(launcherProblem)
	}
	if sess.naming.Status().PromptPending {
		t.Fatal("completed initial launcher left promptPending set")
	}
	sess.launchInitialPromptNamer(context.Background(), " ")
	sess.sendersWG.Wait()
	if launcherCalls != 1 {
		t.Fatal("empty initial prompt started a namer")
	}
	sess.launchCompactionNamer(context.Background(), turn)
	sess.sendersWG.Wait()
	if launcherCalls != 2 {
		t.Fatalf("compaction launcher calls = %d, want 2", launcherCalls)
	}
	if launcherProblem != "" {
		t.Fatal(launcherProblem)
	}
	sess.handleCompactionTurn(turn)
	sess.sendersWG.Wait()
	if launcherCalls != 3 {
		t.Fatalf("compaction handler launcher calls = %d, want 3", launcherCalls)
	}
	if launcherProblem != "" {
		t.Fatal(launcherProblem)
	}
	(&Session{}).appendSessionNamerLog(sessionlog.SessionLogEntry{})
}
