//go:build evenerfuzz

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// This file fuzzes four session-lifecycle + subagent-slot cores:
//
//   - Session.AcceptClientMutationDrainAsSteer (session_client_mutation_queue.go):
//     the atomic force-steer path that appends an optional composer payload,
//     drains the whole input queue, and injects it as ONE steering message.
//     Fuzzed with a program of enqueue/state-flip/drain/pop/close ops.
//   - Session.discardRestoredCandidate (session_lifecycle.go): the restored-
//     candidate teardown twin of Close (closeOnce-guarded, recursive over live
//     children). Fuzzed with an interleaving of discard/Close teardown calls on a
//     parent that may own spawned children.
//   - delegateTreeController.ClaimRuntimeReclamation (delegate_tree_reclaim.go):
//     admission under retention pressure with busy and quiescent siblings.
//   - Session.initPlugins (session_plugins.go): the plugin-load + merge step. Fuzzed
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
