package jobstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/fuzz/aliascheck"
	"primeradiant.com/evener/identifier"
)

func ev(kind EventKind, seq int64, jobID string, mut func(*Event)) Event {
	e := Event{Kind: kind, Seq: seq, TS: time.Unix(seq, 0).UTC(), JobID: jobID}
	if mut != nil {
		mut(&e)
	}
	return e
}

func TestFoldBuildsRunningShellRecord(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.Command = "npm run dev"
			e.Description = "dev server"
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
			e.WorkingDir = "/repo/worktrees/lane"
		}),
	}
	recs := Fold(events)
	r := recs["job_A"]
	if r == nil {
		t.Fatal("expected record for job_A")
	}
	if r.Status != StatusRunning {
		t.Errorf("status = %q, want running", r.Status)
	}
	if r.Command != "npm run dev" || r.Description != "dev server" {
		t.Errorf("command/description not folded: %+v", r)
	}
	if r.WorkingDir != "/repo/worktrees/lane" {
		t.Errorf("working dir = %q, want folded launch workdir", r.WorkingDir)
	}
	if r.NotifyState != NotifyNotArmed {
		t.Errorf("notify state = %q, want not_armed", r.NotifyState)
	}
}

func TestFoldIgnoresWatchSendEventsForJobRecords(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	key := WatchSendKey{
		VisibleSessionID:        "root",
		WatchTarget:             "job_A",
		ResolvedWatchedIdentity: "job_A",
		ResolvedSendTo:          "job_sidecar",
		WatchGeneration:         "wg_1",
	}
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		{Kind: EventWatchSendPending, Seq: 2, WatchSend: &WatchSendState{Key: key, DeliveryID: "d1", Frame: "pending"}},
	}

	recs := Fold(events)
	if _, ok := recs[""]; ok {
		t.Fatalf("watch-send event created blank job record: %+v", recs[""])
	}
	if recs["job_A"] == nil {
		t.Fatal("normal job record missing")
	}
}

func TestFoldAppliesOutputPathFromStarted(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.Task = "summarize"
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
			e.OutputPath = "/tmp/evener/jobs/job_A.log"
		}),
	}
	r := Fold(events)["job_A"]
	if r.OutputPath != "/tmp/evener/jobs/job_A.log" {
		t.Errorf("output_path = %q, want /tmp/evener/jobs/job_A.log", r.OutputPath)
	}
}

func TestFoldWatchesUpsertsByConfigHashAndClearsByID(t *testing.T) {
	events := []Event{
		ev(EventWatchRegistered, 1, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{
				Generation:       "wg_1",
				OwnerSessionID:   "owner",
				VisibleSessionID: "owner",
				Target:           "job_1",
				SendTo:           "dlg_obs",
				ConfigHash:       "hash_A",
				Condition:        "events: [communicate]",
			}
		}),
		ev(EventWatchRegistered, 2, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{
				Generation:       "wg_1",
				OwnerSessionID:   "owner",
				VisibleSessionID: "owner",
				Target:           "job_1",
				SendTo:           "dlg_obs",
				ConfigHash:       "hash_A",
				Condition:        "events: [communicate]",
			}
		}),
		ev(EventWatchCleared, 3, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_1", EndReason: "cleared"}
		}),
	}

	watches := FoldWatches(events)
	w := watches["watch_A"]
	if w == nil {
		t.Fatal("watch_A missing")
	}
	if w.Active || w.EndReason != "cleared" || w.Target != "job_1" || w.SendTo != "dlg_obs" {
		t.Fatalf("watch = %+v, want inactive cleared registry row", w)
	}
}

func TestFoldWatchesRejectsStaleClearGeneration(t *testing.T) {
	events := []Event{
		ev(EventWatchRegistered, 1, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_2", OwnerSessionID: "owner", VisibleSessionID: "owner", Target: "job_1", ConfigHash: "hash_2"}
		}),
		ev(EventWatchCleared, 2, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_1", EndReason: "cleared"}
		}),
	}

	w := FoldWatches(events)["watch_A"]
	if w == nil || !w.Active || w.Generation != "wg_2" {
		t.Fatalf("watch = %+v, want stale clear ignored", w)
	}
}

func TestFoldWatchesRejectsInvalidRegistrationAndEmptyClearGeneration(t *testing.T) {
	events := []Event{
		ev(EventWatchRegistered, 1, "", func(e *Event) {
			e.WatchID = "watch_missing_target"
			e.Watch = &WatchEvent{Generation: "wg_1", OwnerSessionID: "owner", VisibleSessionID: "owner", ConfigHash: "hash_1"}
		}),
		ev(EventWatchRegistered, 2, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_1", OwnerSessionID: "owner", VisibleSessionID: "owner", Target: "job_1", ConfigHash: "hash_1"}
		}),
		ev(EventWatchCleared, 3, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{EndReason: "cleared"}
		}),
	}

	watches := FoldWatches(events)
	if watches["watch_missing_target"] != nil {
		t.Fatalf("invalid registration folded into active registry: %+v", watches["watch_missing_target"])
	}
	w := watches["watch_A"]
	if w == nil || !w.Active {
		t.Fatalf("watch_A = %+v, want active because empty clear generation is ignored", w)
	}
}

func TestFoldWatchesPreservesFirstClearReason(t *testing.T) {
	events := []Event{
		ev(EventWatchRegistered, 1, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_1", OwnerSessionID: "owner", VisibleSessionID: "owner", Target: "job_1", ConfigHash: "hash_1"}
		}),
		ev(EventWatchCleared, 2, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_1", EndReason: "auto_removed_terminal"}
		}),
		ev(EventWatchCleared, 3, "", func(e *Event) {
			e.WatchID = "watch_A"
			e.Watch = &WatchEvent{Generation: "wg_1", EndReason: "cleared"}
		}),
	}

	w := FoldWatches(events)["watch_A"]
	if w == nil || w.Active || w.EndReason != "auto_removed_terminal" {
		t.Fatalf("watch = %+v, want first clear reason preserved", w)
	}
}

func TestFoldStructuredResultReasonOnlyForInvalidStructuredResult(t *testing.T) {
	valid := true
	events := []Event{
		ev(EventJobFinished, 1, "job_valid", func(e *Event) {
			e.Status = StatusCompleted
			e.StructuredResultValid = &valid
			e.StructuredResultReason = "schema_result_missing"
		}),
		ev(EventJobFinished, 1, "job_unspecified", func(e *Event) {
			e.Status = StatusCompleted
			e.StructuredResultReason = "schema_result_missing"
		}),
	}
	recs := Fold(events)
	if recs["job_valid"].StructuredResultReason != "" {
		t.Fatalf("valid structured result folded reason %q", recs["job_valid"].StructuredResultReason)
	}
	if recs["job_unspecified"].StructuredResultReason != "" {
		t.Fatalf("unspecified structured result folded reason %q", recs["job_unspecified"].StructuredResultReason)
	}
}

func TestFoldAppliesFinishAndKeepsFirstGeneration(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	end := time.Unix(2, 0).UTC()
	code := 0
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) {
			valid := true
			e.Status = StatusCompleted
			e.Reason = "exit_zero"
			e.ExitCode = &code
			e.EndedAt = &end
			e.OutputBytes = 2048
			e.StructuredResult = map[string]any{"summary": "done"}
			e.StructuredResultValid = &valid
			e.TerminalGen = "GEN1"
		}),
		// A duplicate reconstructed terminal write must NOT replace the generation.
		ev(EventJobFinished, 3, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN2"
		}),
	}
	r := Fold(events)["job_A"]
	if r.Status != StatusCompleted || r.Reason != "exit_zero" {
		t.Errorf("finish not folded: %+v", r)
	}
	if r.OutputBytes != 2048 || r.ExitCode == nil || *r.ExitCode != 0 {
		t.Errorf("finish payload not folded: %+v", r)
	}
	structured, ok := r.StructuredResult.(map[string]any)
	if !ok || structured["summary"] != "done" {
		t.Errorf("structured result = %+v, want summary=done", r.StructuredResult)
	}
	if r.StructuredResultValid == nil || !*r.StructuredResultValid {
		t.Errorf("structured_result_valid = %v, want true", r.StructuredResultValid)
	}
	if r.TerminalGen != "GEN1" {
		t.Errorf("terminal_generation = %q, want GEN1 (first wins)", r.TerminalGen)
	}
}

// TestFoldStatusFromMalformedFinishTracksTheSupplyingEvent pins the flag to the
// event that actually supplied the current status. A finish that declares no
// status marks the record; a later start that FILLS that empty status makes the
// status the start's, so the flag must clear — otherwise the record keeps
// claiming its "running" came from an end that named no end. A start that
// leaves a finish-supplied status in place changes nothing, so the flag stays.
func TestFoldStatusFromMalformedFinishTracksTheSupplyingEvent(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	cases := map[string]struct {
		events []Event
		want   bool
		status Status
	}{
		"a start fills the empty status and clears the flag": {
			events: []Event{
				ev(EventJobFinished, 1, "job_A", func(e *Event) { e.TerminalGen = "GEN1" }),
				ev(EventJobStarted, 2, "job_A", func(e *Event) {
					e.Type = JobShell
					e.StartedAt = &start
				}),
			},
			want:   false,
			status: StatusRunning,
		},
		"a start leaves the finish-supplied status and keeps the flag": {
			events: []Event{
				ev(EventJobFinished, 1, "job_A", func(e *Event) {
					e.Status = StatusRunning
					e.TerminalGen = "GEN1"
				}),
				ev(EventJobStarted, 2, "job_A", func(e *Event) {
					e.Type = JobShell
					e.StartedAt = &start
				}),
			},
			want:   true,
			status: StatusRunning,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := Fold(tc.events)["job_A"]
			if r == nil {
				t.Fatal("no record folded")
			}
			if r.Status != tc.status {
				t.Fatalf("Status = %q, want %q", r.Status, tc.status)
			}
			if r.StatusFromMalformedFinish != tc.want {
				t.Fatalf("StatusFromMalformedFinish = %t, want %t", r.StatusFromMalformedFinish, tc.want)
			}
		})
	}
}

func TestFold_ExhaustedPreservesBudgetMetadataAndFirstTerminalWins(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) {
			e.Status = StatusExhausted
			e.Reason = "delegate_turn_budget_exhausted"
			e.TerminalGen = "GEN1"
			e.ExhaustionBudget = "max_turns"
			e.ExhaustionLimit = 500
		}),
	}

	r := Fold(events)["job_A"]
	if r.Status != StatusExhausted || r.Reason != "delegate_turn_budget_exhausted" {
		t.Fatalf("exhausted terminal state not folded: %+v", r)
	}
	if r.TerminalGen != "GEN1" {
		t.Fatalf("terminal_generation = %q, want GEN1", r.TerminalGen)
	}
	if r.ExhaustionBudget != "max_turns" || r.ExhaustionLimit != 500 {
		t.Fatalf("exhaustion metadata = (%q, %d), want (max_turns, 500)", r.ExhaustionBudget, r.ExhaustionLimit)
	}
	events = append(events, ev(EventJobFinished, 3, "job_A", func(e *Event) {
		e.Status = StatusCompleted
		e.Reason = "completed_later"
		e.TerminalGen = "GEN2"
		e.ExhaustionBudget = "max_continuations"
		e.ExhaustionLimit = 1
	}))

	r = Fold(events)["job_A"]
	if r.Status != StatusExhausted || r.Reason != "delegate_turn_budget_exhausted" || r.TerminalGen != "GEN1" {
		t.Fatalf("later terminal event replaced exhausted state: %+v", r)
	}
	if r.ExhaustionBudget != "max_turns" || r.ExhaustionLimit != 500 {
		t.Fatalf("later terminal event replaced exhaustion metadata: %+v", r)
	}
}

func TestFoldAppliesEventsInSeqOrder(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobFinished, 3, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN2"
		}),
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN1"
		}),
	}
	r := Fold(events)["job_A"]
	if r.TerminalGen != "GEN1" {
		t.Errorf("terminal_generation = %q, want GEN1 from lower seq event", r.TerminalGen)
	}
}

func TestFoldNotificationStateTransitions(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) { e.Status = StatusCompleted; e.TerminalGen = "GEN1" }),
		ev(EventJobNotificationPending, 3, "job_A", func(e *Event) { e.TerminalGen = "GEN1" }),
		ev(EventJobNotificationDelivered, 4, "job_A", func(e *Event) { e.TerminalGen = "GEN1" }),
	}
	r := Fold(events)["job_A"]
	if r.NotifyState != NotifyDelivered {
		t.Errorf("notify state = %q, want delivered", r.NotifyState)
	}
}

func TestFoldNotificationPendingDoesNotDowngradeDelivered(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) { e.Status = StatusCompleted; e.TerminalGen = "GEN1" }),
		ev(EventJobNotificationDelivered, 3, "job_A", func(e *Event) { e.TerminalGen = "GEN1" }),
		ev(EventJobNotificationPending, 4, "job_A", func(e *Event) { e.TerminalGen = "GEN1" }),
	}
	r := Fold(events)["job_A"]
	if r.NotifyState != NotifyDelivered {
		t.Errorf("notify state = %q, want delivered", r.NotifyState)
	}
}

func TestFoldIgnoresNotificationsForDiscardedTerminalGeneration(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN1"
		}),
		ev(EventJobFinished, 3, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN2"
		}),
		ev(EventJobNotificationPending, 4, "job_A", func(e *Event) { e.TerminalGen = "GEN2" }),
		ev(EventJobNotificationDelivered, 5, "job_A", func(e *Event) { e.TerminalGen = "GEN2" }),
	}
	r := Fold(events)["job_A"]
	if r.TerminalGen != "GEN1" {
		t.Errorf("terminal_generation = %q, want GEN1 (first wins)", r.TerminalGen)
	}
	if r.NotifyState != NotifyNotArmed {
		t.Errorf("notify state = %q, want not_armed", r.NotifyState)
	}
}

func TestFoldStoresJobProvenanceFromStartedEvent(t *testing.T) {
	p := provenance.WithWatch(nil, "watch_A", "wg_1", "wd_1", "session_1", "caller")
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "session_1"
			e.VisibleToSession = "session_1"
			e.Provenance = p
		}),
	}

	rec := Fold(events)["job_A"]
	if rec == nil {
		t.Fatal("job_A missing")
	}
	if !provenance.ContainsWatch(rec.Provenance, "watch_A", "wg_1") {
		t.Fatalf("record provenance = %+v, want watch_A/wg_1", rec.Provenance)
	}
}

func TestFoldStoresRicherJobProvenanceFromFinishedEvent(t *testing.T) {
	startProvenance := provenance.WithWatch(nil, "watch_start", "wg_1", "wd_start", "session_1", "caller")
	finishProvenance := provenance.WithWatch(startProvenance, "watch_finish", "wg_1", "wd_finish", "session_1", "caller")
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "session_1"
			e.VisibleToSession = "session_1"
			e.Provenance = startProvenance
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN1"
			e.Provenance = finishProvenance
		}),
	}

	rec := Fold(events)["job_A"]
	if rec == nil {
		t.Fatal("job_A missing")
	}
	if !provenance.ContainsWatch(rec.Provenance, "watch_start", "wg_1") ||
		!provenance.ContainsWatch(rec.Provenance, "watch_finish", "wg_1") {
		t.Fatalf("record provenance = %+v, want terminal provenance with start and finish watches", rec.Provenance)
	}
}

func TestFoldStoresNotificationProvenanceFromPendingEvent(t *testing.T) {
	p := provenance.WithWatch(nil, "watch_A", "wg_1", "wd_1", "session_1", "caller")
	events := []Event{
		ev(EventJobStarted, 1, "job_A", func(e *Event) {
			e.Type = JobShell
			e.OwnerSessionID = "session_1"
			e.VisibleToSession = "session_1"
		}),
		ev(EventJobFinished, 2, "job_A", func(e *Event) {
			e.Status = StatusCompleted
			e.TerminalGen = "GEN1"
		}),
		ev(EventJobNotificationPending, 3, "job_A", func(e *Event) {
			e.TerminalGen = "GEN1"
			e.Provenance = p
		}),
	}

	rec := Fold(events)["job_A"]
	if rec == nil {
		t.Fatal("job_A missing")
	}
	if !provenance.ContainsWatch(rec.NotificationProvenance, "watch_A", "wg_1") {
		t.Fatalf("notification provenance = %+v, want watch_A/wg_1", rec.NotificationProvenance)
	}
}

// A registry row written before the snapshot carried a receiver still folds — to
// an empty receiver, which is the truth about it, not to a dropped watch.
func TestFoldWatchesToleratesRegistryRowWithoutConfigSnapshot(t *testing.T) {
	t.Parallel()
	events := []Event{{
		Seq:     1,
		Kind:    EventWatchRegistered,
		WatchID: "w1",
		Watch: &WatchEvent{
			Generation:       "g1",
			OwnerSessionID:   "02wMz5TxvEMoJEDTDGOTil",
			VisibleSessionID: "02wMz5TxvEMoJEDTDGOTil",
			Target:           "job_x",
			ConfigHash:       "sha256:old",
		},
	}}
	w := FoldWatches(events)["w1"]
	if w == nil {
		t.Fatalf("watch dropped from the fold of a snapshot-less row")
	}
	if w.ReceiverSessionID != "" || w.ReceiverDelegateID != "" {
		t.Errorf("legacy row receiver = %q/%q, want both empty", w.ReceiverSessionID, w.ReceiverDelegateID)
	}
}

func TestEventJSONRoundTrip(t *testing.T) {
	ts := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	e := Event{
		Kind:        EventJobStarted,
		Seq:         1,
		TS:          ts,
		JobID:       "job_X",
		Type:        JobShell,
		Command:     "make test",
		Description: "run tests",
		StartedAt:   &ts,
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got Event
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Kind != EventJobStarted || got.JobID != "job_X" || got.Command != "make test" {
		t.Errorf("round trip mismatch: %+v", got)
	}
	if got.Type != JobShell {
		t.Errorf("Type: got %q, want %q", got.Type, JobShell)
	}
	if got.Description != "run tests" {
		t.Errorf("Description: got %q, want %q", got.Description, "run tests")
	}
	if got.StartedAt == nil || !got.StartedAt.Equal(ts) {
		t.Errorf("StartedAt: got %v, want %v", got.StartedAt, ts)
	}
	// Absent fields must stay absent in the wire form (omitempty).
	if got.Status != "" {
		t.Errorf("status should be empty, got %q", got.Status)
	}
}

func TestWatchRegistryEventJSONRoundTrip(t *testing.T) {
	raw := []byte(`{"kind":"watch_registered","watch_id":"watch_A","watch":{"generation":"wg_1","owner_session_id":"owner","visible_session_id":"owner","target":"job_1","send_to":"dlg_obs","config_hash":"hash_A"}}`)
	var e Event
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatalf("unmarshal watch event: %v", err)
	}
	if e.Kind != EventWatchRegistered || e.WatchID != "watch_A" || e.Watch == nil || e.Watch.SendTo != "dlg_obs" {
		t.Fatalf("event = %+v, want watch registry payload", e)
	}
	out, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal watch event: %v", err)
	}
	if !bytes.Contains(out, []byte(`"watch_id":"watch_A"`)) || !bytes.Contains(out, []byte(`"send_to":"dlg_obs"`)) {
		t.Fatalf("encoded watch event = %s", out)
	}
}

func TestEventKindsAreStable(t *testing.T) {
	want := map[EventKind]string{
		EventJobStarted:               "job_started",
		EventJobFinished:              "job_finished",
		EventJobNotificationPending:   "job_notification_pending",
		EventJobNotificationDelivered: "job_notification_delivered",
		EventWatchSendPending:         "watch_send_pending",
		EventWatchSendDelivered:       "watch_send_delivered",
		EventWatchSendDropped:         "watch_send_dropped",
		EventWatchSendEvicted:         "watch_send_evicted",
		EventWatchRegistered:          "watch_registered",
		EventWatchCleared:             "watch_cleared",
	}
	for k, s := range want {
		if string(k) != s {
			t.Errorf("event kind %v should serialize as %q", k, s)
		}
	}
}

func TestApplyPreservesTerminalAndWatchFold(t *testing.T) {
	t.Parallel()
	events := []Event{
		{Seq: 1, Kind: EventJobStarted, JobID: "job_one", Type: JobShell},
		{Seq: 2, Kind: EventJobFinished, JobID: "job_one", Status: StatusCompleted, TerminalGen: "first"},
		{Seq: 3, Kind: EventJobFinished, JobID: "job_one", Status: StatusFailed, TerminalGen: "second"},
		{Seq: 4, Kind: EventWatchRegistered, WatchID: "watch_one", Watch: &WatchEvent{Generation: "g", OwnerSessionID: "owner", VisibleSessionID: "owner", Target: "job_one", ConfigHash: "hash", Config: &WatchConfigSnapshot{ReceiverSessionID: "parent"}}},
		{Seq: 5, Kind: EventWatchCleared, WatchID: "watch_one", Watch: &WatchEvent{Generation: "wrong", EndReason: "wrong"}},
		{Seq: 6, Kind: EventWatchCleared, WatchID: "watch_one", Watch: &WatchEvent{Generation: "g", EndReason: "cleared"}},
	}
	jobs := make(map[string]*JobRecord)
	watches := make(map[string]*WatchRecord)
	for _, event := range events {
		Apply(jobs, watches, event)
	}
	if jobs["job_one"].Status != StatusCompleted || jobs["job_one"].TerminalGen != "first" {
		t.Fatalf("terminal authority regressed: %+v", jobs["job_one"])
	}
	if watch := watches["watch_one"]; watch.Active || watch.EndReason != "cleared" || watch.ReceiverSessionID != "parent" {
		t.Fatalf("watch generation or receiver lost: %+v", watch)
	}
}

func TestFoldTakesTheEndThatWasSeen(t *testing.T) {
	started, ended := time.Unix(1, 0).UTC(), time.Unix(3, 0).UTC()
	code := 0
	start := Event{Kind: EventJobStarted, Seq: 1, JobID: "job", Type: JobShell, StartedAt: &started}
	lost := Reconcile(map[string]*JobRecord{"job": {JobID: "job", Status: StatusRunning}}, nil, time.Unix(2, 0).UTC())[0]
	lostNotice := Event{Kind: EventJobNotificationPending, JobID: "job", TerminalGen: lost.TerminalGen}
	seen := Event{Kind: EventJobFinished, JobID: "job", Status: StatusCompleted, Reason: "exit_zero", ExitCode: &code, EndedAt: &ended, OutputBytes: 7, TerminalGen: "seen"}
	seenNotice := Event{Kind: EventJobNotificationPending, JobID: "job", TerminalGen: "seen"}
	number := func(seq int64, e Event) Event { e.Seq = seq; return e }

	for _, test := range []struct {
		name   string
		events []Event
		notify NotifyState
	}{
		{"after the lost one", []Event{start, number(2, lost), number(3, lostNotice), number(4, seen)}, NotifyNotArmed},
		{"with its notice", []Event{start, number(2, lost), number(3, lostNotice), number(4, seen), number(5, seenNotice)}, NotifyPending},
		{"with a repeated number", []Event{start, number(2, lost), number(3, lostNotice), number(2, seen), number(3, seenNotice)}, NotifyPending},
		{"with a lower number", []Event{start, number(4, lost), number(5, lostNotice), number(2, seen), number(3, seenNotice)}, NotifyPending},
	} {
		t.Run(test.name, func(t *testing.T) {
			for name, record := range map[string]*JobRecord{
				"whole journal": Fold(test.events)["job"],
				"in file order": foldOrderedEvents(slices.Clone(test.events))["job"],
			} {
				if record.Status != StatusCompleted || record.Reason != "exit_zero" || record.ExitCode == nil || *record.ExitCode != 0 ||
					record.OutputBytes != 7 || !record.EndedAt.Equal(ended) || record.TerminalGen != "seen" {
					t.Errorf("%s: record = %+v, want the end that was seen", name, record)
				}
				if record.NotifyState != test.notify {
					t.Errorf("%s: notice is %q, want %q", name, record.NotifyState, test.notify)
				}
			}
		})
	}
}

func TestFoldKeepsTheEndThatWasSeen(t *testing.T) {
	first := Event{Kind: EventJobFinished, Seq: 2, JobID: "job", Status: StatusStopped, Reason: "cancelled", TerminalGen: "first"}
	for name, later := range map[string]Event{
		"a second end":     {Kind: EventJobFinished, Seq: 3, JobID: "job", Status: StatusCompleted, Reason: "exit_zero", TerminalGen: "second"},
		"a lost one":       Reconcile(map[string]*JobRecord{"job": {JobID: "job", Status: StatusRunning}}, nil, time.Unix(2, 0).UTC())[0],
		"an end of no use": {Kind: EventJobFinished, Seq: 3, JobID: "job", Status: StatusRunning, TerminalGen: "second"},
	} {
		t.Run(name, func(t *testing.T) {
			later.Seq = 3
			start := Event{Kind: EventJobStarted, Seq: 1, JobID: "job", Type: JobShell}
			if record := Fold([]Event{start, first, later})["job"]; record.TerminalGen != "first" || record.Status != StatusStopped {
				t.Fatalf("record = %+v, want the first end", record)
			}
		})
	}
	lost := Reconcile(map[string]*JobRecord{"job": {JobID: "job", Status: StatusRunning}}, nil, time.Unix(2, 0).UTC())[0]
	unfinished := Event{Kind: EventJobFinished, JobID: "job", Status: StatusRunning, TerminalGen: "second"}
	if record := foldOrderedEvents([]Event{lost, unfinished})["job"]; record.TerminalGen != lost.TerminalGen || record.Status != StatusStopped {
		t.Fatalf("record = %+v, want the lost end over one that names no end", record)
	}
}

func TestJobRecordCloneSharesNoMutableState(t *testing.T) {
	for depth := 2; depth <= 5; depth++ {
		var rec JobRecord
		aliascheck.Populate(reflect.ValueOf(&rec).Elem(), depth)

		clone := rec.Clone()

		if !reflect.DeepEqual(&rec, clone) {
			t.Fatalf("depth %d: clone differs from its original", depth)
		}
		if shared := aliascheck.FindSharedStorage(reflect.ValueOf(&rec), reflect.ValueOf(clone), "JobRecord"); shared != "" {
			t.Fatalf("depth %d: %s", depth, shared)
		}
	}
}

func TestJobRecordCloneOfNilIsNil(t *testing.T) {
	var rec *JobRecord
	if rec.Clone() != nil {
		t.Fatal("nil record cloned to non-nil")
	}
}

func TestNewTerminalGenerationUnique(t *testing.T) {
	a := NewTerminalGeneration()
	b := NewTerminalGeneration()
	if a == "" || b == "" || a == b {
		t.Errorf("terminal generations should be non-empty and unique: %q %q", a, b)
	}
	if len(a) != 22 || len(b) != 22 {
		t.Fatalf("terminal generations should be 22 characters: %q %q", a, b)
	}
	if err := identifier.ValidateTerminalGeneration(a); err != nil {
		t.Fatalf("terminal generation %q: %v", a, err)
	}
}

func TestDedupeKeyComposition(t *testing.T) {
	r := &JobRecord{JobID: "job_A", VisibleToSession: "S1", TerminalGen: "GEN1"}
	k := r.DedupeKey()
	if k != (DedupeKey{VisibleSessionID: "S1", JobID: "job_A", TerminalGen: "GEN1"}) {
		t.Errorf("dedupe key = %+v", k)
	}
}

func TestShouldDeliver(t *testing.T) {
	cases := []struct {
		state NotifyState
		want  bool
	}{
		{NotifyNotArmed, false},
		{NotifyPending, true},
		{NotifyDelivered, false},
	}
	for _, c := range cases {
		r := &JobRecord{NotifyState: c.state}
		if got := ShouldDeliver(r); got != c.want {
			t.Errorf("ShouldDeliver(%q) = %v, want %v", c.state, got, c.want)
		}
	}
}

func TestReconcileFinalizesLostRunningJobs(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	recs := map[string]*JobRecord{
		"job_live":   {JobID: "job_live", Status: StatusRunning, VisibleToSession: "S1"},
		"job_lost_b": {JobID: "job_lost_b", Status: StatusRunning, VisibleToSession: "S1"},
		"job_lost_a": {JobID: "job_lost_a", Status: StatusRunning, VisibleToSession: "S1"},
		"job_done":   {JobID: "job_done", Status: StatusCompleted, VisibleToSession: "S1"},
	}
	live := map[string]bool{"job_live": true}

	events := Reconcile(recs, live, now)

	wantJobIDs := []string{"job_lost_a", "job_lost_b"}
	if len(events) != len(wantJobIDs) {
		t.Fatalf("expected %d reconcile events, got %d: %+v", len(wantJobIDs), len(events), events)
	}
	for i, wantJobID := range wantJobIDs {
		e := events[i]
		if e.JobID != wantJobID || e.Kind != EventJobFinished {
			t.Errorf("event[%d] finalized wrong job: %+v", i, e)
		}
		if e.Status != StatusStopped || e.Reason != "runtime_lost" {
			t.Errorf("event[%d] status/reason = %q/%q, want stopped/runtime_lost", i, e.Status, e.Reason)
		}
		if e.TerminalGen == "" {
			t.Errorf("event[%d] must carry a minted terminal_generation", i)
		}
		if !e.TS.Equal(now) {
			t.Errorf("event[%d] ts = %v, want %v", i, e.TS, now)
		}
		if e.EndedAt == nil || !e.EndedAt.Equal(now) {
			t.Errorf("event[%d] ended_at = %v, want %v", i, e.EndedAt, now)
		}
	}
	if events[0].TerminalGen == events[1].TerminalGen {
		t.Errorf("each lost job must receive a distinct terminal_generation; both got %q", events[0].TerminalGen)
	}
}

func TestReconcileIsIdempotentOnSecondPass(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	recs := map[string]*JobRecord{
		"job_lost": {JobID: "job_lost", Status: StatusRunning, VisibleToSession: "S1"},
	}
	live := map[string]bool{}

	first := Reconcile(recs, live, now)
	if len(first) != 1 {
		t.Fatalf("expected first reconcile to return 1 event, got %d: %+v", len(first), first)
	}
	// Apply the first pass, then re-fold and reconcile again: no new events.
	applyEvent(recs["job_lost"], first[0])
	second := Reconcile(recs, live, now)
	if len(second) != 0 {
		t.Errorf("second reconcile should be a no-op, got %+v", second)
	}
}

func TestGeneratedJobstoreIDsUseIdentifierDomains(t *testing.T) {
	const owner = "02wMz5TxvEMoJEDTDGOTil"
	tests := []struct {
		name     string
		newID    func() string
		validate func(string) error
		prefix   string
	}{
		{"job", func() string { return NewJobID(owner) }, identifier.ValidateJobID, "job_"},
		{"watch", NewWatchID, identifier.ValidateWatchID, "watch_"},
		{"watch generation", NewWatchGeneration, identifier.ValidateWatchGeneration, "wg_"},
		{"watch delivery", NewWatchSendDeliveryID, identifier.ValidateWatchDeliveryID, "wd_"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.newID()
			if !strings.HasPrefix(got, tt.prefix) {
				t.Fatalf("ID = %q, want prefix %s", got, tt.prefix)
			}
			if err := tt.validate(got); err != nil {
				t.Fatalf("validate %q: %v", got, err)
			}
		})
	}
}

// TestWatchSendState_TimestampsAlwaysShipOnWire locks in that CreatedAt and
// UpdatedAt have no "omitempty" tag: encoding/json can never omit a struct
// value regardless of the tag, so both keys ship even for the zero
// time.Time. WatchSendState is purely internal durable job-store state (no
// external wire consumer decodes for key absence), so the tag was already a
// no-op lie.
func TestWatchSendState_TimestampsAlwaysShipOnWire(t *testing.T) {
	data, err := json.Marshal(WatchSendState{})
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, `"created_at":`) {
		t.Errorf("expected created_at key present even for zero time.Time, got %s", got)
	}
	if !strings.Contains(got, `"updated_at":`) {
		t.Errorf("expected updated_at key present even for zero time.Time, got %s", got)
	}
}

// TestJobRecord_BackgroundAndPhaseStayOffTheWire keeps the JobRecord JSON
// shape unchanged. An unmarked journal start carries no background evidence;
// Phase remains live-only.
func TestJobRecord_BackgroundAndPhaseStayOffTheWire(t *testing.T) {
	start := time.Unix(1, 0).UTC()
	folded := Fold([]Event{
		ev(EventJobStarted, 1, "job_bg", func(e *Event) {
			e.Type = JobShell
			e.Command = "npm run dev"
			e.OwnerSessionID = "S1"
			e.VisibleToSession = "S1"
			e.StartedAt = &start
		}),
	})["job_bg"]
	if folded == nil {
		t.Fatal("expected record for job_bg")
	}
	if folded.Background || folded.Phase != "" {
		t.Fatalf("folded record claims background/phase the log never carried: %+v", folded)
	}

	live := *folded
	live.Background = true
	live.Phase = "process_running"
	b, err := json.Marshal(live)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	if _, ok := wire["background"]; ok {
		t.Errorf("background reached the wire: %s", b)
	}
	if _, ok := wire["phase"]; ok {
		t.Errorf("phase reached the wire: %s", b)
	}
	if !live.Background || live.Phase != "process_running" {
		t.Errorf("live record lost its in-memory background/phase: %+v", live)
	}
}

func TestFoldBackgroundEvidenceSurvivesTerminal(t *testing.T) {
	var start Event
	if err := json.Unmarshal([]byte(`{"kind":"job_started","seq":1,"job_id":"bg","type":"shell","background":true}`), &start); err != nil {
		t.Fatal(err)
	}
	finished := Event{Kind: EventJobFinished, Seq: 2, JobID: "bg", Status: StatusFailed, TerminalGen: "first"}
	duplicateStart := Event{Kind: EventJobStarted, Seq: 3, JobID: "bg", Type: JobShell}
	duplicateFinish := Event{Kind: EventJobFinished, Seq: 4, JobID: "bg", Status: StatusCompleted, TerminalGen: "duplicate"}
	events := []Event{start, finished, duplicateStart, duplicateFinish}
	assertRecord := func(t *testing.T, record *JobRecord) {
		t.Helper()
		if record == nil || !record.Background || record.Status != StatusFailed || record.TerminalGen != "first" {
			t.Fatalf("fold lost background evidence or first terminal outcome: %+v", record)
		}
	}
	t.Run("full fold", func(t *testing.T) { assertRecord(t, Fold(events)["bg"]) })
	t.Run("incremental apply", func(t *testing.T) {
		records := make(map[string]*JobRecord)
		for _, event := range events {
			Apply(records, nil, event)
		}
		assertRecord(t, records["bg"])
	})
	t.Run("event JSON round trip", func(t *testing.T) {
		data, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		var roundTrip Event
		if err := json.Unmarshal(data, &roundTrip); err != nil {
			t.Fatal(err)
		}
		assertRecord(t, Fold([]Event{roundTrip, finished})["bg"])
	})
	t.Run("unmarked history", func(t *testing.T) {
		var unmarked Event
		if err := json.Unmarshal([]byte(`{"kind":"job_started","seq":1,"job_id":"old","type":"shell"}`), &unmarked); err != nil {
			t.Fatal(err)
		}
		if record := Fold([]Event{unmarked})["old"]; record == nil || record.Background {
			t.Fatalf("unmarked history claimed background evidence: %+v", record)
		}
	})
}

func TestStatusIsTerminal(t *testing.T) {
	terminal := []Status{StatusCompleted, StatusFailed, StatusCancelled, StatusStopped}
	for _, s := range terminal {
		if !s.IsTerminal() {
			t.Errorf("Status %q should be terminal", s)
		}
	}
	if StatusRunning.IsTerminal() {
		t.Errorf("Status %q should not be terminal", StatusRunning)
	}
}

func TestStatusIsTerminal_Exhausted(t *testing.T) {
	if !StatusExhausted.IsTerminal() {
		t.Fatal("exhausted status is not terminal")
	}
}

func TestNewJobIDFormatAndUniqueness(t *testing.T) {
	const owner = "02wMz5TxvEMoJEDTDGOTil"
	a := NewJobID(owner)
	b := NewJobID(owner)
	if !strings.HasPrefix(a, "job_") {
		t.Errorf("job id %q should start with job_", a)
	}
	if a == b {
		t.Errorf("two job ids should differ: %q == %q", a, b)
	}
	if len(a) != len("job_")+22+1+12 {
		t.Errorf("job id %q has unexpected length %d", a, len(a))
	}
}

func TestJobTranscriptRef(t *testing.T) {
	t.Parallel()
	// Nil record.
	if got := JobTranscriptRef(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	// Shell job.
	if got := JobTranscriptRef(&JobRecord{Type: JobShell, JobID: "job_123"}); got != "job:job_123" {
		t.Fatalf("shell: %q", got)
	}
	// Non-shell job.
	if got := JobTranscriptRef(&JobRecord{Type: JobType("other"), JobID: "job_123"}); got != "" {
		t.Fatalf("non-shell: %q", got)
	}
}

func TestShellTranscriptRef(t *testing.T) {
	t.Parallel()
	if got := ShellTranscriptRef("job_abc"); got != "job:job_abc" {
		t.Fatalf("ShellTranscriptRef = %q", got)
	}
}

func TestRetirementReadyReadsOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.CheckRetirementReady(); err != nil {
		t.Fatalf("ready store reported not ready: %v", err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(path, original, 0o644); err != nil {
			t.Error(err)
		}
	})
	if err := store.CheckRetirementReady(); err == nil {
		t.Fatal("readiness accepted a corrupt original journal")
	}
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckRetirementReady(); err != nil {
		t.Fatalf("readiness did not recover after the original bytes were restored: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

// failingReadFS is the filesystem fault seam for the sticky-read case: stat is
// forwarded to the wrapped store so the store sees the real file identity, but
// the read itself always fails. It stands in for an unreadable primary.
type failingReadFS struct{ afero.Fs }

func (f failingReadFS) Open(string) (afero.File, error) {
	return nil, errors.New("injected read failure")
}

// TestRetirementReadySurfacesStickyReadFailure proves readiness reports an
// unreadable primary instead of trusting the previously cached bytes.
func TestRetirementReadySurfacesStickyReadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	store.fs = failingReadFS{store.fs}
	if err := store.CheckRetirementReady(); err == nil {
		t.Fatal("readiness trusted cached bytes when the primary became unreadable")
	}
}
