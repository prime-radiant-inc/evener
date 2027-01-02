package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestWatchSendDeliveredLockedFlipsOnSettle proves the delivered() oracle: a
// delivery ID is absent until its watch-send settles delivered, then present.
// This is the predicate the self-influence depth metric consults so a
// coalesced-away (never delivered) predecessor cannot inflate depth.
func TestWatchSendDeliveredLockedFlipsOnSettle(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	pre := jm.watchSendDelivered("wd_1")
	if pre {
		t.Fatal("watchSendDelivered(\"wd_1\") = true before settle, want false")
	}

	cfg := &watchConfig{}
	state := jobstore.WatchSendState{
		Key:        jobstore.WatchSendKey{VisibleSessionID: jm.sessionID},
		DeliveryID: "wd_1",
	}
	if err := jm.settleWatchSendDelivered(cfg, state); err != nil {
		t.Fatal(err)
	}

	post := jm.watchSendDelivered("wd_1")
	unknown := jm.watchSendDelivered("wd_missing")
	if !post {
		t.Fatal("watchSendDelivered(\"wd_1\") = false after settle, want true")
	}
	if unknown {
		t.Fatal("watchSendDelivered(\"wd_missing\") = true, want false for unknown id")
	}
}

func TestClassifySelfInfluenceLocked(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	cases := []struct {
		name      string
		delivered map[string]struct{}
		cfg       *watchConfig
		p         *provenance.Causal
		want      selfInfluence
	}{
		{
			name:      "not self-influenced",
			delivered: map[string]struct{}{},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w2", WatchGeneration: "g9"}},
				Chain:     []provenance.Entry{{Kind: "watch", WatchID: "w2", WatchGeneration: "g9", DeliveryID: "wd_other"}},
			},
			want: selfInfluence{self: false, gradientDepth: 0, fuseDepth: 0, truncated: false},
		},
		{
			name:      "one delivered prior same generation",
			delivered: map[string]struct{}{"wd_1": {}},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				Chain:     []provenance.Entry{{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_1"}},
			},
			want: selfInfluence{self: true, gradientDepth: 1, fuseDepth: 1, truncated: false},
		},
		{
			name:      "cross-generation scopes differ",
			delivered: map[string]struct{}{"wd_1": {}, "wd_2": {}},
			cfg:       &watchConfig{watchID: "w1", generation: "g2"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{
					{WatchID: "w1", WatchGeneration: "g1"},
					{WatchID: "w1", WatchGeneration: "g2"},
				},
				Chain: []provenance.Entry{
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_1"},
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g2", DeliveryID: "wd_2"},
				},
			},
			want: selfInfluence{self: true, gradientDepth: 1, fuseDepth: 2, truncated: false},
		},
		{
			name:      "coalesced-away prior excluded",
			delivered: map[string]struct{}{"wd_survivor": {}},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				Chain: []provenance.Entry{
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_survivor"},
					{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "wd_coalesced"},
				},
			},
			want: selfInfluence{self: true, gradientDepth: 1, fuseDepth: 1, truncated: false},
		},
		{
			name:      "truncated backstop",
			delivered: map[string]struct{}{},
			cfg:       &watchConfig{watchID: "w1", generation: "g1"},
			p: &provenance.Causal{
				WatchKeys:      []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
				Chain:          []provenance.Entry{},
				ChainTruncated: true,
			},
			want: selfInfluence{self: true, gradientDepth: 0, fuseDepth: 0, truncated: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jm.mu.Lock()
			for id := range tc.delivered {
				jm.watchSends.MarkDelivered(id)
			}
			got := jm.classifySelfInfluenceLocked(tc.cfg, tc.p)
			jm.mu.Unlock()
			if got != tc.want {
				t.Fatalf("classifySelfInfluenceLocked = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestRecordWatchSendRunawayFuse covers the circuit-breaker fuse core: a send
// whose carried fuseDepth is below the runaway threshold persists as pending
// with its depth stamped on the durable state, while a send at/over the
// threshold is dropped as a runaway (persist-then-drop, mirroring the
// unresolvable-target drop) carrying DiagnosticReason "runaway".
func TestRecordWatchSendRunawayFuse(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
	cfg := onlyWatchConfigForTest(t, jm)

	build := func(fuseDepth int) watchSendDelivery {
		jm.mu.Lock()
		d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.sessionID})
		jm.mu.Unlock()
		d.fuseDepth = fuseDepth
		return d
	}

	// Below threshold: persists pending, depth stamped through.
	state, _, ok, err := jm.recordWatchSend(build(runawaySelfInfluenceDepth - 1))
	if err != nil || !ok {
		t.Fatalf("shallow send should persist: ok=%v err=%v", ok, err)
	}
	if state.SelfInfluenceDepth != runawaySelfInfluenceDepth-1 {
		t.Fatalf("SelfInfluenceDepth=%d, want %d", state.SelfInfluenceDepth, runawaySelfInfluenceDepth-1)
	}

	// At threshold: dropped as runaway (ok=false, no error). A fresh delivery
	// (new updateSeq) so it is the current pending.
	_, _, ok, err = jm.recordWatchSend(build(runawaySelfInfluenceDepth))
	if err != nil {
		t.Fatalf("runaway drop should not error: %v", err)
	}
	if ok {
		t.Fatal("send at runaway depth must be dropped (ok=false)")
	}

	var droppedReason string
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil {
			droppedReason = event.WatchSend.DiagnosticReason
		}
	}
	if droppedReason != "runaway" {
		t.Fatalf("dropped reason = %q, want %q", droppedReason, "runaway")
	}
}

// TestSelfInfluenceNotice covers the breaker's worker-facing wording: empty when
// the delivery is not self-influenced, a terse "responded to your last message"
// line when shallow, a pointed "~N exchanges deep ... disengaging" line as the
// loop tightens, and the depth-less "many exchanges deep" line when the chain
// truncated (so the exact depth is unknown). Every non-empty line is wrapped in a
// <system-reminder> so the worker reads it as machinery, not as the watcher.
func TestSelfInfluenceNotice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		self          bool
		gradientDepth int
		truncated     bool
		wantEmpty     bool
		wantContains  []string
		wantAbsent    []string
	}{
		{
			name:      "not self-influenced is empty",
			self:      false,
			wantEmpty: true,
		},
		{
			name:         "shallow depth 0 is terse",
			self:         true,
			wantContains: []string{"<system-reminder>", "</system-reminder>", "responded to your last message"},
		},
		{
			name:          "shallow depth 1 is terse",
			self:          true,
			gradientDepth: 1,
			wantContains:  []string{"<system-reminder>", "responded to your last message"},
		},
		{
			name:          "deeper depth is pointed with number",
			self:          true,
			gradientDepth: 3,
			wantContains:  []string{"<system-reminder>", "~3", "disengaging"},
		},
		{
			name:         "truncated is pointed without number",
			self:         true,
			truncated:    true,
			wantContains: []string{"<system-reminder>", "many exchanges deep", "disengaging"},
			wantAbsent:   []string{"~"},
		},
		{
			name:          "truncated overrides a known depth (no number)",
			self:          true,
			gradientDepth: 5,
			truncated:     true,
			wantContains:  []string{"many exchanges deep"},
			wantAbsent:    []string{"~5", "~"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selfInfluenceNotice(tc.self, tc.gradientDepth, tc.truncated)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("want empty, got %q", got)
				}
				return
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("notice missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got, absent) {
					t.Fatalf("notice should not contain %q:\n%s", absent, got)
				}
			}
		})
	}
}

// TestSnapshotWatchSendFrameAddsSelfInfluenceNotice guards that a self-influenced
// send delivery gets the breaker's <system-reminder> line prepended to its frame
// (while the normal watch-frame body survives), and that a delivery that is not
// self-influenced carries no such line.
func TestSnapshotWatchSendFrameAddsSelfInfluenceNotice(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
	cfg := onlyWatchConfigForTest(t, jm)

	build := func() watchSendDelivery {
		jm.mu.Lock()
		d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.sessionID})
		jm.mu.Unlock()
		return d
	}

	self := build()
	self.selfInfluence = true
	self.gradientDepth = 1
	self = jm.snapshotWatchSendFrame(self)
	if !strings.HasPrefix(self.frame, "<system-reminder>") {
		t.Fatalf("self-influenced frame should begin with the breaker line:\n%s", self.frame)
	}
	if !strings.Contains(self.frame, "responded to your last message") {
		t.Fatalf("self-influenced frame missing the breaker notice:\n%s", self.frame)
	}
	if !strings.Contains(self.frame, "Watch frame") {
		t.Fatalf("self-influenced frame dropped the normal body:\n%s", self.frame)
	}

	plain := build()
	plain.selfInfluence = false
	plain = jm.snapshotWatchSendFrame(plain)
	if strings.Contains(plain.frame, "<system-reminder>") {
		t.Fatalf("non-self-influenced frame should carry no breaker line:\n%s", plain.frame)
	}
	if !strings.Contains(plain.frame, "Watch frame") {
		t.Fatalf("non-self-influenced frame missing the normal body:\n%s", plain.frame)
	}
}

// TestRecordWatchSendRunawayFuseSeesCoalescedDepth: coalescing unions the
// superseded pending's provenance into the survivor, so the runaway fuse must
// run against the UNIONED ancestry, not the latest trigger's own stamp — two
// below-threshold sends for the same key whose delivered same-watch priors are
// disjoint can cross the threshold only in union.
func TestRecordWatchSendRunawayFuseSeesCoalescedDepth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
	cfg := onlyWatchConfigForTest(t, jm)

	// Half the threshold of delivered priors on each branch, disjoint IDs.
	half := runawaySelfInfluenceDepth / 2
	branch := func(prefix string) *provenance.Causal {
		p := &provenance.Causal{WatchKeys: []provenance.WatchKey{{WatchID: cfg.watchID, WatchGeneration: cfg.generation}}}
		jm.mu.Lock()
		for i := range half {
			id := prefix + string(rune('0'+i))
			p.Chain = append(p.Chain, provenance.Entry{Kind: "watch", WatchID: cfg.watchID, WatchGeneration: cfg.generation, DeliveryID: id})
			jm.watchSends.MarkDelivered(id)
		}
		jm.mu.Unlock()
		return p
	}

	build := func(p *provenance.Causal) watchSendDelivery {
		jm.mu.Lock()
		d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.sessionID, Provenance: p})
		c := jm.classifySelfInfluenceLocked(cfg, p)
		jm.mu.Unlock()
		return d.withSelfInfluence(c)
	}

	// First send: depth = half, persists.
	_, _, ok, err := jm.recordWatchSend(build(branch("wa_")))
	if err != nil || !ok {
		t.Fatalf("first send should persist: ok=%v err=%v", ok, err)
	}

	// Second send for the same key, disjoint priors: its own depth is also
	// half, but the coalesced union reaches the threshold — dropped as runaway.
	_, _, ok, err = jm.recordWatchSend(build(branch("wb_")))
	if err != nil {
		t.Fatalf("coalesced runaway drop should not error: %v", err)
	}
	if ok {
		t.Fatal("coalesced union at runaway depth must be dropped (ok=false)")
	}
	var dropped *jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil {
			dropped = event.WatchSend
		}
	}
	if dropped == nil || dropped.DiagnosticReason != "runaway" {
		t.Fatalf("dropped state = %+v, want runaway drop", dropped)
	}
	// The recorded drop must carry the COALESCED evidence: both branches'
	// delivered priors and the union depth that tripped the fuse.
	if dropped.SelfInfluenceDepth != runawaySelfInfluenceDepth {
		t.Fatalf("dropped SelfInfluenceDepth = %d, want union depth %d", dropped.SelfInfluenceDepth, runawaySelfInfluenceDepth)
	}
	ids := map[string]bool{}
	if dropped.Provenance != nil {
		for _, e := range dropped.Provenance.Chain {
			ids[e.DeliveryID] = true
		}
	}
	if !ids["wa_0"] || !ids["wb_0"] {
		t.Fatalf("dropped provenance chain %v must carry both coalesced branches (wa_*, wb_*)", ids)
	}
}

// TestClassifySelfInfluenceRecreatedWatchStartsFresh: a watch re-created on
// the same key (replaced with a changed config, or cleared and configured
// again) mints a fresh watchID and starts fresh — fuseDepth counts only the
// delivered priors of the CURRENT identity, never the predecessor's.
func TestClassifySelfInfluenceRecreatedWatchStartsFresh(t *testing.T) {
	t.Parallel()
	// Built fresh per call: configureWatch writes through args.Send, and the
	// subtests run in parallel.
	newArgs := func() watch.Request {
		return watch.Request{
			Target: "caller",
			Events: []string{"job.notification"},
			Note:   "v1",
			Send:   &watch.Send{To: watch.Caller},
		}
	}
	recreates := map[string]func(t *testing.T, jm *jobManager, oldID string){
		"replaced": func(t *testing.T, jm *jobManager, _ string) {
			replaced := newArgs()
			replaced.Note = "v2 changed"
			if _, err := jm.configureWatch(replaced); err != nil {
				t.Fatalf("configure v2 (replace): %v", err)
			}
		},
		"cleared and recreated": func(t *testing.T, jm *jobManager, oldID string) {
			if _, err := jm.clearWatchByID(oldID); err != nil {
				t.Fatalf("clear: %v", err)
			}
			if _, err := jm.configureWatch(newArgs()); err != nil {
				t.Fatalf("recreate: %v", err)
			}
		},
	}
	for name, recreate := range recreates {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if _, err := jm.configureWatch(newArgs()); err != nil {
				t.Fatalf("configure v1: %v", err)
			}
			oldCfg := onlyWatchConfigForTest(t, jm)
			oldID, oldGen := oldCfg.watchID, oldCfg.generation
			recreate(t, jm, oldID)
			cfg := onlyWatchConfigForTest(t, jm)
			if cfg.watchID == oldID {
				t.Fatal("test premise broken: re-create did not mint a fresh watchID")
			}

			// An event descending from two delivered priors of the OLD identity
			// and one delivered prior of the re-created watch.
			p := &provenance.Causal{
				WatchKeys: []provenance.WatchKey{
					{WatchID: oldID, WatchGeneration: oldGen},
					{WatchID: cfg.watchID, WatchGeneration: cfg.generation},
				},
				Chain: []provenance.Entry{
					{Kind: "watch", WatchID: oldID, WatchGeneration: oldGen, DeliveryID: "wd_old1"},
					{Kind: "watch", WatchID: oldID, WatchGeneration: oldGen, DeliveryID: "wd_old2"},
					{Kind: "watch", WatchID: cfg.watchID, WatchGeneration: cfg.generation, DeliveryID: "wd_new1"},
				},
			}
			jm.mu.Lock()
			for _, id := range []string{"wd_old1", "wd_old2", "wd_new1"} {
				jm.watchSends.MarkDelivered(id)
			}
			got := jm.classifySelfInfluenceLocked(cfg, p)
			jm.mu.Unlock()

			if got.fuseDepth != 1 {
				t.Fatalf("fuseDepth = %d, want 1 (only the re-created watch's own delivered priors count)", got.fuseDepth)
			}
			if got.gradientDepth != 1 {
				t.Fatalf("gradientDepth = %d, want 1 (gradient stays scoped to the current identity)", got.gradientDepth)
			}
		})
	}
}

// TestRecordWatchSendRunawayFuseSeesEveryExchangeAcrossCoalescing: a busy
// receiver coalesces many matches into each frame it finally takes, so one
// frame stands for a whole exchange and the superseded frames never deliver.
// The fuse must still reach the cap: the superseded frames' fire entries can
// never count toward it (SelfInfluenceDepth counts delivered priors only), and
// spending the record's bounded ancestry on them evicts the delivered
// ancestors, leaving the fuse below the cap while the loop runs on.
//
// Both rails carry the same loop. A loose receiver holds nothing between
// matches; a stable receiver takes a delivery receipt for every frame when its
// pending state lands, and coalescing releases the superseded frame's receipt
// as it installs the survivor. That receipt is enqueue bookkeeping, not
// delivery evidence, so it must not keep a dead fire in the ancestry either.
func TestRecordWatchSendRunawayFuseSeesEveryExchangeAcrossCoalescing(t *testing.T) {
	t.Parallel()
	// Ten matches per exchange: the last is the one the receiver takes.
	const perExchange = 10
	// run drives the loop against one rail. Each exchange descends from the
	// frame the previous exchange delivered, the way a loop's next trigger
	// carries the reply it answered. Every exchange but the last is delivered,
	// so the cap's worth of delivered ancestors exists before the crossing
	// match.
	run := func(fire func(base *provenance.Causal) bool, deliverHead func() *provenance.Causal, readDepth func(base *provenance.Causal) (depth, fires int)) {
		t.Helper()
		var base *provenance.Causal
		for exchange := range runawaySelfInfluenceDepth {
			for range perExchange {
				if !fire(base) {
					t.Fatalf("exchange %d was dropped below the cap", exchange)
				}
			}
			base = deliverHead()
		}
		// The next exchange's first match crosses the cap and must be dropped
		// as a runaway, so the loop stops instead of outliving the guard.
		if fire(base) {
			depth, fires := readDepth(base)
			t.Fatalf("the match past the cap persisted (fuseDepth=%d over %d fire entries), want a runaway drop", depth, fires)
		}
	}
	// fireOn records one match against cfg the way the send rail does: snapshot
	// the frame, classify the lineage, then persist it.
	fireOn := func(jm *jobManager, cfg *watchConfig) func(*provenance.Causal) bool {
		return func(base *provenance.Causal) bool {
			jm.mu.Lock()
			d := jm.watchSendSnapshot(cfg, "caller", "test", events.SessionEvent{SessionID: jm.sessionID, Provenance: provenance.Clone(base)})
			c := jm.classifySelfInfluenceLocked(cfg, base)
			jm.mu.Unlock()
			_, _, ok, err := jm.recordWatchSend(d.withSelfInfluence(c))
			if err != nil {
				t.Fatalf("record match: %v", err)
			}
			return ok
		}
	}
	readDepth := func(jm *jobManager, cfg *watchConfig) func(*provenance.Causal) (int, int) {
		return func(base *provenance.Causal) (depth, fires int) {
			jm.mu.Lock()
			defer jm.mu.Unlock()
			depth = jm.fuseDepthLocked(cfg, base)
			if base != nil {
				fires = len(base.FireKeys)
			}
			return depth, fires
		}
	}

	t.Run("loose receiver", func(t *testing.T) {
		jm := newTestJM(t)
		installWatchBelowValidation(t, jm, watch.Request{Target: "caller", Events: []string{"assistant.message"}, Send: &watch.Send{To: "dlg_obs"}})
		cfg := onlyWatchConfigForTest(t, jm)
		deliverHead := func() *provenance.Causal {
			pending := jm.pendingWatchSendDeliveries()
			if len(pending) == 0 {
				t.Fatal("no pending frame to deliver")
			}
			delivered := provenance.Clone(pending[0].state.Provenance)
			if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
				t.Fatalf("settle head: %v", err)
			}
			return delivered
		}
		run(fireOn(jm, cfg), deliverHead, readDepth(jm, cfg))
	})

	t.Run("stable receiver", func(t *testing.T) {
		fixture := newStableWatchRuntimeFixture(t, nil)
		jm := fixture.sourceJM
		cfg := fixture.onlyWatchConfig(t)
		if !cfg.stableReceiver {
			t.Fatal("test premise broken: the fixture's watch is not a stable receiver")
		}
		deliverHead := func() *provenance.Causal {
			pending := jm.pendingWatchSendDeliveries()
			if len(pending) == 0 {
				t.Fatal("no pending frame to deliver")
			}
			delivered := provenance.Clone(pending[0].state.Provenance)
			if _, err := jm.drainWatchSends(""); err != nil {
				t.Fatalf("deliver head: %v", err)
			}
			if jm.stableWatchReceipt(pending[0].state.DeliveryID) != nil {
				t.Fatal("the delivered head kept its receipt")
			}
			return delivered
		}
		run(fireOn(jm, cfg), deliverHead, readDepth(jm, cfg))
	})
}

// TestSelfDeliveryWatchShapesInstall covers the self-delivery watch shapes the
// removed create-time forbid used to reject: any watch whose resolved event kinds
// include a self-generated kind (assistant.tool/communicate, including via "*")
// AND whose delivery returns to the generating session (send omitted or
// send.to=caller). configureWatch now ACCEPTS every one of these — the send
// path is bounded at runtime by the depth fuse in recordWatchSend, and the
// no-send path by the watch's every setting, instead of a create-time forbid.
func TestSelfDeliveryWatchShapesInstall(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		build func(t *testing.T, jm *jobManager) watch.Request
	}{
		{
			name: "notify_self_assistant_tool",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"assistant.tool"}}
			},
		},
		{
			name: "send_to_self_incident_shape",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"assistant.tool"}, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "every_derived_single_kind_to_self",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"assistant.tool"}, Every: 2, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "job_target_self_kind_to_caller",
			build: func(t *testing.T, jm *jobManager) watch.Request {
				rec, err := jm.createShell(createShellOpts{Command: "x"})
				if err != nil {
					t.Fatalf("createShell: %v", err)
				}
				return watch.Request{Target: rec.JobID, Events: []string{"assistant.tool"}, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "wildcard_send_to_self",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"*"}, Send: &watch.Send{To: "caller"}}
			},
		},
		{
			name: "wildcard_notify_self",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"*"}}
			},
		},
		{
			name: "communicate_notify_self",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"communicate"}}
			},
		},
		{
			name: "job_notification_self_watch",
			build: func(*testing.T, *jobManager) watch.Request {
				return watch.Request{Target: "caller", Events: []string{"job.notification"}}
			},
		},
		{
			name: "output_match_only_to_caller",
			build: func(t *testing.T, jm *jobManager) watch.Request {
				rec, err := jm.createShell(createShellOpts{Command: "x"})
				if err != nil {
					t.Fatalf("createShell: %v", err)
				}
				return watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: "caller"}}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			t.Cleanup(func() { _ = jm.close() })
			jm.enqueue = func(delivery.JobNotification) {}
			args := tt.build(t, jm)
			res, err := jm.configureWatch(args)
			if err != nil {
				t.Fatalf("configureWatch(%+v) = %v, want install under the breaker policy", args, err)
			}
			if jm.watchCount() == 0 {
				t.Fatalf("watch was not installed; watchCount = 0, result = %+v", res)
			}
		})
	}
}

func TestJobWatchCreateSelfSourceFormatsSource(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	res, err := jobWatchTool(sess, map[string]any{
		"operation": "create",
		"source":    "self",
		"events":    []any{"job.notification"},
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("jobWatchTool returned error: %v", err)
	}
	state := res.(tooldefs.StateResult).State.(watch.ToolResult)
	if state.Source != "self" {
		t.Fatalf("Source = %q, want self", state.Source)
	}
}

// TestJobWatchSelfSourceSelfKindInstalls: watching your own assistant.tool events
// with delivery back to yourself is allowed under the breaker policy — the
// create-time loop guard is gone; the runtime breaker bounds the loop.
func TestJobWatchSelfSourceSelfKindInstalls(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	res, err := jobWatchTool(sess, map[string]any{
		"operation": "create",
		"source":    "self",
		"events":    []any{"assistant.tool"},
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("jobWatchTool: %v, want self-watch install under the breaker policy", err)
	}
	state := res.(tooldefs.StateResult).State.(watch.ToolResult)
	if !state.Watching {
		t.Fatalf("watch state = %+v, want watching", state)
	}
}

// TestEventWatchDeliversWatchOriginatedSubagentEventsClassified covers the
// breaker policy on the job.notification rail: an event whose provenance already
// carries THIS watch's (watch_id, generation) key is the watch's own downstream
// echo — delivered (not suppressed) and classified self-influenced, recording a
// pending send like any other fire. The runaway fuse, proven elsewhere, bounds a
// runaway.
func TestEventWatchDeliversWatchOriginatedSubagentEventsClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	ownEcho := events.SessionEvent{
		Kind:       events.EventJobFinished,
		SessionID:  jm.sessionID,
		Data:       events.JobFinishedData{JobID: "job_obs", JobType: "delegate", Status: "completed"},
		Provenance: provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_echo", jm.sessionID, "caller"),
	}
	jm.onSessionEvent(ownEcho)
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("self-echo job event must record one pending send (delivered + classified), got %d: %+v", len(pending), pending)
	}

	// A second fire for the same watch key COALESCES with the pending echo
	// (superseded, not appended): still one pending entry, but the fire counter
	// advanced.
	onSessionEventKD(jm, events.EventJobFinished, events.JobFinishedData{JobID: "job_worker", JobType: "delegate", Status: "completed"})
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("ordinary job event must coalesce into the pending entry, got %d", len(pending))
	}
	if cfg.nextUpdateSeq != 2 {
		t.Fatalf("nextUpdateSeq = %d, want 2 (echo fire + ordinary fire)", cfg.nextUpdateSeq)
	}
}

// TestNoSendWatchNotificationCarriesProvenanceForEchoClassification: the
// notification's provenance still carries the watch key (that is how a downstream
// event is RECOGNIZED as the watch's echo) — but under the breaker policy the
// echo re-notifies instead of being suppressed.
func TestNoSendWatchNotificationCarriesProvenanceForEchoClassification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	if _, err := jm.configureWatch(watch.Request{
		Target: "caller",
		Events: []string{"job.notification"},
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)

	jm.onSessionEvent(events.SessionEvent{
		Kind:      events.EventJobFinished,
		SessionID: jm.sessionID,
		Data:      events.JobFinishedData{JobID: "job_first", JobType: "delegate", Status: "completed"},
	})
	if len(notified) != 1 {
		t.Fatalf("first watch notification count = %d, want 1", len(notified))
	}
	if !provenance.ContainsWatch(notified[0].Provenance, cfg.watchID, cfg.generation) {
		t.Fatalf("notification provenance = %+v, want %s/%s", notified[0].Provenance, cfg.watchID, cfg.generation)
	}

	jm.onSessionEvent(events.SessionEvent{
		Kind:       events.EventJobFinished,
		SessionID:  jm.sessionID,
		Data:       events.JobFinishedData{JobID: "job_echo", JobType: "delegate", Status: "completed"},
		Provenance: notified[0].Provenance,
	})
	if len(notified) != 2 {
		t.Fatalf("self-echo must re-notify once (delivered + classified); notifications = %d: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 2 {
		t.Fatalf("deliveries = %d, want both fires counted", cfg.accounting.Deliveries())
	}
}

// TestWatchOriginDeliversDelegateLifecycleWatchSendsClassified covers the breaker
// policy on the delegate-lifecycle (job.notification on "*") rail: the JobFinished
// event stamped with the watch's own provenance key is delivered (not suppressed)
// and classified self-influenced, recording one pending send. JobStarted/running
// is not a watch-matchable job.notification and never fires.
func TestWatchOriginDeliversDelegateLifecycleWatchSendsClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "*",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	own := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_obs", jm.sessionID, "*")

	jm.onSessionEvent(events.SessionEvent{
		Kind:       events.EventJobStarted,
		SessionID:  jm.sessionID,
		Data:       events.JobStartedData{JobID: "job_obs", JobType: "delegate", Status: "running"},
		Provenance: own,
	})
	jm.onSessionEvent(events.SessionEvent{
		Kind:       events.EventJobFinished,
		SessionID:  jm.sessionID,
		Data:       events.JobFinishedData{JobID: "job_obs", JobType: "delegate", Status: "completed"},
		Provenance: own,
	})

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("self-echo JobFinished must record one pending send (delivered + classified), got %d: %+v", len(pending), pending)
	}
}

// TestOutputMatchDeliversSameWatchProvenanceClassifiedSelfInfluenced proves that
// an output_match feed carrying this watch's own (watch_id, generation) key is the
// watch's echo: delivered (not suppressed) and classified self-influenced under the
// breaker policy, firing once. The runaway fuse, proven elsewhere, bounds a runaway.
func TestOutputMatchDeliversSameWatchProvenanceClassifiedSelfInfluenced(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.sessionID, rec.JobID)

	chunk := []byte("server READY\n")
	jm.feedJobOutputWithProvenance(rec.JobID, chunk, int64(len(chunk)), p)

	if len(notified) != 1 {
		t.Fatalf("self-echo output_match must fire once (delivered + classified); got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for self-echo output_match", cfg.accounting.Deliveries())
	}
}

func TestOutputMatchAllowsDifferentWatchProvenance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "(?i)ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, "watch_other", "wg_other", "wd_other", jm.sessionID, rec.JobID)

	chunk := []byte("server READY\n")
	jm.feedJobOutputWithProvenance(rec.JobID, chunk, int64(len(chunk)), p)

	if len(notified) != 1 {
		t.Fatalf("different-watch output_match must fire once; got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for different-watch output_match", cfg.accounting.Deliveries())
	}
}

// TestOutputMatchDeliversSameWatchProvenanceAcrossSplitLineClassified proves the
// breaker policy holds when the watch's key reaches the match via the FIRST chunk
// of a token split across two feeds: the match is the watch's echo — delivered
// and classified self-influenced, firing once.
func TestOutputMatchDeliversSameWatchProvenanceAcrossSplitLineClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatalf("configure: %v", err)
	}
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.sessionID, rec.JobID)

	jm.feedJobOutputWithProvenance(rec.JobID, []byte("re"), 2, p)
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("ady\n"), 6, nil)

	if len(notified) != 1 {
		t.Fatalf("split self-echo output_match must fire once (delivered + classified); got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for self-echo split output_match", cfg.accounting.Deliveries())
	}
}

// TestOutputMatchDeliversSameWatchProvenanceOnTerminalFlushClassified proves the
// breaker policy on the terminal-flush fire site: a self-echo match completed only
// by the final flush at finalize is delivered and classified self-influenced,
// persisting one pending send.
func TestOutputMatchDeliversSameWatchProvenanceOnTerminalFlushClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.sessionID, rec.JobID)

	jm.feedJobOutputWithProvenance(rec.JobID, []byte("re"), 2, p)
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("ady"), 5, nil)
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("terminal-flush self-echo output_match must persist one pending send (delivered + classified); got %+v", pending)
	}
}

// TestProgressTickDeliversSameWatchProvenanceClassified proves the breaker policy
// on the progress-tick fire site: a tick whose target job provenance carries the
// watch's own key is delivered and classified self-influenced, firing once.
func TestProgressTickDeliversSameWatchProvenanceClassified(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	p := provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.sessionID, rec.JobID)
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = p
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("progress tick returned false for live watch")
	}
	if len(notified) != 1 {
		t.Fatalf("self-echo progress tick must fire once (delivered + classified); got %d notifications: %+v", len(notified), notified)
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1 for self-echo progress tick", cfg.accounting.Deliveries())
	}
}

func TestWatchWatchedAliasSendRejectsConcreteTarget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	target, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell target: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Target:      target.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Watched},
	}); err == nil || !strings.Contains(err.Error(), "watched is not a v1 delivery target") {
		t.Fatalf("error = %v, want watched alias rejection", err)
	}

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("rejected watched alias recorded pending: %+v", pending)
	}
}

func TestWatchWatchedAliasSendRejectsWildcardJobNotification(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	if _, err := jm.configureWatch(watch.Request{
		Target: "*",
		Events: []string{"job.notification"},
		Send:   &watch.Send{To: watch.Watched},
	}); err == nil || !strings.Contains(err.Error(), "watched is not a v1 delivery target") {
		t.Fatalf("error = %v, want watched alias rejection", err)
	}

	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("rejected watched alias recorded pending: %+v", pending)
	}
	if len(notified) != 0 {
		t.Fatalf("rejected watched alias emitted diagnostics: %+v", notified)
	}
}

// TestJobWatchDeliversSameWatchProvenanceClassifiedSelfInfluenced proves the
// breaker policy on the session-event fire site: a communicate event carrying the
// watch's own (watch_id, generation) key is delivered (not suppressed) and
// classified self-influenced, recording one pending send. cfg.accounting.Deliveries() stays 0
// because send deliveries are not pre-counted at fire time (they settle on their
// own path). The runaway fuse, proven elsewhere, bounds a runaway.
func TestJobWatchDeliversSameWatchProvenanceClassifiedSelfInfluenced(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_1"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	ev := events.New(events.CommunicateData{Message: "PYTHON_QUOTE quote=Ni!", EndTurn: false})
	ev.SessionID = jm.sessionID
	ev.Provenance = provenance.WithWatch(nil, cfg.watchID, cfg.generation, "wd_1", jm.sessionID, "caller")

	jm.onSessionEvent(ev)

	if cfg.nextUpdateSeq != 1 {
		t.Fatalf("nextUpdateSeq = %d, want 1 for self-echo event (delivered + classified, fires once)", cfg.nextUpdateSeq)
	}
	if len(cfg.pending) != 1 {
		t.Fatalf("pending sends = %d, want 1 for self-echo event", len(cfg.pending))
	}
}

// TestJobWatchDifferentGenerationFiresUnclassified: an old generation's key does
// not classify the new generation's fire as self-influenced (gradient scope), so
// the watch fires normally.
func TestJobWatchDoesNotSuppressDifferentGeneration(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_1"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	oldGeneration := cfg.generation
	cfg.generation = "wg_recreated"

	ev := events.New(events.CommunicateData{Message: "actually alpha marker", EndTurn: false})
	ev.SessionID = jm.sessionID
	ev.Provenance = provenance.WithWatch(nil, cfg.watchID, oldGeneration, "wd_old", jm.sessionID, "caller")

	jm.onSessionEvent(ev)

	if cfg.accounting.Deliveries() == 0 && len(cfg.pending) == 0 {
		t.Fatal("old generation provenance must not suppress new generation")
	}
}

func TestWatchSendFrameRendersTriggerProvenanceNotDeliveryProvenance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_1"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	ev := events.New(events.CommunicateData{Message: "actually alpha marker", EndTurn: false})
	ev.SessionID = jm.sessionID
	jm.onSessionEvent(ev)

	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("pending sends = %+v, want one", pending)
	}
	var state *jobstore.WatchSendState
	for _, pendingState := range pending {
		state = pendingState
	}
	if !strings.Contains(state.Frame, "provenance: external") {
		t.Fatalf("frame provenance =\n%s\nwant external trigger provenance", state.Frame)
	}
	if !provenance.ContainsWatch(state.Provenance, cfg.watchID, cfg.generation) {
		t.Fatalf("delivery provenance = %+v, want persisted watch key %s/%s", state.Provenance, cfg.watchID, cfg.generation)
	}
}

// shellExecCall builds an exec_command (OpenAI-mapped "shell") tool call.
func shellExecCall(id string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{
		"command":     "echo ok",
		"description": "filler",
	})
	return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
}

// newCallerSendWatchSession builds a session whose scripted provider runs one
// tool round and then communicates "done", and installs a
// caller-send watch on the given event kind BEFORE the turn is driven.
func newCallerSendWatchSession(t *testing.T, watchEvent string) *Session {
	t.Helper()
	// StateDir mirrors the persisted-session incident shape: in the pre-mailbox
	// design a caller watch-send on a transcript-backed session re-locked
	// responseSideEffectsMu under the emit and wedged the loop. Observation is now
	// persist-only (it enqueues a wake token, never delivers), so this drives the
	// same firing path and proves the wedge is gone.
	sess := newSession(t,
		withSteps(
			func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(shellExecCall("s1")) },
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") },
		),
		withConfig(SessionConfig{StateDir: t.TempDir()}),
	)

	// Install the caller-send watch directly (below the configureWatch arg-shape
	// layer) so this test exercises the live firing+delivery path: we need a
	// caller-send watch on jm.watches (target=caller, send.to=caller on a
	// self-generated kind) so driveWithWatchdog drives onSessionEvent ->
	// recordWatchSendsAndKick -> token -> drain. This direct install mirrors exactly
	// what configureWatch builds and installs for this shape.
	installWatchBelowValidation(t, sess.jobManager, watch.Request{
		Target: "caller",
		Events: []string{watchEvent},
		Send:   &watch.Send{To: "caller"},
	})
	return sess
}

// assertToolRoundPersisted fails unless the session history carries both the
// assistant turn that issued the tool call and the TOOL_RESULTS turn that
// recorded its result. The deadlock incident lost the TOOL_RESULTS, so the
// tool-result turn is the load-bearing assertion.
func assertToolRoundPersisted(t *testing.T, sess *Session) {
	t.Helper()
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()

	var sawAssistantToolCall, sawToolResults bool
	for _, turn := range history {
		switch turn.Kind {
		case schema.TurnAssistant:
			for _, part := range turn.Message.Content {
				if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.Name == "exec_command" {
					sawAssistantToolCall = true
				}
			}
		case schema.TurnToolResults:
			sawToolResults = true
		}
	}
	if !sawAssistantToolCall {
		t.Fatalf("history missing assistant exec_command tool call; kinds=%s", turnKinds(history))
	}
	if !sawToolResults {
		t.Fatalf("history missing TOOL_RESULTS turn (incident lost tool results); kinds=%s", turnKinds(history))
	}
}

// driveWithWatchdog runs ProcessInput in a goroutine and fails with a full
// stack dump if the turn does not complete within 30s. A watch-send deadlock
// (the pre-mailbox bug, where observation re-locked responseSideEffectsMu under
// the emit) would wedge the loop goroutine, which the stack dump makes visible.
func driveWithWatchdog(t *testing.T, sess *Session) {
	t.Helper()
	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sess.ProcessInput(ctx, "run the tool", nil)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		t.Fatalf("session wedged (watch-send deadlock):\n%s", buf[:runtime.Stack(buf, true)])
	}
}

func TestCallerSendWatchDoesNotDeadlockOnCommunicateEvents(t *testing.T) {
	t.Parallel()
	sess := newCallerSendWatchSession(t, "communicate")
	driveWithWatchdog(t, sess)
	assertToolRoundPersisted(t, sess)
}

func TestCallerSendWatchDoesNotDeadlockOnToolEvents(t *testing.T) {
	t.Parallel()
	sess := newCallerSendWatchSession(t, "assistant.tool")
	driveWithWatchdog(t, sess)
	assertToolRoundPersisted(t, sess)
}

// stableWatchDeliveryReceiptIDs lists the delivery ids the controller still
// holds a delivery receipt for. A receipt fences a delegate stop until it
// completes, so one that outlives its frame stalls closing the tree.
func stableWatchDeliveryReceiptIDs(c *delegateTreeController) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, receipt := range c.watchDeliveries {
		ids = append(ids, receipt.deliveryID)
	}
	slices.Sort(ids)
	return ids
}

// requireOnlyStableWatchReceipts fails unless the controller holds delivery
// receipts for exactly ids.
func requireOnlyStableWatchReceipts(t *testing.T, fixture *stableWatchRuntimeFixture, ids ...string) {
	t.Helper()
	want := slices.Sorted(slices.Values(ids))
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Equal(got, want) {
		t.Fatalf("delivery receipts = %v, want only %v", got, want)
	}
}

// stableWatchSettlementRetrying reports whether deliveryID is queued for the
// settlement retry.
func stableWatchSettlementRetrying(jm *jobManager, deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.HasRetry(deliveryID)
}

// requireSettlementRetryAcknowledges runs the settlement retry and requires it
// to acknowledge accepted, leaving only pending's receipt.
func requireSettlementRetryAcknowledges(t *testing.T, fixture *stableWatchRuntimeFixture, accepted, pending jobstore.WatchSendState) {
	t.Helper()
	if _, err := fixture.sourceJM.retryStableWatchSettlements(); err != nil {
		t.Fatalf("settlement retry: %v", err)
	}
	if !fixture.sourceJM.watchSendDelivered(accepted.DeliveryID) {
		t.Fatal("the retry did not acknowledge the accepted frame")
	}
	requireOnlyStableWatchReceipts(t, fixture, pending.DeliveryID)
}

// When a second frame coalesces over a stable-receiver frame that is still
// pending, the superseded frame's delivery receipt must be released with it:
// only the frame that will be delivered keeps one. Otherwise the orphaned
// receipt fences the receiver's stop forever, and closing the root waits out
// the close budget.
func TestCoalescedStableWatchFrameReleasesSupersededReceipt(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if second.DeliveryID == first.DeliveryID {
		t.Fatalf("coalesced frame kept delivery id %s", first.DeliveryID)
	}
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// A deliverer already handing off the first frame when the second coalesces
// over it keeps the first receipt through the supersede, then stands down
// without an error and releases it: the newer frame carries the content on.
func TestInFlightSupersededStableWatchFrameStandsDown(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	if !fixture.sourceJM.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); len(got) != 2 {
		t.Fatalf("the in-flight first frame lost its receipt at the supersede: %v", got)
	}
	delivered, err := fixture.sourceJM.deliverStableWatchSend(fixture.onlyWatchConfig(t), first, false)
	fixture.sourceJM.releaseWatchSendDeliveryClaim(first.DeliveryID)
	if delivered || err != nil {
		t.Fatalf("superseded deliverer: delivered=%t err=%v, want a quiet stand-down", delivered, err)
	}
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// A deliverer that claimed the first frame and then exits early, because the
// frame stopped being the current pending one, releases the receipt with its
// claim: the coalescing commit left the receipt to it.
func TestSupersededStableWatchReceiptReleasesWithEarlyExitClaim(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	if !fixture.sourceJM.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if fixture.sourceJM.isCurrentPendingWatchSend(fixture.onlyWatchConfig(t), first) {
		t.Fatal("first frame still current after the coalesce")
	}
	fixture.sourceJM.releaseWatchSendDeliveryClaim(first.DeliveryID)
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// When the replacement is delivered before the superseded deliverer reaches
// its durable check, there is no pending frame left for the key at all. The
// superseded deliverer still stands down without a staleness error, and its
// receipt goes with its claim, leaving none behind.
func TestSupersededStableWatchDelivererAfterReplacementDelivered(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	if !fixture.sourceJM.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if delivered, err := fixture.sourceJM.deliverPendingWatchSend(cfg, second, false); !delivered || err != nil {
		t.Fatalf("deliver replacement: delivered=%t err=%v", delivered, err)
	}
	delivered, err := fixture.sourceJM.deliverStableWatchSend(cfg, first, false)
	fixture.sourceJM.releaseWatchSendDeliveryClaim(first.DeliveryID)
	if delivered || err != nil {
		t.Fatalf("superseded deliverer: delivered=%t err=%v, want a quiet stand-down", delivered, err)
	}
	requireOnlyStableWatchReceipts(t, fixture)
}

// The replacement frame is durable before its runtime commit marks the
// claimed first frame superseded. A deliverer of the first frame that reaches
// its durable check in that window finds a newer pending frame for its key,
// stands down without a staleness error, and its receipt still goes once the
// coalesce and its claim have both finished.
func TestSupersededStableWatchDelivererBeforeRuntimeCommit(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	if !jm.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	var standDown error
	ranInWindow := false
	originalAppend := jm.appendEvent
	jm.appendEvent = func(event jobstore.Event) error {
		if err := originalAppend(event); err != nil {
			return err
		}
		if !ranInWindow && event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.DeliveryID != first.DeliveryID {
			ranInWindow = true
			var delivered bool
			delivered, standDown = jm.deliverStableWatchSend(cfg, first, false)
			if delivered {
				standDown = errors.New("superseded frame was delivered")
			}
		}
		return nil
	}
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	jm.appendEvent = originalAppend
	jm.releaseWatchSendDeliveryClaim(first.DeliveryID)
	if !ranInWindow {
		t.Fatal("the replacement's pending append never ran")
	}
	if standDown != nil {
		t.Fatalf("deliverer in the commit window: %v, want a quiet stand-down", standDown)
	}
	second := fixture.requireOnePending(t).state
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// watchSendFireRecorded reports whether the fire of deliveryID survives in p's
// fire record or its diagnostic chain.
func watchSendFireRecorded(p *provenance.Causal, deliveryID string) bool {
	if p == nil {
		return false
	}
	for _, fire := range p.FireKeys {
		if fire.DeliveryID == deliveryID {
			return true
		}
	}
	for _, entry := range p.Chain {
		if entry.Kind == "watch" && entry.DeliveryID == deliveryID {
			return true
		}
	}
	return false
}

// A coalescing plan prunes the superseded frame's fire from the survivor's
// ancestry because that frame can never count toward the fuse. The prune is a
// decision about a frame that stays the current pending frame in the runtime
// map until the replacement is durable and commits — an fsync and a refold
// later. A drain in that window must not deliver the frame the fuse can no
// longer see: if it does, the frame settles delivered while its fire is gone
// and the runaway fuse counts one fewer delivered ancestor than reality.
//
// The plan therefore takes the frame's delivery claim while it prunes, and the
// persist releases it once the replacement is published. This test drains the
// superseded frame inside the window, before its replacement's pending event is
// durable, and requires the reservation to refuse the claim.
func TestSupersededFramePrunedFireIsNotDeliverableBeforeItsReplacementCommits(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM

	// A delivered ancestor, so the survivor's ancestry holds a fire the fuse
	// must still count after the prune.
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "ancestor"})
	ancestor := fixture.requireOnePending(t).state
	if delivered, err := jm.deliverPendingWatchSend(cfg, ancestor, false); !delivered || err != nil {
		t.Fatalf("deliver the ancestor frame: delivered=%t err=%v", delivered, err)
	}

	// The frame whose fire the coalescing plan will prune.
	jm.onSessionEvent(events.SessionEvent{
		Kind:       events.EventCommunicate,
		SessionID:  jm.sessionID,
		Data:       events.CommunicateData{Message: "superseded"},
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	superseded := fixture.requireOnePending(t).state

	var inWindow []pendingWatchSendDelivery
	var drained bool
	var delivered bool
	var drainErr error
	originalAppend := jm.appendEvent
	jm.appendEvent = func(event jobstore.Event) error {
		// Before the replacement's pending event is durable, the durable fold
		// still names the superseded frame as the pending head, so a drain here
		// would hand the receiver a frame whose fire is already pruned.
		if !drained && event.Kind == jobstore.EventWatchSendPending &&
			event.WatchSend != nil && event.WatchSend.DeliveryID != superseded.DeliveryID && event.WatchSend.UpdateSeq > superseded.UpdateSeq {
			drained = true
			inWindow = jm.pendingWatchSendDeliveries()
			delivered, drainErr = jm.deliverPendingWatchSend(cfg, superseded, false)
		}
		return originalAppend(event)
	}
	jm.onSessionEvent(events.SessionEvent{
		Kind:      events.EventCommunicate,
		SessionID: jm.sessionID,
		Data:      events.CommunicateData{Message: "survivor"},
		// A loop's next trigger descends from the frame the receiver actually
		// took, so the survivor's own lineage carries the delivered ancestor
		// and never the superseded frame the model never saw.
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	jm.appendEvent = originalAppend
	if !drained {
		t.Fatal("the drain never ran inside the replacement's persistence window")
	}
	if len(inWindow) != 1 || inWindow[0].state.DeliveryID != superseded.DeliveryID {
		t.Fatalf("the window's pending frame = %+v, want the superseded frame alone", inWindow)
	}
	if drainErr != nil {
		t.Fatalf("drain the superseded frame in the window: %v", drainErr)
	}
	if delivered {
		t.Fatalf("the drain delivered frame %s after the plan pruned its fire from the survivor's ancestry", superseded.DeliveryID)
	}

	survivor := fixture.requireOnePending(t).state
	if watchSendFireRecorded(survivor.Provenance, superseded.DeliveryID) {
		t.Fatalf("the survivor's fire record still holds the pruned frame %s", superseded.DeliveryID)
	}
	// The invariant the prune exists to keep: every frame in the survivor's
	// ancestry that settled delivered is named in the fire record the fuse
	// counts. A frame delivered inside the window breaks it.
	jm.mu.Lock()
	for _, state := range []jobstore.WatchSendState{ancestor, superseded} {
		if jm.watchSendDeliveredLocked(state.DeliveryID) && !watchSendFireRecorded(survivor.Provenance, state.DeliveryID) {
			jm.mu.Unlock()
			t.Fatalf("frame %s settled delivered but the survivor's fire record cannot count it", state.DeliveryID)
		}
	}
	depth := jm.fuseDepthLocked(cfg, survivor.Provenance)
	jm.mu.Unlock()
	if depth != 1 {
		t.Fatalf("fuse depth over the survivor's ancestry = %d, want 1 (the delivered ancestor alone)", depth)
	}
	requireOnlyStableWatchReceipts(t, fixture, survivor.DeliveryID)
}

// The prune decides the superseded frame can no longer count, but the
// replacement that decision serves may never become durable. When the
// persistence fails, the superseded frame is still the published pending
// frame and is still deliverable, so it must keep its own fire: pruning in
// place would leave a frame the drain can hand over that the fuse cannot
// count.
func TestFailedReplacementLeavesThePublishedFrameWithItsOwnFire(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM

	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "ancestor"})
	ancestor := fixture.requireOnePending(t).state
	jm.onSessionEvent(events.SessionEvent{
		Kind:       events.EventCommunicate,
		SessionID:  jm.sessionID,
		Data:       events.CommunicateData{Message: "superseded"},
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	superseded := fixture.requireOnePending(t).state
	if !watchSendFireRecorded(superseded.Provenance, superseded.DeliveryID) {
		t.Fatalf("the published frame %s does not name its own fire before the plan runs", superseded.DeliveryID)
	}

	appendFailure := errors.New("replacement append failed")
	originalAppend := jm.appendEvent
	failed := false
	jm.appendEvent = func(event jobstore.Event) error {
		if !failed && event.Kind == jobstore.EventWatchSendPending &&
			event.WatchSend != nil && event.WatchSend.DeliveryID != superseded.DeliveryID {
			failed = true
			return appendFailure
		}
		return originalAppend(event)
	}
	jm.onSessionEvent(events.SessionEvent{
		Kind:       events.EventCommunicate,
		SessionID:  jm.sessionID,
		Data:       events.CommunicateData{Message: "survivor"},
		Provenance: provenance.Clone(ancestor.Provenance),
	})
	jm.appendEvent = originalAppend
	if !failed {
		t.Fatal("the replacement append never failed, so the plan's failure path never ran")
	}

	published := fixture.requireOnePending(t).state
	if published.DeliveryID != superseded.DeliveryID {
		t.Fatalf("the pending frame after a failed replacement = %s, want the superseded frame %s", published.DeliveryID, superseded.DeliveryID)
	}
	if !watchSendFireRecorded(published.Provenance, published.DeliveryID) {
		t.Fatalf("the published frame %s lost its own fire though its replacement never became durable", published.DeliveryID)
	}

	// The reservation must be gone too: the frame is deliverable again, and a
	// claim still held would keep it from ever being taken.
	jm.mu.Lock()
	reserved := jm.watchSends.Claimed(superseded.DeliveryID)
	jm.mu.Unlock()
	if reserved {
		t.Fatalf("the plan's reservation on %s outlived the failed persist", superseded.DeliveryID)
	}
	if delivered, err := jm.deliverPendingWatchSend(cfg, published, false); !delivered || err != nil {
		t.Fatalf("deliver the frame whose replacement failed: delivered=%t err=%v", delivered, err)
	}
}

// The receiver takes the first frame, a replacement coalesces over it before
// its acknowledgement, and the acknowledgement fails. The accepted frame is
// no longer pending, so nothing would redeliver it: its receipt stays held
// for a settlement retry, which acknowledges it on the next pass.
func TestSupersededAcceptedFrameRetriesItsAcknowledgement(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	if !jm.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	ackFailure := errors.New("acknowledgement failed")
	failed := false
	originalAppend := jm.appendEvent
	jm.appendEvent = func(event jobstore.Event) error {
		if !failed && exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, first) {
			failed = true
			onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
			return ackFailure
		}
		return originalAppend(event)
	}
	_, err := jm.deliverStableWatchSend(cfg, first, false)
	jm.appendEvent = originalAppend
	jm.releaseWatchSendDeliveryClaim(first.DeliveryID)
	if !errors.Is(err, ackFailure) {
		t.Fatalf("deliver first frame: err = %v, want the acknowledgement failure", err)
	}
	second := fixture.requireOnePending(t).state
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("the accepted, unacknowledged frame lost its receipt: %v", got)
	}
	requireSettlementRetryAcknowledges(t, fixture, first, second)
}

// A caller frame whose content is already in the receiver's transcript is
// certainly delivered: only its delivered record is outstanding, and the
// settle's last retry records it (completeWatchSendSettle) whether or not the
// journal ever accepted an earlier attempt. Coalescing over that frame may
// therefore not prune its fire from the survivor's ancestry. If it does, the
// fuse counts one fewer delivered ancestor than reality: the frame records
// delivered after its fire is gone.
func TestSupersededTranscribedCallerFrameKeepsItsFire(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, 1000)
	fireCommunicate(jm, "transcribed-first")
	drainAndAccept(t, s)
	first := jm.pendingWatchSendDeliveries()
	if len(first) != 1 {
		t.Fatalf("pending frames after the failing settle = %d, want the transcribed frame alone", len(first))
	}
	transcribed := first[0].state
	if attempts.Load() == 0 {
		t.Fatal("test premise broken: the settle never failed, so the frame is not transcribed-but-unsettled")
	}
	if !jm.watchSendTranscribed(transcribed.DeliveryID) {
		t.Fatal("the frame that reached the transcript is not marked transcribed")
	}
	if jm.watchSendDelivered(transcribed.DeliveryID) {
		t.Fatal("test premise broken: a transcribed frame with a failing settle is already delivered")
	}

	fireCommunicate(jm, "transcribed-second")
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 {
		t.Fatalf("pending frames after the coalesce = %d, want 1", len(pending))
	}
	survivor := pending[0].state
	if survivor.DeliveryID == transcribed.DeliveryID {
		t.Fatal("test premise broken: the second fire did not coalesce over the transcribed frame")
	}
	if !watchSendFireRecorded(survivor.Provenance, transcribed.DeliveryID) {
		t.Fatalf("the coalesce pruned frame %s's fire, but its content is already in the receiver's transcript", transcribed.DeliveryID)
	}

	// The sting of that prune: the settle's last retry marks the frame
	// delivered. The survivor's fire record must be able to count it.
	cfg := onlyWatchConfigForTest(t, jm)
	jm.completeWatchSendSettle(cfg, transcribed)
	if !jm.watchSendDelivered(transcribed.DeliveryID) {
		t.Fatal("the transcribed frame did not settle delivered on its last retry")
	}
	jm.mu.Lock()
	depth := jm.fuseDepthLocked(cfg, survivor.Provenance)
	jm.mu.Unlock()
	if depth != 1 {
		t.Fatalf("fuse depth over the survivor's ancestry = %d, want 1 for the delivered transcribed frame", depth)
	}
}

// The first frame's deliverer passed its durable check before the
// replacement's pending append, handed the frame to the receiver, failed the
// acknowledgement and released its claim, all before the replacement's
// runtime commit. That commit then replaces a frame nobody claims but the
// receiver took: it hands the frame to the settlement retry rather than
// dropping its receipt. The deliverer's state at that point is a noted failed
// acknowledgement and no claim.
func TestAcceptedFrameReplacedAfterItsClaimRetriesItsAcknowledgement(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	if !jm.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	jm.noteUnsettledWatchSend(cfg, first, false)
	jm.releaseWatchSendDeliveryClaim(first.DeliveryID)
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("releasing a still-current claim dropped its receipt: %v", got)
	}
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("the accepted, unacknowledged frame lost its receipt: %v", got)
	}
	requireSettlementRetryAcknowledges(t, fixture, first, second)
}

// A frame whose receipt was already released (its watch was cleared between
// the hand-off and the failed acknowledgement) is retired: noting the failed
// acknowledgement keeps nothing, so no note outlives it.
func TestFailedAcknowledgementOfRetiredFrameKeepsNoNote(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	jm.releaseStableWatchReceipt(first.DeliveryID)
	jm.noteUnsettledWatchSend(cfg, first, false)
	jm.mu.Lock()
	noted := jm.watchSends.Unsettled(first.DeliveryID)
	jm.mu.Unlock()
	if noted {
		t.Fatal("a retired frame's failed acknowledgement was kept")
	}
}

// A drain that delivers the replacement frame as soon as the coalesce
// publishes it must find the frame's delivery receipt already promoted and
// reuse it. Otherwise the drain acquires a receipt of its own and the
// coalesce's later promotion makes a second one, which nothing releases. So
// the frame is never visible to drains without a remembered receipt.
func TestCoalescedFramePublishedOnlyAfterItsReceiptIsPromoted(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	visibleWithoutReceipt := false
	jm.watchReceiptBoundary = func() {
		for _, p := range jm.pendingWatchSendDeliveries() {
			if p.state.DeliveryID != first.DeliveryID && jm.stableWatchReceipt(p.state.DeliveryID) == nil {
				visibleWithoutReceipt = true
			}
		}
	}
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	jm.watchReceiptBoundary = nil
	if visibleWithoutReceipt {
		t.Fatal("the replacement was visible to drains before its receipt was promoted")
	}
	second := fixture.requireOnePending(t).state
	if jm.stableWatchReceipt(second.DeliveryID) == nil {
		t.Fatal("the published replacement has no remembered receipt for a drain to reuse")
	}
	if _, err := jm.deliverPendingWatchSend(cfg, second, false); err != nil {
		t.Fatalf("deliver replacement: %v", err)
	}
	requireOnlyStableWatchReceipts(t, fixture)
}

// The receiver took the first frame but its acknowledgement failed. On the
// redelivery a replacement coalesces over it while the receiver's repeated
// append runs, and that append fails. The frame was still accepted the first
// time, so it keeps its receipt and goes to the settlement retry when its
// claim is released.
func TestAcceptedFrameKeepsItsRetryThroughAFailedSupersededRedelivery(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	rootFS := attachEnvironmentFailureFS(t, fixture.root)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	jm.noteUnsettledWatchSend(cfg, first, false)
	if !jm.claimWatchSendDelivery(first.DeliveryID) {
		t.Fatal("claim first frame")
	}
	appendFailure := errors.New("receiver append failed")
	rootFS.mu.Lock()
	rootFS.writeFailure = appendFailure
	rootFS.onWriteFailure = func() {
		onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	}
	rootFS.mu.Unlock()
	_, err := jm.deliverStableWatchSend(cfg, first, false)
	jm.releaseWatchSendDeliveryClaim(first.DeliveryID)
	if !errors.Is(err, appendFailure) {
		t.Fatalf("redelivery: err = %v, want the receiver append failure", err)
	}
	second := fixture.requireOnePending(t).state
	got := stableWatchDeliveryReceiptIDs(fixture.controller)
	if !slices.Contains(got, first.DeliveryID) || !slices.Contains(got, second.DeliveryID) {
		t.Fatalf("delivery receipts = %v, want the accepted frame's kept beside %s", got, second.DeliveryID)
	}
	if !stableWatchSettlementRetrying(jm, first.DeliveryID) {
		t.Fatal("the accepted frame was not handed to the settlement retry")
	}
}

// A frame the receiver durably took whose settlement then failed stays pending,
// and the next drain redelivers it. The receiver may have resolved the attention
// and dropped its cause by then, so the redelivery must not register the cause
// again: a later turn would adopt the finished exchange and count a fresh watch
// event as deeper than it is, dropping it as runaway.
func TestRedeliveryDoesNotResurrectAResolvedCause(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	attentionID := watch.StableAttentionID(first)
	// The receiver takes the frame, then the settlement write fails, which is
	// what leaves the frame pending with an outstanding acknowledgement.
	settleFailure := errors.New("settlement write failed")
	originalAppend := jm.appendEvent
	jm.appendEvent = func(event jobstore.Event) error {
		if exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, first) {
			return settleFailure
		}
		return originalAppend(event)
	}
	if _, err := jm.deliverPendingWatchSend(cfg, first, false); !errors.Is(err, settleFailure) {
		t.Fatalf("deliver first frame: err = %v, want the settlement failure", err)
	}
	jm.appendEvent = originalAppend
	if !jm.hasUnsettledWatchSend(first.DeliveryID) {
		t.Fatal("the taken frame was not noted as unsettled, so this test is not exercising a redelivery")
	}
	if fixture.controller.attentionCauses.Union([]string{attentionID}) == nil {
		t.Fatal("the receiver did not record the first delivery's cause")
	}
	// The receiver resolves the attention, which drops its cause.
	fixture.controller.attentionCauses.Forget(attentionID)
	if got := fixture.controller.attentionCauses.Union([]string{attentionID}); got != nil {
		t.Fatalf("the resolved attention still holds a cause: %+v", got)
	}
	// The next drain redelivers the same pending frame.
	if _, err := jm.deliverPendingWatchSend(cfg, first, false); err != nil {
		t.Fatalf("redeliver the taken frame: %v", err)
	}
	if got := fixture.controller.attentionCauses.Union([]string{attentionID}); got != nil {
		t.Fatalf("the redelivery resurrected the resolved cause: %+v", got)
	}
}

// The receiver takes the first frame but arming its attention fails, and a
// replacement then coalesces over it. Nothing will redeliver the first frame,
// so it keeps its receipt and goes to the settlement retry, which arms and
// acknowledges it.
func TestAcceptedFrameWithFailedArmRetriesAfterACoalesce(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	armFailure := errors.New("arm failed")
	jm.stableWatchArmFailure = func(string) error { return armFailure }
	if _, err := jm.deliverPendingWatchSend(cfg, first, false); !errors.Is(err, armFailure) {
		t.Fatalf("deliver first frame: err = %v, want the arm failure", err)
	}
	jm.stableWatchArmFailure = nil
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("the accepted, unarmed frame lost its receipt: %v", got)
	}
	requireSettlementRetryAcknowledges(t, fixture, first, second)
}

// The settlement retry for an accepted frame whose arm failed arms it before
// acknowledging it. While the arm keeps failing, the retry and the receipt
// stay; once it succeeds the frame is armed, acknowledged and released.
func TestSettlementRetryArmsBeforeItAcknowledges(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	cfg := fixture.onlyWatchConfig(t)
	jm := fixture.sourceJM
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "first"})
	first := fixture.requireOnePending(t).state
	armFailure := errors.New("arm failed")
	jm.stableWatchArmFailure = func(string) error { return armFailure }
	if _, err := jm.deliverPendingWatchSend(cfg, first, false); !errors.Is(err, armFailure) {
		t.Fatalf("deliver first frame: err = %v, want the arm failure", err)
	}
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "second"})
	second := fixture.requireOnePending(t).state
	if _, err := jm.retryStableWatchSettlements(); !errors.Is(err, armFailure) {
		t.Fatalf("retry while the arm still fails: err = %v, want the arm failure", err)
	}
	retrying := stableWatchSettlementRetrying(jm, first.DeliveryID)
	if !retrying || jm.watchSendDelivered(first.DeliveryID) {
		t.Fatalf("after a failed retry arm: retrying=%t acknowledged=%t, want the retry kept and no acknowledgement", retrying, jm.watchSendDelivered(first.DeliveryID))
	}
	if got := stableWatchDeliveryReceiptIDs(fixture.controller); !slices.Contains(got, first.DeliveryID) {
		t.Fatalf("a failed retry arm released the receipt: %v", got)
	}
	jm.stableWatchArmFailure = nil
	if _, err := jm.retryStableWatchSettlements(); err != nil {
		t.Fatalf("retry once the arm succeeds: %v", err)
	}
	if !jm.watchSendDelivered(first.DeliveryID) {
		t.Fatal("the retry did not acknowledge the frame")
	}
	requireOnlyStableWatchReceipts(t, fixture, second.DeliveryID)
}

// Feeding an empty chunk to a watched job changes nothing and fires nothing.
func TestFeedJobOutputIgnoresAnEmptyChunk(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatal(err)
	}

	jm.feedJobOutputWithProvenance(rec.JobID, nil, 0, nil)
	if len(notified) != 0 {
		t.Fatalf("notifications = %d, want none for an empty chunk", len(notified))
	}
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("ready\n"), 6, nil)
	if len(notified) != 1 {
		t.Fatalf("notifications = %d, want the watch to still fire on real output", len(notified))
	}
}

// A watch notification is not routed while the manager is closing, so a close
// does not race a half-delivered notice.
func TestRouteWatchNotificationsDeliversNothingWhileClosing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	notice := []delivery.JobNotification{{JobID: "job_closing", Reason: "output_match: ready"}}
	if got := jm.routeWatchNotifications(notice); len(got) != 1 {
		t.Fatalf("control: routed = %d notices, want the caller's own notice returned", len(got))
	}

	jm.mu.Lock()
	jm.closing = true
	jm.mu.Unlock()
	if got := jm.routeWatchNotifications(notice); got != nil {
		t.Fatalf("routed while closing = %+v, want nothing", got)
	}
}

// The delivery claim treats an empty id as claimable by anyone and releasing
// it is harmless; real ids are exclusive.
func TestWatchSendDeliveryClaimTreatsAnEmptyIDAsUnowned(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for range 2 {
		if !jm.claimWatchSendDelivery("") {
			t.Fatal("an empty delivery id must always be claimable")
		}
	}
	jm.releaseWatchSendDeliveryClaim("")
	if !jm.claimWatchSendDelivery("wd_one") || jm.claimWatchSendDelivery("wd_one") {
		t.Fatal("a real delivery id must be claimable exactly once")
	}
	jm.releaseWatchSendDeliveryClaim("wd_one")
	if !jm.claimWatchSendDelivery("wd_one") {
		t.Fatal("a released delivery id must be claimable again")
	}
}

// A watch whose final frames are still flushing keeps the session from being
// treated as quiet.
func TestHasPendingWatchSendsCountsAWatchWhoseFinalFramesAreFlushing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if jm.hasPendingWatchSends() {
		t.Fatal("control: a fresh manager has no pending sends")
	}
	w2watch_seedDetachedPending(t, jm, "w_flushing", "job_target", watch.Caller)
	if !jm.hasPendingWatchSends() {
		t.Fatal("a flushing watch's pending frame was not counted")
	}
}

// Installing a watch where an earlier watch left flushing frames drops those
// frames durably and then installs, when nobody else took the key meanwhile.
func TestConfigureWatchDropsResidueOfAnEarlierWatchAndInstalls(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	w2watch_seedDetachedPending(t, jm, "w_old", watch.Caller, watch.Caller)

	res, err := jm.configureWatch(watch.Request{Target: watch.Caller, Events: []string{"job.notification"}})
	if err != nil || !res.Watching {
		t.Fatalf("configureWatch = (%+v, %v), want the watch installed", res, err)
	}
	if jm.watchCount() != 1 {
		t.Fatalf("live watches = %d, want 1", jm.watchCount())
	}
	if len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)) == 0 {
		t.Fatal("the earlier watch's flushing frame was not dropped durably")
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("the earlier watch's frames are still pending")
	}
}

// A watch frame recorded but not yet delivered when the watched job ends is
// still owed to its receiver: the watch goes away and the frame stays pending.
func TestJobFinishKeepsAFiredWatchesUndeliveredFramePending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}}); err != nil {
		t.Fatal(err)
	}
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("ready\n"), 6, nil)
	before := jm.pendingWatchSendDeliveries()
	if len(before) != 1 {
		t.Fatalf("precondition: pending frames = %d, want the fired frame", len(before))
	}

	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatal(err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("live watches = %d, want the ended job's watch removed", jm.watchCount())
	}
	after := jm.pendingWatchSendDeliveries()
	if len(after) != 1 || after[0].state.DeliveryID != before[0].state.DeliveryID {
		t.Fatalf("pending frames after the job ended = %+v, want the same undelivered frame", after)
	}
}

// installCallerCommunicateWatch arms a caller-send communicate watch on a fresh
// session. Frames carry the Communicate message, so a test tells fires apart by
// the sentinel it sends.
func installCallerCommunicateWatch(t *testing.T) (*Session, *jobManager, string) {
	t.Helper()
	s := newTestSession(t)
	jm := s.jobManager
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	key := watchKey{VisibleSessionID: jm.sessionID, Target: watch.Caller, SendTo: watch.Caller}
	var watchID string
	matches := 0
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == key.Target && row.cfg.SendTo == key.SendTo {
			watchID = row.cfg.ID
			matches++
		}
	}
	if matches != 1 {
		watchID = ""
	}
	return s, jm, watchID
}

func fireCommunicate(jm *jobManager, msg string) {
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: msg})
}

// watchFrameTurns returns the steering turns the model received that mention
// sentinel, in transcript order.
func watchFrameTurns(s *Session, sentinel string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), sentinel) {
			out = append(out, turn.Message.Text())
		}
	}
	return out
}

// A watch has no lifetime delivery cap: it keeps delivering, and stays armed,
// well past the 50 condition fires that used to end it.
func TestWatchSurvivesBeyondFiftyDeliveries(t *testing.T) {
	t.Parallel()
	s, jm, watchID := installCallerCommunicateWatch(t)
	const fires = 60
	for i := range fires {
		fireCommunicate(jm, fmt.Sprintf("survive-%03d", i))
		drainAndAccept(t, s)
	}
	delivered := 0
	for i := range fires {
		delivered += len(watchFrameTurns(s, fmt.Sprintf("survive-%03d", i)))
	}
	live := managerWatchActive(jm, watchID)
	if delivered != fires || !live {
		t.Fatalf("after %d fires: delivered=%d live=%t, want every fire delivered and the watch still armed", fires, delivered, live)
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("every frame settled, so nothing may remain pending")
	}
}

// A frame that reached the transcript but whose delivered record failed to
// persist is settled on the retry, never rendered to the model again.
func TestWatchSettleIsIdempotentAcrossRetry(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	const sentinel = "settle-retry-sentinel"
	attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, 1)

	fireCommunicate(jm, sentinel)
	drainAndAccept(t, s) // the frame reaches the transcript, then settle fails
	if attempts.Load() != 1 {
		t.Fatalf("settle attempts = %d, want the injected failure to have been hit once", attempts.Load())
	}
	if !jm.hasPendingWatchSends() {
		t.Fatal("a failed settle leaves the frame pending")
	}
	drainAndAccept(t, s) // the rail retries
	drainAndAccept(t, s)

	if got := len(watchFrameTurns(s, sentinel)); got != 1 {
		t.Fatalf("frame delivered to the transcript %d times, want exactly once", got)
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("the retry must settle the frame it already delivered")
	}
}

// A no-send self watch on communicate can feed itself: each notification turn
// that replies through communicate stamps the notification's lineage on that
// event (acceptNotificationInput adopts it), which fires the watch again. The
// runaway guard stops that chain at runawaySelfInfluenceDepth fires and keeps
// the watch armed: a communicate from outside the chain still fires it.
func TestNoSendSelfWatchLoopStopsAtTheRunawayDepth(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var queued []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { queued = append(queued, n) }
	installWatchBelowValidation(t, jm, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	communicate := func(p *provenance.Causal) {
		jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID, Data: events.CommunicateData{Message: "reply"}, Provenance: p})
	}
	deliveries := func() int {
		rows := jm.watchStatusSnapshots()
		if len(rows) == 0 {
			t.Fatal("the watch is no longer armed")
		}
		return rows[0].cfg.Accounting.Deliveries()
	}

	communicate(nil) // the user's own message starts the chain
	turns := 0
	for len(queued) > 0 && turns < 4*runawaySelfInfluenceDepth {
		n := queued[0]
		queued = queued[1:]
		communicate(n.Provenance) // the notification turn replies
		turns++
	}
	if len(queued) != 0 {
		t.Fatalf("the self-feeding chain was still running after %d notification turns", turns)
	}
	if got := deliveries(); got != runawaySelfInfluenceDepth {
		t.Fatalf("the chain delivered %d fires, want it stopped at the runaway depth %d", got, runawaySelfInfluenceDepth)
	}

	communicate(nil) // a fresh message outside the chain
	if got := deliveries(); got != runawaySelfInfluenceDepth+1 {
		t.Fatalf("a communicate outside the chain delivered %d more fires, want 1", got-runawaySelfInfluenceDepth)
	}
}

// A caller frame the model already has, whose delivered record keeps failing to
// persist, must not keep the notification rail busy: after a bounded number of
// attempts it leaves the pending set (so no boundary re-enqueues it), and the
// model still saw it exactly once.
func TestTranscribedFrameWithFailingSettleStopsRetrying(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	const sentinel = "settle-always-fails"
	attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, 1000)

	fireCommunicate(jm, sentinel)
	const passes = 20
	for range passes {
		drainAndAccept(t, s)
	}
	if got := attempts.Load(); got >= passes {
		t.Fatalf("delivered-record attempts = %d over %d passes, want a bounded number", got, passes)
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("the transcribed frame is still pending, so every boundary re-enqueues it")
	}
	if got := len(watchFrameTurns(s, sentinel)); got != 1 {
		t.Fatalf("frame reached the model %d times, want exactly once", got)
	}
}

// A caller frame that reached the transcript, whose delivered record then
// failed, is retried by the notification pass that still holds its token. A
// later fire replaces the frame, so that token resolves stale and the retry can
// never run again. The replacement must not leave the old frame's transcript
// entry behind: a stranded entry never counts as a delivered fire, so a loop
// that delivers every frame stays under the runaway depth.
func TestReplacedTranscribedFrameStillCountsAsDelivered(t *testing.T) {
	t.Parallel()
	s, jm, _ := installCallerCommunicateWatch(t)
	failAppendN(jm, jobstore.EventWatchSendDelivered, 1)
	// The frame reaches the model, then its delivered record fails, which is
	// what marks it transcribed with a settle still owed.
	fireCommunicate(jm, "first")
	drainAndAccept(t, s)
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) == 0 {
		t.Fatal("setup: no pending frame")
	}
	first := pending[0].state.DeliveryID
	if first == "" {
		t.Fatal("setup: no pending frame")
	}
	if !jm.watchSendTranscribed(first) {
		t.Fatalf("setup: frame %s is not marked transcribed", first)
	}
	// A later fire replaces the transcribed frame before its settle succeeded.
	fireCommunicate(jm, "second")
	for range transcribedWatchSendSettleRetries + 2 {
		drainAndAccept(t, s)
	}
	stranded := jm.watchSendTranscribed(first)
	delivered := jm.watchSendDelivered(first)
	// Both halves matter and neither stands in for the other: clearing the
	// marker stops the leak, but the fuse counts deliveries, so a frame the
	// receiver already holds has to be recorded as one.
	if stranded {
		t.Fatalf("the replaced frame %s kept a transcript entry that nothing retries", first)
	}
	if !delivered {
		t.Fatalf("the replaced frame %s reached the receiver's transcript but never counts as delivered", first)
	}
}

// noSendCommunicateWatch arms a no-send caller watch on communicate and
// returns its config and the notifications it queues, in order.
func noSendCommunicateWatch(t *testing.T, jm *jobManager) (*watchConfig, *[]delivery.JobNotification) {
	t.Helper()
	queued := &[]delivery.JobNotification{}
	jm.enqueue = func(n delivery.JobNotification) { *queued = append(*queued, n) }
	installWatchBelowValidation(t, jm, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
		return cfg, queued
	}
	t.Fatal("watch not installed")
	return nil, nil
}

func communicateWith(jm *jobManager, p *provenance.Causal) {
	jm.onSessionEvent(events.SessionEvent{Kind: events.EventCommunicate, SessionID: jm.sessionID, Data: events.CommunicateData{Message: "reply"}, Provenance: p})
}

func watchDeliveries(jm *jobManager, cfg *watchConfig) int {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return cfg.accounting.Deliveries()
}

// The runaway notice is not a fire of the watch: it adds nothing to the
// lineage, and a back-and-forth that carries the notice's lineage on — even one
// long enough to truncate that lineage — stays stopped instead of raising a
// notice per hop. A fire from outside the chain still delivers.
func TestNoSendRunawayNoticeIsNotAFireAfterLineageTruncation(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, queued := noSendCommunicateWatch(t, jm)
	ownFires := func(p *provenance.Causal) int {
		return provenance.SelfInfluenceDepth(p, cfg.watchID, "", func(string) bool { return true })
	}
	// Hops through another watch push the lineage past its diagnostic bound.
	otherHops := func(p *provenance.Causal) *provenance.Causal {
		for range 20 {
			p = provenance.WithWatch(p, "watch_other", "wg_other", jobstore.NewWatchSendDeliveryID(), jm.sessionID, "")
		}
		return p
	}
	var chain *provenance.Causal
	for range runawaySelfInfluenceDepth {
		chain = provenance.WithWatch(chain, cfg.watchID, cfg.generation, jobstore.NewWatchSendDeliveryID(), jm.sessionID, "")
	}
	chain = otherHops(chain)
	if !chain.ChainTruncated || ownFires(chain) != runawaySelfInfluenceDepth {
		t.Fatalf("setup: truncated=%t own fires=%d, want a truncated lineage holding %d own fires", chain.ChainTruncated, ownFires(chain), runawaySelfInfluenceDepth)
	}

	communicateWith(jm, chain)
	if len(*queued) != 1 || watchDeliveries(jm, cfg) != 0 {
		t.Fatalf("at the runaway depth: queued=%d deliveries=%d, want one notice and no delivery", len(*queued), watchDeliveries(jm, cfg))
	}
	notice := (*queued)[0]
	if got := ownFires(notice.Provenance); got != ownFires(chain) {
		t.Fatalf("the notice's lineage holds %d own fires, want %d: the notice is not a fire", got, ownFires(chain))
	}

	reply := notice.Provenance
	for range 10 {
		reply = otherHops(reply)
		communicateWith(jm, reply)
	}
	if len(*queued) != 1 || watchDeliveries(jm, cfg) != 0 {
		t.Fatalf("after the notice's turn and more hops: queued=%d deliveries=%d, want the chain to stay stopped", len(*queued), watchDeliveries(jm, cfg))
	}

	communicateWith(jm, nil)
	if got := watchDeliveries(jm, cfg); got != 1 {
		t.Fatalf("a communicate outside the chain delivered %d fires, want 1", got)
	}
}

// After 60 deliveries within an hour, the next
// delivery still goes out and carries a notice with the count; the notice is
// not repeated within the window, and comes back once the window has passed.
func TestWatchBackstopNoticeRidesTheDeliveryPastTheHourlyThreshold(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	_, queued := noSendCommunicateWatch(t, jm)
	fire := func() delivery.JobNotification {
		t.Helper()
		before := len(*queued)
		communicateWith(jm, nil)
		if len(*queued) != before+1 {
			t.Fatalf("fire queued %d notifications, want 1", len(*queued)-before)
		}
		now = now.Add(10 * time.Second)
		return (*queued)[before]
	}

	for i := range 60 {
		if n := fire(); n.BackstopFires != 0 {
			t.Fatalf("delivery %d carried the backstop notice, want none before the threshold", i+1)
		}
	}
	nextNotice := now.Add(time.Hour)
	crossing := fire()
	if crossing.BackstopFires != 61 {
		t.Fatalf("delivery 61 carried backstop count %d, want 61", crossing.BackstopFires)
	}
	if block := delivery.FormatJobNotificationBlock(crossing, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent); !strings.Contains(block, llm.SystemNotificationOpenTag) {
		t.Fatal("the rendered delivery does not carry a system notification")
	}
	for i := range 60 {
		if n := fire(); n.BackstopFires != 0 {
			t.Fatalf("delivery %d after the notice repeated it within the hour", i+1)
		}
	}

	// Exactly the first notice ages out. The 60 deliveries since it still count.
	now = nextNotice
	if again := fire(); again.BackstopFires != 61 {
		t.Fatalf("an hour later, the delivery past the threshold carried count %d, want 61", again.BackstopFires)
	}
}

// A send watch's frame delivered past the hourly threshold carries the notice too.
func TestSendWatchBackstopNoticeRidesTheFrame(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	frameOfFire := func() string {
		t.Helper()
		communicateWith(jm, nil)
		now = now.Add(10 * time.Second)
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].state)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
			t.Fatalf("settle: %v", err)
		}
		return rendered
	}
	for i := range 60 {
		if strings.Contains(frameOfFire(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d carried a system notification before the threshold", i+1)
		}
	}
	if !strings.Contains(frameOfFire(), llm.SystemNotificationOpenTag) {
		t.Fatal("the frame past the threshold does not carry the backstop notice")
	}
	if strings.Contains(frameOfFire(), llm.SystemNotificationOpenTag) {
		t.Fatal("the next frame repeated the notice within the hour")
	}
}

// The hourly backstop counts only the deliveries inside the window: ones that
// aged out of the hour no longer count toward the threshold, so the notice
// waits for enough fresh deliveries.
func TestSendWatchBackstopExpiresDeliveriesOutsideTheWindow(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	deliverFrame := func() string {
		t.Helper()
		communicateWith(jm, nil)
		now = now.Add(10 * time.Second)
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].state)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
			t.Fatalf("settle: %v", err)
		}
		return rendered
	}
	// Ten deliveries that will age out of the window, then fifty that stay
	// inside it: at most fifty count.
	for i := range 10 {
		if strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d carried the notice before the threshold", i+1)
		}
	}
	now = now.Add(30 * time.Minute)
	for i := range 50 {
		if strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d carried the notice before the threshold", i+1)
		}
	}
	// The first ten deliveries are now outside the hour, so the count reads
	// only the fifty inside it and the threshold is ten deliveries away.
	now = now.Add(40 * time.Minute)
	for i := range 10 {
		if strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
			t.Fatalf("frame %d after the window edge carried the notice %d deliveries early", i+1, 10-i)
		}
	}
	if !strings.Contains(deliverFrame(), llm.SystemNotificationOpenTag) {
		t.Fatal("the frame past the fresh threshold does not carry the backstop notice")
	}
}

// A send watch's runaway drop raises one diagnostic carrying the triggering
// lineage (not a fire), and the stopped chain stays stopped: a later fire in
// it, even after its lineage truncates, records nothing and raises nothing. A
// fire from outside the chain records a frame again.
func TestSendRunawayDiagnosticCarriesTheLineageAndTheChainStaysStopped(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var diagnostics []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { diagnostics = append(diagnostics, n) }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: "dlg_observer"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	ownFires := func(p *provenance.Causal) int {
		return provenance.SelfInfluenceDepth(p, cfg.watchID, "", func(string) bool { return true })
	}
	var chain *provenance.Causal
	jm.mu.Lock()
	for range runawaySelfInfluenceDepth {
		id := jobstore.NewWatchSendDeliveryID()
		jm.watchSends.MarkDelivered(id)
		chain = provenance.WithWatch(chain, cfg.watchID, cfg.generation, id, jm.sessionID, "")
	}
	jm.mu.Unlock()

	communicateWith(jm, chain)
	if jm.hasPendingWatchSends() || len(diagnostics) != 1 {
		t.Fatalf("at the runaway depth: pending=%t diagnostics=%d, want the frame dropped with one diagnostic", jm.hasPendingWatchSends(), len(diagnostics))
	}
	notice := diagnostics[0]
	if notice.Provenance == nil || ownFires(notice.Provenance) != ownFires(chain) {
		t.Fatalf("the diagnostic's lineage holds %d own fires, want the triggering %d", ownFires(notice.Provenance), ownFires(chain))
	}

	reply := notice.Provenance
	for range 5 {
		for range 20 {
			reply = provenance.WithWatch(reply, "watch_other", "wg_other", jobstore.NewWatchSendDeliveryID(), jm.sessionID, "")
		}
		communicateWith(jm, reply)
	}
	if jm.hasPendingWatchSends() || len(diagnostics) != 1 {
		t.Fatalf("after the diagnostic's turn: pending=%t diagnostics=%d, want the chain to stay stopped", jm.hasPendingWatchSends(), len(diagnostics))
	}

	communicateWith(jm, nil)
	if !jm.hasPendingWatchSends() {
		t.Fatal("a fire from outside the stopped chain recorded no frame")
	}
}

// The hourly backstop counts delivered frames: matches that coalesce into one
// pending frame are one delivery, and a due notice rides whichever frame
// survives to delivery.
func TestSendWatchBackstopCountsDeliveredFramesAcrossCoalescing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	deliverPending := func() string {
		t.Helper()
		pending := jm.pendingWatchSendDeliveries()
		if len(pending) != 1 {
			t.Fatalf("pending frames = %d, want 1", len(pending))
		}
		rendered := jm.renderWatchSendFrame(pending[0].cfg, pending[0].state)
		if err := jm.settleWatchSendDelivered(pending[0].cfg, pending[0].state); err != nil {
			t.Fatalf("settle: %v", err)
		}
		return rendered
	}
	// Two matches coalesce into each delivered frame, so the matches pass the
	// threshold long before the deliveries do.
	for i := range 60 {
		communicateWith(jm, nil)
		communicateWith(jm, nil)
		now = now.Add(10 * time.Second)
		if strings.Contains(deliverPending(), llm.SystemNotificationOpenTag) {
			t.Fatalf("delivered frame %d carried the notice, want none before the threshold", i+1)
		}
	}
	communicateWith(jm, nil)
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || jm.watchSendBackstopFires(pending[0].cfg, pending[0].state) != 61 {
		t.Fatal("the pending frame did not reserve the notice")
	}
	// The busy receiver settles nothing, so every match replaces the frame.
	for range 10 {
		communicateWith(jm, nil)
	}
	if !strings.Contains(deliverPending(), llm.SystemNotificationOpenTag) {
		t.Fatal("the delivered frame past the threshold does not carry the notice")
	}
	communicateWith(jm, nil)
	if strings.Contains(deliverPending(), llm.SystemNotificationOpenTag) {
		t.Fatal("the next delivered frame repeated the notice within the hour")
	}
}

// Past the hourly threshold, a batch of pending observations from one watch
// carries the notice on exactly one frame: settlement is what makes the notice
// given, so a frame that has not settled yet must not release the choice of
// which frame carries it to the rest of the batch.
func TestSendWatchBackstopNoticeRidesOnePendingFramePerBatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := agenttest.ClockStart()
	jm.now = func() time.Time { return now }
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"assistant.message"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	// The watch has already delivered past the threshold this hour, so its
	// next frame is due the notice.
	jm.mu.Lock()
	for range 60 {
		cfg.accounting.Notify(now, now)
	}
	jm.mu.Unlock()

	// The receiver settles none of these, so the observations pend together.
	for i := range 5 {
		jm.mu.Lock()
		delivery := jm.conditionFireSendLocked(jm.watchSendSnapshot(cfg, fmt.Sprintf("obs_%d", i), "observation", events.SessionEvent{SessionID: jm.sessionID}))
		jm.mu.Unlock()
		if _, _, ok, err := jm.recordWatchSend(delivery); err != nil || !ok {
			t.Fatalf("observation %d: ok=%v err=%v", i, ok, err)
		}
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 5 {
		t.Fatalf("pending frames = %d, want 5", len(pending))
	}
	carried := 0
	for _, frame := range pending {
		if strings.Contains(jm.renderWatchSendFrame(frame.cfg, frame.state), llm.SystemNotificationOpenTag) {
			carried++
		}
	}
	if carried != 1 {
		t.Fatalf("%d of %d pending frames carried the hourly notice, want exactly 1", carried, len(pending))
	}
}

// TestWatchSendDeliveryConcurrentExecutorsClaimOnce drives two executors of the
// SAME watch-send delivery id through the exact window issue #327 describes: the
// ancestor drain and the child turn-boundary flush can both reach
// deliverPendingWatchSend for one delivery id. Executor A is parked after its
// durable Delivered event lands but before it removes the in-memory pending and
// releases its receipt, so executor B enters and observes that same in-memory
// pending as current. Without a per-delivery executor claim, B re-appends the
// old pending behind Delivered and raises the "stable watch delivery is not the
// durable pending head" hard error, which the drain path escalates to exit 1.
// With the claim, B stands down before it touches the store.
func TestWatchSendDeliveryConcurrentExecutorsClaimOnce(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "concurrent delivery"})
	cfg := fixture.onlyWatchConfig(t)
	state := fixture.requireOnePending(t).state

	deliveredAppended := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	var pendingAppends atomic.Int32
	originalAppend := fixture.sourceJM.appendEvent
	fixture.sourceJM.appendEvent = func(event jobstore.Event) error {
		if exactWatchSendEvent(event, jobstore.EventWatchSendPending, state) {
			pendingAppends.Add(1)
		}
		err := originalAppend(event)
		if err == nil && exactWatchSendEvent(event, jobstore.EventWatchSendDelivered, state) {
			deliveredAppended <- struct{}{}
			<-releaseA
		}
		return err
	}
	released := false
	defer func() {
		if !released {
			close(releaseA)
		}
		fixture.sourceJM.appendEvent = originalAppend
	}()

	aDone := make(chan error, 1)
	go func() {
		_, err := fixture.sourceJM.deliverPendingWatchSend(cfg, state, true)
		aDone <- err
	}()
	<-deliveredAppended

	// A's Delivered event is durable but A is still parked before removing the
	// in-memory pending, so B observes the same current pending. Reset the append
	// counter so it isolates only what B appends.
	pendingAppends.Store(0)
	deliveredB, errB := fixture.sourceJM.deliverPendingWatchSend(cfg, state, true)
	if errB != nil {
		close(releaseA)
		released = true
		<-aDone
		t.Fatalf("second deliverer error = %v, want stand-down without error", errB)
	}
	if deliveredB {
		close(releaseA)
		released = true
		<-aDone
		t.Fatal("second deliverer reported a delivery")
	}
	if got := pendingAppends.Load(); got != 0 {
		close(releaseA)
		released = true
		<-aDone
		t.Fatalf("second deliverer appended %d pending events, want 0", got)
	}

	close(releaseA)
	released = true
	if err := <-aDone; err != nil {
		t.Fatalf("first deliverer: %v", err)
	}

	eventsLog := loadJobStoreEvents(t, fixture.sourceJM)
	if got := countExactWatchSendEvents(eventsLog, jobstore.EventWatchSendDelivered, state); got != 1 {
		t.Fatalf("durable delivered events = %d, want exactly 1", got)
	}
	if receipt := fixture.sourceJM.stableWatchReceipt(state.DeliveryID); receipt != nil {
		t.Fatal("delivery receipt held after the first deliverer settled")
	}
}

// TestWatchSendDeliverySettledRerunStandsDown isolates the durable-head belt and
// braces independently of the executor claim. The claim is free (no executor is
// running), but the delivery has already settled durably; a rerun that still sees
// the in-memory pending must consult the delivered set and stand down instead of
// raising the hard "not the durable pending head" error.
func TestWatchSendDeliverySettledRerunStandsDown(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "settled rerun"})
	cfg := fixture.onlyWatchConfig(t)
	state := fixture.requireOnePending(t).state

	if err := fixture.sourceJM.settleWatchSendDelivered(cfg, state); err != nil {
		t.Fatalf("settle delivery: %v", err)
	}
	// Re-materialize the in-memory pending so the rerun passes the entry read
	// while the durable pending head is already gone.
	fixture.sourceJM.rememberUnpersistedTerminalPendingWatchSend(cfg, state)

	delivered, err := fixture.sourceJM.deliverPendingWatchSend(cfg, state, false)
	if err != nil {
		t.Fatalf("settled delivery rerun error = %v, want stand-down", err)
	}
	if delivered {
		t.Fatal("settled delivery rerun reported a delivery")
	}
	if receipt := fixture.sourceJM.stableWatchReceipt(state.DeliveryID); receipt != nil {
		t.Fatal("settled delivery rerun leaked a delivery receipt")
	}
}

// installedSendWatch installs a send watch on target and returns it with the
// key it is installed under.
func installedSendWatch(t *testing.T, jm *jobManager, target, sendTo string) (*watchConfig, watchKey) {
	t.Helper()
	cfg, err := newWatchConfig(watch.Request{Target: target, Send: &watch.Send{To: sendTo}}, jm.now(), "")
	if err != nil {
		t.Fatalf("new watch config: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: cfg.target, SendTo: sendTo}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
	return cfg, key
}

// storedWatchSendEvents returns the events of one kind in jm's store.
func storedWatchSendEvents(t *testing.T, jm *jobManager, kind jobstore.EventKind) []jobstore.Event {
	t.Helper()
	all, err := jm.store.LoadEvents()
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	var matched []jobstore.Event
	for _, event := range all {
		if event.Kind == kind {
			matched = append(matched, event)
		}
	}
	return matched
}

// A send to the watched identity of a watch whose target is a session has no
// identity to resolve to. The fire is dropped durably and nothing stays pending
// or is delivered.
func TestRecordWatchSendDropsASendWhoseWatchedIdentityCannotBeResolved(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_target", watch.Watched)
	delivery := jm.watchSendSnapshot(cfg, watch.Caller, "trigger", events.SessionEvent{SessionID: jm.sessionID})
	if !jm.isCurrentWatchSendDelivery(delivery) {
		t.Fatal("precondition: a freshly installed watch's delivery is current")
	}

	_, _, ok, err := jm.recordWatchSend(delivery)
	if ok || err != nil {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want the send dropped without error", ok, err)
	}
	if got := len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)); got != 1 {
		t.Fatalf("dropped events = %d, want 1", got)
	}
	if len(cfg.pending) != 0 || jm.hasPendingWatchSends() {
		t.Fatalf("pending sends = %d, want none left behind", len(cfg.pending))
	}
}

// Every send state carries a delivery id of its own, so two frames of one watch
// are never mistaken for one delivery.
func TestWatchSendStateMintsADistinctDeliveryID(t *testing.T) {
	t.Parallel()
	d := watchSendDelivery{cfg: &watchConfig{watchID: "watch", generation: "generation"}}
	first := d.pendingState(watch.Caller)
	second := d.pendingState(watch.Caller)
	if first.DeliveryID == "" || first.DeliveryID == second.DeliveryID {
		t.Fatalf("delivery ids = %q and %q, want two distinct non-empty ids", first.DeliveryID, second.DeliveryID)
	}
}

func TestSendFrameRendersFrameAndClonesStateProvenance(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_target", watch.Caller)
	cfg.note = "include this note"
	ev := events.New(events.CommunicateData{Message: "payload", EndTurn: true})
	ev.SessionID = jm.sessionID
	ev.Provenance = provenance.WithWatch(nil, "watch_parent", "gen_parent", "wd_parent", jm.sessionID, "job_parent")
	d := jm.watchSendSnapshot(cfg, cfg.target, "trigger", ev)
	d = jm.snapshotWatchSendFrame(d)
	state := d.pendingState(watch.Caller)
	want := watch.Frame(cfg.watchID, cfg.note, cfg.target, "trigger", d.deliveryID, ev, ev.Provenance, nil)
	if state.Frame != want || state.Key.ResolvedSendTo != watch.Caller || state.DeliveryID != d.deliveryID {
		t.Fatalf("pending state = %+v, want the caller delivery with frame %q", state, want)
	}
	d.provenance.WatchKeys[0].WatchID = "mutated"
	if !provenance.ContainsWatch(state.Provenance, "watch_parent", "gen_parent") ||
		!provenance.ContainsWatch(state.Provenance, cfg.watchID, cfg.generation) ||
		provenance.LatestDeliveryID(state.Provenance) != d.deliveryID {
		t.Fatalf("pending provenance lost the parent or current fire: %+v", state.Provenance)
	}
}

// A delivery that is not for a live watch, or whose watch was replaced after
// the frame was taken, records nothing and raises nothing.
func TestRecordWatchSendIgnoresADeliveryThatIsNoLongerCurrent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, key := installedSendWatch(t, jm, "job_target", watch.Caller)
	delivery := jm.watchSendSnapshot(cfg, "job_target", "trigger", events.SessionEvent{SessionID: jm.sessionID})
	jm.mu.Lock()
	jm.watches.Remove(key)
	jm.mu.Unlock()

	for name, d := range map[string]watchSendDelivery{
		"empty delivery":   {},
		"superseded watch": delivery,
	} {
		if _, _, ok, err := jm.recordWatchSend(d); ok || err != nil {
			t.Fatalf("%s: recordWatchSend = (ok=%v, err=%v), want ignored", name, ok, err)
		}
	}
	if got := len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendPending)); got != 0 {
		t.Fatalf("pending events = %d, want none", got)
	}
}

// A send already settled for its update sequence is not recorded again.
func TestRecordWatchSendIgnoresADeliveryAlreadySettled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_settled", watch.Caller)
	d := jm.watchSendSnapshot(cfg, "job_settled", "settled", events.SessionEvent{SessionID: jm.sessionID})
	state := d.pendingState(watch.Caller)
	cfg.settledUpdateSeq = map[jobstore.WatchSendKey]uint64{state.Key: d.updateSeq}

	if _, _, ok, err := jm.recordWatchSend(d); ok || err != nil {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want ignored", ok, err)
	}
	if got := len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendPending)); got != 0 {
		t.Fatalf("pending events = %d, want none", got)
	}
}

// A send that is the end of a self-influence chain at the depth limit is
// dropped and the stop is recorded with its reason, so the chain ends once.
func TestRecordWatchSendStopsARunawayChainAndRecordsWhy(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, _ := installedSendWatch(t, jm, "job_runaway", watch.Caller)
	d := jm.watchSendSnapshot(cfg, "job_runaway", "runaway", events.SessionEvent{SessionID: jm.sessionID})
	d.fuseDepth = runawaySelfInfluenceDepth

	if _, _, ok, err := jm.recordWatchSend(d); ok || err != nil {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want the runaway send dropped", ok, err)
	}
	dropped := storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)
	if len(dropped) != 1 || dropped[0].WatchSend == nil || dropped[0].WatchSend.DiagnosticReason != "runaway" {
		t.Fatalf("dropped events = %+v, want one with the runaway reason", dropped)
	}
}

// When the pending record of a watch's final frame cannot be written, the frame
// stays in memory so the end of the watch can retry it, and the write error is
// returned.
func TestRecordWatchSendKeepsATerminalFrameWhoseRecordFailed(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, err := newWatchConfig(watch.Request{Target: "job_terminal", Send: &watch.Send{To: watch.Caller}}, jm.now(), "")
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()
	d := jm.watchSendSnapshot(cfg, "job_terminal", "terminal", events.SessionEvent{SessionID: jm.sessionID})
	d.allowAfterTerminalExpiry = true
	fault := errors.New("terminal pending append fault")
	jm.appendEvent = func(jobstore.Event) error { return fault }

	if _, _, ok, err := jm.recordWatchSend(d); ok || !errors.Is(err, fault) {
		t.Fatalf("recordWatchSend = (ok=%v, err=%v), want the append fault", ok, err)
	}
	if len(cfg.pending) != 1 {
		t.Fatalf("retained pending frames = %d, want the unpersisted terminal frame kept", len(cfg.pending))
	}
}

func TestClearWatchByIDClearsDurableActiveWatchWithoutLiveConfig(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	jm.mu.Lock()
	for key, cfg := range jm.watches.All() {
		if cfg.watchID == res.WatchID {
			closeWatchConfig(cfg)
			jm.watches.Remove(key)
		}
	}
	jm.mu.Unlock()

	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatalf("clear by watch_id: %v", err)
	}
	watches, err := jm.store.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	watch := watches[res.WatchID]
	if watch == nil || watch.Active || watch.EndReason != "cleared" {
		t.Fatalf("watch = %+v, want durable cleared row", watch)
	}
}

func TestWatchSendTokenResolvesAndSettlesByDurableKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, key, deliveryID := installCallerSendWatchWithCurrentFrame(t, jm, "frame-v2")
	tok := &delivery.WatchSendToken{Key: key, UpdateSeq: 2, DeliveryID: deliveryID}
	send, ok := jm.resolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	if _, ok := jm.resolveWatchSendToken(&delivery.WatchSendToken{Key: key, UpdateSeq: 1, DeliveryID: deliveryID}); ok {
		t.Fatal("stale update token resolved")
	}
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != "frame-v2" {
		t.Fatalf("prepare: frame=%q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.settle(); err != nil {
		t.Fatalf("settle watch send: %v", err)
	}
	if _, ok := jm.resolveWatchSendToken(tok); ok {
		t.Fatal("settled token resolved again")
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDelivered && event.WatchSend != nil && event.WatchSend.Key == key && event.WatchSend.DeliveryID == deliveryID {
			if jm.hasPendingWatchSends() {
				t.Fatal("settled caller frame remains pending")
			}
			return
		}
	}
	t.Fatal("durable watch_send_delivered event missing")
}

func TestWatchSendTokenSettlementPreservesReplacement(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, key, id := installCallerSendWatchWithCurrentFrame(t, jm, "original")
	tok := &delivery.WatchSendToken{Key: key, UpdateSeq: 2, DeliveryID: id}
	send, ok := jm.resolveWatchSendToken(tok)
	if !ok {
		t.Fatal("current token did not resolve")
	}
	fireCommunicate(jm, "replacement")
	n := delivery.JobNotification{WatchSend: tok}
	if render, err := send.prepare(&n); err != nil || !render || n.WatchSendFrame != "original" {
		t.Fatalf("bound frame = %q render=%t err=%v", n.WatchSendFrame, render, err)
	}
	if err := send.settle(); err != nil {
		t.Fatal(err)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key != key || pending[0].state.UpdateSeq <= tok.UpdateSeq || !jm.watchSendDelivered(id) {
		t.Fatalf("expected original delivered and replacement pending, got %+v", pending)
	}
	next := pending[0].state
	if err := jm.dropWatchSend(next, cfg, "test drop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := jm.resolveWatchSendToken(delivery.WatchSendTokenNotification("", next).WatchSend); ok {
		t.Fatal("dropped token still resolved")
	}
}

func TestJobManagerWakeAndHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	woke := 0
	jm.wake = func() { woke++ }
	if jm.hasPendingWatchSends() {
		t.Fatal("fresh manager has pending watch sends")
	}
	jm.kick()
	if woke != 1 {
		t.Fatalf("wake count = %d, want 1", woke)
	}
	jm.wake = nil
	jm.kick()
	installCallerSendWatchWithPending(t, jm)
	if !jm.hasPendingWatchSends() {
		t.Fatal("pending entry is not visible")
	}
}

// A watch token that names a child session with no live session behind it
// resolves to no manager.
func TestJobManagerForTokenWithAChildThatHasNoSession(t *testing.T) {
	parent := &Session{jobManager: newOutputWatchManager(t), subagents: newSubagentManager(nil)}
	parent.subagents.track(&subagent{id: "child-empty"})
	_, key, id := installCallerSendWatchWithCurrentFrame(t, parent.jobManager, "parent")
	tok := &delivery.WatchSendToken{ChildSessionID: "child-empty", Key: key, UpdateSeq: 2, DeliveryID: id}
	if got := parent.jobManagerForToken(tok); got != nil {
		t.Fatalf("manager for a child without a session = %p, want none", got)
	}
	got, retry, injected := parent.filterDeliverableJobNotifications([]delivery.JobNotification{{WatchSend: tok}})
	if len(got)+len(retry)+len(injected) != 0 || !parent.jobManager.hasPendingWatchSends() {
		t.Fatal("child token must be ignored without consuming the parent's matching frame")
	}
}

// jobManagerForToken resolves which jobManager owns a token's pending state:
// nil token -> nil; own-session token (empty child id) -> the session's manager;
// child token with no subagent manager -> nil; child token whose subagent exists
// -> that child's manager; child token with no matching subagent -> nil.
func TestW2Watch_jobManagerForToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No subagent manager: a child-scoped token cannot resolve.
	noSub := &Session{id: "S1", jobManager: jm}
	if got := noSub.jobManagerForToken(nil); got != nil {
		t.Fatalf("nil token -> %v, want nil", got)
	}
	if got := noSub.jobManagerForToken(&delivery.WatchSendToken{}); got != jm {
		t.Fatalf("own-session token -> %v, want the session manager", got)
	}
	if got := noSub.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "C1"}); got != nil {
		t.Fatalf("child token with no subagent manager -> %v, want nil", got)
	}

	// With a subagent manager holding one child session.
	sm := newSubagentManager(nil)
	parent := &Session{id: "S1", jobManager: jm, subagents: sm}
	child := newSession(t)
	sm.track(&subagent{id: "C1", sess: child})

	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "C1"}); got != child.jobManager {
		t.Fatalf("child token -> %v, want the child's manager", got)
	}
	if got := parent.jobManagerForToken(&delivery.WatchSendToken{ChildSessionID: "MISSING"}); got != nil {
		t.Fatalf("child token with no matching subagent -> %v, want nil", got)
	}
}

// TestCovJobManagerForToken covers jobManagerForToken.
func TestCovJobManagerForToken(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	own, err := sessionJobManager(s)
	if err != nil {
		t.Fatalf("sessionJobManager: %v", err)
	}

	// nil token — returns nil.
	if s.jobManagerForToken(nil) != nil {
		t.Fatal("nil token should return nil")
	}

	// Token with empty ChildSessionID — returns the session's own jm.
	tok := &delivery.WatchSendToken{ChildSessionID: ""}
	if s.jobManagerForToken(tok) != own {
		t.Fatal("empty child session should return session's own jm")
	}

	// Token with non-existent child session — returns nil.
	tok.ChildSessionID = "nonexistent"
	if s.jobManagerForToken(tok) != nil {
		t.Fatal("non-existent child should return nil")
	}

	// nil subagents — returns nil.
	s2 := &Session{}
	tok2 := &delivery.WatchSendToken{ChildSessionID: "child_1"}
	if s2.jobManagerForToken(tok2) != nil {
		t.Fatal("nil subagents should return nil")
	}
}

func (f *stableWatchRuntimeFixture) bindWatchActivity(buffer int) {
	f.source.stream = newEventStream(buffer)
	f.sourceJM.emitWatchActivity = f.source.emitWatchActivity
}

// newWatchNoticeFixture is a stable watch whose source publishes activity on a
// buffered stream, with the registration's own notice already flushed and
// discarded.
func newWatchNoticeFixture(t *testing.T) *stableWatchRuntimeFixture {
	t.Helper()
	fixture := newStableWatchRuntimeFixture(t, nil)
	fixture.bindWatchActivity(64)
	fixture.sourceJM.publishWatchActivity()
	if got := takeWatchNotices(fixture); got != 1 {
		t.Fatalf("watch registration notices = %d, want 1", got)
	}
	return fixture
}

// takeWatchNotices empties the source's stream and returns how many watches
// invalidations for the receiver it held.
func takeWatchNotices(f *stableWatchRuntimeFixture) int {
	notices := 0
	for {
		select {
		case event := <-f.source.Events():
			payload, ok := event.Data.(events.SessionActivityChangedData)
			if ok && payload.ThreadID == f.root.ID() && payload.SessionID == f.root.ID() &&
				slices.Contains(payload.Resources, appwire.SessionActivityResourceWatches) {
				notices++
			}
		default:
			return notices
		}
	}
}

func TestWatchActivityRetriesCancelledReceiverOnce(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	f.bindWatchActivity(1)
	f.source.stream.authoritativeConsumer = true
	f.source.stream.queue <- events.New(events.HookStartData{})
	budget := publishCloseBudgetForTest(t, f.source, 30*time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.sourceJM.publishWatchActivityContext(ctx)
	if budget.Err() != nil {
		t.Fatal("watch publication waited for the close budget despite caller cancellation")
	}
	if got := takeWatchNotices(f); got != 0 {
		t.Fatalf("notices before the receiver drained = %d, want 0", got)
	}
	f.sourceJM.publishWatchActivity()
	if got := takeWatchNotices(f); got != 1 {
		t.Fatalf("notices after retry = %d, want 1", got)
	}
	f.sourceJM.publishWatchActivity()
	if got := takeWatchNotices(f); got != 0 {
		t.Fatalf("notices after successful retry = %d, want 0", got)
	}
}

func TestWatchSendDeliveryPublishesOneNoticeAfterItIsCounted(t *testing.T) {
	t.Parallel()
	fixture := newWatchNoticeFixture(t)
	jm := fixture.sourceJM
	cfg := fixture.onlyWatchConfig(t)
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "delivery"})
	state := fixture.requireOnePending(t).state

	// counts holds the delivery count a reader saw as each notice arrived.
	var counts []int
	readOnNotice := func() {
		for range takeWatchNotices(fixture) {
			page, err := fixture.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", fixture.root.ID())})
			if err != nil || len(page.Watches) != 1 {
				t.Errorf("activity read on notice = %+v, error = %v", page, err)
				return
			}
			counts = append(counts, page.Watches[0].Watch.Deliveries)
		}
	}
	flushedInWindow := false
	jm.watchReceiptBoundary = func() {
		journaled := countExactWatchSendEvents(loadJobStoreEvents(t, jm), jobstore.EventWatchSendDelivered, state) == 1
		jm.mu.Lock()
		counted := cfg.accounting.Deliveries()
		jm.mu.Unlock()
		if journaled && counted == 0 {
			flushedInWindow = true
		}
		jm.publishWatchActivity()
		readOnNotice()
	}
	if _, err := jm.drainWatchSends(""); err != nil {
		t.Fatalf("deliver watch frame: %v", err)
	}
	readOnNotice()

	if !flushedInWindow {
		t.Fatal("no flush ran between the journaled delivery and its count")
	}
	if !slices.Equal(counts, []int{1}) {
		t.Fatalf("delivery count seen at each notice = %v, want one notice showing 1", counts)
	}
}

// TestAppendWatchSendEventsBatchesMultiEventGroups pins the AppendBatch seam
// added for perf(watch-batch): a co-generated multi-event group (pending +
// cap-overflow evictions, as planned by planWatchSendPending) must go through
// jm.appendEvents in ONE call — one fsync, all-or-nothing — while single-event
// appends stay on the appendEvent seam so fault-injection harnesses stubbing
// only appendEvent keep intercepting them.
func TestAppendWatchSendEventsBatchesMultiEventGroups(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	var batches [][]jobstore.Event
	var singles int
	origSingle := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		singles++
		return origSingle(e)
	}
	jm.appendEvents = func(events []jobstore.Event) error {
		batches = append(batches, events)
		// Mirror AppendBatch semantics for the test store: append each event
		// through the real single seam so the fold stays identical.
		for _, e := range events {
			if err := origSingle(e); err != nil {
				return err
			}
		}
		return nil
	}

	// Single event: must stay on the appendEvent seam (no batch call).
	single := jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: jm.now()}
	if err := jm.appendWatchSendEvents([]jobstore.Event{single}); err != nil {
		t.Fatalf("appendWatchSendEvents single: %v", err)
	}
	if len(batches) != 0 {
		t.Fatalf("single-event append went through AppendBatch (%d batch calls); singles must stay on the appendEvent seam", len(batches))
	}
	if singles != 1 {
		t.Fatalf("single-event append hit appendEvent %d times, want 1", singles)
	}

	// Multi-event group: exactly one batch call carrying every event.
	evicted := single
	evicted.Kind = jobstore.EventWatchSendEvicted
	if err := jm.appendWatchSendEvents([]jobstore.Event{single, evicted}); err != nil {
		t.Fatalf("appendWatchSendEvents multi: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("multi-event append made %d AppendBatch calls, want exactly 1 (one fsync per co-generated group)", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Fatalf("batch carried %d events, want 2 (pending + eviction land together or roll back together)", len(batches[0]))
	}
	if singles != 1 {
		t.Fatalf("multi-event append leaked %d extra appendEvent calls; the batch seam must own the group", singles-1)
	}

	// Batch error propagates (all-or-nothing surfaces to the caller).
	want := errors.New("batch fsync failed")
	jm.appendEvents = func([]jobstore.Event) error { return want }
	if err := jm.appendWatchSendEvents([]jobstore.Event{single, evicted}); !errors.Is(err, want) {
		t.Fatalf("multi-event append error = %v, want the batch failure", err)
	}
}

// TestPersistPendingWatchSendBatchesCapOverflowEvictions drives a real
// cap-overflow through persistPendingWatchSend (via recordWatchSend): with the
// pending map full, the next send evicts the oldest entry, and the pending
// event plus the eviction terminal event must land in ONE AppendBatch call —
// one fsync, all-or-nothing — with no per-event appendEvent calls. A batch
// failure must leave neither event durable nor the runtime map changed.
func TestPersistPendingWatchSendBatchesCapOverflowEvictions(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"assistant.message"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)

	build := func(target string) watchSendDelivery {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.watchSendSnapshot(cfg, target, "test", events.SessionEvent{SessionID: jm.sessionID})
	}

	// Fill the pending map to the cap through the durable path.
	for i := range defaultWatchSendPendingCap {
		if _, _, ok, err := jm.recordWatchSend(build(fmt.Sprintf("target_%d", i))); err != nil || !ok {
			t.Fatalf("fill send %d: ok=%v err=%v", i, ok, err)
		}
	}
	if len(cfg.pending) != defaultWatchSendPendingCap {
		t.Fatalf("pending entries = %d, want %d", len(cfg.pending), defaultWatchSendPendingCap)
	}
	oldestKey := cfg.pendingOrder[0]

	// Count seam calls for the overflow send.
	var batches [][]jobstore.Event
	var singles int
	origSingle := jm.appendEvent
	origBatch := jm.appendEvents
	jm.appendEvent = func(e jobstore.Event) error {
		singles++
		return origSingle(e)
	}
	jm.appendEvents = func(evts []jobstore.Event) error {
		batches = append(batches, evts)
		return origBatch(evts)
	}

	state, _, ok, err := jm.recordWatchSend(build("target_overflow"))
	if err != nil || !ok {
		t.Fatalf("overflow send: ok=%v err=%v", ok, err)
	}
	if len(batches) != 1 {
		t.Fatalf("overflow persist made %d AppendBatch calls, want exactly 1 (pending + eviction share one fsync)", len(batches))
	}
	if len(batches[0]) != 2 {
		t.Fatalf("batch carried %d events, want 2 (pending + eviction land together or roll back together)", len(batches[0]))
	}
	if batches[0][0].Kind != jobstore.EventWatchSendPending || batches[0][1].Kind != jobstore.EventWatchSendEvicted {
		t.Fatalf("batch kinds = [%v %v], want [pending evicted]", batches[0][0].Kind, batches[0][1].Kind)
	}
	if singles != 0 {
		t.Fatalf("overflow persist leaked %d appendEvent calls; the batch seam must own the group", singles)
	}

	// Runtime map: oldest evicted, newcomer present, size still at cap.
	if cfg.pending[oldestKey] != nil {
		t.Fatal("evicted oldest key still in runtime pending map")
	}
	if cfg.pending[state.Key] == nil {
		t.Fatal("overflow send missing from runtime pending map")
	}
	if len(cfg.pending) != defaultWatchSendPendingCap {
		t.Fatalf("pending entries = %d, want %d", len(cfg.pending), defaultWatchSendPendingCap)
	}

	// Durable fold: newcomer pending, oldest gone.
	folded := loadWatchSendRecord(t, jm).Pending
	if folded[state.Key] == nil {
		t.Fatal("overflow send missing from durable pending fold")
	}
	if folded[oldestKey] != nil {
		t.Fatal("evicted oldest key still in durable pending fold")
	}
	if len(folded) != defaultWatchSendPendingCap {
		t.Fatalf("durable pending entries = %d, want %d", len(folded), defaultWatchSendPendingCap)
	}

	// Batch failure: all-or-nothing — neither event durable, runtime unchanged.
	want := errors.New("batch fsync failed")
	jm.appendEvents = func([]jobstore.Event) error { return want }
	before := len(loadJobStoreEvents(t, jm))
	runtimeBefore := len(cfg.pending)
	if _, _, ok, err := jm.recordWatchSend(build("target_lost")); !errors.Is(err, want) || ok {
		t.Fatalf("failed batch: ok=%v err=%v, want ok=false + the batch failure", ok, err)
	}
	if got := len(loadJobStoreEvents(t, jm)); got != before {
		t.Fatalf("failed batch left %d journal events, want %d (all-or-nothing)", got, before)
	}
	if len(cfg.pending) != runtimeBefore {
		t.Fatalf("failed batch changed runtime pending %d -> %d, want unchanged", runtimeBefore, len(cfg.pending))
	}
}
