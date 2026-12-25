package jobstore

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/provenance"
)

// journalFixture is a journal that holds every event kind the store folds,
// together with the records and watch state those events fold to. The
// expectations are written out by hand, so they do not move when the fold does.
type journalFixture struct {
	events  []Event
	jobs    map[string]*JobRecord
	watches map[string]*WatchRecord
	pending map[WatchSendKey]*WatchSendState
}

func newJournalFixture() journalFixture {
	at := func(sec int) time.Time { return time.Unix(1_700_000_000+int64(sec), 0).UTC() }
	ptr := func(t time.Time) *time.Time { return &t }
	exit0, exit2 := 0, 2
	valid, invalid := true, false
	startLineage := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_a", WatchGeneration: "wg_a"}},
		Chain:     []provenance.Entry{{Kind: "job", JobID: "job_a", SessionID: "s_owner"}},
	}
	finishLineage := &provenance.Causal{
		FireKeys: []provenance.FireKey{{WatchID: "watch_a", WatchGeneration: "wg_a", DeliveryID: "wd_a"}},
	}
	notifyLineage := &provenance.Causal{SessionMessageIDs: []string{"msg_1"}}
	sendLineage := &provenance.Causal{Chain: []provenance.Entry{{Kind: "watch", WatchID: "watch_a"}}}

	keyOf := func(n string) WatchSendKey {
		return WatchSendKey{
			VisibleSessionID: "s_visible_" + n, WatchID: "watch_" + n, WatchTarget: "target_" + n,
			ResolvedWatchedIdentity: "identity_" + n, ResolvedSendTo: "send_to_" + n, WatchGeneration: "wg_" + n,
		}
	}
	fullSend := WatchSendState{
		Key: keyOf("full"), DeliveryID: "wd_full", UpdateSeq: 7, Frame: "frame text",
		TriggerIdentity: "trigger", TriggerReason: "matched", CoalescedCount: 3,
		ReceiverSessionID: "s_recv", ReceiverDelegateID: "d_recv", SourceDelegateID: "d_src",
		SourceDelegateGeneration: 9, StableReceiver: true, NotificationJobID: "job_a",
		DiagnosticReason: "diag", SelfInfluenceDepth: 2, CreatedAt: at(40), UpdatedAt: at(41),
		Provenance: sendLineage, EndNotice: true,
	}
	plainSend := func(n string, updateSeq uint64) *WatchSendState {
		return &WatchSendState{Key: keyOf(n), DeliveryID: "wd_" + n, UpdateSeq: updateSeq, CreatedAt: at(50), UpdatedAt: at(51)}
	}
	settle := func(kind EventKind, n string) Event {
		return Event{Kind: kind, TS: at(60), WatchSend: &WatchSendState{Key: keyOf(n), DeliveryID: "wd_" + n, UpdateSeq: 1}}
	}

	events := []Event{
		{
			Kind: EventJobStarted, TS: at(1), JobID: "job_a", Type: JobShell, Command: "make test",
			Background: true, Intent: "run the suite", Task: "task a", Description: "desc a",
			ParentSessionID: "s_parent", OwnerSessionID: "s_owner", VisibleToSession: "s_visible",
			ParentJobID: "job_parent", ParentDelegateID: "d_parent", OriginTurnID: "turn_1",
			OriginToolCallID: "call_1", OriginItemID: "item_1", StartedAt: ptr(at(2)),
			OutputPath: "/out/a.log", WorkingDir: "/work/a", ProcessGroupID: 4242,
			ProcessStartTime: ptr(at(3)), Provenance: startLineage,
		},
		{Kind: EventJobStarted, TS: at(4), JobID: "job_b", Type: JobShell, Command: "sleep 100"},
		{
			Kind: EventJobFinished, TS: at(5), JobID: "job_a", Status: StatusCompleted, Reason: "done",
			ExitCode: &exit0, EndedAt: ptr(at(6)), OutputBytes: 1234, TerminalGen: "tg_a",
			StructuredResult:      map[string]any{"answer": float64(42)},
			StructuredResultValid: &valid, Provenance: finishLineage,
		},
		{Kind: EventJobNotificationPending, TS: at(7), JobID: "job_a", TerminalGen: "tg_a", Provenance: notifyLineage},
		{Kind: EventJobNotificationDelivered, TS: at(8), JobID: "job_a", TerminalGen: "tg_a"},
		{Kind: EventJobStarted, TS: at(9), JobID: "job_c", Type: JobShell, Command: "false"},
		{
			Kind: EventJobFinished, TS: at(10), JobID: "job_c", Status: StatusFailed, Reason: "budget",
			ExhaustionBudget: "output", ExhaustionLimit: 5, ExitCode: &exit2, EndedAt: ptr(at(11)),
			OutputBytes: 77, TerminalGen: "tg_c", StructuredResultValid: &invalid,
			StructuredResultReason: "not json",
		},
		{Kind: EventJobNotificationPending, TS: at(12), JobID: "job_c", TerminalGen: "tg_c"},
		{Kind: EventJobNotificationConsumed, TS: at(13), JobID: "job_c", TerminalGen: "tg_c"},
		// A notification for another terminal generation leaves the record alone.
		{Kind: EventJobNotificationConsumed, TS: at(14), JobID: "job_b", TerminalGen: "tg_other"},
		{
			Kind: EventWatchRegistered, TS: at(20), WatchID: "watch_a",
			Watch: &WatchEvent{
				Generation: "wg_a", OwnerSessionID: "s_owner", VisibleSessionID: "s_visible",
				Target: "caller", SendTo: "s_send", ConfigHash: "hash_a", Condition: "exit 0", Deliveries: 1,
				Config: &WatchConfigSnapshot{
					HubRef: "hub_1", ReceiverSessionID: "s_recv", ReceiverDelegateID: "d_recv",
					Source: "delegate", SourceDelegateID: "d_src", SourceDelegateGeneration: 4,
					StableReceiver: true, Note: "remember",
				},
			},
		},
		{
			Kind: EventWatchRegistered, TS: at(21), WatchID: "watch_b",
			Watch: &WatchEvent{Generation: "wg_b", OwnerSessionID: "s_owner", VisibleSessionID: "s_visible", Target: "job_a", ConfigHash: "hash_b"},
		},
		{
			Kind: EventWatchCleared, TS: at(22), WatchID: "watch_b",
			Watch: &WatchEvent{Generation: "wg_b", EndReason: "target_finished", Deliveries: 3},
		},
		{Kind: EventWatchSendPending, TS: at(30), WatchSend: &fullSend},
		{Kind: EventWatchSendPending, TS: at(31), WatchSend: plainSend("delivered", 1)},
		{Kind: EventWatchSendPending, TS: at(32), WatchSend: plainSend("dropped", 1)},
		{Kind: EventWatchSendPending, TS: at(33), WatchSend: plainSend("evicted", 1)},
		{Kind: EventWatchSendPending, TS: at(34), WatchSend: plainSend("kept", 1)},
		settle(EventWatchSendDelivered, "delivered"),
		settle(EventWatchSendDropped, "dropped"),
		settle(EventWatchSendEvicted, "evicted"),
	}

	return journalFixture{
		events: events,
		jobs: map[string]*JobRecord{
			"job_a": {
				JobID: "job_a", Type: JobShell, Status: StatusCompleted, Reason: "done",
				Description: "desc a", Command: "make test", Intent: "run the suite", Background: true,
				WorkingDir: "/work/a", ProcessGroupID: 4242, ProcessStartTime: ptr(at(3)),
				Task: "task a", ParentSessionID: "s_parent", OwnerSessionID: "s_owner",
				VisibleToSession: "s_visible", ParentJobID: "job_parent", ParentDelegateID: "d_parent",
				OriginTurnID: "turn_1", OriginToolCallID: "call_1", OriginItemID: "item_1",
				StartedAt: at(2), EndedAt: ptr(at(6)), ExitCode: &exit0, OutputPath: "/out/a.log",
				OutputBytes: 1234, StructuredResult: map[string]any{"answer": float64(42)},
				StructuredResultValid: &valid, TerminalGen: "tg_a", NotifyState: NotifyDelivered,
				Provenance: finishLineage, NotificationProvenance: notifyLineage,
			},
			"job_b": {
				JobID: "job_b", Type: JobShell, Status: StatusRunning, Command: "sleep 100",
				NotifyState: NotifyNotArmed,
			},
			"job_c": {
				JobID: "job_c", Type: JobShell, Status: StatusFailed, Reason: "budget", Command: "false",
				ExhaustionBudget: "output", ExhaustionLimit: 5, ExitCode: &exit2, EndedAt: ptr(at(11)),
				OutputBytes: 77, StructuredResultValid: &invalid, StructuredResultReason: "not json",
				TerminalGen: "tg_c", NotifyState: NotifyConsumed,
			},
		},
		watches: map[string]*WatchRecord{
			"watch_a": {
				WatchID: "watch_a", HubRef: "hub_1", Generation: "wg_a", OwnerSessionID: "s_owner",
				VisibleSessionID: "s_visible", Target: "self", SendTo: "s_send", ConfigHash: "hash_a",
				Condition: "exit 0", Note: "remember", Deliveries: 1, Active: true, Source: "delegate",
				SourceDelegateID: "d_src", SourceDelegateGeneration: 4, StableReceiver: true,
				ReceiverSessionID: "s_recv", ReceiverDelegateID: "d_recv",
			},
			"watch_b": {
				WatchID: "watch_b", Generation: "wg_b", OwnerSessionID: "s_owner", VisibleSessionID: "s_visible",
				Target: "job_a", ConfigHash: "hash_b", Deliveries: 3, EndReason: "target_finished",
				EndedAt: at(22), EndedSeq: 1,
			},
		},
		pending: map[WatchSendKey]*WatchSendState{
			fullSend.Key:  &fullSend,
			keyOf("kept"): plainSend("kept", 1),
		},
	}
}

// appendInChunks writes events through Append and AppendBatch, so both write
// paths contribute to the journal under test.
func appendInChunks(t *testing.T, s *Store, events []Event) {
	t.Helper()
	for i := 0; i < len(events); {
		if i%3 == 0 {
			appendEvent(t, s, events[i])
			i++
			continue
		}
		end := min(i+3, len(events))
		if err := s.AppendBatch(events[i:end]); err != nil {
			t.Fatalf("append batch %d..%d: %v", i, end, err)
		}
		i = end
	}
}

func withSeqs(events []Event) []Event {
	out := append([]Event(nil), events...)
	for i := range out {
		out[i].Seq = int64(i + 1)
	}
	return out
}

// requireFixtureFold fails unless s holds exactly the journal and the folds the
// fixture describes.
func requireFixtureFold(t *testing.T, s *Store, fx journalFixture) {
	t.Helper()
	if got := readAllEvents(t, s); !reflect.DeepEqual(got, withSeqs(fx.events)) {
		t.Fatalf("events differ from what was appended:\n got  %+v\n want %+v", got, withSeqs(fx.events))
	}
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(jobs, fx.jobs) {
		t.Fatalf("job fold differs:\n got  %+v\n want %+v", jobs, fx.jobs)
	}
	ordered, err := loadOrderedForTest(s)
	if err != nil {
		t.Fatalf("loadOrderedForTest: %v", err)
	}
	if got := jobIDs(ordered); !reflect.DeepEqual(got, []string{"job_a", "job_b", "job_c"}) {
		t.Fatalf("ordered fold lists jobs %v, want append order", got)
	}
	watches, err := s.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if !reflect.DeepEqual(watches, fx.watches) {
		t.Fatalf("watch fold differs:\n got  %+v\n want %+v", watches, fx.watches)
	}
	sends, err := s.LoadWatchSends()
	if err != nil {
		t.Fatalf("LoadWatchSends: %v", err)
	}
	if !reflect.DeepEqual(sends.Pending, fx.pending) {
		t.Fatalf("pending watch sends differ:\n got  %+v\n want %+v", sends.Pending, fx.pending)
	}
}

func jobIDs(records []*JobRecord) []string {
	ids := make([]string, len(records))
	for i, r := range records {
		ids[i] = r.JobID
	}
	return ids
}

func TestStoreReopenKeepsEveryEventKindAndItsFold(t *testing.T) {
	fx := newJournalFixture()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendInChunks(t, s, fx.events)
	requireFixtureFold(t, s, fx) // the live store already agrees
	closeStore(t, s)

	reopened := openStore(t, path)
	defer closeStore(t, reopened)
	requireFixtureFold(t, reopened, fx)
}

func TestStoreReopenAfterTornTailKeepsFoldAndAcceptsAppend(t *testing.T) {
	for name, torn := range map[string]string{
		"object cut inside a value": `{"kind":"job_finished","job_id":"job_9","status":"comple`,
		"object cut after a key":    `{"seq":42,"kind":`,
		"started event cut":         `{"kind":"job_started","job_id":"job_9"`,
	} {
		t.Run(name, func(t *testing.T) {
			fx := newJournalFixture()
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			s := openStore(t, path)
			appendInChunks(t, s, fx.events)
			closeStore(t, s)
			intact, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read journal: %v", err)
			}

			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				t.Fatalf("open journal: %v", err)
			}
			if _, err := f.WriteString(torn); err != nil {
				t.Fatalf("write torn tail: %v", err)
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close journal: %v", err)
			}

			recovered := openStore(t, path)
			requireFixtureFold(t, recovered, fx)
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, intact) {
				t.Fatalf("journal after recovery = %q (err %v), want the intact prefix %q", got, err, intact)
			}

			later := Event{Kind: EventJobStarted, TS: time.Unix(1_700_001_000, 0).UTC(), JobID: "job_d", Type: JobShell, Command: "echo later"}
			appendEvent(t, recovered, later)
			closeStore(t, recovered)

			again := openStore(t, path)
			defer closeStore(t, again)
			want := append(withSeqs(fx.events), later)
			want[len(want)-1].Seq = int64(len(want))
			if got := readAllEvents(t, again); !reflect.DeepEqual(got, want) {
				t.Fatalf("events after the later append:\n got  %+v\n want %+v", got, want)
			}
			job, err := again.LoadJob("job_d")
			if err != nil || job == nil || job.Command != "echo later" {
				t.Fatalf("LoadJob(job_d) = %+v, %v; want the appended job", job, err)
			}
		})
	}
}
