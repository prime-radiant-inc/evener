package agent

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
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
