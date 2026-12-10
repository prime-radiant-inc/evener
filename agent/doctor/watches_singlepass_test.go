package doctor

import (
	"math/rand"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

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
