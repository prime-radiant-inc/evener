package doctor

import (
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

func key(visible, watchID, target, sendTo, gen string) jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        visible,
		WatchID:                 watchID,
		WatchTarget:             target,
		ResolvedWatchedIdentity: visible,
		ResolvedSendTo:          sendTo,
		WatchGeneration:         gen,
	}
}

// ownStamp builds the provenance a healthy delivery carries: just its own
// (watch_id, generation) WatchKey + a single Chain hop with its own delivery id.
func ownStamp(watchID, gen, deliveryID string) *provenance.Causal {
	return &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: watchID, WatchGeneration: gen}},
		Chain:     []provenance.Entry{{Kind: "watch", WatchID: watchID, WatchGeneration: gen, DeliveryID: deliveryID}},
	}
}

func watchesFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")

	kW1Deliv := key("worker", "w1", "job:j1", "obs", "g1")
	kW1Drop := key("worker", "w1", "job:j2", "obs", "g1")
	kW1Evict := key("worker", "w1", "job:j3", "obs", "g1")
	kW2Healthy := key("worker", "w2", "job:j9", "obs", "g2")
	kW2Prior := key("worker", "w2", "job:j8", "obs", "g2")
	kW2Influenced := key("worker", "w2", "job:j9b", "obs", "g2")
	kW2Runaway := key("worker", "w2", "job:j9c", "obs", "g2")

	writeJobsEvents(t, jobsPath, []jobstore.Event{
		// w1 registration.
		{Kind: jobstore.EventWatchRegistered, WatchID: "w1", Watch: &jobstore.WatchEvent{
			Generation: "g1", OwnerSessionID: "obs", VisibleSessionID: "worker",
			Target: "job:j1", SendTo: "obs", Condition: "output_match", ConfigHash: "cfg1"}},
		// w1: 3 pending updates coalescing into ONE delivered (delivery d1).
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1Deliv, DeliveryID: "d1", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1Deliv, DeliveryID: "d1", UpdateSeq: 2}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1Deliv, DeliveryID: "d1", UpdateSeq: 3}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w1", WatchSend: &jobstore.WatchSendState{
			Key: kW1Deliv, DeliveryID: "d1", UpdateSeq: 3, CoalescedCount: 3,
			TriggerIdentity: "worker", TriggerReason: "output_match", Provenance: ownStamp("w1", "g1", "d1")}},
		// w1: a dropped delivery d2 (with a diagnostic reason).
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1Drop, DeliveryID: "d2", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendDropped, WatchID: "w1", WatchSend: &jobstore.WatchSendState{
			Key: kW1Drop, DeliveryID: "d2", UpdateSeq: 1, DiagnosticReason: "send_to gone"}},
		// w1: an evicted delivery d3.
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1Evict, DeliveryID: "d3", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendEvicted, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1Evict, DeliveryID: "d3", UpdateSeq: 1}},

		// w2 registration.
		{Kind: jobstore.EventWatchRegistered, WatchID: "w2", Watch: &jobstore.WatchEvent{
			Generation: "g2", OwnerSessionID: "obs", VisibleSessionID: "worker", Target: "job:j9", SendTo: "obs", ConfigHash: "cfg2"}},
		// w2: a HEALTHY delivery (no self-influence; depth stamp 0).
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w2", WatchSend: &jobstore.WatchSendState{
			Key: kW2Healthy, DeliveryID: "dh", UpdateSeq: 1, Provenance: ownStamp("w2", "g2", "dh")}},
		// w2: dprior — another delivered delivery, also without self-influence.
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w2", WatchSend: &jobstore.WatchSendState{
			Key: kW2Prior, DeliveryID: "dprior", UpdateSeq: 1, Provenance: ownStamp("w2", "g2", "dprior")}},
		// w2: a BOUNDED self-influenced delivery — the runtime stamped depth 2 (the
		// breaker informed but did not fire).
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w2", WatchSend: &jobstore.WatchSendState{
			Key: kW2Influenced, DeliveryID: "dl", UpdateSeq: 1, SelfInfluenceDepth: 2, Provenance: ownStamp("w2", "g2", "dl")}},
		// w2: the runaway fuse FIRING — a dropped send the depth fuse rejected at
		// depth 8, carrying DiagnosticReason "runaway".
		{Kind: jobstore.EventWatchSendDropped, WatchID: "w2", WatchSend: &jobstore.WatchSendState{
			Key: kW2Runaway, DeliveryID: "dr", UpdateSeq: 1, SelfInfluenceDepth: 8, DiagnosticReason: "runaway", Provenance: ownStamp("w2", "g2", "dr")}},
	})
	return base, sid
}

func findWatch(r WatchReport, watchID string) *WatchView {
	for i := range r.Watches {
		if r.Watches[i].WatchID == watchID {
			return &r.Watches[i]
		}
	}
	return nil
}

// Not parallel: rows share one fixture built once.
func TestWatches_Report(t *testing.T) {
	base, sid := watchesFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	for _, tc := range []struct {
		name  string
		check func(t *testing.T)
	}{
		{
			name: "coalescing collapse",
			check: func(t *testing.T) {
				w1 := findWatch(r, "w1")
				if w1 == nil {
					t.Fatal("w1 missing from report")
				}
				if w1.PendingLines != 5 {
					t.Errorf("PendingLines = %d, want 5 (raw pending events)", w1.PendingLines)
				}
				if w1.DistinctDeliveries != 3 {
					t.Errorf("DistinctDeliveries = %d, want 3 (d1 delivered, d2 dropped, d3 evicted)", w1.DistinctDeliveries)
				}
				if w1.Delivered != 1 || w1.Dropped != 1 || w1.Evicted != 1 {
					t.Errorf("terminal breakdown = %d/%d/%d, want 1/1/1", w1.Delivered, w1.Dropped, w1.Evicted)
				}
				if !w1.Coalesced {
					t.Error("Coalesced should be true (5 pending lines collapsed to 3 deliveries)")
				}
			},
		},
		{
			name: "registration",
			check: func(t *testing.T) {
				w1 := findWatch(r, "w1")
				if w1.Generation != "g1" || w1.OwnerSessionID != "obs" || w1.VisibleSessionID != "worker" {
					t.Errorf("registration not surfaced: %+v", w1)
				}
				if w1.Target != "job:j1" || w1.SendTo != "obs" || w1.Condition != "output_match" {
					t.Errorf("registration config not surfaced: %+v", w1)
				}
				if !w1.Active {
					t.Error("w1 should be active (registered, not cleared)")
				}
			},
		},
		{
			name: "dropped and evicted have terminal and reason",
			check: func(t *testing.T) {
				w1 := findWatch(r, "w1")
				var dropped, evicted *DeliveryView
				for i := range w1.Deliveries {
					switch w1.Deliveries[i].Terminal {
					case "dropped":
						dropped = &w1.Deliveries[i]
					case "evicted":
						evicted = &w1.Deliveries[i]
					}
				}
				if dropped == nil || dropped.DiagnosticReason != "send_to gone" {
					t.Errorf("dropped delivery missing/without reason: %+v", dropped)
				}
				if evicted == nil {
					t.Error("evicted delivery missing")
				}
			},
		},
		{
			name: "breaker telemetry from stamps",
			check: func(t *testing.T) {
				w2 := findWatch(r, "w2")
				if w2 == nil {
					t.Fatal("w2 missing")
				}
				// The deepest stamped self-influence is the runaway drop's depth 8.
				if w2.MaxSelfInfluenceDepth != 8 {
					t.Errorf("MaxSelfInfluenceDepth = %d, want 8 (the runaway drop's stamp)", w2.MaxSelfInfluenceDepth)
				}
				if w2.RunawayDrops != 1 {
					t.Errorf("RunawayDrops = %d, want 1", w2.RunawayDrops)
				}
				// A healthy delivery carries no self-influence; the breaker stamps it 0.
				for _, d := range w2.Deliveries {
					if d.DeliveryID == "dh" && d.SelfInfluenceDepth != 0 {
						t.Errorf("healthy delivery dh has SelfInfluenceDepth = %d, want 0", d.SelfInfluenceDepth)
					}
				}
			},
		},
		{
			name: "healthy watch has no self influence",
			check: func(t *testing.T) {
				w1 := findWatch(r, "w1")
				if w1.MaxSelfInfluenceDepth != 0 {
					t.Errorf("w1 MaxSelfInfluenceDepth = %d, want 0", w1.MaxSelfInfluenceDepth)
				}
				if w1.RunawayDrops != 0 {
					t.Errorf("w1 RunawayDrops = %d, want 0", w1.RunawayDrops)
				}
			},
		},
		{
			name: "render surfaces coalescing and breaker telemetry",
			check: func(t *testing.T) {
				out := RenderWatches(r)
				for _, tc := range []struct {
					name  string
					parts []string
				}{
					{name: "coalescing indicator", parts: []string{"coalescing collapsed"}},
					{name: "breaker telemetry", parts: []string{"breaker:", "FIRED", "runaway"}},
					{name: "distinct deliveries", parts: []string{"deliveries:", "3 distinct"}},
				} {
					if !renderedLineContainsAll(out, tc.parts...) {
						t.Errorf("render missing %s (%s on one line); got:\n%s", tc.name, strings.Join(tc.parts, " / "), out)
					}
				}
				w1 := watchViewByID(t, r, "w1")
				w2 := watchViewByID(t, r, "w2")
				if !w1.Coalesced {
					t.Fatalf("fixture w1 Coalesced = false, want true")
				}
				if w1.DistinctDeliveries == 0 {
					t.Fatalf("fixture w1 DistinctDeliveries = 0, want a delivery count to render")
				}
				if w2.RunawayDrops == 0 {
					t.Fatalf("fixture w2 RunawayDrops = 0, want the fired fuse")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t)
		})
	}
}

func TestWatches_CoalescingCollapse(t *testing.T) {
	base, sid := watchesFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	w1 := findWatch(r, "w1")
	if w1 == nil {
		t.Fatal("w1 missing from report")
	}
	if w1.PendingLines != 5 {
		t.Errorf("PendingLines = %d, want 5 (raw pending events)", w1.PendingLines)
	}
	if w1.DistinctDeliveries != 3 {
		t.Errorf("DistinctDeliveries = %d, want 3 (d1 delivered, d2 dropped, d3 evicted)", w1.DistinctDeliveries)
	}
	if w1.Delivered != 1 || w1.Dropped != 1 || w1.Evicted != 1 {
		t.Errorf("terminal breakdown = %d/%d/%d, want 1/1/1", w1.Delivered, w1.Dropped, w1.Evicted)
	}
	if !w1.Coalesced {
		t.Error("Coalesced should be true (5 pending lines collapsed to 3 deliveries)")
	}
}

func TestWatches_Registration(t *testing.T) {
	base, sid := watchesFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{})
	w1 := findWatch(r, "w1")
	if w1.Generation != "g1" || w1.OwnerSessionID != "obs" || w1.VisibleSessionID != "worker" {
		t.Errorf("registration not surfaced: %+v", w1)
	}
	if w1.Target != "job:j1" || w1.SendTo != "obs" || w1.Condition != "output_match" {
		t.Errorf("registration config not surfaced: %+v", w1)
	}
	if !w1.Active {
		t.Error("w1 should be active (registered, not cleared)")
	}
}

func TestWatches_DroppedAndEvictedHaveTerminalAndReason(t *testing.T) {
	base, sid := watchesFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{})
	w1 := findWatch(r, "w1")
	var dropped, evicted *DeliveryView
	for i := range w1.Deliveries {
		switch w1.Deliveries[i].Terminal {
		case "dropped":
			dropped = &w1.Deliveries[i]
		case "evicted":
			evicted = &w1.Deliveries[i]
		}
	}
	if dropped == nil || dropped.DiagnosticReason != "send_to gone" {
		t.Errorf("dropped delivery missing/without reason: %+v", dropped)
	}
	if evicted == nil {
		t.Error("evicted delivery missing")
	}
}

func TestWatches_BreakerTelemetryFromStamps(t *testing.T) {
	base, sid := watchesFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{})
	w2 := findWatch(r, "w2")
	if w2 == nil {
		t.Fatal("w2 missing")
	}
	// The deepest stamped self-influence is the runaway drop's depth 8.
	if w2.MaxSelfInfluenceDepth != 8 {
		t.Errorf("MaxSelfInfluenceDepth = %d, want 8 (the runaway drop's stamp)", w2.MaxSelfInfluenceDepth)
	}
	if w2.RunawayDrops != 1 {
		t.Errorf("RunawayDrops = %d, want 1", w2.RunawayDrops)
	}
	// A healthy delivery carries no self-influence; the breaker stamps it 0.
	for _, d := range w2.Deliveries {
		if d.DeliveryID == "dh" && d.SelfInfluenceDepth != 0 {
			t.Errorf("healthy delivery dh has SelfInfluenceDepth = %d, want 0", d.SelfInfluenceDepth)
		}
	}
}

func TestWatches_HealthyWatchHasNoSelfInfluence(t *testing.T) {
	base, sid := watchesFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{})
	w1 := findWatch(r, "w1")
	if w1.MaxSelfInfluenceDepth != 0 {
		t.Errorf("w1 MaxSelfInfluenceDepth = %d, want 0", w1.MaxSelfInfluenceDepth)
	}
	if w1.RunawayDrops != 0 {
		t.Errorf("w1 RunawayDrops = %d, want 0", w1.RunawayDrops)
	}
}

func TestWatches_SelfLoopsOnlyFilter(t *testing.T) {
	base, sid := watchesFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{SelfLoopsOnly: true})
	if len(r.Watches) != 1 || r.Watches[0].WatchID != "w2" {
		t.Errorf("SelfLoopsOnly should yield only w2 (where the runaway fuse fired), got %d watches", len(r.Watches))
	}
	if r.Watches[0].RunawayDrops == 0 {
		t.Error("the filtered watch must have a runaway drop")
	}
}

func TestWatches_WatchIDFilter(t *testing.T) {
	base, sid := watchesFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{WatchID: "w1"})
	if len(r.Watches) != 1 || r.Watches[0].WatchID != "w1" {
		t.Errorf("WatchID filter should yield only w1, got %d watches", len(r.Watches))
	}
}

func TestRenderWatches_SurfacesCoalescingAndBreakerTelemetry(t *testing.T) {
	t.Parallel()
	base, sid := watchesFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatal(err)
	}
	out := RenderWatches(r)
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{name: "coalescing indicator", parts: []string{"coalescing collapsed"}},
		{name: "breaker telemetry", parts: []string{"breaker:", "FIRED", "runaway"}},
		{name: "distinct deliveries", parts: []string{"deliveries:", "3 distinct"}},
	} {
		if !renderedLineContainsAll(out, tc.parts...) {
			t.Errorf("render missing %s (%s on one line); got:\n%s", tc.name, strings.Join(tc.parts, " / "), out)
		}
	}
	w1 := watchViewByID(t, r, "w1")
	w2 := watchViewByID(t, r, "w2")
	if !w1.Coalesced {
		t.Fatalf("fixture w1 Coalesced = false, want true")
	}
	if w1.DistinctDeliveries == 0 {
		t.Fatalf("fixture w1 DistinctDeliveries = 0, want a delivery count to render")
	}
	if w2.RunawayDrops == 0 {
		t.Fatalf("fixture w2 RunawayDrops = 0, want the fired fuse")
	}
}

func watchViewByID(t *testing.T, r WatchReport, id string) WatchView {
	t.Helper()
	for _, w := range r.Watches {
		if w.WatchID == id {
			return w
		}
	}
	t.Fatalf("watch %q not found in report (%d watches)", id, len(r.Watches))
	return WatchView{}
}

func renderedLineContainsAll(output string, parts ...string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		matches := true
		for _, part := range parts {
			if !strings.Contains(line, part) {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func TestRenderWatches_EmptyReportReflectsFilter(t *testing.T) {
	t.Parallel()
	const selfLoopsMessage = "no watches where the runaway fuse fired (self-influence is bounded)"
	for filtered, want := range map[string]string{
		"":                    "no watches recorded",
		"self-loops":          selfLoopsMessage,
		"watch:w9":            "watch w9 not found in this session",
		"self-loops,watch:w9": selfLoopsMessage,
	} {
		if got := emptyWatchesMessage(filtered); got != want {
			t.Errorf("emptyWatchesMessage(%q) = %q, want %q", filtered, got, want)
		}
	}
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)
	var unfiltered string
	for _, tc := range []struct {
		name string
		opts WatchOpts
		want string
	}{
		{name: "unfiltered", opts: WatchOpts{}, want: "no watches recorded"},
		{name: "self-loops", opts: WatchOpts{SelfLoopsOnly: true}, want: selfLoopsMessage},
		{name: "missing watch", opts: WatchOpts{WatchID: "w9"}, want: "watch w9 not found in this session"},
		{name: "combined", opts: WatchOpts{SelfLoopsOnly: true, WatchID: "w9"}, want: selfLoopsMessage},
	} {
		r, err := Watches(t.Context(), base, sidA, tc.opts)
		if err != nil {
			t.Fatalf("Watches(%s): %v", tc.name, err)
		}
		if len(r.Watches) != 0 {
			t.Fatalf("Watches(%s) = %d watches, want none", tc.name, len(r.Watches))
		}
		out := RenderWatches(r)
		if !renderedLineContainsAll(out, tc.want) {
			t.Errorf("%s empty render missing %q; got:\n%s", tc.name, tc.want, out)
		}
		if tc.name == "unfiltered" {
			unfiltered = out
			continue
		}
		if out == unfiltered {
			t.Errorf("a %s empty result must not render like a session with no watches:\n%s", tc.name, unfiltered)
		}
	}
}

func TestFilterLabel(t *testing.T) {
	if got := filterLabel(WatchOpts{SelfLoopsOnly: true}); got != "self-loops" {
		t.Errorf("filterLabel(self-loops) = %q", got)
	}
	if got := filterLabel(WatchOpts{WatchID: "w1"}); got != "watch:w1" {
		t.Errorf("filterLabel(watch) = %q", got)
	}
	if got := filterLabel(WatchOpts{}); got != "" {
		t.Errorf("filterLabel(none) = %q", got)
	}
}

// A watch with no runaway drop under --self-loops must not read as "no watches
// recorded": w1 in the fixture never fired the fuse, so the filtered result is
// empty but the session clearly has watches.
func TestWatches_SelfLoopsEmptyMessageIsUnambiguous(t *testing.T) {
	base, sid := watchesFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{WatchID: "w1", SelfLoopsOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Watches) != 0 {
		t.Fatalf("w1 never fired the fuse, so --self-loops should drop it; got %d watches", len(r.Watches))
	}
	if r.Filtered != "self-loops,watch:w1" {
		t.Errorf("Filtered = %q, want the self-loops filter named so the empty result reads as filtered", r.Filtered)
	}
	if RenderWatches(r) == RenderWatches(WatchReport{SessionID: r.SessionID, JobsPath: r.JobsPath}) {
		t.Error("an empty --self-loops result must not render like a session with no watches")
	}
}

func TestWatches_HistoricalCallerTargetNormalizedToSelf(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidA
	writeSession(t, bucket, sid)
	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")

	writeJobsEvents(t, jobsPath, []jobstore.Event{
		{Kind: jobstore.EventWatchRegistered, WatchID: "w_caller", Watch: &jobstore.WatchEvent{
			Generation: "g1", OwnerSessionID: sid, VisibleSessionID: sid,
			Target: "caller", Condition: "assistant.message", ConfigHash: "cfg1"}},
	})

	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	w := findWatch(r, "w_caller")
	if w == nil {
		t.Fatal("w_caller missing from report")
	}
	if w.Target != "self" {
		t.Errorf("w.Target = %q, want %q", w.Target, "self")
	}
	out := RenderWatches(r)
	if !strings.Contains(out, "target=self") || strings.Contains(out, "target=caller") {
		t.Errorf("render output must contain target=self and not target=caller; got:\n%s", out)
	}
}

func TestWatches_TerminalCatchupRecordedInLog(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidA
	writeSession(t, bucket, sid)
	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")

	wKey := key("worker", "w_catchup", "job_term", "", "g1")
	writeJobsEvents(t, jobsPath, []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_term", Type: jobstore.JobShell, OwnerSessionID: sid},
		{Kind: jobstore.EventJobFinished, JobID: "job_term", Status: jobstore.StatusCompleted, Reason: "done"},
		{Kind: jobstore.EventWatchRegistered, WatchID: "w_catchup", Watch: &jobstore.WatchEvent{
			Generation: "g1", OwnerSessionID: sid, VisibleSessionID: sid,
			Target: "job_term", Condition: "output_match:ready", ConfigHash: "cfg1", Deliveries: 1}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w_catchup", WatchSend: &jobstore.WatchSendState{
			Key: wKey, DeliveryID: "d_catchup", TriggerIdentity: "job_term", TriggerReason: "output_match: ready"}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w_catchup", WatchSend: &jobstore.WatchSendState{
			Key: wKey, DeliveryID: "d_catchup", TriggerIdentity: "job_term", TriggerReason: "output_match: ready"}},
		{Kind: jobstore.EventWatchCleared, WatchID: "w_catchup", Watch: &jobstore.WatchEvent{
			Generation: "g1", EndReason: "completed"}},
	})

	r, err := Watches(t.Context(), base, sid, WatchOpts{WatchID: "w_catchup"})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	w := findWatch(r, "w_catchup")
	if w == nil {
		t.Fatal("w_catchup missing from report")
	}
	if w.DistinctDeliveries != 1 || w.Delivered != 1 {
		t.Errorf("w.DistinctDeliveries = %d, w.Delivered = %d, want 1/1", w.DistinctDeliveries, w.Delivered)
	}
}

// A terminal event kind with no short label is reported by its raw kind.
func TestTerminalKind_Default(t *testing.T) {
	if got := terminalKind(jobstore.EventKind("something_else")); got != "something_else" {
		t.Errorf("terminalKind fallback = %q, want the raw kind", got)
	}
}
