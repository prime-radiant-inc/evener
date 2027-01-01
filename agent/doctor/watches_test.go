package doctor

import (
	"math/rand"
	"path/filepath"
	"reflect"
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

const (
	endNoticeWatchID = "watch_02wMz5TxvEMoJEDTDGOTa4"
	endNoticeJobID   = "job_02wMz5TxvEMoJEDTDGOTb4"
	endNoticeGen     = "wg_02wMz5TxvEMoJEDTDGOTc4"
	firedWatchID     = "watch_02wMz5TxvEMoJEDTDGOTa5"
	firedJobID       = "job_02wMz5TxvEMoJEDTDGOTb5"
	firedGen         = "wg_02wMz5TxvEMoJEDTDGOTc5"
	endNoticeReason  = "watch ended: " + endNoticeJobID +
		" is terminal (status=stopped reason=run_timeout output_bytes=0); condition never matched"
)

// endNoticeFixture reproduces what the runtime writes now that a watch which
// never fired says so before it ends: the end notice rides the send rail like
// any other frame (two pending lines, one delivered) and is marked as the
// teardown frame it is. Next to it sits a watch that actually matched, so the
// report has to tell the two apart instead of counting them the same.
func endNoticeFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	exitTimeout := -1

	endNoticeKey := jobstore.WatchSendKey{
		VisibleSessionID: sidA, WatchID: endNoticeWatchID, WatchTarget: endNoticeJobID,
		ResolvedWatchedIdentity: endNoticeJobID, ResolvedSendTo: "dlg_obs", WatchGeneration: endNoticeGen,
	}
	firedKey := jobstore.WatchSendKey{
		VisibleSessionID: sidA, WatchID: firedWatchID, WatchTarget: firedJobID,
		ResolvedWatchedIdentity: firedJobID, ResolvedSendTo: "dlg_obs", WatchGeneration: firedGen,
	}

	writeJobsEvents(t, filepath.Join(bucket, "sessions", sid, "jobs.jsonl"), []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: endNoticeJobID, Type: jobstore.JobShell,
			Command: "go test ./...", OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},
		{Kind: jobstore.EventJobFinished, JobID: endNoticeJobID, Status: jobstore.StatusStopped,
			Reason: "run_timeout", ExitCode: &exitTimeout, EndedAt: &jobEndedAt, OutputBytes: 0, TerminalGen: "tg_end"},
		{Kind: jobstore.EventWatchRegistered, WatchID: endNoticeWatchID, Watch: &jobstore.WatchEvent{
			Generation: endNoticeGen, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: endNoticeJobID, SendTo: "dlg_obs", Condition: "output_match: (FAIL|ok  |PASS)", ConfigHash: "cfg_end"}},
		{Kind: jobstore.EventWatchCleared, WatchID: endNoticeWatchID, Watch: &jobstore.WatchEvent{
			Generation: endNoticeGen, EndReason: "auto_removed_terminal"}},
		{Kind: jobstore.EventWatchSendPending, WatchID: endNoticeWatchID, WatchSend: &jobstore.WatchSendState{
			Key: endNoticeKey, DeliveryID: "wd_end", UpdateSeq: 1, EndNotice: true,
			TriggerIdentity: endNoticeJobID, TriggerReason: endNoticeReason}},
		{Kind: jobstore.EventWatchSendPending, WatchID: endNoticeWatchID, WatchSend: &jobstore.WatchSendState{
			Key: endNoticeKey, DeliveryID: "wd_end", UpdateSeq: 1, EndNotice: true,
			TriggerIdentity: endNoticeJobID, TriggerReason: endNoticeReason}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: endNoticeWatchID, WatchSend: &jobstore.WatchSendState{
			Key: endNoticeKey, DeliveryID: "wd_end", UpdateSeq: 1, EndNotice: true,
			TriggerIdentity: endNoticeJobID, TriggerReason: endNoticeReason}},

		{Kind: jobstore.EventJobStarted, JobID: firedJobID, Type: jobstore.JobShell,
			Command: "npm run dev", OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},
		{Kind: jobstore.EventWatchRegistered, WatchID: firedWatchID, Watch: &jobstore.WatchEvent{
			Generation: firedGen, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: firedJobID, SendTo: "dlg_obs", Condition: "output_match: ready", ConfigHash: "cfg_fired"}},
		{Kind: jobstore.EventWatchSendPending, WatchID: firedWatchID, WatchSend: &jobstore.WatchSendState{
			Key: firedKey, DeliveryID: "wd_fired", UpdateSeq: 1,
			TriggerIdentity: firedJobID, TriggerReason: "output_match: server ready"}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: firedWatchID, WatchSend: &jobstore.WatchSendState{
			Key: firedKey, DeliveryID: "wd_fired", UpdateSeq: 1,
			TriggerIdentity: firedJobID, TriggerReason: "output_match: server ready"}},
	})
	return base, sid
}

// The zero that started the 2026-07-31 diagnosis has to survive the end notice.
// "deliveries" answers "did this watch's condition ever produce anything", and a
// teardown frame the watch sent to say the condition NEVER matched must not be
// the thing that makes the answer look like yes.
func TestWatches_EndNoticeIsNotCountedAsADelivery(t *testing.T) {
	base, sid := endNoticeFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}

	w := findWatch(r, endNoticeWatchID)
	if w == nil {
		t.Fatalf("%s missing from report", endNoticeWatchID)
	}
	if w.DistinctDeliveries != 0 {
		t.Errorf("DistinctDeliveries = %d, want 0 — the watch never fired", w.DistinctDeliveries)
	}
	if w.Delivered != 0 {
		t.Errorf("Delivered = %d, want 0 — the only settled frame is the end notice", w.Delivered)
	}
	if w.EndNotices != 1 {
		t.Errorf("EndNotices = %d, want 1", w.EndNotices)
	}
	if w.PendingLines != 2 {
		t.Errorf("PendingLines = %d, want 2 (the raw pending events are unchanged)", w.PendingLines)
	}
	if len(w.Deliveries) != 1 || !w.Deliveries[0].EndNotice {
		t.Fatalf("delivery list = %+v, want the end notice kept as evidence and marked", w.Deliveries)
	}
	if w.Deliveries[0].Terminal != "delivered" {
		t.Errorf("end notice terminal = %q, want delivered", w.Deliveries[0].Terminal)
	}

	fired := findWatch(r, firedWatchID)
	if fired == nil {
		t.Fatalf("%s missing from report", firedWatchID)
	}
	if fired.DistinctDeliveries != 1 || fired.Delivered != 1 {
		t.Errorf("fired watch = %d distinct / %d delivered, want 1/1", fired.DistinctDeliveries, fired.Delivered)
	}
	if fired.EndNotices != 0 {
		t.Errorf("fired watch EndNotices = %d, want 0", fired.EndNotices)
	}
}

// The summary-by-default view is what the doctoring workflow reads first, so the
// distinction has to be legible there and not only in the verbose delivery list.
func TestWatches_RenderSeparatesEndNoticeFromDeliveries(t *testing.T) {
	base, sid := endNoticeFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{WatchID: endNoticeWatchID})
	out := RenderWatches(r)

	for _, want := range []string{
		"(ended: auto_removed_terminal)",
		"deliveries: 0 distinct",
		"end notices: 1",
		"[end notice]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "deliveries: 1 distinct") {
		t.Errorf("render counts the end notice as a delivery; got:\n%s", out)
	}
}

const (
	receiverWatchID  = "watch_02wMz5TxvEMoJEDTDGOTa4"
	ownWatchID       = "watch_02wMz5TxvEMoJEDTDGOTa5"
	receiverJobID    = "job_02wMz5TxvEMoJEDTDGOTb3"
	receiverSession  = "01SESSIONOBSERVER00000000"
	receiverDelegate = "dlg_02wMz5TxvEMoJEDTDGOTd1"
)

// receiverWatchFixture puts the two shapes side by side that owner/visible alone
// cannot tell apart: a cross-session receiver watch, installed on the OWNER's
// manager so both session fields name the owner, and the owner's own watch on
// the same job.
func receiverWatchFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)

	writeJobsEvents(t, filepath.Join(bucket, "sessions", sid, "jobs.jsonl"), []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: receiverJobID, Type: jobstore.JobShell,
			Command: "npm run dev", OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},

		{Kind: jobstore.EventWatchRegistered, WatchID: receiverWatchID, Watch: &jobstore.WatchEvent{
			Generation: watchGenerationID, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: receiverJobID, Condition: "output_match:ready", ConfigHash: "cfg4",
			Config: &jobstore.WatchConfigSnapshot{
				Target: receiverJobID, OutputMatch: "ready",
				ReceiverSessionID: receiverSession, ReceiverDelegateID: receiverDelegate}}},

		{Kind: jobstore.EventWatchRegistered, WatchID: ownWatchID, Watch: &jobstore.WatchEvent{
			Generation: watchGenerationID, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: receiverJobID, Condition: "output_match:ready", ConfigHash: "cfg5",
			Config: &jobstore.WatchConfigSnapshot{Target: receiverJobID, OutputMatch: "ready"}}},
	})
	return base, sid
}

// Receiver identity is reported on cross-session watches and rendered only
// when present.
func TestWatches_ReceiverIdentityAndRender(t *testing.T) {
	base, sid := receiverWatchFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	receiver := findWatch(r, receiverWatchID)
	if receiver == nil || receiver.ReceiverSessionID != receiverSession || receiver.ReceiverDelegateID != receiverDelegate {
		t.Fatalf("receiver watch = %+v, want receiver %q/%q", receiver, receiverSession, receiverDelegate)
	}
	own := findWatch(r, ownWatchID)
	if own == nil || own.ReceiverSessionID != "" || own.ReceiverDelegateID != "" {
		t.Fatalf("owner watch = %+v, want empty receiver", own)
	}
	recOnly, err := Watches(t.Context(), base, sid, WatchOpts{WatchID: receiverWatchID})
	if err != nil {
		t.Fatalf("Watches(receiver): %v", err)
	}
	out := RenderWatches(recOnly)
	for _, want := range []string{"receiver session=" + receiverSession, "receiver delegate=" + receiverDelegate} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; got:\n%s", want, out)
		}
	}
	ownOnly, err := Watches(t.Context(), base, sid, WatchOpts{WatchID: ownWatchID})
	if err != nil {
		t.Fatalf("Watches(own): %v", err)
	}
	if ownOut := RenderWatches(ownOnly); strings.Contains(ownOut, "receiver") {
		t.Errorf("owner watch render mentions a receiver; got:\n%s", ownOut)
	}
}

// multiPassWatchReport is the watch report as it was built before the single
// pass: jobstore's own watch, watch-send, and job folds, then a raw scan of the
// settled watch sends, then a second pair of folds for the legacy-failure
// scan. It is the differential oracle: the single-pass report must be
// DeepEqual-identical on every journal shape.
func multiPassWatchReport(paths Paths, events []jobstore.Event, opts WatchOpts) WatchReport {
	registry := jobstore.FoldWatches(events)
	pending := jobstore.FoldWatchSends(events).Pending
	jobs := jobstore.Fold(events)

	terminals := map[string]map[string]settledDelivery{} // watchID -> deliveryID -> settled
	pendingLines := map[string]int{}
	stillPending := map[string]int{}

	for key := range pending {
		stillPending[key.WatchID]++
	}
	for _, e := range events {
		if e.WatchSend == nil {
			continue
		}
		wID := e.WatchSend.Key.WatchID
		switch e.Kind {
		case jobstore.EventWatchSendPending:
			pendingLines[wID]++
		case jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted:
			byID := terminals[wID]
			if byID == nil {
				byID = map[string]settledDelivery{}
				terminals[wID] = byID
			}
			id := e.WatchSend.DeliveryID
			if prev, ok := byID[id]; !ok || e.Seq > prev.ev.Seq {
				byID[id] = settledDelivery{ev: e, kind: terminalKind(e.Kind)}
			}
		}
	}

	report := WatchReport{SessionID: paths.SessionID, JobsPath: paths.JobsPath, Watches: []WatchView{}}
	report.Filtered = filterLabel(opts)
	for _, wID := range orderedWatchIDs(registry, terminals) {
		if opts.WatchID != "" && wID != opts.WatchID {
			continue
		}
		view := buildWatchView(wID, registry[wID], terminals[wID], pendingLines[wID], stillPending[wID])
		attachTargetJob(&view, jobs)
		if opts.SelfLoopsOnly && view.RunawayDrops == 0 {
			continue
		}
		report.Watches = append(report.Watches, view)
	}
	report.Failures = legacyDelegateFailures(events)
	return report
}

func watchDifferentialEvents() []jobstore.Event {
	kW1 := key("worker", "w1", "job:j1", "obs", "g1")
	kW1b := key("worker", "w1", "job:j2", "obs", "g1")
	kW2 := key("worker", "w2", "job:j9", "obs", "g2")
	kW2b := key("worker", "w2", "job:j8", "obs", "g2")
	kW3 := key("worker", "w3", "job:j3", "obs", "g3")
	legacyKey := key("worker", "wlegacy", "job_j_dlg", "obs", "gL")
	return []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_j_dlg", Type: "delegate", Status: jobstore.StatusRunning},
		{Kind: jobstore.EventJobStarted, JobID: "job_j1", Type: "shell", Status: jobstore.StatusRunning},
		{Kind: jobstore.EventJobFinished, JobID: "job_j1", Status: jobstore.StatusCompleted},
		{Kind: jobstore.EventWatchRegistered, WatchID: "w1", Watch: &jobstore.WatchEvent{
			Generation: "g1", OwnerSessionID: "obs", VisibleSessionID: "worker",
			Target: "job:j1", SendTo: "obs", Condition: "output_match", ConfigHash: "cfg1"}},
		{Kind: jobstore.EventWatchRegistered, WatchID: "w2", Watch: &jobstore.WatchEvent{
			Generation: "g2", OwnerSessionID: "obs", VisibleSessionID: "worker",
			Target: "caller", SendTo: "obs", ConfigHash: "cfg2",
			Config: &jobstore.WatchConfigSnapshot{ReceiverSessionID: "recv", ReceiverDelegateID: "dlg"}}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1, DeliveryID: "d1", UpdateSeq: 2}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1, DeliveryID: "d1", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w1", WatchSend: &jobstore.WatchSendState{
			Key: kW1, DeliveryID: "d1", UpdateSeq: 2, CoalescedCount: 2, Provenance: ownStamp("w1", "g1", "d1")}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1b, DeliveryID: "d2", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w1", WatchSend: &jobstore.WatchSendState{Key: kW1b, DeliveryID: "d2", UpdateSeq: 3}},
		{Kind: jobstore.EventWatchSendDropped, WatchID: "w2", WatchSend: &jobstore.WatchSendState{
			Key: kW2, DeliveryID: "d3", UpdateSeq: 1, DiagnosticReason: "runaway", SelfInfluenceDepth: 6}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w2", WatchSend: &jobstore.WatchSendState{Key: kW2b, DeliveryID: "d4", UpdateSeq: 4}},
		{Kind: jobstore.EventWatchSendEvicted, WatchID: "w2", WatchSend: &jobstore.WatchSendState{Key: kW2b, DeliveryID: "d4", UpdateSeq: 4}},
		{Kind: jobstore.EventWatchSendEvicted, WatchID: "w2", WatchSend: &jobstore.WatchSendState{Key: kW2b, DeliveryID: "d4", UpdateSeq: 9}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w2", WatchSend: &jobstore.WatchSendState{Key: kW2b, DeliveryID: "d5", UpdateSeq: 2}},
		{Kind: jobstore.EventWatchSendDelivered, WatchID: "w2", WatchSend: &jobstore.WatchSendState{
			Key: kW2b, DeliveryID: "d5", UpdateSeq: 2, EndNotice: true}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "w3", WatchSend: &jobstore.WatchSendState{Key: kW3, DeliveryID: "d6", UpdateSeq: 1}},
		{Kind: jobstore.EventWatchRegistered, WatchID: "w3", Watch: &jobstore.WatchEvent{
			Generation: "g3", OwnerSessionID: "obs", VisibleSessionID: "worker",
			Target: "job:j3", SendTo: "obs", ConfigHash: "cfg3"}},
		{Kind: jobstore.EventWatchCleared, WatchID: "w3", Watch: &jobstore.WatchEvent{Generation: "g3", EndReason: "done"}},
		{Kind: jobstore.EventWatchCleared, WatchID: "w1", Watch: &jobstore.WatchEvent{Generation: "stale", EndReason: "ignored"}},
		{Kind: jobstore.EventWatchRegistered, WatchID: "wlegacy", Watch: &jobstore.WatchEvent{
			Generation: "gL", OwnerSessionID: "obs", VisibleSessionID: "worker",
			Target: "job:job_j_dlg", SendTo: "obs", ConfigHash: "cfgL"}},
		{Kind: jobstore.EventWatchSendPending, WatchID: "wlegacy", WatchSend: &jobstore.WatchSendState{Key: legacyKey, DeliveryID: "d7", UpdateSeq: 1}},
	}
}

func TestBuildWatchReportSinglePassMatchesMultiPass(t *testing.T) {
	t.Parallel()
	paths := Paths{SessionID: "sid", JobsPath: "/tmp/jobs.jsonl"}
	base := watchDifferentialEvents()
	shapes := map[string][]jobstore.Event{
		"empty": nil,
		"ascending": func() []jobstore.Event {
			evs := append([]jobstore.Event(nil), base...)
			for i := range evs {
				evs[i].Seq = int64(i)
			}
			return evs
		}(),
		"shuffled": func() []jobstore.Event {
			evs := append([]jobstore.Event(nil), base...)
			rng := rand.New(rand.NewSource(7))
			rng.Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
			for i := range evs {
				evs[i].Seq = int64(i)
			}
			return evs
		}(),
	}
	opts := []WatchOpts{{}, {WatchID: "w1"}, {SelfLoopsOnly: true}, {WatchID: "absent"}, {WatchID: "w2", SelfLoopsOnly: true}}
	for name, events := range shapes {
		for _, opt := range opts {
			got := buildWatchReport(paths, events, opt)
			want := multiPassWatchReport(paths, events, opt)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s %+v: single-pass report differs from multi-pass\n got: %#v\nwant: %#v", name, opt, got, want)
			}
		}
	}
}

func TestBuildWatchReportSinglePassMatchesMultiPassUnderPermutation(t *testing.T) {
	t.Parallel()
	paths := Paths{SessionID: "sid", JobsPath: "/tmp/jobs.jsonl"}
	base := watchDifferentialEvents()
	for i := range base {
		base[i].Seq = int64(i)
	}
	rng := rand.New(rand.NewSource(11))
	for round := range 200 {
		evs := append([]jobstore.Event(nil), base...)
		rng.Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
		// Hand out ascending seqs in the shuffled order, so stale updates and
		// superseded watch generations land in different positions every round.
		offset := rng.Intn(3)
		for i := range evs {
			evs[i].Seq = int64(i + offset)
		}
		opt := WatchOpts{WatchID: []string{"", "w1", "w2", "w3"}[rng.Intn(4)], SelfLoopsOnly: rng.Intn(2) == 0}
		got := buildWatchReport(paths, evs, opt)
		want := multiPassWatchReport(paths, evs, opt)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d: single-pass report differs from multi-pass\n got: %#v\nwant: %#v", round, got, want)
		}
	}
}

const (
	targetJobWatchID  = "watch_02wMz5TxvEMoJEDTDGOTa1"
	orphanWatchID     = "watch_02wMz5TxvEMoJEDTDGOTa2"
	sessionWatchID    = "watch_02wMz5TxvEMoJEDTDGOTa3"
	watchedJobID      = "job_02wMz5TxvEMoJEDTDGOTb1"
	unrecordedJobID   = "job_02wMz5TxvEMoJEDTDGOTb2"
	watchGenerationID = "wg_02wMz5TxvEMoJEDTDGOTc1"
)

// targetJobFixture reproduces the 2026-07-31 diagnosis shape: a watch on a job
// that was ALREADY stopped by the run timeout with zero output bytes, so its
// output_match condition could never match. It ends unfired
// (auto_removed_terminal) with no deliveries at all. Alongside it sit the two
// other target shapes: a watch on a job this log never recorded, and a watch on
// the session itself (target "caller"), which has no job to join.
func targetJobFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	exitTimeout := -1

	writeJobsEvents(t, filepath.Join(bucket, "sessions", sid, "jobs.jsonl"), []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: watchedJobID, Type: jobstore.JobShell,
			Command: "npm run dev", OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},
		{Kind: jobstore.EventJobFinished, JobID: watchedJobID, Status: jobstore.StatusStopped,
			Reason: "run_timeout", ExitCode: &exitTimeout, EndedAt: &jobEndedAt, OutputBytes: 0, TerminalGen: "tg1"},

		{Kind: jobstore.EventWatchRegistered, WatchID: targetJobWatchID, Watch: &jobstore.WatchEvent{
			Generation: watchGenerationID, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: watchedJobID, SendTo: "caller", Condition: "output_match:ready", ConfigHash: "cfg1"}},
		{Kind: jobstore.EventWatchCleared, WatchID: targetJobWatchID, Watch: &jobstore.WatchEvent{
			Generation: watchGenerationID, EndReason: "auto_removed_terminal"}},

		{Kind: jobstore.EventWatchRegistered, WatchID: orphanWatchID, Watch: &jobstore.WatchEvent{
			Generation: watchGenerationID, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: unrecordedJobID, SendTo: "caller", Condition: "output_match:ready", ConfigHash: "cfg2"}},

		{Kind: jobstore.EventWatchRegistered, WatchID: sessionWatchID, Watch: &jobstore.WatchEvent{
			Generation: watchGenerationID, OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: "caller", SendTo: "caller", Condition: "assistant.message", ConfigHash: "cfg3"}},
	})
	return base, sid
}

// "Why didn't my watch fire": the answer is the target job's state, and it must
// be readable from the watch row itself.
func TestWatches_TargetJobStateJoined(t *testing.T) {
	base, sid := targetJobFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	w := findWatch(r, targetJobWatchID)
	if w == nil {
		t.Fatalf("%s missing from report", targetJobWatchID)
	}
	if w.TargetJob == nil {
		t.Fatal("watch row carries no target job state — the answer to 'why didn't it fire' is missing")
	}
	if w.TargetJobMissing {
		t.Error("TargetJobMissing set for a target job this log DOES record")
	}
	if w.TargetJob.JobID != watchedJobID {
		t.Errorf("TargetJob.JobID = %q, want %q", w.TargetJob.JobID, watchedJobID)
	}
	if w.TargetJob.Status != "stopped" || w.TargetJob.Reason != "run_timeout" {
		t.Errorf("target job status/reason = %q/%q, want stopped/run_timeout", w.TargetJob.Status, w.TargetJob.Reason)
	}
	if w.TargetJob.ExitCode == nil || *w.TargetJob.ExitCode != -1 {
		t.Errorf("target job ExitCode = %v, want -1", w.TargetJob.ExitCode)
	}
	if w.TargetJob.OutputBytes != 0 {
		t.Errorf("target job OutputBytes = %d, want 0", w.TargetJob.OutputBytes)
	}
}

// The whole story in one block: ended unfired, zero deliveries, because the
// target was already dead and produced nothing to match.
func TestWatches_RenderTellsTheUnfiredStory(t *testing.T) {
	base, sid := targetJobFixture(t)
	r, _ := Watches(t.Context(), base, sid, WatchOpts{WatchID: targetJobWatchID})
	out := RenderWatches(r)

	for _, want := range []string{
		"(ended: auto_removed_terminal)",
		"condition=output_match:ready",
		"target job: status=stopped  reason=run_timeout  exit=-1  output_bytes=0",
		"deliveries: 0 distinct",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; got:\n%s", want, out)
		}
	}
}

// A target job this session's log never recorded is reported as exactly that —
// never guessed at, and never crashed on.
func TestWatches_TargetJobAbsentIsHonest(t *testing.T) {
	base, sid := targetJobFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{WatchID: orphanWatchID})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	w := findWatch(r, orphanWatchID)
	if w == nil {
		t.Fatalf("%s missing from report", orphanWatchID)
	}
	if w.TargetJob != nil {
		t.Errorf("TargetJob = %+v, want nil for a job absent from jobs.jsonl", w.TargetJob)
	}
	if !w.TargetJobMissing {
		t.Error("TargetJobMissing should mark a job target this log does not record")
	}
	out := RenderWatches(r)
	if !strings.Contains(out, "target job: not recorded in this session's jobs.jsonl") {
		t.Errorf("render should say the target job is unrecorded; got:\n%s", out)
	}
}

// A watch on the session (target "caller") has no target job at all: neither a
// joined state nor a missing-job claim.
func TestWatches_SessionTargetHasNoTargetJob(t *testing.T) {
	base, sid := targetJobFixture(t)
	r, err := Watches(t.Context(), base, sid, WatchOpts{WatchID: sessionWatchID})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	w := findWatch(r, sessionWatchID)
	if w == nil {
		t.Fatalf("%s missing from report", sessionWatchID)
	}
	if w.TargetJob != nil || w.TargetJobMissing {
		t.Errorf("session-target watch claims a target job: TargetJob=%+v missing=%t", w.TargetJob, w.TargetJobMissing)
	}
	if out := RenderWatches(r); strings.Contains(out, "target job:") {
		t.Errorf("session-target watch should render no target-job line; got:\n%s", out)
	}
}
