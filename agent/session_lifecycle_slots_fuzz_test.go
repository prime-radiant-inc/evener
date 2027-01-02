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

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/appwire"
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
